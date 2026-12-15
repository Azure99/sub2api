//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type openAIProviderRefreshHTTPUpstream struct {
	responseJSON          string
	beforeTokenResponse   func() error
	refreshCalls          int
	requestedClientID     string
	requestedRefreshToken string
	unexpectedRequests    []string
}

func (upstream *openAIProviderRefreshHTTPUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	responseJSON := `{}`
	switch {
	case request.Method == http.MethodPost && request.URL.String() == openai.TokenURL:
		upstream.refreshCalls++
		if strings.HasPrefix(request.Header.Get("Content-Type"), "application/json") {
			var credentials struct {
				ClientID     string `json:"client_id"`
				RefreshToken string `json:"refresh_token"`
			}
			if err := json.NewDecoder(request.Body).Decode(&credentials); err != nil {
				return nil, err
			}
			upstream.requestedClientID = credentials.ClientID
			upstream.requestedRefreshToken = credentials.RefreshToken
		} else {
			if err := request.ParseForm(); err != nil {
				return nil, err
			}
			upstream.requestedClientID = request.PostForm.Get("client_id")
			upstream.requestedRefreshToken = request.PostForm.Get("refresh_token")
		}
		if upstream.beforeTokenResponse != nil {
			if err := upstream.beforeTokenResponse(); err != nil {
				return nil, err
			}
		}
		responseJSON = upstream.responseJSON
	case request.URL.Host == "chatgpt.com" && request.Method == http.MethodGet && request.URL.Path == "/backend-api/accounts/check/v4-2023-04-27":
	case request.URL.Host == "chatgpt.com" && request.Method == http.MethodGet && request.URL.Path == "/backend-api/subscriptions":
	case request.URL.Host == "chatgpt.com" && request.Method == http.MethodPatch && request.URL.Path == "/backend-api/settings/account_user_setting":
	default:
		description := request.Method + " " + request.URL.String()
		upstream.unexpectedRequests = append(upstream.unexpectedRequests, description)
		return nil, fmt.Errorf("unexpected synthetic provider upstream request: %s", description)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(responseJSON)),
		Request:    request,
	}, nil
}

func (upstream *openAIProviderRefreshHTTPUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func newOpenAIProviderRefreshHTTPUpstream(t *testing.T, account *service.Account) *openAIProviderRefreshHTTPUpstream {
	t.Helper()
	responseJSON, err := json.Marshal(openai.TokenResponse{
		AccessToken: "provider-refreshed-access",
		IDToken:     account.GetCredential("id_token"),
		TokenType:   "Bearer",
		ExpiresIn:   int64(time.Hour / time.Second),
	})
	require.NoError(t, err)
	return &openAIProviderRefreshHTTPUpstream{responseJSON: string(responseJSON)}
}

func createOpenAIProviderRefreshAccount(t *testing.T, repo *accountRepository) *service.Account {
	t.Helper()
	ctx := context.Background()
	account := createPartialCredentialAccount(t, repo, "off")
	credentials := copyJSONMap(account.Credentials)
	credentials["client_id"] = "synthetic-client-a"
	credentials["base_url"] = "https://original-api.example.invalid"
	credentials["expires_at"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	return stored
}

func TestOpenAIProviderRefreshRebasesConfigurationButRejectsClientChanges(t *testing.T) {
	for _, scenario := range []struct {
		name                 string
		credentialUpdates    map[string]any
		credentialUpdateMode service.AccountCredentialsUpdateMode
		expectSourceChanged  bool
	}{
		{
			name: "client change rejects the old client's response",
			credentialUpdates: map[string]any{
				"client_id": "synthetic-client-b",
			},
			credentialUpdateMode: service.AccountCredentialsAdminEdit,
			expectSourceChanged:  true,
		},
		{
			name: "configuration edit preserves the completed rotation",
			credentialUpdates: map[string]any{
				"base_url": "https://edited-api.example.invalid",
			},
			credentialUpdateMode: service.AccountCredentialsConfiguration,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createOpenAIProviderRefreshAccount(t, repo)
			admin := newAdminAccountWriteTestService(repo, repo.client)
			cache := NewGeminiTokenCache(integrationRedis)
			cacheKey := service.OpenAITokenCacheKey(account)
			t.Cleanup(func() {
				require.NoError(t, cache.DeleteAccessToken(ctx, cacheKey))
			})
			upstream := newOpenAIProviderRefreshHTTPUpstream(t, account)
			var committedEdit *service.Account
			var editError error
			credentialsForEdit := copyJSONMap(account.Credentials)
			for key, value := range scenario.credentialUpdates {
				credentialsForEdit[key] = value
			}
			upstream.beforeTokenResponse = func() error {
				committedEdit, editError = admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
					CredentialsUpdateMode: scenario.credentialUpdateMode,
					Credentials:           credentialsForEdit,
				})
				return editError
			}
			factory := NewOpenAIPrivacyClientFactory(upstream)
			api := service.NewOAuthRefreshAPI(repo, cache)
			oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
			t.Cleanup(oauth.Stop)
			provider := service.ProvideOpenAITokenProvider(repo, cache, oauth, api)

			token, source, refreshError := provider.GetAccessTokenWithSource(ctx, account)

			require.NoError(t, editError)
			require.NotNil(t, committedEdit)
			require.Equal(t, credentialsForEdit, committedEdit.Credentials, "the concurrent edit must change only the requested credential")
			require.Equal(t, 1, upstream.refreshCalls)
			require.Equal(t, "synthetic-client-a", upstream.requestedClientID)
			require.Equal(t, account.GetCredential("refresh_token"), upstream.requestedRefreshToken)
			require.Empty(t, upstream.unexpectedRequests)
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if scenario.expectSourceChanged {
				require.Equal(t, committedEdit.Credentials, stored.Credentials, "the old client's token response must not be rebased")
				require.Equal(t, committedEdit.Extra, stored.Extra)
				require.Error(t, refreshError)
				require.Empty(t, token)
				require.Nil(t, source)
				cached, cacheError := cache.GetAccessToken(ctx, cacheKey)
				require.ErrorIs(t, cacheError, redis.Nil)
				require.Empty(t, cached, "the changed-source request must not refill its old bearer")
				return
			}
			require.NoError(t, refreshError)
			require.Equal(t, "provider-refreshed-access", token)
			require.Equal(t, "provider-refreshed-access", stored.GetCredential("access_token"))
			require.Equal(t, account.GetCredential("refresh_token"), stored.GetCredential("refresh_token"), "an omitted refresh token preserves the one actually used")
			require.Equal(t, "synthetic-client-a", stored.GetCredential("client_id"))
			require.Equal(t, "https://edited-api.example.invalid", stored.GetCredential("base_url"))
			require.Equal(t, account.GetCredential("id_token"), stored.GetCredential("id_token"))
			require.NotNil(t, source)
			require.Equal(t, stored.Credentials, source.Credentials)
			cached, cacheError := cache.GetAccessToken(ctx, cacheKey)
			require.NoError(t, cacheError)
			require.Equal(t, token, cached)
		})
	}
}

func TestOpenAIRefreshAPIRejectsSuccessfulJSONWithoutAccessToken(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIProviderRefreshAccount(t, repo)
	upstream := &openAIProviderRefreshHTTPUpstream{
		responseJSON: `{"access_token":"","refresh_token":"malformed-response-refresh","expires_in":3600,"token_type":"Bearer"}`,
	}
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)

	result, refreshError := api.RefreshIfNeeded(ctx, account, service.NewOpenAITokenRefresher(oauth, repo), 3*time.Minute)

	require.Equal(t, 1, upstream.refreshCalls)
	require.Equal(t, "synthetic-client-a", upstream.requestedClientID)
	require.Equal(t, account.GetCredential("refresh_token"), upstream.requestedRefreshToken)
	require.Empty(t, upstream.unexpectedRequests)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, account.Credentials, stored.Credentials, "a malformed rotation must not fall through to an unconditional credential save")
	require.Equal(t, account.Extra, stored.Extra)
	require.Error(t, refreshError)
	if result != nil {
		require.False(t, result.Refreshed)
	}
}

type openAIProviderReauthorizationAfterCAS struct {
	*accountRepository
	afterSuccessfulCAS func(context.Context) error
}

func (repo *openAIProviderReauthorizationAfterCAS) UpdateOpenAIOAuthCredentialsIfUnchanged(ctx context.Context, expected *service.Account, credentials map[string]any) (bool, error) {
	applied, err := repo.accountRepository.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, expected, credentials)
	if err != nil || !applied {
		return applied, err
	}
	// The real CAS has committed; interleave another writer before its caller
	// can read the durable row or invalidate the previous token's cache entry.
	return applied, repo.afterSuccessfulCAS(ctx)
}

func TestOpenAIProviderRejectsAuthorizationChangedAfterSuccessfulCAS(t *testing.T) {
	ctx := context.Background()
	realRepo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIProviderRefreshAccount(t, realRepo)
	admin := newAdminAccountWriteTestService(realRepo, realRepo.client)
	cache := NewGeminiTokenCache(integrationRedis)
	cacheKey := service.OpenAITokenCacheKey(account)
	t.Cleanup(func() {
		require.NoError(t, cache.DeleteAccessToken(ctx, cacheKey))
	})
	var committedReplacement *service.Account
	var replacementCacheExpiry int64
	var replacementError error
	repo := &openAIProviderReauthorizationAfterCAS{
		accountRepository: realRepo,
		afterSuccessfulCAS: func(saveContext context.Context) error {
			credentials := copyJSONMap(account.Credentials)
			credentials["access_token"] = "same-owner-replacement-access"
			credentials["refresh_token"] = "same-owner-replacement-refresh"
			credentials["expires_at"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			_, replacementError = admin.UpdateAccount(saveContext, account.ID, &service.UpdateAccountInput{
				Type:                  service.AccountTypeOAuth,
				CredentialsUpdateMode: service.AccountCredentialsOAuthReauthorization,
				Credentials:           credentials,
				Extra: map[string]any{
					"codex_fingerprint_mode": "device",
				},
			})
			if replacementError != nil {
				return replacementError
			}
			committedReplacement, replacementError = realRepo.GetByID(saveContext, account.ID)
			if replacementError != nil {
				return replacementError
			}
			replacementError = cache.SetAccessToken(saveContext, cacheKey, committedReplacement.GetCredential("access_token"), 2*time.Hour)
			if replacementError != nil {
				return replacementError
			}
			replacementCacheExpiry, replacementError = integrationRedis.Do(saveContext, "PEXPIRETIME", oauthTokenKeyPrefix+cacheKey).Int64()
			return replacementError
		},
	}
	upstream := newOpenAIProviderRefreshHTTPUpstream(t, account)
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, cache)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	provider := service.ProvideOpenAITokenProvider(repo, cache, oauth, api)

	token, source, refreshError := provider.GetAccessTokenWithSource(ctx, account)

	require.NoError(t, replacementError)
	require.NotNil(t, committedReplacement, "the production CAS must succeed before the replacement authorization is committed")
	require.EqualValues(t, "device", committedReplacement.GetCodexFingerprintMode())
	require.Equal(t, account.GetCredential("chatgpt_user_id"), committedReplacement.GetCredential("chatgpt_user_id"))
	require.Equal(t, account.GetCredential("chatgpt_account_id"), committedReplacement.GetCredential("chatgpt_account_id"))
	require.Equal(t, 1, upstream.refreshCalls)
	require.Empty(t, upstream.unexpectedRequests)
	stored, err := realRepo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, committedReplacement.Credentials, stored.Credentials)
	require.Equal(t, committedReplacement.Extra, stored.Extra)
	cached, err := cache.GetAccessToken(ctx, cacheKey)
	require.NoError(t, err)
	require.Equal(t, committedReplacement.GetCredential("access_token"), cached)
	cacheExpiry, err := integrationRedis.Do(ctx, "PEXPIRETIME", oauthTokenKeyPrefix+cacheKey).Int64()
	require.NoError(t, err)
	require.Equal(t, replacementCacheExpiry, cacheExpiry, "the old refresh must not delete and republish the replacement's cache entry")
	require.Error(t, refreshError)
	require.Empty(t, token, "the old request must not adopt the new authorization's bearer")
	require.Nil(t, source)
}
