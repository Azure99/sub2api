package service

import (
	"context"
	"errors"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync/atomic"
	"time"
)

const (
	openAITokenRefreshSkew    = 3 * time.Minute
	openAITokenCacheSkew      = 5 * time.Minute
	openAILockInitialWait     = 20 * time.Millisecond
	openAILockMaxWait         = 120 * time.Millisecond
	openAILockMaxAttempts     = 5
	openAILockJitterRatio     = 0.2
	openAILockWarnThresholdMs = 250
)

// OpenAITokenRuntimeMetrics is a snapshot of refresh and lock contention metrics.
type OpenAITokenRuntimeMetrics struct {
	RefreshRequests    int64
	RefreshSuccess     int64
	RefreshFailure     int64
	LockAcquireFailure int64
	LockContention     int64
	LockWaitSamples    int64
	LockWaitTotalMs    int64
	LockWaitHit        int64
	LockWaitMiss       int64
	LastObservedUnixMs int64
}

type openAITokenRuntimeMetricsStore struct {
	refreshRequests    atomic.Int64
	refreshSuccess     atomic.Int64
	refreshFailure     atomic.Int64
	lockAcquireFailure atomic.Int64
	lockContention     atomic.Int64
	lockWaitSamples    atomic.Int64
	lockWaitTotalMs    atomic.Int64
	lockWaitHit        atomic.Int64
	lockWaitMiss       atomic.Int64
	lastObservedUnixMs atomic.Int64
}

func (m *openAITokenRuntimeMetricsStore) snapshot() OpenAITokenRuntimeMetrics {
	if m == nil {
		return OpenAITokenRuntimeMetrics{}
	}
	return OpenAITokenRuntimeMetrics{
		RefreshRequests:    m.refreshRequests.Load(),
		RefreshSuccess:     m.refreshSuccess.Load(),
		RefreshFailure:     m.refreshFailure.Load(),
		LockAcquireFailure: m.lockAcquireFailure.Load(),
		LockContention:     m.lockContention.Load(),
		LockWaitSamples:    m.lockWaitSamples.Load(),
		LockWaitTotalMs:    m.lockWaitTotalMs.Load(),
		LockWaitHit:        m.lockWaitHit.Load(),
		LockWaitMiss:       m.lockWaitMiss.Load(),
		LastObservedUnixMs: m.lastObservedUnixMs.Load(),
	}
}

func (m *openAITokenRuntimeMetricsStore) touchNow() {
	if m == nil {
		return
	}
	m.lastObservedUnixMs.Store(time.Now().UnixMilli())
}

// OpenAITokenCache token cache interface.
type OpenAITokenCache = GeminiTokenCache

// OpenAITokenProvider manages access_token for OpenAI OAuth accounts.
type OpenAITokenProvider struct {
	accountRepo        AccountRepository
	tokenCache         OpenAITokenCache
	openAIOAuthService *OpenAIOAuthService
	runtimeBlocker     AccountRuntimeBlocker
	metrics            *openAITokenRuntimeMetricsStore
	refreshAPI         *OAuthRefreshAPI
	executor           OAuthRefreshExecutor
	refreshPolicy      ProviderRefreshPolicy
}

func NewOpenAITokenProvider(
	accountRepo AccountRepository,
	tokenCache OpenAITokenCache,
	openAIOAuthService *OpenAIOAuthService,
) *OpenAITokenProvider {
	return &OpenAITokenProvider{
		accountRepo:        accountRepo,
		tokenCache:         tokenCache,
		openAIOAuthService: openAIOAuthService,
		metrics:            &openAITokenRuntimeMetricsStore{},
		refreshPolicy:      OpenAIProviderRefreshPolicy(),
	}
}

// SetRefreshAPI injects unified OAuth refresh API and executor.
func (p *OpenAITokenProvider) SetRefreshAPI(api *OAuthRefreshAPI, executor OAuthRefreshExecutor) {
	p.refreshAPI = api
	p.executor = executor
}

// SetRefreshPolicy injects caller-side refresh policy.
func (p *OpenAITokenProvider) SetRefreshPolicy(policy ProviderRefreshPolicy) {
	p.refreshPolicy = policy
}

func (p *OpenAITokenProvider) SetAccountRuntimeBlocker(blocker AccountRuntimeBlocker) {
	p.runtimeBlocker = blocker
}

func (p *OpenAITokenProvider) SnapshotRuntimeMetrics() OpenAITokenRuntimeMetrics {
	if p == nil {
		return OpenAITokenRuntimeMetrics{}
	}
	p.ensureMetrics()
	return p.metrics.snapshot()
}

func (p *OpenAITokenProvider) ensureMetrics() {
	if p != nil && p.metrics == nil {
		p.metrics = &openAITokenRuntimeMetricsStore{}
	}
}

// GetAccessToken returns a valid access_token.
func (p *OpenAITokenProvider) GetAccessToken(ctx context.Context, account *Account) (string, error) {
	token, _, err := p.getAccessToken(ctx, account, openAITokenSourceLegacy)
	return token, err
}

// GetAccessTokenWithSource returns the actual bearer snapshot for supported HTTP results.
func (p *OpenAITokenProvider) GetAccessTokenWithSource(ctx context.Context, account *Account) (string, *Account, error) {
	return p.getAccessToken(ctx, account, openAITokenSourceForResult)
}

type openAITokenSourcePurpose uint8

const (
	openAITokenSourceLegacy openAITokenSourcePurpose = iota
	openAITokenSourceForResult
)

func (p *OpenAITokenProvider) getAccessToken(ctx context.Context, account *Account, purpose openAITokenSourcePurpose) (string, *Account, error) {
	p.ensureMetrics()
	if account == nil {
		return "", nil, errors.New("account is nil")
	}
	if account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth {
		return "", nil, errors.New("not an openai oauth account")
	}

	originalAccount := account
	device := account.IsOpenAIDeviceRefresh()
	bindResultSource := purpose == openAITokenSourceForResult
	patSourceBound := bindResultSource && account.GetCodexFingerprintMode() == codexFingerprintDevice && account.IsOpenAIPersonalAccessToken()
	sourceBound := device || patSourceBound
	expiryBound := device
	// Only shadow selections add the parent-source guard. Direct snapshots carry
	// the refreshed identity to HTTP consumers without changing provider policy.
	if attempt, ok := ctx.Value(openAIAttemptCredentialsKey{}).(openAICredentialsSnapshot); ok && attempt.selectedID != account.ID && attempt.credential.ID == account.ID {
		originalAccount = attempt.credential
		sourceBound = true
		expiryBound = true
	}
	sameSource := func(current *Account) bool {
		if current == nil {
			return false
		}
		if bindResultSource {
			if current.IsOpenAIAgentIdentity() != originalAccount.IsOpenAIAgentIdentity() {
				return false
			}
			if current.IsOpenAIPersonalAccessToken() != originalAccount.IsOpenAIPersonalAccessToken() {
				return false
			}
		}
		if patSourceBound && current.GetCodexFingerprintMode() != codexFingerprintDevice {
			return false
		}
		if device {
			return sameOpenAIDeviceRefreshContext(originalAccount, current)
		}
		return sameOpenAIRefreshContext(originalAccount, current)
	}
	sourceSnapshot := func(account *Account) *Account {
		if bindResultSource {
			return snapshotOAuthRefreshAccount(account)
		}
		return account
	}
	cacheKey := OpenAITokenCacheKey(account)

	// 1) Try cache first.
	if p.tokenCache != nil {
		if token, err := p.tokenCache.GetAccessToken(ctx, cacheKey); err == nil && strings.TrimSpace(token) != "" {
			usableCachedToken := true
			if sourceBound {
				usableCachedToken = token == originalAccount.GetOpenAIAccessToken()
			}
			if expiryBound {
				expiresAt := originalAccount.GetCredentialAsTime("expires_at")
				if expiresAt == nil || time.Until(*expiresAt) <= openAITokenRefreshSkew {
					usableCachedToken = false
				}
			}
			if usableCachedToken {
				slog.Debug("openai_token_cache_hit", "account_id", account.ID)
				return token, sourceSnapshot(account), nil
			}
		} else if err != nil {
			slog.Warn("openai_token_cache_get_failed", "account_id", account.ID, "error", err)
		}
	}

	slog.Debug("openai_token_cache_miss", "account_id", account.ID)

	// 2) Refresh if needed (pre-expiry skew).
	expiresAt := account.GetCredentialAsTime("expires_at")
	needsRefresh := !account.IsOpenAIPersonalAccessToken() && (expiresAt == nil || time.Until(*expiresAt) <= openAITokenRefreshSkew)
	if needsRefresh && strings.TrimSpace(account.GetOpenAIRefreshToken()) == "" {
		if expiresAt != nil && !time.Now().Before(*expiresAt) {
			const reason = "openai access_token expired and refresh_token is missing"
			// 永久故障：缺失 refresh_token 时账号无法自愈，必须立即从调度池剔除，
			// 否则会被反复选中、每次都在 token 阶段直接返回错误，对用户呈现持续 502。
			p.disableAccountMissingRefreshToken(account, reason)
			return "", nil, errors.New(reason)
		}
		needsRefresh = false
	}
	refreshFailed := false

	if needsRefresh && p.refreshAPI != nil && p.executor != nil {
		sourceBound = true
		p.metrics.refreshRequests.Add(1)
		p.metrics.touchNow()

		result, err := p.refreshAPI.RefreshIfNeeded(ctx, account, p.executor, openAITokenRefreshSkew)
		if err != nil {
			if isProviderScopedTerminalRefreshError(err) {
				return "", nil, err
			}
			current, readErr := p.accountRepo.GetByID(ctx, account.ID)
			failedSource := account
			if result != nil && result.Account != nil {
				failedSource = result.Account
			}
			if readErr == nil && !sameOpenAIRefreshAuthentication(failedSource, current) {
				return "", nil, errOpenAIDeviceRefreshStateChanged
			}
			if account.IsOpenAIDeviceRefresh() {
				if ctx.Err() != nil {
					return "", nil, err
				}
				if expiresAt != nil && !time.Now().Before(*expiresAt) {
					return "", nil, err
				}
				if infraerrors.Reason(err) == "OPENAI_OAUTH_REFRESH_OWNER_MISMATCH" {
					return "", nil, err
				}
			}
			if p.refreshPolicy.OnRefreshError == ProviderRefreshErrorReturn {
				return "", nil, err
			}
			slog.Warn("openai_token_refresh_failed", "account_id", account.ID, "error", err)
			p.metrics.refreshFailure.Add(1)
			refreshFailed = true
		} else if result.LockHeld {
			if device {
				return "", nil, infraerrors.New(409, "OPENAI_REFRESH_BUSY", "another worker is refreshing this account")
			}
			if p.refreshPolicy.OnLockHeld == ProviderLockHeldWaitForCache {
				p.metrics.lockContention.Add(1)
				p.metrics.touchNow()
				token, waitErr := p.waitForTokenAfterLockRace(ctx, cacheKey)
				if waitErr != nil {
					return "", nil, waitErr
				}
				if strings.TrimSpace(token) != "" && !sourceBound {
					slog.Debug("openai_token_cache_hit_after_wait", "account_id", account.ID)
					return token, sourceSnapshot(account), nil
				}
			}
		} else if result.Refreshed {
			if result.OpenAIRefreshSource != nil {
				if !reflect.DeepEqual(originalAccount.ProxyID, result.OpenAIRefreshSource.ProxyID) {
					return "", nil, errOpenAIDeviceRefreshStateChanged
				}
				if !device && !sameOpenAIRefreshAuthentication(result.OpenAIRefreshSource, result.Account) {
					return "", nil, errOpenAIDeviceRefreshStateChanged
				}
				originalAccount = result.OpenAIRefreshSource
			}
			if !sameSource(result.Account) {
				return "", nil, errOpenAIDeviceRefreshStateChanged
			}
			p.metrics.refreshSuccess.Add(1)
			if device {
				source := result.OpenAIRefreshSource
				if result.OpenAIRefreshSource != nil {
					originalAccount = source
				}
				result.Account = p.openAIOAuthService.enrichAndPersistDeviceRefreshMetadata(ctx, source, result.Account)
			}
			account = result.Account
			expiresAt = account.GetCredentialAsTime("expires_at")
		} else {
			account = result.Account
			expiresAt = account.GetCredentialAsTime("expires_at")
		}
	} else if needsRefresh && p.tokenCache != nil {
		// Backward-compatible test path when refreshAPI is not injected.
		p.metrics.refreshRequests.Add(1)
		p.metrics.touchNow()
		locked, lockErr := p.tokenCache.AcquireRefreshLock(ctx, cacheKey, 30*time.Second)
		if lockErr == nil && locked {
			defer func() { _ = p.tokenCache.ReleaseRefreshLock(ctx, cacheKey) }()
		} else if lockErr != nil {
			p.metrics.lockAcquireFailure.Add(1)
			p.metrics.touchNow()
			slog.Warn("openai_token_lock_failed", "account_id", account.ID, "error", lockErr)
		} else {
			p.metrics.lockContention.Add(1)
			p.metrics.touchNow()
			token, waitErr := p.waitForTokenAfterLockRace(ctx, cacheKey)
			if waitErr != nil {
				return "", nil, waitErr
			}
			if strings.TrimSpace(token) != "" && !sourceBound {
				slog.Debug("openai_token_cache_hit_after_wait", "account_id", account.ID)
				return token, sourceSnapshot(account), nil
			}
		}
	}

	if sourceBound && !sameSource(account) {
		return "", nil, errOpenAIDeviceRefreshStateChanged
	}
	accessToken := account.GetCredential("access_token")
	if strings.TrimSpace(accessToken) == "" {
		return "", nil, errors.New("access_token not found in credentials")
	}

	// 3) Select the durable token before checking expiry or publishing it.
	// A cache update after lock contention is only a signal: the cached bearer
	// itself does not identify the owner of this device shadow attempt.
	isStale := false
	if p.tokenCache != nil {
		var latestAccount *Account
		latestAccount, isStale = CheckTokenVersion(ctx, account, p.accountRepo)
		if sourceBound && latestAccount != nil {
			if !sameSource(latestAccount) {
				return "", nil, errOpenAIDeviceRefreshStateChanged
			}
			// Admin reauthorization does not necessarily increase _token_version.
			// Compare the token too, using the read already made by the version check.
			isStale = isStale || latestAccount.GetOpenAIAccessToken() != accessToken
			expiresAt = latestAccount.GetCredentialAsTime("expires_at")
		}
		if isStale && latestAccount != nil {
			slog.Debug("openai_token_version_stale_use_latest", "account_id", account.ID)
			account = latestAccount
			accessToken = latestAccount.GetOpenAIAccessToken()
			if strings.TrimSpace(accessToken) == "" {
				return "", nil, errors.New("access_token not found after version check")
			}
		}
	}
	if expiryBound && expiresAt != nil && !time.Now().Before(*expiresAt) {
		return "", nil, errors.New("openai device access_token is expired")
	}
	if p.tokenCache != nil && !isStale {
		ttl := 30 * time.Minute
		if refreshFailed {
			if p.refreshPolicy.FailureTTL > 0 {
				ttl = p.refreshPolicy.FailureTTL
			} else {
				ttl = time.Minute
			}
			slog.Debug("openai_token_cache_short_ttl", "account_id", account.ID, "reason", "refresh_failed")
		} else if expiresAt != nil {
			until := time.Until(*expiresAt)
			switch {
			case until > openAITokenCacheSkew:
				ttl = until - openAITokenCacheSkew
			case until > 0:
				ttl = until
			default:
				ttl = time.Minute
			}
		}
		if err := p.tokenCache.SetAccessToken(ctx, cacheKey, accessToken, ttl); err != nil {
			slog.Warn("openai_token_cache_set_failed", "account_id", account.ID, "error", err)
		}
	}

	return accessToken, sourceSnapshot(account), nil
}

// disableAccountMissingRefreshToken 在请求路径上发现 OpenAI OAuth 账号
// 凭证已过期且 refresh_token 缺失时，将账号标记为 error 状态。
// 这是一种永久性故障：仅靠后续请求或 TokenRefreshService 不会自愈
// （NeedsRefresh 也会因 refresh_token 为空直接跳过），
// 必须主动剔除以避免账号被持续选中导致用户端反复 502。
// 使用 background context 是因为请求 context 可能很快结束。
func (p *OpenAITokenProvider) disableAccountMissingRefreshToken(account *Account, reason string) {
	if p == nil || p.accountRepo == nil || account == nil {
		return
	}
	bgCtx := context.Background()
	if account.IsOpenAIDeviceRefresh() {
		bounded, cancel := context.WithTimeout(bgCtx, defaultTokenRefreshCleanupTimeout)
		defer cancel()
		bgCtx = bounded
	}
	repository, ok := p.accountRepo.(openAIMissingRefreshTokenRepository)
	if !ok {
		slog.Error("openai_token_provider.state_repository_missing", "account_id", account.ID)
		return
	}
	applied, err := repository.SetOpenAIMissingRefreshTokenErrorIfUnchanged(bgCtx, account, reason)
	if err != nil {
		slog.Warn("openai_token_provider.set_error_failed", "account_id", account.ID, "error", err)
		return
	}
	if !applied {
		return
	}

	if p.runtimeBlocker != nil {
		notifyOpenAIRefreshSchedulingBlocked(p.runtimeBlocker, account, time.Time{}, "missing_refresh_token")
	}

	if p.tokenCache != nil {
		var err error
		if account.IsOpenAIOAuth() {
			err = NewCompositeTokenCacheInvalidator(p.tokenCache).InvalidateOpenAITokenIfCurrent(bgCtx, account)
		} else {
			err = p.tokenCache.DeleteAccessToken(bgCtx, OpenAITokenCacheKey(account))
		}
		if err != nil {
			slog.Warn("openai_token_provider.cache_delete_failed",
				"account_id", account.ID,
				"error", err,
			)
		}
	}
	slog.Warn("openai_token_provider.account_disabled_missing_refresh_token",
		"account_id", account.ID,
		"reason", reason,
	)
}

func (p *OpenAITokenProvider) waitForTokenAfterLockRace(ctx context.Context, cacheKey string) (string, error) {
	wait := openAILockInitialWait
	totalWaitMs := int64(0)
	for i := 0; i < openAILockMaxAttempts; i++ {
		actualWait := jitterLockWait(wait)
		timer := time.NewTimer(actualWait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return "", ctx.Err()
		case <-timer.C:
		}

		waitMs := actualWait.Milliseconds()
		if waitMs < 0 {
			waitMs = 0
		}
		totalWaitMs += waitMs
		p.metrics.lockWaitSamples.Add(1)
		p.metrics.lockWaitTotalMs.Add(waitMs)
		p.metrics.touchNow()

		token, err := p.tokenCache.GetAccessToken(ctx, cacheKey)
		if err == nil && strings.TrimSpace(token) != "" {
			p.metrics.lockWaitHit.Add(1)
			if totalWaitMs >= openAILockWarnThresholdMs {
				slog.Warn("openai_token_lock_wait_high", "wait_ms", totalWaitMs, "attempts", i+1)
			}
			return token, nil
		}

		if wait < openAILockMaxWait {
			wait *= 2
			if wait > openAILockMaxWait {
				wait = openAILockMaxWait
			}
		}
	}

	p.metrics.lockWaitMiss.Add(1)
	if totalWaitMs >= openAILockWarnThresholdMs {
		slog.Warn("openai_token_lock_wait_high", "wait_ms", totalWaitMs, "attempts", openAILockMaxAttempts)
	}
	return "", nil
}

func jitterLockWait(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	minFactor := 1 - openAILockJitterRatio
	maxFactor := 1 + openAILockJitterRatio
	factor := minFactor + rand.Float64()*(maxFactor-minFactor)
	return time.Duration(float64(base) * factor)
}
