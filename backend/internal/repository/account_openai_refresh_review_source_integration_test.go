//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const openAIRefreshReviewSubscriptionExpiry = "2099-05-01T00:00:00Z"

type openAIRefreshReviewAuxRequest struct {
	path          string
	proxyURL      string
	authorization string
}

type openAIRefreshReviewHTTPUpstream struct {
	*openAIProviderRefreshHTTPUpstream
	subscriptionJSON  string
	tokenProxyURL     string
	auxRequests       []openAIRefreshReviewAuxRequest
	modelRequests     int
	beforeAuxResponse func(string) error
}

func (upstream *openAIRefreshReviewHTTPUpstream) Do(request *http.Request, proxyURL string, accountID int64, concurrency int) (*http.Response, error) {
	if request.URL.String() == openai.TokenURL {
		upstream.tokenProxyURL = proxyURL
		return upstream.openAIProviderRefreshHTTPUpstream.Do(request, proxyURL, accountID, concurrency)
	}
	if request.URL.Host != "chatgpt.com" {
		return upstream.openAIProviderRefreshHTTPUpstream.Do(request, proxyURL, accountID, concurrency)
	}
	responseBody := `{}`
	contentType := "application/json"
	switch request.URL.Path {
	case "/backend-api/accounts/check/v4-2023-04-27":
		responseBody = `{"accounts":{"owner-workspace":{"account":{"account_id":"owner-workspace","plan_type":"plus","is_default":true}}}}`
	case "/backend-api/subscriptions":
		responseBody = upstream.subscriptionJSON
	case "/backend-api/settings/account_user_setting":
	case "/backend-api/codex/responses":
		upstream.modelRequests++
		contentType = "text/event-stream"
		responseBody = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_review\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
	default:
		return upstream.openAIProviderRefreshHTTPUpstream.Do(request, proxyURL, accountID, concurrency)
	}
	if request.URL.Path != "/backend-api/codex/responses" {
		upstream.auxRequests = append(upstream.auxRequests, openAIRefreshReviewAuxRequest{
			path:          request.URL.Path,
			proxyURL:      proxyURL,
			authorization: request.Header.Get("Authorization"),
		})
		if upstream.beforeAuxResponse != nil {
			if err := upstream.beforeAuxResponse(request.URL.Path); err != nil {
				return nil, err
			}
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(responseBody)),
		Request:    request,
	}, nil
}

func (upstream *openAIRefreshReviewHTTPUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxyURL, accountID, concurrency)
}

func newOpenAIRefreshReviewHTTPUpstream(t *testing.T, account *service.Account) *openAIRefreshReviewHTTPUpstream {
	t.Helper()
	tokenJSON, err := json.Marshal(openai.TokenResponse{
		AccessToken:  "review-refreshed-access",
		RefreshToken: "review-refreshed-refresh",
		IDToken:      account.GetCredential("id_token"),
		TokenType:    "Bearer",
		ExpiresIn:    int64(time.Hour / time.Second),
	})
	require.NoError(t, err)
	subscriptionJSON, err := json.Marshal(map[string]any{
		"plan_type":    "plus",
		"active_until": openAIRefreshReviewSubscriptionExpiry,
		"will_renew":   true,
		"id":           "synthetic-review-subscription",
	})
	require.NoError(t, err)
	return &openAIRefreshReviewHTTPUpstream{
		openAIProviderRefreshHTTPUpstream: &openAIProviderRefreshHTTPUpstream{
			responseJSON: string(tokenJSON),
		},
		subscriptionJSON: string(subscriptionJSON),
	}
}

func createOpenAIRefreshReviewAccount(t *testing.T, repo *accountRepository, mode string) *service.Account {
	t.Helper()
	ctx := context.Background()
	account := createPartialCredentialAccount(t, repo, mode)
	credentials := copyJSONMap(account.Credentials)
	credentials["client_id"] = "synthetic-review-client"
	credentials["expires_at"] = time.Now().UTC().Truncate(time.Second).Add(time.Minute).Format(time.RFC3339)
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	return stored
}

func createOpenAIRefreshReviewProxy(t *testing.T, repo *accountRepository, host string) *service.Proxy {
	t.Helper()
	ctx := context.Background()
	created, err := repo.client.Proxy.Create().
		SetName(host).
		SetProtocol("http").
		SetHost(host).
		SetPort(80).
		Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, repo.client.Proxy.DeleteOneID(created.ID).Exec(ctx))
	})
	proxy, err := NewProxyRepository(repo.client, integrationDB).GetByID(ctx, created.ID)
	require.NoError(t, err)
	return proxy
}

func requireOpenAIRefreshReviewAuxRequests(t *testing.T, upstream *openAIRefreshReviewHTTPUpstream, proxyURL string) {
	t.Helper()
	var paths []string
	for _, request := range upstream.auxRequests {
		paths = append(paths, request.path)
		require.Equal(t, proxyURL, request.proxyURL, "auxiliary request %s used a stale proxy", request.path)
		require.Equal(t, "Bearer review-refreshed-access", request.authorization)
	}
	require.ElementsMatch(t, []string{
		"/backend-api/accounts/check/v4-2023-04-27",
		"/backend-api/subscriptions",
		"/backend-api/settings/account_user_setting",
	}, paths)
	require.Empty(t, upstream.unexpectedRequests)
}

func TestOpenAIRefreshProxyRebaseUsesNewProxyAndStopsSelectedGatewayRequest(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	proxyA := createOpenAIRefreshReviewProxy(t, repo, "refresh-proxy-a.example.invalid")
	proxyB := createOpenAIRefreshReviewProxy(t, repo, "refresh-proxy-b.example.invalid")
	account := createOpenAIRefreshReviewAccount(t, repo, "off")
	admin := newAdminAccountWriteTestService(repo, repo.client)
	selected, err := admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
		ProxyID: &proxyA.ID,
	})
	require.NoError(t, err)
	require.NotNil(t, selected.Proxy)
	require.Equal(t, proxyA.ID, selected.Proxy.ID)
	require.Equal(t, proxyA.URL(), selected.Proxy.URL())
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, selected)
	var committedProxyEdit *service.Account
	var proxyEditError error
	upstream.beforeTokenResponse = func() error {
		committedProxyEdit, proxyEditError = admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
			ProxyID: &proxyB.ID,
		})
		return proxyEditError
	}
	proxyRepo := NewProxyRepository(repo.client, integrationDB)
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(proxyRepo, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	provider := service.ProvideOpenAITokenProvider(repo, nil, oauth, api)
	gateway := service.NewOpenAIGatewayService(
		repo,
		nil, // usage logs
		nil, // usage billing
		nil, // users
		nil, // subscriptions
		nil, // user group rates
		nil, // gateway cache
		&config.Config{},
		nil, // scheduler snapshots
		nil, // concurrency
		nil, // billing
		nil, // rate limits
		nil, // billing cache
		upstream,
		nil, // deferred work
		provider,
		nil, // Grok token provider
		nil, // pricing resolver
		nil, // channels
		nil, // balance notifications
		nil, // settings
		nil, // platform quota
	)
	body := []byte(`{"model":"gpt-5.4","stream":false,"input":[{"role":"user","content":"synthetic proxy refresh review"}]}`)
	requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
	requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	requestContext.Request.Header.Set("User-Agent", "codex_vscode/0.177.4")
	service.SetOpenAIClientTransport(requestContext, service.OpenAIClientTransportHTTP)

	_, forwardError := gateway.Forward(ctx, requestContext, selected, body)

	require.NoError(t, proxyEditError)
	require.NotNil(t, committedProxyEdit)
	require.Equal(t, account.Credentials, committedProxyEdit.Credentials, "the concurrent edit changes only the proxy")
	require.NotNil(t, committedProxyEdit.Proxy)
	require.Equal(t, proxyB.ID, committedProxyEdit.Proxy.ID)
	require.Equal(t, 1, upstream.refreshCalls)
	require.Equal(t, proxyA.URL(), upstream.tokenProxyURL)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "review-refreshed-access", stored.GetCredential("access_token"))
	require.Equal(t, "review-refreshed-refresh", stored.GetCredential("refresh_token"))
	require.Equal(t, &proxyB.ID, stored.ProxyID)
	require.NotNil(t, stored.Proxy)
	require.Equal(t, proxyB.URL(), stored.Proxy.URL())
	requireOpenAIRefreshReviewAuxRequests(t, upstream, proxyB.URL())
	require.Error(t, forwardError)
	require.Equal(t, "OPENAI_OAUTH_REFRESH_STATE_CHANGED", infraerrors.Reason(forwardError))
	require.Zero(t, upstream.modelRequests, "the request selected with proxy A must stop after its token is saved with proxy B")
}

func TestOpenAIRefreshOuterCommitWithRedisGuardRunsMetadataAndCacheCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshReviewAccount(t, repo, "off")
	cache := NewGeminiTokenCache(integrationRedis)
	cacheKey := service.OpenAITokenCacheKey(account)
	require.NoError(t, cache.SetAccessToken(ctx, cacheKey, account.GetCredential("access_token"), time.Hour))
	t.Cleanup(func() {
		require.NoError(t, cache.DeleteAccessToken(context.Background(), cacheKey))
	})
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, account)
	var observedRefreshLock int64
	var lockObservationError error
	upstream.beforeTokenResponse = func() error {
		observedRefreshLock, lockObservationError = integrationRedis.Exists(ctx, oauthRefreshLockKeyPrefix+cacheKey).Result()
		return lockObservationError
	}
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, cache)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	tx, err := repo.client.Tx(ctx)
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback()
	}()
	txctx := dbent.NewTxContext(ctx, tx)

	result, refreshError := api.RefreshIfNeeded(txctx, account, service.NewOpenAITokenRefresher(oauth, repo), 3*time.Minute)

	require.NoError(t, refreshError)
	require.True(t, result.Refreshed)
	require.NoError(t, lockObservationError)
	require.EqualValues(t, 1, observedRefreshLock)
	require.Equal(t, 1, upstream.refreshCalls)
	require.Empty(t, upstream.auxRequests, "optional HTTP must wait for the outer transaction to commit")
	require.NoError(t, ctx.Err(), "the original caller remains active after the API returns")
	inside, err := repo.GetByID(txctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "review-refreshed-access", inside.GetCredential("access_token"))
	require.Empty(t, inside.GetCredential("plan_type"))
	require.Empty(t, inside.GetCredential("subscription_expires_at"))
	outside, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, account.Credentials, outside.Credentials)
	cached, err := cache.GetAccessToken(ctx, cacheKey)
	require.NoError(t, err)
	require.Equal(t, account.GetCredential("access_token"), cached)

	require.NoError(t, tx.Commit())

	require.NoError(t, ctx.Err())
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "review-refreshed-access", stored.GetCredential("access_token"))
	require.Equal(t, "review-refreshed-refresh", stored.GetCredential("refresh_token"))
	requireOpenAIRefreshReviewAuxRequests(t, upstream, "")
	require.Equal(t, "plus", stored.GetCredential("plan_type"))
	require.Equal(t, openAIRefreshReviewSubscriptionExpiry, stored.GetCredential("subscription_expires_at"))
	require.Equal(t, account.Extra["privacy_mode"], stored.Extra["privacy_mode"], "this API caller preserves the original privacy fact without gaining an Extra write")
	cached, err = cache.GetAccessToken(ctx, cacheKey)
	require.ErrorIs(t, err, redis.Nil)
	require.Empty(t, cached, "old AT cleanup belongs to the successful outer commit")
}

type openAIRefreshReviewDeviceRotationAfterCAS struct {
	*accountRepository
	rotation         *service.Account
	rotationError    error
	clientIDAfterCAS string
}

func (repo *openAIRefreshReviewDeviceRotationAfterCAS) UpdateOpenAIDeviceRefreshIfUnchanged(ctx context.Context, id int64, expected map[string]any, proxyID *int64, credentials map[string]any, extra map[string]any) (bool, error) {
	applied, err := repo.accountRepository.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, id, expected, proxyID, credentials, extra)
	if err != nil || !applied {
		return applied, err
	}
	if repo.rotation != nil {
		return applied, nil
	}
	// Preserve a real successful device CAS, then commit a normal rotation
	// before the provider's durable reread. Owner, mode and proxy stay fixed.
	current, err := repo.accountRepository.GetByID(ctx, id)
	if err != nil {
		repo.rotationError = err
		return applied, err
	}
	nextCredentials := copyJSONMap(current.Credentials)
	nextCredentials["access_token"] = "device-competing-access"
	nextCredentials["refresh_token"] = "device-competing-refresh"
	nextCredentials["expires_at"] = time.Now().UTC().Truncate(time.Second).Add(time.Hour).Format(time.RFC3339)
	if repo.clientIDAfterCAS != "" {
		nextCredentials["client_id"] = repo.clientIDAfterCAS
	}
	repo.rotationError = repo.accountRepository.UpdateCredentials(ctx, id, nextCredentials)
	if repo.rotationError != nil {
		return applied, repo.rotationError
	}
	repo.rotation, repo.rotationError = repo.accountRepository.GetByID(ctx, id)
	return applied, repo.rotationError
}

func TestOpenAIDeviceProviderFollowsSameContextRotationAfterSuccessfulCAS(t *testing.T) {
	ctx := context.Background()
	realRepo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshReviewAccount(t, realRepo, "device")
	repo := &openAIRefreshReviewDeviceRotationAfterCAS{accountRepository: realRepo}
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, account)
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	provider := service.ProvideOpenAITokenProvider(repo, nil, oauth, api)

	token, source, refreshError := provider.GetAccessTokenWithSource(ctx, account)

	require.NoError(t, repo.rotationError)
	require.NotNil(t, repo.rotation, "a competing rotation must follow the real successful device CAS")
	require.Equal(t, account.GetCredential("chatgpt_user_id"), repo.rotation.GetCredential("chatgpt_user_id"))
	require.Equal(t, account.GetCredential("chatgpt_account_id"), repo.rotation.GetCredential("chatgpt_account_id"))
	require.Equal(t, account.ProxyID, repo.rotation.ProxyID)
	require.EqualValues(t, "device", repo.rotation.GetCodexFingerprintMode())
	require.Equal(t, 1, upstream.refreshCalls)
	require.Empty(t, upstream.unexpectedRequests)
	require.Empty(t, upstream.auxRequests, "the saved old bearer cannot start auxiliary requests after the competing rotation")
	stored, err := realRepo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, repo.rotation.Credentials, stored.Credentials)
	require.Equal(t, repo.rotation.Extra, stored.Extra)
	require.NoError(t, refreshError)
	require.Equal(t, "device-competing-access", token)
	require.NotNil(t, source)
	require.Equal(t, stored.Credentials, source.Credentials)
}

func TestOpenAIRefreshNumericClientChangeRejectsOldFailureWrite(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshReviewAccount(t, repo, "off")
	credentials := copyJSONMap(account.Credentials)
	credentials["client_id"] = 101
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
	source, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "101", source.GetCredential("client_id"))
	credentials = copyJSONMap(source.Credentials)
	credentials["client_id"] = 202
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
	countOutboxEvents := func() int {
		var count int
		err := integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1 AND event_type = $2`,
			account.ID, service.SchedulerOutboxEventAccountChanged).Scan(&count)
		require.NoError(t, err)
		return count
	}
	eventsBeforeFailure := countOutboxEvents()

	matched, failureError := repo.SetOpenAIOAuthRefreshErrorIfUnchanged(ctx, source, "synthetic failure from numeric client 101")

	require.NoError(t, failureError)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "202", stored.GetCredential("client_id"))
	require.Equal(t, service.StatusActive, stored.Status)
	require.True(t, stored.Schedulable)
	require.Empty(t, stored.ErrorMessage)
	require.False(t, matched, "a failure from client 101 must not match client 202")
	require.Equal(t, eventsBeforeFailure, countOutboxEvents(), "an unmatched old failure must not enqueue a scheduler event")
}

func TestOpenAIRefreshNumericClientUsesTheActualGetterRounding(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		attemptedClient   string
		currentClientJSON string
		wantClient        string
		wantMatched       bool
	}{
		{
			name:              "ordinary integer stays the same client",
			attemptedClient:   "101",
			currentClientJSON: "101",
			wantClient:        "101",
			wantMatched:       true,
		},
		{
			name:              "decimal rounds before integer conversion",
			attemptedClient:   "101",
			currentClientJSON: "100.9999999999999999",
			wantClient:        "101",
			wantMatched:       true,
		},
		{
			name:              "large numeric is a different actual client",
			attemptedClient:   "1234567890123456800",
			currentClientJSON: "1234567890123456800",
			wantClient:        "1234567890123456768",
		},
		{
			name:              "underflowing historical numeric is client zero",
			attemptedClient:   "0",
			currentClientJSON: "1e-400",
			wantClient:        "0",
			wantMatched:       true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createOpenAIRefreshReviewAccount(t, repo, "off")
			credentials := copyJSONMap(account.Credentials)
			credentials["client_id"] = scenario.attemptedClient
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
			source, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET credentials = jsonb_set(credentials, '{client_id}', $1::jsonb) WHERE id = $2`, scenario.currentClientJSON, account.ID)
			require.NoError(t, err)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.wantClient, current.GetCredential("client_id"))

			matched, writeError := repo.SetOpenAIOAuthRefreshErrorIfUnchanged(ctx, source, "synthetic numeric-client failure")

			require.NoError(t, writeError)
			require.Equal(t, scenario.wantMatched, matched)
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if scenario.wantMatched {
				require.Equal(t, service.StatusError, stored.Status)
			} else {
				require.Equal(t, service.StatusActive, stored.Status)
				require.Empty(t, stored.ErrorMessage)
			}
		})
	}
}

func createOpenAIRefreshReviewExpiredATOnlyAccount(t *testing.T, repo *accountRepository) *service.Account {
	t.Helper()
	ctx := context.Background()
	account := createOpenAIRefreshReviewAccount(t, repo, "off")
	credentials := copyJSONMap(account.Credentials)
	delete(credentials, "refresh_token")
	credentials["expires_at"] = time.Now().UTC().Truncate(time.Second).Add(-time.Minute).Format(time.RFC3339)
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	return stored
}

func TestOpenAIProviderMissingRefreshTokenKeepsCorrectedExpiryAndBlocksExpiredAccount(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	correctedExpirySource := createOpenAIRefreshReviewExpiredATOnlyAccount(t, repo)
	expiredSource := createOpenAIRefreshReviewExpiredATOnlyAccount(t, repo)
	correctedCredentials := copyJSONMap(correctedExpirySource.Credentials)
	correctedCredentials["expires_at"] = time.Now().UTC().Truncate(time.Second).Add(time.Hour).Format(time.RFC3339)
	require.NoError(t, repo.UpdateCredentials(ctx, correctedExpirySource.ID, correctedCredentials))
	cache := NewGeminiTokenCache(integrationRedis)
	for _, account := range []*service.Account{correctedExpirySource, expiredSource} {
		cacheKey := service.OpenAITokenCacheKey(account)
		cached, err := cache.GetAccessToken(ctx, cacheKey)
		require.ErrorIs(t, err, redis.Nil)
		require.Empty(t, cached)
		t.Cleanup(func() {
			require.NoError(t, cache.DeleteAccessToken(context.Background(), cacheKey))
		})
	}
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, correctedExpirySource)
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, cache)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	provider := service.ProvideOpenAITokenProvider(repo, cache, oauth, api)

	t.Run("still expired without a refresh token", func(t *testing.T) {
		token, source, expiredError := provider.GetAccessTokenWithSource(ctx, expiredSource)

		require.Error(t, expiredError)
		require.Empty(t, token)
		require.Nil(t, source)
		expired, err := repo.GetByID(ctx, expiredSource.ID)
		require.NoError(t, err)
		require.Equal(t, expiredSource.Credentials, expired.Credentials)
		require.Equal(t, service.StatusError, expired.Status)
		require.False(t, expired.Schedulable)
		require.Contains(t, expired.ErrorMessage, "access_token expired and refresh_token is missing")
	})
	t.Run("same access token with a corrected expiry", func(t *testing.T) {
		// Only the stale snapshot's database side effects are under test here.
		_, _, _ = provider.GetAccessTokenWithSource(ctx, correctedExpirySource)

		corrected, err := repo.GetByID(ctx, correctedExpirySource.ID)
		require.NoError(t, err)
		require.Equal(t, correctedCredentials, corrected.Credentials)
		require.Equal(t, service.StatusActive, corrected.Status)
		require.True(t, corrected.Schedulable)
		require.Empty(t, corrected.ErrorMessage)
	})
	require.Zero(t, upstream.refreshCalls)
	require.Empty(t, upstream.auxRequests)
	require.Zero(t, upstream.modelRequests)
	require.Empty(t, upstream.unexpectedRequests)
}
