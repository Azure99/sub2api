package service

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// OpenAIResultSource binds the selected row to its credential source. Requests
// use the bearer actually sent; local scheduling uses rows read under lock.
type OpenAIResultSource struct {
	Selected                  *Account
	Credential                *Account
	RequireCurrentAccessToken bool
}

// A credential-specific 403 keeps the existing selected-row penalty policy,
// while its effects belong only to the bearer that produced this error.
func openAIResultSourceForError(source *OpenAIResultSource, statusCode int, body []byte) *OpenAIResultSource {
	if source == nil || source.RequireCurrentAccessToken || statusCode != http.StatusForbidden || !openAIStreamCredentialAuthFailure(body) {
		return source
	}
	currentTokenSource := *source
	currentTokenSource.RequireCurrentAccessToken = true
	return &currentTokenSource
}

type OpenAIResultWrite struct {
	Matched bool
}

type OpenAIResultRepository interface {
	MergeOpenAIResultPATMetadata(context.Context, *OpenAIResultSource, map[string]any) (OpenAIResultWrite, error)
	SetOpenAIResult401(context.Context, *OpenAIResultSource, OpenAI401Diagnosis) (OpenAI401Effect, error)
	SetOpenAIResultError(context.Context, *OpenAIResultSource, string, bool) (OpenAIResultWrite, error)
	SetOpenAIResultPenaltyCooldown(context.Context, *OpenAIResultSource, time.Time, string) (OpenAIResultWrite, error)
	SetOpenAIResultOverloaded(context.Context, *OpenAIResultSource, time.Time) (OpenAIResultWrite, error)
	SetOpenAIResultModelRateLimit(context.Context, *OpenAIResultSource, string, time.Time, string) (OpenAIResultWrite, error)
	UpdateOpenAIResultUsage(context.Context, *OpenAIResultSource, map[string]any) (OpenAIResultWrite, error)
}

// OpenAIDeviceSchedulingThresholdRepository evaluates persisted quota while
// holding the selected row and its credential parent, rather than combining a
// stale scheduler candidate's quota with current credentials.
type OpenAIDeviceSchedulingThresholdRepository interface {
	ApplyOpenAIDeviceSchedulingThreshold(context.Context, int64, *int64, map[string]int) (*OpenAIResultSource, bool, error)
}

// MatchOpenAIResultSource compares current rows while the repository holds both locks.
func MatchOpenAIResultSource(expected *OpenAIResultSource, selected, credential *Account, ownerFact bool) bool {
	if selected.ID != expected.Selected.ID || selected.Platform != expected.Selected.Platform || selected.Type != expected.Selected.Type ||
		selected.GetCodexFingerprintMode() != expected.Selected.GetCodexFingerprintMode() ||
		selected.IsOpenAIAgentIdentity() != expected.Selected.IsOpenAIAgentIdentity() ||
		selected.IsOpenAIPersonalAccessToken() != expected.Selected.IsOpenAIPersonalAccessToken() ||
		!reflect.DeepEqual(selected.ProxyID, expected.Selected.ProxyID) || !reflect.DeepEqual(selected.ParentAccountID, expected.Selected.ParentAccountID) {
		return false
	}
	if credential.ID != expected.Credential.ID || credential.Platform != expected.Credential.Platform || credential.Type != expected.Credential.Type ||
		credential.GetCodexFingerprintMode() != expected.Credential.GetCodexFingerprintMode() ||
		credential.IsOpenAIAgentIdentity() != expected.Credential.IsOpenAIAgentIdentity() ||
		credential.IsOpenAIPersonalAccessToken() != expected.Credential.IsOpenAIPersonalAccessToken() ||
		!reflect.DeepEqual(credential.ProxyID, expected.Credential.ProxyID) || credential.IsShadow() {
		return false
	}
	if selected.IsShadow() && (selected.ParentAccountID == nil || *selected.ParentAccountID != credential.ID) {
		return false
	}
	if !selected.IsShadow() && selected.ID != credential.ID {
		return false
	}
	if ownerFact && !expected.RequireCurrentAccessToken {
		return matchOpenAIResultOwnerFact(expected.Credential, credential)
	}
	return expected.Credential.GetOpenAIAccessToken() == credential.GetOpenAIAccessToken() &&
		sameOpenAIRefreshOwnerAndProxy(expected.Credential, credential) &&
		openAIQuotaWorkspaceID(expected.Credential) == openAIQuotaWorkspaceID(credential)
}

func matchOpenAIResultTuple(before, after *Account) bool {
	for _, key := range []string{"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		if !reflect.DeepEqual(before.Credentials[key], after.Credentials[key]) {
			return false
		}
	}
	return openAIQuotaWorkspaceID(before) == openAIQuotaWorkspaceID(after)
}

// Confirmed owner facts remain valid across ordinary token rotation.
func matchOpenAIResultOwnerFact(before, after *Account) bool {
	if confirmedOpenAIRefreshUser(before) == "" || confirmedOpenAIRefreshUser(after) == "" ||
		strings.TrimSpace(before.GetChatGPTAccountID()) == "" || strings.TrimSpace(after.GetChatGPTAccountID()) == "" {
		return matchOpenAIResultTuple(before, after)
	}
	return sameOpenAIRefreshOwnerAndProxy(before, after)
}

func (s *OpenAIGatewayService) getOpenAIResultToken(ctx context.Context, selected *Account) (string, *OpenAIResultSource, error) {
	if selected.Platform != PlatformOpenAI || selected.GetCodexFingerprintMode() != codexFingerprintDevice || !selected.IsOpenAIOAuth() {
		token, _, err := s.GetAccessToken(ctx, selected)
		return token, nil, err
	}
	credential, err := resolveCredentialAccount(ctx, s.accountRepo, selected)
	if err != nil {
		return "", nil, err
	}
	if credential.IsOpenAIAgentIdentity() {
		token, _, err := s.GetAccessToken(ctx, selected)
		return token, nil, err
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
	return token, &OpenAIResultSource{Selected: snapshotOAuthRefreshAccount(selected), Credential: snapshotOAuthRefreshAccount(actual)}, nil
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

func (diagnosis OpenAI401Diagnosis) Resolve(hasRefreshToken bool) OpenAI401Effect {
	if diagnosis.PermanentReason != "" {
		return OpenAI401Effect{Permanent: true, Reason: diagnosis.PermanentReason}
	}
	if !hasRefreshToken {
		return OpenAI401Effect{Permanent: true, Invalidate: true, Reason: diagnosis.MissingRefreshReason}
	}
	return OpenAI401Effect{Invalidate: true, Reason: diagnosis.CooldownReason, Until: diagnosis.Until}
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
	decision := diagnosis.Resolve(strings.TrimSpace(account.GetOpenAIRefreshToken()) != "")
	if source != nil {
		effect, err := s.accountRepo.(OpenAIResultRepository).SetOpenAIResult401(ctx, source, diagnosis)

		if err != nil {
			slog.Warn("openai_result_401_write_failed", "account_id", account.ID, "error", err)
		}
		if !effect.Matched {
			return false
		}
		decision = effect
		if decision.Permanent {
			notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, time.Time{}, "auth_error", true)
		} else {
			notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, until, "oauth_401", true)
		}
		if decision.Invalidate && s.tokenCacheInvalidator != nil {
			invalidator, ok := s.tokenCacheInvalidator.(interface {
				InvalidateOpenAITokenIfCurrent(context.Context, *Account) error
			})
			if !ok {
				err = fmt.Errorf("OpenAI result token invalidator requires compare-and-delete support")
			} else {
				err = invalidator.InvalidateOpenAITokenIfCurrent(ctx, account)
			}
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

func (s *OpenAIGatewayService) newOpenAIStreamFailoverErrorForSource(source *OpenAIResultSource, c *gin.Context, account *Account, passthrough bool, upstreamRequestID string, payload []byte, message string, responseHeaders ...http.Header) *UpstreamFailoverError {
	return s.newOpenAIStreamFailoverErrorWithModelForSource(source, c, account, passthrough, upstreamRequestID, payload, message, "", responseHeaders...)
}
