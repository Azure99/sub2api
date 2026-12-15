//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type openAIBackgroundRefreshPageObserver struct {
	*accountRepository
	targetAccountID int64
	processed       chan struct{}
	processedOnce   sync.Once
}

func (repo *openAIBackgroundRefreshPageObserver) ListOAuthRefreshCandidatePage(ctx context.Context, options service.OAuthRefreshPageOptions) (*service.OAuthRefreshCandidatePage, error) {
	page, err := repo.accountRepository.ListOAuthRefreshCandidatePage(ctx, options)
	if err != nil {
		return nil, err
	}
	if options.AfterID >= repo.targetAccountID {
		// The production loop waits for all work in the previous page before
		// advancing this cursor. The SQL query and its result remain unchanged.
		repo.processedOnce.Do(func() {
			close(repo.processed)
		})
	}
	return page, nil
}

type openAIBackgroundRefreshHTTPUpstream struct {
	*openAIProviderRefreshHTTPUpstream
	tokenStatusCode int
}

func (upstream *openAIBackgroundRefreshHTTPUpstream) Do(request *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	response, err := upstream.openAIProviderRefreshHTTPUpstream.Do(request, proxy, accountID, concurrency)
	if err != nil {
		return nil, err
	}
	if request.Method == http.MethodPost && request.URL.String() == openai.TokenURL {
		response.StatusCode = upstream.tokenStatusCode
	}
	return response, nil
}

func (upstream *openAIBackgroundRefreshHTTPUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func createOpenAIBackgroundRefreshPageObserver(t *testing.T, repo *accountRepository, account *service.Account) *openAIBackgroundRefreshPageObserver {
	t.Helper()
	ctx := context.Background()
	neutral := createPartialCredentialAccount(t, repo, "off")
	credentials := copyJSONMap(neutral.Credentials)
	credentials["expires_at"] = "2099-01-01T00:00:00Z"
	require.NoError(t, repo.UpdateCredentials(ctx, neutral.ID, credentials))
	require.Greater(t, neutral.ID, account.ID)
	return &openAIBackgroundRefreshPageObserver{
		accountRepository: repo,
		targetAccountID:   account.ID,
		processed:         make(chan struct{}),
	}
}

func startAndStopOpenAIBackgroundRefreshAfterTarget(t *testing.T, repo *openAIBackgroundRefreshPageObserver, upstream *openAIBackgroundRefreshHTTPUpstream) {
	t.Helper()
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	cfg := &config.Config{
		TokenRefresh: config.TokenRefreshConfig{
			Enabled:                  true,
			CheckIntervalMinutes:     1,
			RefreshBeforeExpiryHours: 1,
			MaxRetries:               1,
			CandidatePageSize:        1,
			ProviderConcurrency:      1,
		},
	}
	background := service.NewTokenRefreshService(repo, nil, oauth, nil, nil, nil, nil, cfg, nil)
	background.SetRefreshAPI(api)
	background.SetPrivacyDeps(factory, nil)
	t.Cleanup(background.Stop)
	background.Start()

	const completionTimeout = 5 * time.Second
	timer := time.NewTimer(completionTimeout)
	defer timer.Stop()
	select {
	case <-repo.processed:
	case <-timer.C:
		t.Fatal("background refresh did not advance the real SQL cursor past the target within five seconds")
	}
	background.Stop()
}

func TestOpenAIBackgroundRefreshRejectsFailuresAfterModeChange(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		tokenStatus    int
		tokenErrorJSON string
	}{
		{
			name:           "invalid grant cannot disable the changed source",
			tokenStatus:    http.StatusBadRequest,
			tokenErrorJSON: `{"error":"invalid_grant","error_description":"synthetic revoked refresh"}`,
		},
		{
			name:           "retry exhaustion cannot cool down the changed source",
			tokenStatus:    http.StatusServiceUnavailable,
			tokenErrorJSON: `{"error":"temporarily_unavailable","error_description":"synthetic transient refresh failure"}`,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			realRepo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createOpenAIProviderRefreshAccount(t, realRepo)
			repo := createOpenAIBackgroundRefreshPageObserver(t, realRepo, account)
			var changedSource *service.Account
			var modeChangeError error
			upstream := &openAIBackgroundRefreshHTTPUpstream{
				openAIProviderRefreshHTTPUpstream: &openAIProviderRefreshHTTPUpstream{
					responseJSON: scenario.tokenErrorJSON,
					beforeTokenResponse: func() error {
						modeChangeError = realRepo.UpdateExtra(ctx, account.ID, map[string]any{
							"codex_fingerprint_mode": "device",
						})
						if modeChangeError != nil {
							return modeChangeError
						}
						changedSource, modeChangeError = realRepo.GetByID(ctx, account.ID)
						return modeChangeError
					},
				},
				tokenStatusCode: scenario.tokenStatus,
			}

			startAndStopOpenAIBackgroundRefreshAfterTarget(t, repo, upstream)

			require.NoError(t, modeChangeError)
			require.NotNil(t, changedSource)
			require.Equal(t, account.Credentials, changedSource.Credentials, "only the fingerprint mode changes while the request is in flight")
			require.EqualValues(t, "device", changedSource.GetCodexFingerprintMode())
			require.Equal(t, 1, upstream.refreshCalls)
			require.Equal(t, account.GetCredential("refresh_token"), upstream.requestedRefreshToken)
			require.Empty(t, upstream.unexpectedRequests)
			stored, err := realRepo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, changedSource.Credentials, stored.Credentials)
			require.Equal(t, changedSource.Extra, stored.Extra)
			require.Equal(t, service.StatusActive, stored.Status, "an old refresh failure must not disable the changed source")
			require.Empty(t, stored.ErrorMessage)
			require.True(t, stored.Schedulable)
			require.Nil(t, stored.TempUnschedulableUntil, "an old refresh failure must not install cooldown on the changed source")
			require.Empty(t, stored.TempUnschedulableReason)
		})
	}
}

func TestOpenAIBackgroundRefreshPreservesCooldownInstalledDuringSuccessfulRefresh(t *testing.T) {
	ctx := context.Background()
	realRepo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIProviderRefreshAccount(t, realRepo)
	require.Nil(t, account.TempUnschedulableUntil)
	require.Empty(t, account.TempUnschedulableReason)
	repo := createOpenAIBackgroundRefreshPageObserver(t, realRepo, account)
	newCooldownUntil := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	const newCooldownReason = "synthetic newer upstream cooldown"
	responseJSON, err := json.Marshal(openai.TokenResponse{
		AccessToken:  "background-refreshed-access",
		RefreshToken: "background-refreshed-refresh",
		IDToken:      account.GetCredential("id_token"),
		TokenType:    "Bearer",
		ExpiresIn:    int64(time.Hour / time.Second),
	})
	require.NoError(t, err)
	var installedCooldown *service.Account
	var cooldownError error
	upstream := &openAIBackgroundRefreshHTTPUpstream{
		openAIProviderRefreshHTTPUpstream: &openAIProviderRefreshHTTPUpstream{
			responseJSON: string(responseJSON),
			beforeTokenResponse: func() error {
				cooldownError = realRepo.SetTempUnschedulable(ctx, account.ID, newCooldownUntil, newCooldownReason)
				if cooldownError != nil {
					return cooldownError
				}
				installedCooldown, cooldownError = realRepo.GetByID(ctx, account.ID)
				return cooldownError
			},
		},
		tokenStatusCode: http.StatusOK,
	}

	startAndStopOpenAIBackgroundRefreshAfterTarget(t, repo, upstream)

	require.NoError(t, cooldownError)
	require.NotNil(t, installedCooldown)
	require.Equal(t, account.Credentials, installedCooldown.Credentials, "the in-flight cooldown must not change the authorization")
	require.NotNil(t, installedCooldown.TempUnschedulableUntil)
	require.Equal(t, newCooldownUntil, *installedCooldown.TempUnschedulableUntil)
	require.Equal(t, newCooldownReason, installedCooldown.TempUnschedulableReason)
	require.Equal(t, 1, upstream.refreshCalls)
	require.Equal(t, account.GetCredential("refresh_token"), upstream.requestedRefreshToken)
	require.Empty(t, upstream.unexpectedRequests)
	stored, err := realRepo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "background-refreshed-access", stored.GetCredential("access_token"))
	require.Equal(t, "background-refreshed-refresh", stored.GetCredential("refresh_token"))
	require.Equal(t, account.GetCredential("id_token"), stored.GetCredential("id_token"))
	require.EqualValues(t, "off", stored.GetCodexFingerprintMode())
	require.Equal(t, service.StatusActive, stored.Status)
	require.Empty(t, stored.ErrorMessage)
	require.True(t, stored.Schedulable)
	require.NotNil(t, stored.TempUnschedulableUntil, "the successful old attempt did not observe the new cooldown")
	require.Equal(t, newCooldownUntil, *stored.TempUnschedulableUntil)
	require.Equal(t, newCooldownReason, stored.TempUnschedulableReason)
}
