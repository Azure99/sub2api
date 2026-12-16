//go:build integration

package repository

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Only the remote service is replaced. The management handler builds its
// request and processes the resulting HTTP/SSE response on the normal path.
type managementAccountResultUpstream struct {
	account        *service.Account
	responseStatus int
	beforeResponse func(*http.Request)
	calls          int
	t              *testing.T
}

func (upstream *managementAccountResultUpstream) Do(request *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	upstream.t.Helper()
	upstream.calls++
	require.Equal(upstream.t, upstream.account.ID, accountID)
	require.Equal(upstream.t, http.MethodPost, request.Method)
	require.Equal(upstream.t, "https://chatgpt.com/backend-api/codex/responses", request.URL.String())
	require.Equal(upstream.t, "Bearer "+upstream.account.GetOpenAIAccessToken(), request.Header.Get("Authorization"))
	require.Equal(upstream.t, upstream.account.GetChatGPTAccountID(), request.Header.Get("ChatGPT-Account-ID"))
	if upstream.beforeResponse != nil {
		upstream.beforeResponse(request)
	}

	contentType := "text/event-stream"
	payload := "data: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n"
	if upstream.responseStatus == http.StatusUnauthorized {
		contentType = "application/json"
		payload = `{"error":{"message":"old account test authorization rejected"}}`
	}
	return &http.Response{
		Request:    request,
		StatusCode: upstream.responseStatus,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(payload)),
	}, nil
}

func (upstream *managementAccountResultUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func runOpenAIManagementConnectionTest(t *testing.T, repository *accountRepository, rates *service.RateLimitService, upstream *managementAccountResultUpstream) {
	t.Helper()
	tests := service.NewAccountTestService(repository, nil, nil, nil, nil, upstream, nil, nil)
	handler := adminhandler.NewAccountHandler(nil, nil, nil, nil, nil, nil, rates, nil, tests, nil, nil, nil, nil, nil)
	router := gin.New()
	router.POST("/api/v1/admin/accounts/:id/test", handler.Test)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/"+strconv.FormatInt(upstream.account.ID, 10)+"/test", strings.NewReader(`{"model_id":"gpt-5.4"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, 1, upstream.calls)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	if upstream.responseStatus == http.StatusUnauthorized {
		require.Contains(t, response.Body.String(), `"type":"error"`)
		require.Contains(t, response.Body.String(), "old account test authorization rejected")
	} else {
		require.Contains(t, response.Body.String(), `"type":"test_complete","success":true`)
	}
}

func TestOpenAILegacyManagementTestPreservesNewDeviceAccount(t *testing.T) {
	for _, outcome := range []struct {
		name   string
		status int
	}{
		{"unauthorized", http.StatusUnauthorized},
		{"successful", http.StatusOK},
	} {
		for _, change := range []openAIRefreshSourceChange{openAIRefreshSourceUnchanged, openAIRefreshNewAuthorization} {
			t.Run(outcome.name+"/"+string(change), func(t *testing.T) {
				ctx := context.Background()
				repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
				account := createPartialCredentialAccount(t, repository, "off")
				admin := newAdminAccountWriteTestService(repository, repository.client)
				rates := service.NewRateLimitService(repository, nil, nil, nil, nil)
				const storedError = "newer authentication error installed while the prior test is in flight"
				upstream := &managementAccountResultUpstream{
					t:              t,
					account:        account,
					responseStatus: outcome.status,
					beforeResponse: func(request *http.Request) {
						require.NoError(t, changeOpenAIRefreshSource(ctx, admin, account, change))
						require.NoError(t, repository.SetError(ctx, account.ID, storedError))
						current, err := repository.GetByID(ctx, account.ID)
						require.NoError(t, err)
						require.Equal(t, storedError, current.ErrorMessage)
						require.Equal(t, service.StatusError, current.Status)
						if change == openAIRefreshNewAuthorization {
							require.EqualValues(t, "device", current.GetCodexFingerprintMode())
							require.NotEqual(t, "Bearer "+current.GetOpenAIAccessToken(), request.Header.Get("Authorization"))
						}
					},
				}
				runOpenAIManagementConnectionTest(t, repository, rates, upstream)
				current, err := repository.GetByID(ctx, account.ID)
				require.NoError(t, err)
				if change == openAIRefreshNewAuthorization {
					require.EqualValues(t, "device", current.GetCodexFingerprintMode())
					require.Equal(t, "new-authorization-access", current.GetOpenAIAccessToken())
					require.Equal(t, "new-authorization-refresh", current.GetOpenAIRefreshToken())
					require.Equal(t, storedError, current.ErrorMessage)
					require.Equal(t, service.StatusError, current.Status)
				} else if outcome.status == http.StatusUnauthorized {
					require.Contains(t, current.ErrorMessage, "old account test authorization rejected")
					require.Equal(t, service.StatusError, current.Status)
				} else {
					require.Empty(t, current.ErrorMessage)
					require.Equal(t, service.StatusActive, current.Status)
				}
			})
		}
	}
}

type managementRecoverySnapshotObserver struct {
	schedulerCacheRecorder
	afterPublication func(*service.Account)
}

func (cache *managementRecoverySnapshotObserver) SetAccount(ctx context.Context, account *service.Account) error {
	if err := cache.schedulerCacheRecorder.SetAccount(ctx, account); err != nil {
		return err
	}
	if cache.afterPublication != nil {
		observe := cache.afterPublication
		cache.afterPublication = nil
		observe(account)
	}
	return nil
}

func TestOpenAILegacyManagementRecoveryPreservesDeviceRetryStartedAfterDatabaseClear(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repository := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := createPartialCredentialAccount(t, repository, "off")
	require.NoError(t, repository.SetError(ctx, account.ID, "previous account test failed"))
	admin := newAdminAccountWriteTestService(repository, client)
	gateway := service.NewOpenAIGatewayService(
		repository,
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
		&refreshRuntime429Upstream{},
		nil, // deferred work
		nil, // OpenAI token provider
		nil, // Grok token provider
		nil, // pricing resolver
		nil, // channels
		nil, // balance notifications
		nil, // settings
		nil, // platform quota
	)
	forwardAndReadRetryDeadline := func() time.Time {
		current, err := repository.GetByID(ctx, account.ID)
		require.NoError(t, err)
		require.Equal(t, account.GetOpenAIAccessToken(), current.GetOpenAIAccessToken())
		require.EqualValues(t, "device", current.GetCodexFingerprintMode())
		body := []byte(`{"id":"management-recovery-search","model":"gpt-5.4","commands":{}}`)
		ginContext, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))
		_, source, err := gateway.ForwardAlphaSearch(ctx, ginContext, current, body)
		require.NotNil(t, source)
		var failure *service.UpstreamFailoverError
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.RetryableOnSameAccount)
		require.False(t, failure.SameAccountRetryDeadline.IsZero())
		return failure.SameAccountRetryDeadline
	}

	// Wait for the synchronous scheduler snapshot that follows the committed
	// ClearError. A separate repository reads the durable row before the
	// management request can release any of its remaining runtime effects.
	var firstDeadline time.Time
	observer := &managementRecoverySnapshotObserver{
		afterPublication: func(published *service.Account) {
			require.Equal(t, account.ID, published.ID)
			current, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, service.StatusActive, current.Status)
			require.Empty(t, current.ErrorMessage)
			require.EqualValues(t, "off", current.GetCodexFingerprintMode())
			require.NoError(t, changeOpenAIRefreshSource(ctx, admin, account, openAIRefreshModeChanged))
			firstDeadline = forwardAndReadRetryDeadline()
			require.Equal(t, firstDeadline, forwardAndReadRetryDeadline(), "two consecutive device 429s reuse their live retry window")
		},
	}
	recoveryRepo := newAccountRepositoryWithSQL(client, integrationDB, observer)
	rates := service.NewRateLimitService(recoveryRepo, nil, nil, nil, nil)
	rates.SetAccountRuntimeBlocker(gateway)
	upstream := &managementAccountResultUpstream{t: t, account: account, responseStatus: http.StatusOK}
	runOpenAIManagementConnectionTest(t, recoveryRepo, rates, upstream)
	require.False(t, firstDeadline.IsZero(), "the committed database recovery published its snapshot")
	require.Equal(t, firstDeadline, forwardAndReadRetryDeadline(), "the earlier management test must preserve the newer device retry window")
}
