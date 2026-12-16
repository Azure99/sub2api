//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAlphaSearchHandlerKeeps429WindowUntilActualSearchSuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	enableGrokMediaValidationTestScheduler(t)
	const model = "gpt-6.3-astra"
	const rejection = `{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"This search request was rejected."}}`
	const rejectedSSE = `event: response.failed
data: {"type":"response.failed","response":{"id":"resp_rejected_search","status":"failed","error":{"type":"invalid_request_error","code":"invalid_prompt","message":"This search request was rejected."}}}

`
	const completedSSE = `event: response.completed
data: {"type":"response.completed","response":{"id":"resp_completed_search","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"search result"}]}]}}

`
	for _, scenario := range []struct {
		name           string
		personal       bool
		upstreamStatus int
		contentType    string
		upstreamBody   string
		clientStatus   int
		clientBody     string
		searchSucceeds bool
	}{
		{
			name:           "standalone explicit HTTP rejection keeps the window",
			upstreamStatus: http.StatusBadRequest,
			contentType:    "application/json",
			upstreamBody:   rejection,
			clientStatus:   http.StatusBadRequest,
			clientBody:     rejection,
		},
		{
			name:           "PAT explicit HTTP rejection keeps the window",
			personal:       true,
			upstreamStatus: http.StatusBadRequest,
			contentType:    "application/json",
			upstreamBody:   rejection,
			clientStatus:   http.StatusBadRequest,
			clientBody:     rejection,
		},
		{
			name:           "PAT explicit SSE rejection keeps the window",
			personal:       true,
			upstreamStatus: http.StatusOK,
			contentType:    "text/event-stream",
			upstreamBody:   rejectedSSE,
			clientStatus:   http.StatusBadRequest,
			clientBody:     rejection,
		},
		{
			name:           "standalone ordinary HTTP rejection keeps the window",
			upstreamStatus: http.StatusBadRequest,
			contentType:    "application/json",
			upstreamBody:   `{"error":{"message":"The search input is invalid."}}`,
			clientStatus:   http.StatusBadRequest,
			clientBody:     `{"error":{"message":"The search input is invalid."}}`,
		},
		{
			name:           "PAT ordinary HTTP rejection keeps the window",
			personal:       true,
			upstreamStatus: http.StatusBadRequest,
			contentType:    "application/json",
			upstreamBody:   `{"error":{"message":"The search input is invalid."}}`,
			clientStatus:   http.StatusBadRequest,
			clientBody:     `{"error":{"message":"The search input is invalid."}}`,
		},
		{
			name:           "standalone redirect without a location keeps the window",
			upstreamStatus: http.StatusFound,
			contentType:    "application/json",
			upstreamBody:   `{"message":"Search is unavailable at this endpoint."}`,
			clientStatus:   http.StatusFound,
			clientBody:     `{"message":"Search is unavailable at this endpoint."}`,
		},
		{
			name:           "standalone successful search clears the window",
			upstreamStatus: http.StatusOK,
			contentType:    "application/json",
			upstreamBody:   alphaSearchSuccess,
			clientStatus:   http.StatusOK,
			clientBody:     alphaSearchSuccess,
			searchSucceeds: true,
		},
		{
			name:           "PAT completed search clears the window",
			personal:       true,
			upstreamStatus: http.StatusOK,
			contentType:    "text/event-stream",
			upstreamBody:   completedSSE,
			clientStatus:   http.StatusOK,
			clientBody:     alphaSearchSuccess,
			searchSucceeds: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := newPinnedCodexAccount(1, service.StatusActive, true, false)
			account.Type = service.AccountTypeOAuth
			account.Concurrency = 0
			account.Credentials = map[string]any{
				"access_token":       "search-outcome-access-token",
				"refresh_token":      "search-outcome-refresh-token",
				"chatgpt_account_id": "search-outcome-workspace",
				"chatgpt_user_id":    "search-outcome-user",
				"expires_at":         time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			}
			account.Extra = map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": "11111111-1111-4111-8111-111111111111",
			}
			if scenario.personal {
				account.Credentials["auth_mode"] = service.OpenAIAuthModePersonalAccessToken
				delete(account.Credentials, "refresh_token")
			}
			repository := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{account}}
			var searchRequests []compositePoolUpstreamCall
			var retryRequests []compositePoolUpstreamCall
			upstream := &compositePoolFakeUpstream{
				respond: func(call compositePoolUpstreamCall, _ int) *http.Response {
					standaloneSearch := call.Path == "/backend-api/codex/alpha/search"
					hostedSearch := gjson.GetBytes(call.Body, "tools.0.type").String() == "web_search"
					if standaloneSearch || hostedSearch {
						searchRequests = append(searchRequests, call)
						return &http.Response{
							StatusCode: scenario.upstreamStatus,
							Header:     http.Header{"Content-Type": {scenario.contentType}},
							Body:       io.NopCloser(strings.NewReader(scenario.upstreamBody)),
						}
					}
					require.Equal(t, "/backend-api/codex/responses", call.Path)
					retryRequests = append(retryRequests, call)
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{
							"error": {
								"type": "rate_limit_error",
								"code": "rate_limit_exceeded",
								"message": "Please retry this request later."
							}
						}`)),
					}
				},
			}
			usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)}
			configuration := &config.Config{RunMode: config.RunModeSimple}
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, configuration, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(repository, usage, nil, nil, nil, nil, nil, configuration,
				nil, nil, service.NewBillingService(configuration, nil), service.NewRateLimitService(repository, nil, configuration, nil, nil), billing, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			handler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, &service.APIKeyService{}, nil, nil, nil, nil, configuration)
			forward429 := func() *service.UpstreamFailoverError {
				body := []byte(`{"model":"gpt-6.3-astra","input":"Check the existing retry window.","stream":false}`)
				requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
				requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
				requestContext.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.4")
				_, err := gateway.Forward(context.Background(), requestContext, &account, body)
				var failover *service.UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.Equal(t, http.StatusTooManyRequests, failover.StatusCode)
				require.NotNil(t, failover.ResultSource)
				require.Equal(t, account.ID, failover.ResultSource.Selected.ID)
				require.Equal(t, account.Credentials["access_token"], failover.ResultSource.Credential.GetOpenAIAccessToken())
				require.False(t, failover.SameAccountRetryDeadline.IsZero())
				return failover
			}
			original := forward429()
			require.Len(t, retryRequests, 1)
			// A cleared window must yield a distinguishably later deadline when
			// another ordinary 429 creates it again after the search.
			const minimumClockSeparation = time.Millisecond
			time.Sleep(minimumClockSeparation)
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"model":"gpt-6.3-astra","commands":{"search_query":[{"q":"search outcome"}]}}`))
			requestContext.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.4")
			group := &service.Group{ID: 42, Platform: service.PlatformOpenAI}
			requestContext.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group, User: &service.User{ID: 2}})
			requestContext.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 2})

			handler.AlphaSearch(requestContext)

			require.Len(t, searchRequests, 1, "the search response must not be retried or sent to another account")
			search := searchRequests[0]
			require.Equal(t, account.ID, search.AccountID)
			require.Equal(t, model, gjson.GetBytes(search.Body, "model").String())
			require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), search.Headers.Get("Authorization"))
			if scenario.personal {
				require.Equal(t, "/backend-api/codex/responses", search.Path)
				require.Equal(t, "web_search", gjson.GetBytes(search.Body, "tools.0.type").String())
			} else {
				require.Equal(t, "/backend-api/codex/alpha/search", search.Path)
			}
			require.Equal(t, scenario.clientStatus, recorder.Code)
			require.JSONEq(t, scenario.clientBody, recorder.Body.String())
			require.Empty(t, repository.rateLimitedIDs)
			require.Equal(t, 1, gateway.SnapshotOpenAIAccountSchedulerMetrics().RuntimeStatsAccountCount, "the existing row-level performance sample must still be reported")
			if scenario.searchSucceeds {
				require.Len(t, usage.created, 1)
				require.Equal(t, account.ID, (<-usage.created).AccountID)
			} else {
				require.Empty(t, usage.created, "a written search rejection must not be billed")
			}
			following := forward429()
			require.Len(t, retryRequests, 2)
			for _, request := range retryRequests {
				require.Equal(t, account.ID, request.AccountID)
				require.Equal(t, model, gjson.GetBytes(request.Body, "model").String())
				require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), request.Headers.Get("Authorization"))
			}
			require.Equal(t, original.ResultSource.Selected.ID, following.ResultSource.Selected.ID)
			require.Equal(t, original.ResultSource.Credential.GetOpenAIAccessToken(), following.ResultSource.Credential.GetOpenAIAccessToken())
			if scenario.searchSucceeds {
				require.True(t, following.SameAccountRetryDeadline.After(original.SameAccountRetryDeadline), "a successful search must clear the original window")
			} else {
				require.Equal(t, original.SameAccountRetryDeadline, following.SameAccountRetryDeadline, "a rejected search must retain the original same-source retry window")
			}
		})
	}
}
