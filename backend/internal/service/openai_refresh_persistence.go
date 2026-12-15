package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// OpenAIRefreshPersistence separates the authentication actually saved by
// this attempt from the row read afterward, including a later authorization.
type OpenAIRefreshPersistence struct {
	Saved  *Account
	Latest *Account
}

type openAIOAuthRefreshStateRepository interface {
	SetOpenAIOAuthRefreshErrorIfUnchanged(ctx context.Context, source *Account, reason string) (bool, error)
	SetOpenAIOAuthRefreshCooldownIfUnchanged(ctx context.Context, source *Account, until time.Time, reason string) (bool, error)
	ClearOpenAIOAuthRefreshCooldownIfUnchanged(ctx context.Context, source *Account) (bool, error)
}

type openAIMissingRefreshTokenRepository interface {
	SetOpenAIMissingRefreshTokenErrorIfUnchanged(ctx context.Context, source *Account, reason string) (bool, error)
}

func OpenAIRefreshClientID(account *Account) string {
	clientID := strings.TrimSpace(account.GetCredential("client_id"))
	if clientID == "" {
		return openai.ClientID
	}
	return clientID
}

// The same authorization may acquire a new proxy or non-token configuration
// while its completed rotation is being persisted. Those changes are rebased.
func sameOpenAIRefreshAuthorization(before, current *Account) bool {
	if before == nil || current == nil || current.ID != before.ID || !current.IsOpenAIOAuth() || current.IsCredentialShadow() {
		return false
	}
	if current.GetCodexFingerprintMode() != before.GetCodexFingerprintMode() {
		return false
	}
	if current.IsOpenAIAgentIdentity() != before.IsOpenAIAgentIdentity() || current.IsOpenAIPersonalAccessToken() != before.IsOpenAIPersonalAccessToken() {
		return false
	}
	if OpenAIRefreshClientID(current) != OpenAIRefreshClientID(before) {
		return false
	}
	if current.GetCredentialAsInt64("_token_version") != before.GetCredentialAsInt64("_token_version") {
		return false
	}
	return matchOpenAIResultTuple(before, current)
}

// A competing normal rotation can be adopted only for the same confirmed
// owner and request context; unknown owners retain the complete token tuple.
func sameOpenAIRefreshContext(before, current *Account) bool {
	if before == nil || current == nil {
		return false
	}
	if before.IsOpenAIDeviceRefresh() {
		return sameOpenAIDeviceRefreshContext(before, current)
	}
	if current.ID != before.ID || !current.IsOpenAIOAuth() || current.IsCredentialShadow() {
		return false
	}
	if current.GetCodexFingerprintMode() != before.GetCodexFingerprintMode() {
		return false
	}
	if current.IsOpenAIAgentIdentity() != before.IsOpenAIAgentIdentity() || current.IsOpenAIPersonalAccessToken() != before.IsOpenAIPersonalAccessToken() {
		return false
	}
	if OpenAIRefreshClientID(current) != OpenAIRefreshClientID(before) {
		return false
	}
	return sameOpenAIRefreshOwnerAndProxy(before, current) && matchOpenAIResultOwnerFact(before, current)
}

func sameOpenAIRefreshAuthentication(before, current *Account) bool {
	return sameOpenAIRefreshAuthorization(before, current) && reflect.DeepEqual(before.ProxyID, current.ProxyID)
}

func savedOpenAIRefreshAccount(attempted, expected *Account, credentials map[string]any) *Account {
	saved := snapshotOAuthRefreshAccount(attempted)
	saved.Credentials = shallowCopyMap(credentials)
	saved.ProxyID = expected.ProxyID
	saved.Proxy = expected.Proxy
	saved.Extra = shallowCopyMap(expected.Extra)
	if !attempted.IsOpenAIDeviceRefresh() && OpenAIOwnerFactsInvalidated(expected, saved, credentials) {
		DiscardOpenAIOwnerFacts(saved.Extra)
	}
	return saved
}

func persistOpenAIRefreshCredentials(parent context.Context, repo AccountRepository, attempted *Account, credentials map[string]any) (*OpenAIRefreshPersistence, error) {
	accessToken, _ := credentials["access_token"].(string)
	if strings.TrimSpace(accessToken) == "" {
		return nil, &providerCycleContainmentRefreshError{err: errors.New("OpenAI refresh response contains no access_token")}
	}
	rotated := !attempted.IsOpenAIPersonalAccessToken() && strings.TrimSpace(attempted.GetOpenAIRefreshToken()) != ""
	ctx := parent
	if rotated {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(parent), defaultOpenAIRefreshPersistTimeout)
		defer cancel()
		credentials["_token_version"] = time.Now().UnixMilli()
	}
	if attempted.IsOpenAIDeviceRefresh() {
		return persistOpenAIDeviceRefreshCredentials(ctx, repo, attempted, credentials)
	}
	conditionalRepo, ok := repo.(OpenAIOAuthRefreshSuccessRepository)
	if !ok {
		return nil, &providerConfigurationRefreshError{err: errors.New("OpenAI OAuth refresh success CAS repository is not configured")}
	}
	const maxRotationSaveAttempts = 3
	maxSaveAttempts := 1
	if rotated {
		maxSaveAttempts = maxRotationSaveAttempts
	}
	expected := attempted
	replacement := credentials
	for saveAttempt := 0; saveAttempt < maxSaveAttempts; saveAttempt++ {
		applied, err := conditionalRepo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, expected, replacement)
		if err != nil {
			return nil, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: %v", errOAuthRefreshCredentialPersist, err)}
		}
		result := &OpenAIRefreshPersistence{}
		if applied {
			result.Saved = savedOpenAIRefreshAccount(attempted, expected, replacement)
		}
		result.Latest, err = repo.GetByID(ctx, attempted.ID)
		if err != nil || result.Latest == nil || result.Latest.ID != attempted.ID {
			return result, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: durable account unavailable after OpenAI refresh", errOAuthRefreshCredentialPersist)}
		}
		if applied || !rotated || !sameOpenAIRefreshAuthorization(attempted, result.Latest) {
			return result, nil
		}
		// Keep the original cooldown observation; only credential configuration
		// and the next CAS proxy follow this newer row.
		expected = snapshotOAuthRefreshAccount(result.Latest)
		replacement = shallowCopyMap(expected.Credentials)
		for key, value := range credentials {
			previous, exists := attempted.Credentials[key]
			if !exists || !reflect.DeepEqual(previous, value) {
				replacement[key] = value
			}
		}
		for key := range attempted.Credentials {
			if _, exists := credentials[key]; !exists {
				delete(replacement, key)
			}
		}
	}
	return nil, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: OpenAI credentials changed repeatedly during persistence", errOAuthRefreshCredentialPersist)}
}

func persistOpenAIDeviceRefreshCredentials(ctx context.Context, repo AccountRepository, attempted *Account, credentials map[string]any) (*OpenAIRefreshPersistence, error) {
	conditionalRepo, ok := repo.(openAIDeviceRefreshSuccessRepository)
	if !ok {
		return nil, &providerConfigurationRefreshError{err: errors.New("OpenAI device refresh success CAS repository is not configured")}
	}
	applied, err := conditionalRepo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, attempted.ID, attempted.Credentials, attempted.ProxyID, credentials, nil)
	if err != nil {
		return nil, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: %v", errOAuthRefreshCredentialPersist, err)}
	}
	if !applied {
		return nil, &providerCycleContainmentRefreshError{err: errOpenAIDeviceRefreshStateChanged}
	}
	result := &OpenAIRefreshPersistence{Saved: savedOpenAIRefreshAccount(attempted, attempted, MergeCredentials(attempted.Credentials, shallowCopyMap(credentials)))}
	result.Latest, err = repo.GetByID(ctx, attempted.ID)
	if err != nil || result.Latest == nil || result.Latest.ID != attempted.ID {
		return result, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: durable account unavailable after OpenAI refresh", errOAuthRefreshCredentialPersist)}
	}
	if attempted.IsOpenAIAgentIdentity() != result.Latest.IsOpenAIAgentIdentity() {
		return result, &providerCycleContainmentRefreshError{err: errOpenAIDeviceRefreshStateChanged}
	}
	return result, nil
}

func (s *adminServiceImpl) SaveOpenAIRefreshResult(ctx context.Context, attempted *Account, tokenInfo *OpenAITokenInfo) (*OpenAIRefreshPersistence, error) {
	credentials := BuildRefreshedAccountCredentials(attempted, tokenInfo)
	result, err := persistOpenAIRefreshCredentials(ctx, s.accountRepo, attempted, credentials)
	if err != nil {
		return result, err
	}
	if result.Saved == nil || !sameOpenAIRefreshAuthentication(result.Saved, result.Latest) {
		return result, errOpenAIDeviceRefreshStateChanged
	}
	return result, nil
}

// InvalidatePreviousAccountToken runs at the caller's successful commit boundary.
// A missing coordinator is a configuration error; its nil cache means caching
// was explicitly left unconfigured by the existing production provider.
func (s *OpenAIOAuthService) InvalidatePreviousAccountToken(ctx context.Context, attempted *Account) error {
	if s.deviceRefreshAPI == nil {
		return &providerConfigurationRefreshError{err: errors.New("OpenAI refresh cache coordinator is not configured")}
	}
	if s.deviceRefreshAPI.tokenCache == nil {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRefreshPostPersistCleanupTimeout)
	defer cancel()
	return NewCompositeTokenCacheInvalidator(s.deviceRefreshAPI.tokenCache).InvalidateOpenAITokenIfCurrent(cleanup, attempted)
}

// OpenAIRefreshMetadata carries the actual optional response separately from
// the latest row; receiving a privacy result does not grant every caller a write.
type OpenAIRefreshMetadata struct {
	Latest    *Account
	TokenInfo *OpenAITokenInfo
}

func (s *adminServiceImpl) EnrichAndPersistOpenAIRefreshMetadata(ctx context.Context, source *Account, tokenInfo *OpenAITokenInfo, latest *Account) OpenAIRefreshMetadata {
	return enrichAndPersistOpenAIRefreshMetadata(ctx, s.accountRepo, s.proxyRepo, s.privacyClientFactory, source, tokenInfo, latest)
}

func enrichAndPersistOpenAIRefreshMetadata(ctx context.Context, repo AccountRepository, proxyRepo ProxyRepository, privacyClientFactory PrivacyClientFactory, saved *Account, tokenInfo *OpenAITokenInfo, latest *Account) OpenAIRefreshMetadata {
	if privacyClientFactory == nil || ctx.Err() != nil || saved.IsOpenAIPersonalAccessToken() {
		return OpenAIRefreshMetadata{Latest: latest, TokenInfo: tokenInfo}
	}
	proxyURL, err := resolveOpenAIAccountProxy(ctx, saved, proxyRepo)
	if err != nil {
		slog.Warn("openai_refresh_metadata_proxy_failed", "account_id", saved.ID, "error", err)
		return OpenAIRefreshMetadata{Latest: latest, TokenInfo: tokenInfo}
	}
	info := *tokenInfo
	before := buildOpenAIAccountCredentials(&info)
	readCurrentSource := func() error {
		current, err := repo.GetByID(ctx, saved.ID)
		if err != nil {
			return err
		}
		latest = current
		if !sameOpenAIRefreshAuthentication(saved, current) {
			return errOpenAIDeviceRefreshStateChanged
		}
		return nil
	}
	if err := enrichOpenAITokenInfoWhileCurrent(WithOpenAIHTTPAccount(ctx, saved.ID), privacyClientFactory, &info, proxyURL, readCurrentSource); err != nil {
		slog.Warn("openai_refresh_metadata_stopped", "account_id", saved.ID, "error", err)
		return OpenAIRefreshMetadata{Latest: latest, TokenInfo: &info}
	}
	delta := buildOpenAIAccountCredentials(&info)
	for key, value := range delta {
		if reflect.DeepEqual(value, before[key]) {
			delete(delta, key)
		}
	}

	if len(delta) != 0 {
		writer, ok := repo.(OpenAIOAuthRefreshSuccessRepository)
		if !ok {
			slog.Error("openai_refresh_metadata_repository_missing", "account_id", saved.ID)
			return OpenAIRefreshMetadata{Latest: latest, TokenInfo: &info}
		}
		applied, err := writer.UpdateOpenAIRefreshMetadataIfUnchanged(ctx, saved, delta, nil)
		if err != nil || !applied {
			slog.Warn("openai_refresh_metadata_not_applied", "account_id", saved.ID, "applied", applied, "error", err)
		}
	}
	current, err := repo.GetByID(ctx, saved.ID)
	if err != nil {
		slog.Warn("openai_refresh_metadata_reread_failed", "account_id", saved.ID, "error", err)
		return OpenAIRefreshMetadata{Latest: latest, TokenInfo: &info}
	}
	return OpenAIRefreshMetadata{Latest: current, TokenInfo: &info}
}

// EnsureOpenAIRefreshPrivacy retains the generic management endpoint's privacy
// opportunity for PAT and failed refreshes, with authentication-bound results.
func (s *adminServiceImpl) EnsureOpenAIRefreshPrivacy(ctx context.Context, source *Account, tokenInfo *OpenAITokenInfo) {
	ensureOpenAIRefreshPrivacy(ctx, s.accountRepo, s.proxyRepo, s.privacyClientFactory, source, tokenInfo)
}

func (s *TokenRefreshService) ensureOpenAIPrivacy(ctx context.Context, source *Account, tokenInfo *OpenAITokenInfo) {
	ensureOpenAIRefreshPrivacy(ctx, s.accountRepo, s.proxyRepo, s.privacyClientFactory, source, tokenInfo)
}

func ensureOpenAIRefreshPrivacy(ctx context.Context, repo AccountRepository, proxyRepo ProxyRepository, privacyClientFactory PrivacyClientFactory, source *Account, tokenInfo *OpenAITokenInfo) {
	if privacyClientFactory == nil || shouldSkipOpenAIPrivacyEnsure(source.Extra) {
		return
	}
	current, err := repo.GetByID(ctx, source.ID)
	if err != nil || !sameOpenAIRefreshAuthentication(source, current) {
		return
	}
	if shouldSkipOpenAIPrivacyEnsure(current.Extra) {
		return
	}
	mode := ""
	if tokenInfo != nil {
		mode = tokenInfo.PrivacyMode
	}
	if mode != PrivacyModeTrainingOff {
		proxyURL, err := resolveOpenAIAccountProxy(ctx, source, proxyRepo)
		if err != nil {
			return
		}
		mode = disableOpenAITraining(WithOpenAIHTTPAccount(ctx, source.ID), privacyClientFactory, source.GetOpenAIAccessToken(), proxyURL)
	}
	if mode == "" {
		return
	}
	writer, ok := repo.(OpenAIOAuthRefreshSuccessRepository)
	if !ok {
		slog.Error("openai_refresh_privacy_repository_missing", "account_id", source.ID)
		return
	}
	matched, err := writer.UpdateOpenAIRefreshMetadataIfUnchanged(ctx, source, nil, map[string]any{"privacy_mode": mode})
	if err != nil || !matched {
		slog.Warn("openai_refresh_privacy_not_applied", "account_id", source.ID, "matched", matched, "error", err)
	}
}
