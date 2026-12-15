//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type openAITokenSourceReadRepository struct {
	AccountRepository
	account *Account
	reads   int
	failAt  int
}

func (repository *openAITokenSourceReadRepository) GetByID(_ context.Context, _ int64) (*Account, error) {
	repository.reads++
	if repository.failAt > 0 && repository.reads >= repository.failAt {
		return nil, errors.New("token-version read unavailable")
	}
	return snapshotOAuthRefreshAccount(repository.account), nil
}

func openAITokenSourceAccount() *Account {
	return &Account{
		ID:       931,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra: map[string]any{
			codexFingerprintModeExtraKey: "device",
		},
		Credentials: map[string]any{
			"access_token":       "owner-access-token",
			"refresh_token":      "owner-refresh-token",
			"chatgpt_account_id": "workspace",
			"chatgpt_user_id":    "user",
			"expires_at":         time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}

func TestOpenAITokenSourceReturnsTheAdoptedBearerSnapshot(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		unknownOwner bool
		rotate       bool
		personal     bool
	}{
		{
			name:         "unchanged unknown owner",
			unknownOwner: true,
		},
		{
			name:         "unknown owner replacement",
			unknownOwner: true,
			rotate:       true,
		},
		{
			name:         "unknown PAT replacement",
			unknownOwner: true,
			rotate:       true,
			personal:     true,
		},
		{
			name:   "confirmed owner rotation",
			rotate: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			selected := openAITokenSourceAccount()
			if scenario.unknownOwner {
				delete(selected.Credentials, "chatgpt_user_id")
			}
			if scenario.personal {
				selected.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			}
			current := snapshotOAuthRefreshAccount(selected)
			if scenario.rotate {
				current.Credentials["access_token"] = "rotated-access-token"
				current.Credentials["refresh_token"] = "rotated-refresh-token"
			}
			repository := &openAITokenSourceReadRepository{account: current}
			provider := NewOpenAITokenProvider(repository, newOpenAITokenCacheStub(), nil)

			token, actual, err := provider.GetAccessTokenWithSource(context.Background(), selected)

			if scenario.unknownOwner && scenario.rotate {
				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
				require.Empty(t, token)
				require.Nil(t, actual)
				return
			}
			require.NoError(t, err)
			require.Equal(t, current.GetOpenAIAccessToken(), token)
			require.Equal(t, token, actual.GetOpenAIAccessToken())
			current.Credentials["access_token"] = "later-authorization"
			require.Equal(t, token, actual.GetOpenAIAccessToken())
		})
	}
}

func TestOpenAITokenSourcePreservesKnownSourceChangeAcrossLaterReadFailure(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		unknownOwner bool
		replace      bool
	}{
		{name: "same source retains unexpired token fallback"},
		{
			name:         "unknown owner replacement",
			unknownOwner: true,
			replace:      true,
		},
		{
			name:    "different confirmed owner",
			replace: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			selected := openAITokenSourceAccount()
			selected.Credentials["expires_at"] = time.Now().Add(time.Minute).Format(time.RFC3339)
			if scenario.unknownOwner {
				delete(selected.Credentials, "chatgpt_user_id")
			}
			repository := &openAITokenSourceReadRepository{
				account: snapshotOAuthRefreshAccount(selected),
				failAt:  3,
			}
			executor := &refreshAPIExecutorStub{
				needsRefresh: true,
				err:          errors.New("invalid_grant: refresh token rejected"),
				onRefresh: func() {
					if !scenario.replace {
						return
					}
					repository.account.Credentials["access_token"] = "replacement-access-token"
					repository.account.Credentials["refresh_token"] = "replacement-refresh-token"
					if !scenario.unknownOwner {
						repository.account.Credentials["chatgpt_user_id"] = "replacement-user"
					}
				},
			}
			cache := newOpenAITokenCacheStub()
			provider := NewOpenAITokenProvider(repository, cache, nil)
			provider.SetRefreshAPI(NewOAuthRefreshAPI(repository, nil), executor)

			token, actual, err := provider.GetAccessTokenWithSource(context.Background(), selected)

			require.Equal(t, 1, executor.refreshCalls)
			if scenario.replace {
				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
				require.Nil(t, actual)
				require.Empty(t, token)
				require.Zero(t, cache.setCalled)
				return
			}
			require.NoError(t, err)
			require.GreaterOrEqual(t, repository.reads, repository.failAt, "the control must reach the injected read failure")
			require.EqualValues(t, 1, cache.setCalled)
			require.Equal(t, selected.GetOpenAIAccessToken(), token)
			require.Equal(t, token, actual.GetOpenAIAccessToken())
		})
	}
}

func TestOpenAIHeldRefreshGuardUsesOnlyItsRemainingRedisLease(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		cache *refreshAPICacheStub
	}{
		{
			name:  "acquired lease",
			cache: &refreshAPICacheStub{lockResult: true},
		},
		{name: "no Redis cache"},
		{
			name:  "Redis failure retains original degradation",
			cache: &refreshAPICacheStub{lockErr: errors.New("Redis unavailable")},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := openAITokenSourceAccount()
				repository := &openAITokenSourceReadRepository{account: account}
				var cache GeminiTokenCache
				if scenario.cache != nil {
					cache = scenario.cache
				}
				api := NewOAuthRefreshAPI(repository, cache)
				oauth := NewOpenAIOAuthService(nil, nil)
				defer oauth.Stop()
				oauth.deviceRefreshAPI = api
				expectedError := errors.New("synthetic refresh refusal")
				executor := &refreshAPIExecutorStub{
					needsRefresh: true,
					err:          expectedError,
					onRefreshContext: func(ctx context.Context) {
						deadline, bounded := ctx.Deadline()
						if scenario.cache == nil || scenario.cache.lockErr != nil {
							require.False(t, bounded)
							return
						}
						require.True(t, bounded)
						const authorizationTime = 5 * time.Second
						reserved := defaultOpenAIRefreshPersistTimeout + defaultRefreshRepositorySyncTimeout + defaultRefreshPostPersistCleanupTimeout + defaultRefreshLockReleaseTimeout + maxTokenRefreshLockSafetyMargin
						require.Equal(t, defaultRefreshLockTTL-reserved-authorizationTime, time.Until(deadline))
					},
				}

				err := oauth.WithDeviceRefreshLock(context.Background(), account, func(ctx context.Context) error {
					// Represent time spent authorizing and locking the SQL row.
					time.Sleep(5 * time.Second)
					_, err := api.RefreshIfNeeded(ctx, account, executor, 0)
					return err
				})

				require.ErrorIs(t, err, expectedError)
				require.Equal(t, 1, executor.refreshCalls)
				if scenario.cache != nil && scenario.cache.lockResult {
					require.Equal(t, 1, scenario.cache.releaseCalls)
				}
			})
		})
	}
}

func TestOpenAIResultTokenBindsUncapturedDeviceShadowParent(t *testing.T) {
	parent := openAITokenSourceAccount()
	parent.Extra[codexFingerprintModeExtraKey] = "off"
	repository := &openAITokenSourceReadRepository{account: snapshotOAuthRefreshAccount(parent)}
	cache := newOpenAITokenCacheStub()
	const cachedDifferentToken = "cached-token-without-a-matching-parent-snapshot"
	cache.tokens[OpenAITokenCacheKey(parent)] = cachedDifferentToken
	provider := NewOpenAITokenProvider(repository, cache, nil)
	gateway := &OpenAIGatewayService{
		accountRepo:         repository,
		openAITokenProvider: provider,
	}

	legacyToken, legacySource, err := gateway.getOpenAIResultToken(context.Background(), parent)
	require.NoError(t, err)
	require.Equal(t, cachedDifferentToken, legacyToken, "a nondevice unbound getter keeps its existing cache policy")
	require.Nil(t, legacySource)

	const shadowAccountID = int64(1201)
	parentID := parent.ID
	shadow := &Account{
		ID:              shadowAccountID,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		ParentAccountID: &parentID,
		Extra: map[string]any{
			codexFingerprintModeExtraKey: "device",
		},
		Credentials: map[string]any{},
	}

	token, source, err := gateway.getOpenAIResultToken(context.Background(), shadow)

	require.NoError(t, err)
	require.Equal(t, parent.GetOpenAIAccessToken(), token)
	require.Equal(t, token, source.Credential.GetOpenAIAccessToken())
	require.Equal(t, parentID, source.Credential.ID)
	require.Equal(t, shadowAccountID, source.Selected.ID)
	require.Equal(t, codexFingerprintOff, source.Credential.GetCodexFingerprintMode())
}

func TestOpenAIResultTokenKeepsAnAlreadyCapturedShadowParent(t *testing.T) {
	parent := openAITokenSourceAccount()
	parent.Extra[codexFingerprintModeExtraKey] = "off"
	current := snapshotOAuthRefreshAccount(parent)
	current.Credentials["access_token"] = "replacement-access-token"
	current.Credentials["refresh_token"] = "replacement-refresh-token"
	current.Credentials["chatgpt_user_id"] = "replacement-owner"
	repository := &openAITokenSourceReadRepository{account: current}
	cache := newOpenAITokenCacheStub()
	cache.tokens[OpenAITokenCacheKey(parent)] = current.GetOpenAIAccessToken()
	gateway := &OpenAIGatewayService{
		accountRepo:         repository,
		openAITokenProvider: NewOpenAITokenProvider(repository, cache, nil),
	}
	const shadowAccountID = int64(1201)
	parentID := parent.ID
	shadow := &Account{
		ID:              shadowAccountID,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		ParentAccountID: &parentID,
		Extra: map[string]any{
			codexFingerprintModeExtraKey: "device",
		},
		Credentials: map[string]any{},
	}
	ctx := withOpenAIAttemptCredentials(context.Background(), shadow, parent)

	token, source, err := gateway.getOpenAIResultToken(ctx, shadow)

	require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
	require.Empty(t, token)
	require.Nil(t, source)
	require.Zero(t, cache.setCalled, "the captured source cannot publish a replacement owner's token")
}

func TestOpenAIResultTokenKeepsAgentIdentityParentOutsideBearerSources(t *testing.T) {
	parent := openAITokenSourceAccount()
	parent.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
	repository := &openAITokenSourceReadRepository{account: parent}
	cache := newOpenAITokenCacheStub()
	cache.tokens[OpenAITokenCacheKey(parent)] = "unused-cached-bearer"
	gateway := &OpenAIGatewayService{
		accountRepo:         repository,
		openAITokenProvider: NewOpenAITokenProvider(repository, cache, nil),
	}
	const shadowAccountID = int64(1201)
	parentID := parent.ID
	shadow := &Account{
		ID:              shadowAccountID,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		ParentAccountID: &parentID,
		Extra: map[string]any{
			codexFingerprintModeExtraKey: "device",
		},
		Credentials: map[string]any{},
	}

	token, source, err := gateway.getOpenAIResultToken(context.Background(), shadow)

	require.NoError(t, err)
	require.Empty(t, token)
	require.Nil(t, source)
	require.Equal(t, "unused-cached-bearer", cache.tokens[OpenAITokenCacheKey(parent)])
	require.Zero(t, cache.setCalled)
	legacyToken, authMode, err := gateway.GetAccessToken(context.Background(), shadow)
	require.NoError(t, err)
	require.Empty(t, legacyToken)
	require.Equal(t, OpenAIAuthModeAgentIdentity, authMode)
}
