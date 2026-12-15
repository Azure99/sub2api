//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

type deviceRefreshResponseClient struct {
	OpenAIOAuthClient
	response *openai.TokenResponse
}

func TestOrdinaryOpenAIRefreshBlockStopsInFlight429OnlyForCurrentSource(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		change func(*Account)
	}{
		{
			name: "client changes",
			change: func(account *Account) {
				account.Credentials["client_id"] = "replacement-client"
			},
		},
		{
			name: "token version changes",
			change: func(account *Account) {
				account.Credentials["_token_version"] = int64(2)
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = "off"
			account.Credentials["client_id"] = "original-client"
			account.Credentials["_token_version"] = int64(1)
			until := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
			gateway.BlockOpenAIRefreshScheduling(account, until)

			require.False(t, gateway.ShouldRetryOpenAIOAuth429(account, http.Header{}, nil), "the ordinary in-flight reader must see its refresh block")
			current := snapshotOAuthRefreshAccount(account)
			scenario.change(current)
			require.True(t, gateway.ShouldRetryOpenAIOAuth429(current, http.Header{}, nil), "an older client or version cannot block the new source")
		})
	}
}

func TestOrdinaryOpenAIRefreshClearConsumesOnlyObservedLegacyBlock(t *testing.T) {
	for _, scenario := range []struct {
		name                  string
		initialDeadlineOffset time.Duration
		replaceAfterObserve   bool
		wantBlocked           bool
	}{
		{
			name: "matching original block clears",
		},
		{
			name:                "same deadline new generation remains",
			replaceAfterObserve: true,
			wantBlocked:         true,
		},
		{
			name:                  "different persisted cooldown remains",
			initialDeadlineOffset: time.Second,
			wantBlocked:           true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = "off"
			persistedUntil := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
			account.TempUnschedulableUntil = &persistedUntil
			gateway.BlockAccountScheduling(account, persistedUntil.Add(scenario.initialDeadlineOffset), "original cooldown")
			clearObserved := gateway.PrepareOpenAIRefreshSchedulingClear(account)
			if scenario.replaceAfterObserve {
				gateway.BlockAccountScheduling(account, persistedUntil, "new failure with the same deadline")
			}

			clearObserved()

			require.Equal(t, !scenario.wantBlocked, gateway.ShouldRetryOpenAIOAuth429(account, http.Header{}, nil))
		})
	}
}

func TestOrdinaryOpenAIRefreshClearPreservesInFlight429RetryWindow(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	account := openAITokenSourceAccount()
	account.Extra[codexFingerprintModeExtraKey] = "off"
	until := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	account.TempUnschedulableUntil = &until
	gateway.BlockAccountScheduling(account, until, "original refresh cooldown")
	clearObserved := gateway.PrepareOpenAIRefreshSchedulingClear(account)

	gateway.markOpenAIOAuth429RateLimitedForSource(context.Background(), nil, account, http.Header{}, nil)
	originalDeadline := gateway.openAIOAuth429RetryDeadlineForSource(nil, account)
	require.True(t, originalDeadline.After(time.Now()))
	clearObserved()

	require.True(t, gateway.ShouldRetryOpenAIOAuth429(account, http.Header{}, nil))
	require.Equal(t, originalDeadline, gateway.openAIOAuth429RetryDeadlineForSource(nil, account), "clearing the earlier refresh cooldown cannot reset this 429 window")
}

func TestOrdinaryOpenAIRefreshPreparePreservesRetryBesideExpiredLegacyBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gateway := &OpenAIGatewayService{}
		account := openAITokenSourceAccount()
		account.Extra[codexFingerprintModeExtraKey] = "off"
		persistedUntil := time.Now().Add(time.Minute)
		account.TempUnschedulableUntil = &persistedUntil
		gateway.BlockAccountScheduling(account, time.Now().Add(time.Second), "earlier short cooldown")
		time.Sleep(2 * time.Second)
		gateway.markOpenAIOAuth429RateLimitedForSource(context.Background(), nil, account, http.Header{}, nil)
		originalDeadline := gateway.openAIOAuth429RetryDeadlineForSource(nil, account)
		require.True(t, originalDeadline.After(time.Now()))

		_ = gateway.PrepareOpenAIRefreshSchedulingClear(account)

		require.Equal(t, originalDeadline, gateway.openAIOAuth429RetryDeadlineForSource(nil, account), "observation before an unmatched SQL write must not consume the new 429 window")
	})
}

func (client *deviceRefreshResponseClient) RefreshTokenWithClientID(context.Context, string, string, string) (*openai.TokenResponse, error) {
	return client.response, nil
}

func TestOpenAIDeviceRefreshRequiresAccessTokenAndRetainsOmittedRefreshToken(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		response *openai.TokenResponse
	}{
		{
			name:     "empty successful response",
			response: &openai.TokenResponse{},
		},
		{
			name: "refresh token without access token",
			response: &openai.TokenResponse{
				RefreshToken: "rotated-refresh-token",
			},
		},
		{
			name: "valid access token with omitted replacement refresh token",
			response: &openai.TokenResponse{
				AccessToken: "rotated-access-token",
				ExpiresIn:   3600,
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			oauth := NewOpenAIOAuthService(nil, &deviceRefreshResponseClient{response: scenario.response})
			defer oauth.Stop()
			refresher := NewOpenAITokenRefresher(oauth, nil)

			credentials, err := refresher.Refresh(context.Background(), account)

			if scenario.response.AccessToken == "" {
				require.Error(t, err)
				require.True(t, isProviderScopedTerminalRefreshError(err))
				require.Nil(t, credentials)
				return
			}
			require.NoError(t, err)
			require.Equal(t, scenario.response.AccessToken, credentials["access_token"])
			require.Equal(t, account.GetOpenAIRefreshToken(), credentials["refresh_token"])
		})
	}
}

type deviceRefreshModeAfterCASRepository struct {
	*refreshAPIAccountRepo
}

func (repository *deviceRefreshModeAfterCASRepository) UpdateOpenAIDeviceRefreshIfUnchanged(ctx context.Context, accountID int64, expected map[string]any, proxyID *int64, credentials map[string]any, _ map[string]any) (bool, error) {
	applied, err := repository.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, &Account{ID: accountID, Credentials: expected, ProxyID: proxyID}, credentials)
	if applied {
		repository.account.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
	}
	return applied, err
}

func TestOpenAIDeviceRefreshStopsOnObservedModeChangeAfterCAS(t *testing.T) {
	for _, entry := range []string{"coordinator", "background fallback"} {
		for _, cacheContents := range []string{"attempted access token", "replacement access token"} {
			t.Run(entry+"/"+cacheContents, func(t *testing.T) {
				account := openAITokenSourceAccount()
				repository := &deviceRefreshModeAfterCASRepository{
					refreshAPIAccountRepo: &refreshAPIAccountRepo{
						account: snapshotOAuthRefreshAccount(account),
					},
				}
				cache := newOpenAITokenCacheStub()
				cacheKey := OpenAITokenCacheKey(account)
				cachedToken := account.GetOpenAIAccessToken()
				if cacheContents == "replacement access token" {
					cachedToken = "replacement-access-token"
				}
				cache.tokens[cacheKey] = cachedToken
				executor := &refreshAPIExecutorStub{
					needsRefresh: true,
					credentials: MergeCredentials(account.Credentials, map[string]any{
						"access_token":  "rotated-access-token",
						"refresh_token": "rotated-refresh-token",
					}),
				}
				var err error
				if entry == "coordinator" {
					var result *OAuthRefreshResult
					result, err = NewOAuthRefreshAPI(repository, cache).RefreshIfNeeded(context.Background(), account, executor, time.Hour)
					require.Nil(t, result)
				} else {
					configuration := &config.Config{
						TokenRefresh: config.TokenRefreshConfig{MaxRetries: 1},
					}
					background := NewTokenRefreshService(repository, nil, nil, nil, nil, NewCompositeTokenCacheInvalidator(cache), nil, configuration, nil)
					err = background.refreshWithRetry(context.Background(), account, executor, executor, time.Hour)
				}

				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
				require.True(t, isProviderScopedTerminalRefreshError(err))
				require.Equal(t, 1, executor.refreshCalls)
				require.Equal(t, "rotated-access-token", repository.account.GetOpenAIAccessToken(), "the first CAS completed before the observed replacement")
				require.True(t, repository.account.IsOpenAIAgentIdentity())
				remainingToken, cacheErr := cache.GetAccessToken(context.Background(), cacheKey)
				require.NoError(t, cacheErr)
				if cacheContents == "replacement access token" {
					require.Equal(t, cachedToken, remainingToken)
				} else {
					require.Empty(t, remainingToken)
				}
			})
		}
	}
}

func TestOpenAIDeviceRefreshCooldownClearPreservesLaterRuntimeBlock(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		replaceSource bool
	}{
		{name: "same source new generation"},
		{
			name:          "replacement source",
			replaceSource: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			account := openAITokenSourceAccount()
			until := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
			account.TempUnschedulableUntil = &until
			gateway.BlockOpenAIRefreshScheduling(account, until)
			clearObserved := gateway.PrepareOpenAIRefreshSchedulingClear(account)
			current := snapshotOAuthRefreshAccount(account)
			if scenario.replaceSource {
				current.Credentials["access_token"] = "replacement-access-token"
				current.Credentials["refresh_token"] = "replacement-refresh-token"
			}
			gateway.BlockOpenAIRefreshScheduling(current, until)

			clearObserved()

			require.True(t, gateway.isOpenAIAccountRequestRuntimeBlocked(current, ""), "an older clear cannot remove a later block")
			clearCurrent := gateway.PrepareOpenAIRefreshSchedulingClear(current)
			clearCurrent()
			require.False(t, gateway.isOpenAIAccountRequestRuntimeBlocked(current, ""), "the matching current clear still works")
		})
	}
}
