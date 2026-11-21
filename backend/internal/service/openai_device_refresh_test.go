//go:build unit

package service

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type deviceRefreshRepo struct {
	tokenRefreshAccountRepo
	mu                sync.Mutex
	beforeState       func()
	stateWrites       int
	afterTokenPersist func()
}

func (r *deviceRefreshRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tokenRefreshAccountRepo.GetByID(ctx, id)
}

func (r *deviceRefreshRepo) matches(snapshot *Account) bool {
	current := r.accountsByID[snapshot.ID]
	if current == nil || !current.IsOpenAIDeviceRefresh() || !reflect.DeepEqual(current.ProxyID, snapshot.ProxyID) ||
		current.IsOpenAIAgentIdentity() != snapshot.IsOpenAIAgentIdentity() {
		return false
	}
	for _, field := range []string{"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		if !reflect.DeepEqual(current.Credentials[field], snapshot.Credentials[field]) {
			return false
		}
	}
	return true
}

func (r *deviceRefreshRepo) UpdateOpenAIDeviceRefreshIfUnchanged(_ context.Context, id int64, expected map[string]any, proxy *int64, credentials, extra map[string]any) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot := &Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: expected, ProxyID: proxy}
	if !r.matches(snapshot) {
		return false, nil
	}
	current := r.accountsByID[id]
	// A database write does not alias the caller's refresh result document.
	current.Credentials = MergeCredentials(current.Credentials, shallowCopyMap(credentials))
	current.Extra = MergeCredentials(current.Extra, shallowCopyMap(extra))
	if credentials != nil && r.afterTokenPersist != nil {
		hook := r.afterTokenPersist
		r.afterTokenPersist = nil
		hook()
	}
	return true, nil
}

func (r *deviceRefreshRepo) SetOpenAIDeviceRefreshErrorIfUnchanged(_ context.Context, snapshot *Account, reason string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.beforeState != nil {
		r.beforeState()
	}
	if !r.matches(snapshot) {
		return false, nil
	}
	r.stateWrites++
	r.accountsByID[snapshot.ID].Status = StatusError
	r.accountsByID[snapshot.ID].ErrorMessage = reason
	return true, nil
}

func (r *deviceRefreshRepo) SetOpenAIDeviceRefreshCooldownIfUnchanged(_ context.Context, snapshot *Account, until time.Time, reason string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.beforeState != nil {
		r.beforeState()
	}
	if !r.matches(snapshot) {
		return false, nil
	}
	r.stateWrites++
	r.accountsByID[snapshot.ID].TempUnschedulableUntil = &until
	r.accountsByID[snapshot.ID].TempUnschedulableReason = reason
	return true, nil
}

func (r *deviceRefreshRepo) ClearOpenAIDeviceRefreshCooldownIfUnchanged(_ context.Context, snapshot *Account) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.beforeState != nil {
		r.beforeState()
	}
	current := r.accountsByID[snapshot.ID]
	if !r.matches(snapshot) || !reflect.DeepEqual(current.TempUnschedulableUntil, snapshot.TempUnschedulableUntil) || current.TempUnschedulableReason != snapshot.TempUnschedulableReason {
		return false, nil
	}
	r.stateWrites++
	current.TempUnschedulableUntil = nil
	current.TempUnschedulableReason = ""
	return true, nil
}

func deviceRefreshAccount() *Account {
	return &Account{ID: 931, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
		Extra:       map[string]any{codexFingerprintModeExtraKey: "device"},
		Credentials: map[string]any{"access_token": "owner-A-at", "refresh_token": "owner-A-rt", "chatgpt_account_id": "owner-A", "chatgpt_user_id": "user-A", "expires_at": time.Now().Add(-time.Hour).Format(time.RFC3339)}}
}

func newDeviceRefreshRepo(account *Account) *deviceRefreshRepo {
	return &deviceRefreshRepo{tokenRefreshAccountRepo: tokenRefreshAccountRepo{snapshotReads: true, accountsByID: map[int64]*Account{account.ID: account}}}
}

func TestDeviceLateRefreshFailuresCannotBlockReplacement(t *testing.T) {
	for _, message := range []string{"refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated", "upstream status 500"} {
		t.Run(message, func(t *testing.T) {
			account := deviceRefreshAccount()
			repo := newDeviceRefreshRepo(account)
			replacement := snapshotOAuthRefreshAccount(account)
			replacement.Credentials["chatgpt_user_id"] = "replacement-user"
			// Change state at the atomic mutation boundary, after any reread.
			repo.beforeState = func() { repo.accountsByID[account.ID] = replacement }
			invalidator := &tokenCacheInvalidatorStub{}
			blocker := &tokenRefreshRuntimeBlocker{}
			svc := &TokenRefreshService{accountRepo: repo, refreshAPI: NewOAuthRefreshAPI(repo, nil), refreshPolicy: DefaultBackgroundRefreshPolicy(), cfg: &config.TokenRefreshConfig{MaxRetries: 1}, cacheInvalidator: invalidator}
			svc.SetAccountRuntimeBlocker(blocker)
			executor := &refreshAPIExecutorStub{needsRefresh: true, err: errors.New(message)}
			err := svc.refreshWithRetry(context.Background(), account, executor, executor, time.Hour)
			require.ErrorIs(t, err, errRefreshSkipped)
			require.Zero(t, repo.stateWrites)
			require.Zero(t, repo.setErrorCalls)
			require.Zero(t, repo.setTempUnschedCalls)
			require.Zero(t, blocker.blockCalls)
			require.Zero(t, invalidator.calls)
			require.Equal(t, StatusActive, replacement.Status)
		})
	}
}

func TestDeviceBackgroundOwnerMismatchDoesNotRetry(t *testing.T) {
	for _, reauthorized := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged source", true: "reauthorized before status update"}[reauthorized], func(t *testing.T) {
			ctx := context.Background()
			original := deviceRefreshAccount()
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(original))
			if reauthorized {
				repo.beforeState = func() {
					replacement := snapshotOAuthRefreshAccount(original)
					replacement.Credentials["access_token"] = "replacement-access"
					replacement.Credentials["refresh_token"] = "replacement-refresh"
					replacement.Credentials["chatgpt_account_id"] = "owner-B"
					replacement.Credentials["chatgpt_user_id"] = "user-B"
					repo.accountsByID[original.ID] = replacement
				}
			}
			client := &deviceRefreshOAuthClient{}
			client.refresh = func(context.Context) (*openai.TokenResponse, error) {
				if client.calls.Load() > 1 {
					return nil, errors.New("invalid_grant: original RT was already consumed")
				}
				return &openai.TokenResponse{
					AccessToken: metadataRefreshJWT("owner-B", "user-B"), RefreshToken: "conflicting-owner-refresh", ExpiresIn: 3600,
				}, nil
			}
			oauth := NewOpenAIOAuthService(nil, client)
			defer oauth.Stop()
			oauth.deviceRefreshAPI = NewOAuthRefreshAPI(repo, nil)
			refresher := NewOpenAITokenRefresher(oauth, repo)
			invalidator := &tokenCacheInvalidatorStub{}
			blocker := &tokenRefreshRuntimeBlocker{}
			background := &TokenRefreshService{
				accountRepo: repo, refreshAPI: oauth.deviceRefreshAPI, refreshPolicy: DefaultBackgroundRefreshPolicy(),
				cfg: &config.TokenRefreshConfig{MaxRetries: 3}, cacheInvalidator: invalidator, runtimeBlocker: blocker,
			}
			err := background.refreshWithRetry(ctx, original, refresher, refresher, time.Hour)
			require.Error(t, err)
			require.EqualValues(t, 1, client.calls.Load(), "an explicit owner conflict must not reuse the consumed RT in the same call")
			current, readErr := repo.GetByID(ctx, original.ID)
			require.NoError(t, readErr)
			if reauthorized {
				require.ErrorIs(t, err, errRefreshSkipped)
				require.Equal(t, "replacement-access", current.GetOpenAIAccessToken())
				require.Equal(t, "replacement-refresh", current.GetOpenAIRefreshToken())
				require.Equal(t, StatusActive, current.Status)
				require.Zero(t, repo.stateWrites)
				require.Zero(t, blocker.blockCalls)
				require.Zero(t, invalidator.calls)
			} else {
				require.Equal(t, "OPENAI_OAUTH_REFRESH_OWNER_MISMATCH", infraerrors.Reason(err))
				require.Equal(t, original.GetOpenAIAccessToken(), current.GetOpenAIAccessToken())
				require.Equal(t, original.GetOpenAIRefreshToken(), current.GetOpenAIRefreshToken())
				require.Equal(t, StatusError, current.Status)
				require.Contains(t, current.ErrorMessage, "different user")
				require.Contains(t, current.ErrorMessage, "reauthorize this account")
				require.NotContains(t, current.ErrorMessage, "invalid_grant")
				require.Equal(t, 1, repo.stateWrites)
				require.Equal(t, 1, blocker.blockCalls)
				require.Equal(t, 1, invalidator.calls)
				require.Equal(t, original.GetOpenAIAccessToken(), invalidator.lastAccount.GetOpenAIAccessToken())
			}
		})
	}
}

func TestDeviceMissingRefreshTokenDoesNotDisableReplacement(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "reauthorized"}[replacement], func(t *testing.T) {
			account := deviceRefreshAccount()
			delete(account.Credentials, "refresh_token")
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(account))
			if replacement {
				repo.accountsByID[account.ID].Credentials["refresh_token"] = "new-refresh-token"
			}
			blocker := &tokenRefreshRuntimeBlocker{}
			provider := NewOpenAITokenProvider(repo, nil, nil)
			provider.SetAccountRuntimeBlocker(blocker)
			_, err := provider.GetAccessToken(context.Background(), account)
			require.Error(t, err)
			require.Zero(t, repo.setErrorCalls)
			if replacement {
				require.Zero(t, repo.stateWrites)
				require.Zero(t, blocker.blockCalls)
			} else {
				require.Equal(t, 1, repo.stateWrites)
				require.Equal(t, 1, blocker.blockCalls)
			}
		})
	}
}

func TestDevicePostRefreshHasOnePrivacyAndDurableSchedulerPublisher(t *testing.T) {
	account := deviceRefreshAccount()
	account.Extra["privacy_mode"] = PrivacyModeFailed
	repo := newDeviceRefreshRepo(account)
	cache := &tokenRefreshSchedulerCache{}
	privacyCalls := 0
	svc := &TokenRefreshService{accountRepo: repo, schedulerCache: cache, privacyClientFactory: func(string) (*req.Client, error) {
		privacyCalls++
		return nil, errors.New("unexpected duplicate privacy")
	}}
	svc.postRefreshActions(context.Background(), account, account)
	require.Zero(t, privacyCalls)
	require.Zero(t, cache.setAccountCalls)
	require.Zero(t, repo.updateExtraCalls)
}

type deviceRefreshOAuthClient struct {
	OpenAIOAuthClient
	calls   atomic.Int32
	refresh func(context.Context) (*openai.TokenResponse, error)
}

func (c *deviceRefreshOAuthClient) RefreshTokenWithClientID(ctx context.Context, _, _, _ string) (*openai.TokenResponse, error) {
	c.calls.Add(1)
	return c.refresh(ctx)
}

func TestDeviceConcurrentExplicitRefreshPersistsBeforeMetadata(t *testing.T) {
	account := deviceRefreshAccount()
	repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(account))
	client := &deviceRefreshOAuthClient{refresh: func(context.Context) (*openai.TokenResponse, error) {
		return &openai.TokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 3600}, nil
	}}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()
	svc.deviceRefreshAPI = NewOAuthRefreshAPI(repo, nil)
	var metadataCalls atomic.Int32
	svc.privacyClientFactory = func(string) (*req.Client, error) {
		metadataCalls.Add(1)
		current, err := repo.GetByID(context.Background(), account.ID)
		require.NoError(t, err)
		require.Equal(t, "new-refresh", current.GetOpenAIRefreshToken(), "one-use token must be durable before privacy")
		return nil, errors.New("synthetic metadata failure")
	}
	errors := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { _, err := svc.RefreshDeviceAccount(context.Background(), account); errors <- err }()
	}
	for i := 0; i < 2; i++ {
		require.NoError(t, <-errors)
	}
	require.EqualValues(t, 1, client.calls.Load(), "duplicate observers consume the original RT once")
	require.EqualValues(t, 1, metadataCalls.Load())
}

func TestDeviceBackgroundRefreshOnlyClearsItsObservedCooldown(t *testing.T) {
	for _, moment := range []string{"after token persistence", "during metadata"} {
		for _, mutation := range []string{"unchanged", "replacement owner", "same owner new cooldown"} {
			t.Run(moment+"/"+mutation, func(t *testing.T) {
				original := deviceRefreshAccount()
				oldUntil := time.Now().Add(30 * time.Minute)
				original.TempUnschedulableUntil = &oldUntil
				original.TempUnschedulableReason = "observed before refresh"
				repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(original))
				newUntil := time.Now().Add(time.Hour)
				mutate := func() {
					if mutation == "unchanged" {
						return
					}
					current := snapshotOAuthRefreshAccount(repo.accountsByID[original.ID])
					if mutation == "replacement owner" {
						current.Credentials["chatgpt_account_id"] = "owner-B"
						current.Credentials["chatgpt_user_id"] = "user-B"
						current.Credentials["access_token"] = "owner-B-at"
						current.Credentials["refresh_token"] = "owner-B-rt"
					}
					current.TempUnschedulableUntil = &newUntil
					current.TempUnschedulableReason = "new upstream cooldown"
					repo.accountsByID[original.ID] = current
				}
				if moment == "after token persistence" {
					repo.afterTokenPersist = mutate
				}
				client := &deviceRefreshOAuthClient{refresh: func(context.Context) (*openai.TokenResponse, error) {
					return &openai.TokenResponse{AccessToken: "rotated-owner-A-at", RefreshToken: "rotated-owner-A-rt", ExpiresIn: 3600}, nil
				}}
				oauth := NewOpenAIOAuthService(nil, client)
				defer oauth.Stop()
				oauth.deviceRefreshAPI = NewOAuthRefreshAPI(repo, nil)
				metadataCalls := 0
				oauth.privacyClientFactory = func(string) (*req.Client, error) {
					metadataCalls++
					if moment == "during metadata" {
						repo.mu.Lock()
						mutate()
						repo.mu.Unlock()
					}
					return nil, errors.New("synthetic privacy failure")
				}
				svc := &TokenRefreshService{accountRepo: repo, refreshAPI: oauth.deviceRefreshAPI,
					refreshPolicy: DefaultBackgroundRefreshPolicy(), cfg: &config.TokenRefreshConfig{MaxRetries: 1}}
				refresher := NewOpenAITokenRefresher(oauth, repo)
				require.NoError(t, svc.refreshWithRetry(context.Background(), original, refresher, refresher, time.Hour))
				expectedMetadataCalls := 1
				if moment == "after token persistence" && mutation == "replacement owner" {
					expectedMetadataCalls = 0
				}
				require.Equal(t, expectedMetadataCalls, metadataCalls)
				current, err := repo.GetByID(context.Background(), original.ID)
				require.NoError(t, err)
				if mutation == "unchanged" {
					require.Nil(t, current.TempUnschedulableUntil)
					require.Equal(t, 1, repo.stateWrites)
				} else {
					require.Equal(t, &newUntil, current.TempUnschedulableUntil)
					require.Equal(t, "new upstream cooldown", current.TempUnschedulableReason)
					require.Zero(t, repo.stateWrites)
				}
			})
		}
	}
}
