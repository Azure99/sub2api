package service

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// OpenAIResultSource binds a selected local row to the credential row used by
// an upstream attempt. Protection controls result writes, not outbound policy.
type OpenAIResultSource struct {
	Selected                  *Account
	Credential                *Account
	RequireCurrentAccessToken bool
	Protection                OpenAIResultProtection
	SentBearer                string
}

type OpenAIResultProtection uint8

const (
	OpenAIResultProtectSource OpenAIResultProtection = iota
	OpenAIResultProtectDeviceTarget
)

func OpenAIStrictResultSource(source *OpenAIResultSource) *OpenAIResultSource {
	if source == nil || source.Protection == OpenAIResultProtectDeviceTarget {
		return nil
	}
	return source
}

type OpenAIResultTarget uint8

const (
	OpenAIResultSelectedTarget OpenAIResultTarget = iota
	OpenAIResultCredentialTarget
)

type OpenAIResultWrite struct {
	Matched bool
}

// OpenAIResultMatchPolicy distinguishes owner facts from authentication effects.
// Unknown owners still use the complete tuple for owner facts.
type OpenAIResultMatchPolicy uint8

const (
	OpenAIResultMatchAccessToken OpenAIResultMatchPolicy = iota
	OpenAIResultMatchOwnerFact
)

type OpenAIResultRepository interface {
	MergeOpenAIResultPATMetadata(context.Context, *OpenAIResultSource, map[string]any) (OpenAIResultWrite, error)
	SetOpenAIResult401(
		ctx context.Context,
		source *OpenAIResultSource,
		diagnosis OpenAI401Diagnosis,
	) (OpenAI401Effect, error)
	SetOpenAIResultError(
		ctx context.Context,
		source *OpenAIResultSource,
		reason string,
		policy OpenAIResultMatchPolicy,
	) (OpenAIResultWrite, error)
	SetOpenAIResultPenaltyCooldown(
		ctx context.Context,
		source *OpenAIResultSource,
		until time.Time,
		reason string,
	) (OpenAIResultWrite, error)
	SetOpenAIResultOverloaded(
		ctx context.Context,
		source *OpenAIResultSource,
		until time.Time,
	) (OpenAIResultWrite, error)
	SetOpenAIResultModelRateLimit(
		ctx context.Context,
		source *OpenAIResultSource,
		scope string,
		resetAt time.Time,
		reason string,
	) (OpenAIResultWrite, error)
	UpdateOpenAIResultUsage(
		ctx context.Context,
		source *OpenAIResultSource,
		updates map[string]any,
	) (OpenAIResultWrite, error)
}

func mustOpenAIResultRepository(repository AccountRepository) OpenAIResultRepository {
	resultRepository, supportsSourceWrites := repository.(OpenAIResultRepository)
	if !supportsSourceWrites {
		panic("account repository does not support OpenAI result source writes")
	}
	return resultRepository
}

type OpenAIDeviceSchedulingThresholdRepository interface {
	ApplyOpenAIDeviceSchedulingThreshold(
		ctx context.Context,
		accountID int64,
		parentID *int64,
		thresholds map[string]int,
	) (*OpenAIResultSource, bool, error)
}

// Credential-specific 403 effects belong to the actual bearer while retaining
// the selected row as the target of the existing penalty policy.
func openAIResultSourceForError(source *OpenAIResultSource, statusCode int, body []byte) *OpenAIResultSource {
	if source == nil || source.RequireCurrentAccessToken {
		return source
	}
	if statusCode != http.StatusForbidden || !openAIStreamCredentialAuthFailure(body) {
		return source
	}
	authenticationSource := *source
	authenticationSource.RequireCurrentAccessToken = true
	return &authenticationSource
}

func matchOpenAIResultRoute(expected, current *Account) bool {
	if current.ID != expected.ID || current.Platform != expected.Platform || current.Type != expected.Type {
		return false
	}
	if current.GetCodexFingerprintMode() != expected.GetCodexFingerprintMode() {
		return false
	}
	if current.IsOpenAIAgentIdentity() != expected.IsOpenAIAgentIdentity() {
		return false
	}
	if current.IsOpenAIPersonalAccessToken() != expected.IsOpenAIPersonalAccessToken() {
		return false
	}
	return reflect.DeepEqual(current.ProxyID, expected.ProxyID)
}

// MatchOpenAIResultSource compares both rows while the repository holds their
// locks. Authentication effects use the actual AT; owner facts can survive a
// normal rotation of an already confirmed owner.
func MatchOpenAIResultSource(expected *OpenAIResultSource, selected, credential *Account, policy OpenAIResultMatchPolicy) bool {
	if !matchOpenAIResultRoute(expected.Selected, selected) {
		return false
	}
	if !reflect.DeepEqual(selected.ParentAccountID, expected.Selected.ParentAccountID) {
		return false
	}
	if !matchOpenAIResultRoute(expected.Credential, credential) || credential.IsShadow() {
		return false
	}
	if selected.IsShadow() {
		if selected.ParentAccountID == nil || *selected.ParentAccountID != credential.ID {
			return false
		}
	} else if selected.ID != credential.ID {
		return false
	}
	if policy == OpenAIResultMatchOwnerFact && !expected.RequireCurrentAccessToken {
		return matchOpenAIResultOwnerFact(expected.Credential, credential)
	}
	if expected.Credential.GetOpenAIAccessToken() != credential.GetOpenAIAccessToken() {
		return false
	}
	return sameOpenAIRefreshOwnerAndProxy(expected.Credential, credential)
}

// Legacy results retain ID-based effects while their actual write target is
// legacy. Ordinary device targets retain the source that produced the result.
func MatchOpenAIResultWrite(expected *OpenAIResultSource, selected, credential *Account, target OpenAIResultTarget, policy OpenAIResultMatchPolicy) bool {
	if expected.Protection != OpenAIResultProtectDeviceTarget {
		if selected == nil || credential == nil {
			return false
		}
		return MatchOpenAIResultSource(expected, selected, credential, policy)
	}
	if target == OpenAIResultSelectedTarget {
		if selected == nil {
			return false
		}
		if !selected.IsOpenAIOAuth() || selected.GetCodexFingerprintMode() != codexFingerprintDevice {
			return true
		}
		if selected.IsShadow() && !reflect.DeepEqual(selected.ParentAccountID, expected.Selected.ParentAccountID) {
			return false
		}
		if credential == nil {
			return false
		}
		if credential.IsOpenAIAgentIdentity() {
			return true
		}
		if expected.SentBearer == "" || expected.SentBearer != expected.Credential.GetOpenAIAccessToken() {
			return false
		}
		return MatchOpenAIResultSource(expected, selected, credential, policy)
	}
	if target != OpenAIResultCredentialTarget {
		panic("unknown OpenAI result write target")
	}
	if credential == nil {
		return false
	}
	if !credential.IsOpenAIOAuth() || credential.GetCodexFingerprintMode() != codexFingerprintDevice {
		return true
	}
	if credential.IsOpenAIAgentIdentity() {
		return true
	}
	if expected.SentBearer == "" || expected.SentBearer != expected.Credential.GetOpenAIAccessToken() {
		return false
	}
	credentialSource := *expected
	credentialSource.Selected = expected.Credential
	return MatchOpenAIResultSource(&credentialSource, credential, credential, policy)
}

// Legacy accounts may persist only the organization ID used by quota calls.
func openAIQuotaWorkspaceID(account *Account) string {
	if workspace := strings.TrimSpace(account.GetCredential("chatgpt_account_id")); workspace != "" {
		return workspace
	}
	return strings.TrimSpace(account.GetCredential("organization_id"))
}

func matchOpenAIResultTuple(before, after *Account) bool {
	for _, key := range []string{"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		if !reflect.DeepEqual(before.Credentials[key], after.Credentials[key]) {
			return false
		}
	}
	return openAIQuotaWorkspaceID(before) == openAIQuotaWorkspaceID(after)
}

// Confirmed owner facts remain valid across normal token rotation. An unknown
// owner continues to require the complete authentication tuple.
func matchOpenAIResultOwnerFact(before, after *Account) bool {
	if confirmedOpenAIRefreshUser(before) == "" || confirmedOpenAIRefreshUser(after) == "" {
		return matchOpenAIResultTuple(before, after)
	}
	if strings.TrimSpace(before.GetChatGPTAccountID()) == "" || strings.TrimSpace(after.GetChatGPTAccountID()) == "" {
		return matchOpenAIResultTuple(before, after)
	}
	return sameOpenAIRefreshOwnerAndProxy(before, after)
}

func (s *OpenAIGatewayService) getOpenAIResultToken(ctx context.Context, selected *Account) (string, *OpenAIResultSource, error) {
	if err := validateOpenAIHTTPRecoverySelectedAccount(ctx, selected); err != nil {
		return "", nil, err
	}
	if selected.Platform != PlatformOpenAI || selected.GetCodexFingerprintMode() != codexFingerprintDevice || !selected.IsOpenAIOAuth() {
		credential, err := s.getAccessTokenWithCredential(ctx, selected)
		if err != nil {
			return "", nil, err
		}
		source := openAIResultSourceForAttempt(selected, credential.Credential)
		if source != nil {
			source.SentBearer = credential.Token
		}
		return credential.Token, source, nil
	}
	credential, err := resolveCredentialAccount(ctx, s.accountRepo, selected)
	if err != nil {
		return "", nil, err
	}
	if err := validateOpenAIHTTPRecoveryParsedCredentials(ctx, selected, credential); err != nil {
		return "", nil, err
	}
	if selected.IsShadow() && openAIAttemptCredentials(ctx, selected) == nil {
		ctx = withOpenAIAttemptCredentials(ctx, selected, credential)
	}
	if credential.IsOpenAIAgentIdentity() {
		actual, err := s.getAccessTokenWithCredential(ctx, selected)
		if err != nil {
			return "", nil, err
		}
		source := openAIResultSourceForAttempt(selected, actual.Credential)
		return actual.Token, source, nil
	}
	actual := credential
	token := credential.GetOpenAIAccessToken()
	if s.openAITokenProvider == nil && token == "" {
		return "", nil, fmt.Errorf("access_token not found in credentials")
	}
	if s.openAITokenProvider != nil {
		token, actual, err = s.openAITokenProvider.GetAccessTokenWithSource(ctx, credential)
		if err != nil {
			return "", nil, err
		}
	}
	source := &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(selected),
		Credential: snapshotOAuthRefreshAccount(actual),
		SentBearer: token,
	}
	if err := s.readAndValidateOpenAIHTTPRecoverySource(ctx, source); err != nil {
		return "", nil, err
	}
	return token, source, nil
}

type OpenAI401Diagnosis struct {
	PermanentReason      string
	MissingRefreshReason string
	CooldownReason       string
	Until                time.Time
}

type OpenAI401Effect struct {
	OpenAIResultWrite
	Permanent  bool
	Invalidate bool
	Reason     string
	Until      time.Time
}

func (diagnosis OpenAI401Diagnosis) Resolve(credential *Account) OpenAI401Effect {
	if diagnosis.PermanentReason != "" {
		return OpenAI401Effect{
			Permanent: true,
			Reason:    diagnosis.PermanentReason,
		}
	}
	if strings.TrimSpace(credential.GetOpenAIRefreshToken()) == "" {
		return OpenAI401Effect{
			Permanent:  true,
			Invalidate: true,
			Reason:     diagnosis.MissingRefreshReason,
		}
	}
	return OpenAI401Effect{
		Invalidate: true,
		Reason:     diagnosis.CooldownReason,
		Until:      diagnosis.Until,
	}
}

func classifyOpenAIOAuth401(body []byte, upstreamMessage string, until time.Time) OpenAI401Diagnosis {
	diagnosis := OpenAI401Diagnosis{Until: until}
	code := extractUpstreamErrorCode(body)
	if code == "token_invalidated" || code == "token_revoked" {
		diagnosis.PermanentReason = "Token revoked (401): account authentication permanently revoked"
		if upstreamMessage != "" {
			diagnosis.PermanentReason = "Token revoked (401): " + upstreamMessage
		}
		return diagnosis
	}
	if gjson.GetBytes(body, "detail").String() == "Unauthorized" {
		diagnosis.PermanentReason = "Unauthorized (401): account authentication failed permanently"
		if upstreamMessage != "" {
			diagnosis.PermanentReason = "Unauthorized (401): " + upstreamMessage
		}
		return diagnosis
	}
	diagnosis.MissingRefreshReason = "Authentication failed (401): refresh_token missing, cannot recover"
	diagnosis.CooldownReason = "Authentication failed (401): invalid or expired credentials"
	if upstreamMessage != "" {
		diagnosis.MissingRefreshReason = "OAuth 401 (no refresh_token): " + upstreamMessage
		diagnosis.CooldownReason = "OAuth 401: " + upstreamMessage
	}
	return diagnosis
}

func (s *RateLimitService) handleOpenAIOAuth401(ctx context.Context, source *OpenAIResultSource, account *Account, body []byte, upstreamMessage string) bool {
	minutes := s.cfg.RateLimit.OAuth401CooldownMinutes
	if minutes <= 0 {
		minutes = 10
	}
	until := time.Now().Add(time.Duration(minutes) * time.Minute)
	diagnosis := classifyOpenAIOAuth401(body, upstreamMessage, until)
	decision := diagnosis.Resolve(account)
	if source != nil {
		effect, err := mustOpenAIResultRepository(s.accountRepo).SetOpenAIResult401(ctx, source, diagnosis)
		if err != nil {
			slog.Warn("openai_result_401_write_failed", "account_id", account.ID, "error", err)
			return false
		}
		if !effect.Matched {
			return false
		}
		decision = effect
		if decision.Permanent {
			notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, time.Time{}, "auth_error", OpenAIResultMatchAccessToken)
		} else {
			notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, until, "oauth_401", OpenAIResultMatchAccessToken)
		}
		if decision.Invalidate && s.tokenCacheInvalidator != nil {
			err = s.invalidateOpenAIResultToken(ctx, source)
			if err != nil {
				slog.Warn("oauth_401_invalidate_cache_failed", "account_id", account.ID, "error", err)
			}
		}
		return true
	}
	if decision.Invalidate && s.tokenCacheInvalidator != nil {
		if err := s.tokenCacheInvalidator.InvalidateToken(ctx, account); err != nil {
			slog.Warn("oauth_401_invalidate_cache_failed", "account_id", account.ID, "error", err)
		}
	}
	if decision.Permanent {
		s.handleAuthError(ctx, account, decision.Reason)
	} else {
		s.notifyAccountSchedulingBlocked(account, until, "oauth_401")
		if err := s.accountRepo.SetTempUnschedulable(ctx, account.ID, until, decision.Reason); err != nil {
			slog.Warn("oauth_401_set_temp_unschedulable_failed", "account_id", account.ID, "error", err)
		}
	}
	return true
}

func (s *RateLimitService) invalidateOpenAIResultToken(ctx context.Context, source *OpenAIResultSource) error {
	if strictSource := OpenAIStrictResultSource(source); strictSource != nil {
		invalidator, ok := s.tokenCacheInvalidator.(interface {
			InvalidateOpenAITokenIfCurrent(context.Context, *Account) error
		})
		if !ok {
			return fmt.Errorf("OpenAI result token invalidator requires compare-and-delete support")
		}
		return invalidator.InvalidateOpenAITokenIfCurrent(ctx, strictSource.Credential)
	}
	if source.SentBearer == "" {
		return nil
	}
	invalidator, ok := s.tokenCacheInvalidator.(interface {
		InvalidateOpenAISentBearer(context.Context, *Account, string) error
	})
	if !ok {
		return fmt.Errorf("OpenAI legacy result token invalidator requires sent-bearer compare-and-delete support")
	}
	return invalidator.InvalidateOpenAISentBearer(ctx, source.Credential, source.SentBearer)
}
