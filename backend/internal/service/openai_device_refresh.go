package service

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

type openAIRefreshDeviceContextKey struct{}
type openAIRefreshReasonContextKey struct{}

// OpenAIRefreshRequest describes only the RT endpoint. A row snapshot is
// already available at RefreshAccountToken; no account lookup is added here.
func OpenAIRefreshRequest(ctx context.Context) (device bool, reason string) {
	device, _ = ctx.Value(openAIRefreshDeviceContextKey{}).(bool)
	reason, _ = ctx.Value(openAIRefreshReasonContextKey{}).(string)
	if reason == "" {
		// Direct row refresh is an explicit request. The automatic executor
		// supplies its expiry/scheduled cause before reaching this method.
		reason = "forced"
	}
	return device, reason
}

// The selected workspace is independent of an ID token's home workspace.
// Claims read from the authenticated token response can refine metadata;
// a different workspace claim alone is not proof that the AT cannot use it.
func confirmedOpenAIRefreshUser(account *Account) string {
	user := strings.TrimSpace(account.GetCredential("chatgpt_user_id"))
	if user == "" {
		if old, err := openai.DecodeIDToken(account.GetCredential("id_token")); err == nil {
			user = strings.TrimSpace(old.GetUserInfo().ChatGPTUserID)
		}
	}
	return user
}

func retainDeviceRefreshOwner(info *OpenAITokenInfo, account *Account) error {
	selected := openAIQuotaWorkspaceID(account)
	user := confirmedOpenAIRefreshUser(account)
	mismatch := func() error {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_OAUTH_REFRESH_OWNER_MISMATCH", "refreshed credentials name a different user; refresh token may already have rotated, reauthorize this account")
	}
	if user != "" && info.ChatGPTUserID != "" && info.ChatGPTUserID != user {
		return mismatch()
	}
	metadataMatches := selected == "" || (info.ChatGPTAccountID == selected && user != "" && info.ChatGPTUserID == user)
	if !metadataMatches {
		info.PlanType = account.GetCredential("plan_type")
		info.OrganizationID = account.GetCredential("organization_id")
		info.SubscriptionExpiresAt = account.GetCredential("subscription_expires_at")
	}
	if claims, err := openai.DecodeIDToken(info.AccessToken); err == nil && claims.OpenAIAuth != nil {
		accessUser := claims.GetUserInfo().ChatGPTUserID
		if accessUser != "" && ((user != "" && accessUser != user) || (info.ChatGPTUserID != "" && accessUser != info.ChatGPTUserID)) {
			return mismatch()
		}
		if selected != "" && claims.OpenAIAuth.ChatGPTAccountID == selected && user != "" && accessUser == user {
			info.PlanType = claims.OpenAIAuth.ChatGPTPlanType
			organization := claims.OpenAIAuth.POID
			if organization == "" {
				organization = claims.GetUserInfo().OrganizationID
			}
			if organization != "" {
				info.OrganizationID = organization
			}
		}
	}
	if selected != "" {
		// An organization-only selection must stay organization-only: adding
		// a primary ID would also change the Responses request header.
		info.ChatGPTAccountID = strings.TrimSpace(account.GetCredential("chatgpt_account_id"))
		if info.ChatGPTAccountID == "" {
			info.OrganizationID = account.GetCredential("organization_id")
		}
	}
	if user != "" {
		info.ChatGPTUserID = user
	}
	return nil
}

type openAIRefreshForceContextKey struct{}

var errOpenAIDeviceRefreshStateChanged = infraerrors.New(http.StatusConflict,
	"OPENAI_OAUTH_REFRESH_STATE_CHANGED", "account authentication source changed; cannot continue using the previous state")

type openAIDeviceRefreshSuccessRepository interface {
	UpdateOpenAIDeviceRefreshIfUnchanged(context.Context, int64, map[string]any, *int64, map[string]any, map[string]any) (bool, error)
}

// Failure and cooldown updates use the same observed authentication tuple as
// token persistence. Runtime and cache effects follow only an applied write.
type openAIDeviceRefreshStateRepository interface {
	SetOpenAIDeviceRefreshErrorIfUnchanged(context.Context, *Account, string) (bool, error)
	SetOpenAIDeviceRefreshCooldownIfUnchanged(context.Context, *Account, time.Time, string) (bool, error)
	ClearOpenAIDeviceRefreshCooldownIfUnchanged(context.Context, *Account) (bool, error)
}

func (account *Account) IsOpenAIDeviceRefresh() bool {
	return account != nil && account.Platform == PlatformOpenAI && account.Type == AccountTypeOAuth &&
		!account.IsCredentialShadow() && !account.IsOpenAIPersonalAccessToken() && account.GetCodexFingerprintMode() == codexFingerprintDevice
}

type openAIRefreshHeldGuardKey struct{}
type openAIRefreshHeldGuard struct {
	api        *OAuthRefreshAPI
	accountID  int64
	observedRT string
	release    func()
}

// WithDeviceRefreshLock preserves scoped administration's row/group transaction
// while acquiring refresh locks before SQL row locks, like every other entry.
func (s *OpenAIOAuthService) WithDeviceRefreshLock(ctx context.Context, account *Account, run func(context.Context) error) error {
	if s.deviceRefreshAPI == nil {
		return infraerrors.New(http.StatusInternalServerError, "OPENAI_REFRESH_NOT_CONFIGURED", "device refresh coordinator is not configured")
	}
	release, busy, err := s.deviceRefreshAPI.acquireRefreshGuard(ctx, OpenAITokenCacheKey(account))
	if err != nil {
		return err
	}
	if busy {
		return infraerrors.New(http.StatusConflict, "OPENAI_REFRESH_BUSY", "another worker is refreshing this account")
	}
	// Commit releases before metadata; rollback/cancellation releases on return.
	var once sync.Once
	held := &openAIRefreshHeldGuard{api: s.deviceRefreshAPI, accountID: account.ID, observedRT: account.GetOpenAIRefreshToken(), release: func() { once.Do(release) }}
	defer held.release()
	return run(context.WithValue(ctx, openAIRefreshHeldGuardKey{}, held))
}

// Explicit refresh uses the same existing lock and persistence boundary as
// automatic refresh. Reauthorization remains the separate admin operation.
func (s *OpenAIOAuthService) RefreshDeviceAccount(ctx context.Context, account *Account) (*Account, error) {
	if s.deviceRefreshAPI == nil {
		return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_REFRESH_NOT_CONFIGURED", "device refresh coordinator is not configured")
	}
	observedRT := account.GetOpenAIRefreshToken()
	held, _ := ctx.Value(openAIRefreshHeldGuardKey{}).(*openAIRefreshHeldGuard)
	if held != nil && held.api == s.deviceRefreshAPI && held.accountID == account.ID {
		observedRT = held.observedRT
	}
	ctx = context.WithValue(ctx, openAIRefreshForceContextKey{}, observedRT)
	ctx = context.WithValue(ctx, openAIRefreshReasonContextKey{}, "forced")
	result, err := s.deviceRefreshAPI.RefreshIfNeeded(ctx, account, NewOpenAITokenRefresher(s, s.deviceRefreshAPI.accountRepo), 0)
	if err != nil {
		return nil, err
	}
	if result.LockHeld {
		return nil, infraerrors.New(http.StatusConflict, "OPENAI_REFRESH_BUSY", "another worker is refreshing this account")
	}
	expectedSource := account
	if result.Refreshed {
		returned := result.Account
		source := deviceRefreshSavedSource(result)
		if result.DeviceRefreshSource != nil {
			// This successful CAS can establish previously absent owner fields.
			expectedSource = source
		}
		transactional := dbent.TxFromContext(ctx) != nil
		AfterAccountCommit(ctx, func(committed context.Context) {
			if transactional {
				latest, readErr := s.deviceRefreshAPI.loadDurableAccountAfterPersist(committed, OpenAITokenCacheKey(returned), returned.ID, result.DeviceRefreshSource)
				if held != nil {
					held.release()
				}
				if readErr != nil || latest == nil {
					slog.Warn("openai_refresh_committed_reread_failed", "account_id", returned.ID, "error", readErr)
					return
				}
				*returned = *latest
			}
			if sameOpenAIDeviceRefreshContext(expectedSource, returned) {
				*returned = *s.finishDeviceRefresh(committed, source, returned)
			}
		})
	}
	if !sameOpenAIDeviceRefreshContext(expectedSource, result.Account) {
		return nil, errOpenAIDeviceRefreshStateChanged
	}
	return result.Account, nil
}

// Refresh may adopt rotated credentials for a confirmed owner on the same proxy.
// Without a confirmed owner, the original credential tuple must still match.
func sameOpenAIDeviceRefreshContext(before, after *Account) bool {
	return after != nil && after.IsOpenAIDeviceRefresh() && sameOpenAIRefreshOwnerAndProxy(before, after) &&
		matchOpenAIResultOwnerFact(before, after)
}

// Refresh ownership includes the authentication mode and proxy used by the caller.
func sameOpenAIRefreshOwnerAndProxy(before, after *Account) bool {
	if before == nil || after == nil {
		return false
	}
	if before.IsOpenAIAgentIdentity() != after.IsOpenAIAgentIdentity() {
		return false
	}
	if before.GetChatGPTAccountID() != after.GetChatGPTAccountID() ||
		openAIQuotaWorkspaceID(before) != openAIQuotaWorkspaceID(after) ||
		confirmedOpenAIRefreshUser(before) != confirmedOpenAIRefreshUser(after) {
		return false
	}
	if (before.ProxyID == nil) != (after.ProxyID == nil) {
		return false
	}
	return before.ProxyID == nil || *before.ProxyID == *after.ProxyID
}

// deviceRefreshSavedSource binds auxiliary work to this successful token CAS,
// even if the API's subsequent read already observes another rotation.
func deviceRefreshSavedSource(result *OAuthRefreshResult) *Account {
	if result.DeviceRefreshSource == nil {
		return result.Account
	}
	source := snapshotOAuthRefreshAccount(result.DeviceRefreshSource)
	source.Credentials = MergeCredentials(source.Credentials, result.NewCredentials)
	return source
}

func sameOpenAIDeviceAuthentication(source, current *Account) bool {
	if current == nil || !current.IsOpenAIDeviceRefresh() || !reflect.DeepEqual(source.ProxyID, current.ProxyID) ||
		source.IsOpenAIAgentIdentity() != current.IsOpenAIAgentIdentity() {
		return false
	}
	for _, field := range []string{"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		if !reflect.DeepEqual(source.Credentials[field], current.Credentials[field]) {
			return false
		}
	}
	return openAIQuotaWorkspaceID(source) == openAIQuotaWorkspaceID(current)
}

// finishDeviceRefresh preserves the existing management metadata/privacy work,
// after the one-use RT is durable and the refresh locks have been released.
// Its conditional write cannot undo a newer rotation, reauthorization, or
// unrelated account configuration edit. The return fallback is the newest row
// already read by this call, independent of the saved source used for requests.
func (s *OpenAIOAuthService) finishDeviceRefresh(ctx context.Context, source, knownLatest *Account) *Account {
	if ctx.Err() != nil || source == nil || !source.IsOpenAIDeviceRefresh() {
		return knownLatest
	}
	proxyURL, err := resolveOpenAIAccountProxy(ctx, source, s.proxyRepo)
	if err != nil {
		slog.Warn("openai_refresh_metadata_proxy_failed", "account_id", source.ID, "error", err)
		return knownLatest
	}
	info := &OpenAITokenInfo{
		AccessToken:           source.GetOpenAIAccessToken(),
		Email:                 source.GetCredential("email"),
		ChatGPTAccountID:      source.GetChatGPTAccountID(),
		ChatGPTUserID:         source.GetChatGPTUserID(),
		OrganizationID:        source.GetCredential("organization_id"),
		PlanType:              source.GetCredential("plan_type"),
		SubscriptionExpiresAt: source.GetCredential("subscription_expires_at"),
	}
	// AT-only management keeps its existing metadata lookup even for opaque
	// access tokens. RT refresh still needs matching owner/workspace claims.
	lookupMetadata := source.GetOpenAIRefreshToken() == ""
	for _, token := range []string{source.GetCredential("access_token"), source.GetCredential("id_token")} {
		claims, decodeErr := openai.DecodeIDToken(token)
		if decodeErr == nil {
			user := claims.GetUserInfo()
			if info.ChatGPTAccountID != "" && info.ChatGPTUserID != "" && user.ChatGPTAccountID == info.ChatGPTAccountID && user.ChatGPTUserID == info.ChatGPTUserID {
				lookupMetadata = true
			}
		}
	}
	checkSource := func() error {
		current, readErr := s.deviceRefreshAPI.accountRepo.GetByID(ctx, source.ID)
		if readErr != nil {
			return fmt.Errorf("read device refresh source before auxiliary request: %w", readErr)
		}
		if current != nil {
			knownLatest = current
		}
		if !sameOpenAIDeviceAuthentication(source, current) {
			return errOpenAIDeviceRefreshStateChanged
		}
		return nil
	}
	ctx = WithOpenAIHTTPAccount(ctx, source.ID)
	var sourceErr error
	if lookupMetadata {
		sourceErr = s.enrichTokenInfoWhileCurrent(ctx, info, proxyURL, checkSource)
	} else {
		sourceErr = checkSource()
		if sourceErr == nil {
			info.PrivacyMode = disableOpenAITraining(ctx, s.privacyClientFactory, info.AccessToken, proxyURL)
		}
	}
	if sourceErr != nil {
		slog.Warn("openai_refresh_metadata_stopped", "account_id", source.ID, "error", sourceErr)
	} else if ctx.Err() == nil {
		extra := map[string]any{}
		if info.PrivacyMode != "" {
			extra["privacy_mode"] = info.PrivacyMode
		}
		repository := s.deviceRefreshAPI.accountRepo.(openAIDeviceRefreshSuccessRepository)
		applied, updateErr := repository.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, source.ID, source.Credentials, source.ProxyID, s.BuildAccountCredentials(info), extra)
		if updateErr != nil || !applied {
			slog.Warn("openai_refresh_metadata_not_applied", "account_id", source.ID, "applied", applied, "error", updateErr)
		}
	} else {
		slog.Warn("openai_refresh_metadata_deadline", "account_id", source.ID, "error", ctx.Err())
	}
	// The row may have been reauthorized while metadata was in flight.
	latest, readErr := s.deviceRefreshAPI.loadDurableAccountAfterMetadata(ctx, source.ID)
	if readErr != nil || latest == nil {
		slog.Warn("openai_refresh_metadata_reread_failed", "account_id", source.ID, "error", readErr)
		return knownLatest
	}
	return latest
}

// Device metadata/privacy work runs once in finishDeviceRefresh. Keep the
// existing cooldown cleanup, but never clear a replacement owner's state.
func (s *TokenRefreshService) postDeviceRefreshActions(ctx context.Context, account, cleanupSource *Account) {
	if account.TempUnschedulableUntil != nil && time.Now().Before(*account.TempUnschedulableUntil) {
		repository, ok := s.accountRepo.(openAIDeviceRefreshStateRepository)
		if !ok {
			slog.Error("openai_refresh_cooldown_repository_missing", "account_id", account.ID)
			return
		}
		var clearRuntime func()
		if scoped, ok := s.runtimeBlocker.(interface{ PrepareOpenAIRefreshSchedulingClear(*Account) func() }); ok {
			clearRuntime = scoped.PrepareOpenAIRefreshSchedulingClear(account)
		}
		applied, err := repository.ClearOpenAIDeviceRefreshCooldownIfUnchanged(ctx, account)
		if err != nil {
			slog.Warn("openai_refresh_cooldown_clear_failed", "account_id", account.ID, "error", err)
			return
		}
		if applied {
			if clearRuntime != nil {
				clearRuntime()
			} else {
				s.notifyAccountSchedulingBlockCleared(account.ID)
			}
			if s.tempUnschedCache != nil {
				if err := s.tempUnschedCache.DeleteTempUnsched(ctx, account.ID); err != nil {
					slog.Warn("openai_refresh_cooldown_cache_clear_failed", "account_id", account.ID, "error", err)
				}
			}
		}
	}
	s.postRefreshStateSync(ctx, account, cleanupSource)
}
