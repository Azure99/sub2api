//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAlphaSearchRequestRejectionPrecedesEndpointAndAccountRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, upstreamStatus := range []int{
		http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusTooManyRequests,
	} {
		t.Run(http.StatusText(upstreamStatus), func(t *testing.T) {
			requestBody := []byte(`{"model":"gpt-5.5","commands":{"search_query":[{"q":"example"}]}}`)
			upstreamBody := `{"error":{"type":"invalid_request_error","code":"invalid_prompt","param":"prompt","message":"Request rejected; server is overloaded","misalignment":{"detailed_explanation":"private search review"}}}`
			headers := make(http.Header)
			headers.Set("Content-Type", "application/json")
			headers.Set("X-Request-ID", "req_standalone_rejection")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: upstreamStatus,
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(upstreamBody)),
			}}
			repository := &rateLimitAccountRepoStub{}
			gateway := &OpenAIGatewayService{
				cfg:              &config.Config{},
				httpUpstream:     upstream,
				accountRepo:      repository,
				rateLimitService: NewRateLimitService(repository, nil, &config.Config{}, nil, nil),
			}
			account := &Account{
				ID:       42,
				Platform: PlatformOpenAI,
				Type:     AccountTypeAPIKey,
				Credentials: map[string]any{
					"api_key":  "search-fixture-key",
					"base_url": "https://relay.example",
				},
			}
			recorder := httptest.NewRecorder()
			ginContext, _ := gin.CreateTestContext(recorder)
			ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(requestBody))

			result, _, err := gateway.ForwardAlphaSearch(context.Background(), ginContext, account, requestBody)

			require.NoError(t, err)
			require.Nil(t, result, "a written search refusal must not be billed")
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "/v1/alpha/search", upstream.lastReq.URL.Path)
			require.Equal(t, upstreamStatus, recorder.Code)
			require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"invalid_prompt","param":"prompt","message":"Request rejected; server is overloaded"}}`, recorder.Body.String())
			require.Zero(t, repository.setErrorCalls)
			require.Zero(t, repository.tempCalls)
			require.Zero(t, repository.rateLimitedCalls)
			require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
			assertSearchCountUpstreamFact(t, ginContext, upstreamStatus, "req_standalone_rejection")
		})
	}
}

func TestHostedAlphaSearchRequestRejectionWritesJSONWithoutRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	testCases := []struct {
		name       string
		wire       string
		wantStatus int
		wantCode   string
	}{
		{
			name: "failed inference uses forbidden default",
			wire: "event: response.failed\n" +
				`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"inference_hook_denied","type":"invalid_request_error","param":"prompt","message":"Request rejected","misalignment":{"detailed_explanation":"private search review"}}}}` + "\n\n",
			wantStatus: http.StatusForbidden,
			wantCode:   "inference_hook_denied",
		},
		{
			name: "named flat cyber preserves transport and usage",
			wire: "event: error\r\n" +
				`data: {"code":"cyber_policy","param":"prompt","message":"Request rejected","status_code":429,"usage":{"input_tokens":17,"output_tokens":3},"misalignment":{"detailed_explanation":"private search review"}}` + "\r\n\r\n",
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "cyber_policy",
		},
		{
			name: "named multiline failed retains explicit status",
			wire: "event: response.failed\n" +
				"data: {\n" +
				`data: "response":{"status":"failed","error":{"code":"invalid_prompt","type":"invalid_request_error","param":"prompt","message":"Request rejected","status":503,"misalignment":{"detailed_explanation":"private search review"}}}` + "\n" +
				"data: }\n\n",
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "invalid_prompt",
		},
		{
			name: "compatible independent data values retain failure",
			wire: "event: error\n" +
				`data: {"type":"response.output_text.delta","delta":"partial search output"}` + "\n" +
				`data: {"code":"content_policy_violation","param":"prompt","message":"Request rejected","misalignment":{"detailed_explanation":"private search review"}}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "content_policy_violation",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			requestBody := []byte(`{"model":"gpt-5.5","commands":{"search_query":[{"q":"example"}]}}`)
			headers := make(http.Header)
			headers.Set("Content-Type", "text/event-stream")
			headers.Set("X-Request-ID", "req_hosted_rejection")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(testCase.wire)),
			}}
			repository := &rateLimitAccountRepoStub{}
			gateway := &OpenAIGatewayService{
				cfg:              &config.Config{},
				httpUpstream:     upstream,
				accountRepo:      repository,
				rateLimitService: NewRateLimitService(repository, nil, &config.Config{}, nil, nil),
			}
			account := &Account{
				ID:       43,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Credentials: map[string]any{
					"access_token":       "at-search-fixture-token",
					"auth_mode":          OpenAIAuthModePersonalAccessToken,
					"chatgpt_account_id": "search-fixture-account",
				},
			}
			source := &OpenAIResultSource{Selected: account, Credential: account}
			recorder := httptest.NewRecorder()
			ginContext, _ := gin.CreateTestContext(recorder)
			ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(requestBody))

			result, err := gateway.forwardAlphaSearchViaResponsesWebSearch(context.Background(), source, ginContext, account, requestBody, "at-search-fixture-token", "", "gpt-5.5", "gpt-5.5")

			require.NoError(t, err)
			require.Nil(t, result, "a failed hosted search must not be billed")
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "/backend-api/codex/responses", upstream.lastReq.URL.Path)
			require.Equal(t, testCase.wantStatus, recorder.Code)
			require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			var clientError struct {
				Error map[string]string `json:"error"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &clientError))
			require.Equal(t, map[string]string{
				"type":    "invalid_request_error",
				"code":    testCase.wantCode,
				"param":   "prompt",
				"message": "Request rejected",
			}, clientError.Error)
			require.NotContains(t, recorder.Body.String(), "private search review")
			require.Zero(t, repository.setErrorCalls)
			require.Zero(t, repository.tempCalls)
			require.Zero(t, repository.rateLimitedCalls)
			assertSearchCountUpstreamFact(t, ginContext, http.StatusOK, "req_hosted_rejection")
			if testCase.wantCode == "cyber_policy" {
				mark := GetOpsCyberPolicy(ginContext)
				require.NotNil(t, mark)
				require.NotNil(t, mark.ResultSource)
				require.Equal(t, source.Selected, mark.ResultSource.Selected)
				require.Equal(t, source.Credential, mark.ResultSource.Credential)
				require.Equal(t, http.StatusOK, mark.UpstreamStatus)
				require.Equal(t, 17, mark.UpstreamInTok)
				require.Equal(t, 3, mark.UpstreamOutTok)
			}
		})
	}
}

func TestAlphaSearchCompletionAcceptsNamedAndCompatibleDataValues(t *testing.T) {
	wire := "event: response.output_text.delta\n" +
		`data: {"delta":"first "}` + "\n" +
		`data: {"delta":"second"}` + "\n\n" +
		"event: response.completed\n" +
		"data: {\n" +
		`data: "response":{"status":"completed","output":[]}` + "\n" +
		"data: }\n\n"
	response, err := openAIAlphaSearchResponseFromResponsesSSE([]byte(wire))
	require.NoError(t, err)
	require.JSONEq(t, `{"output":"first second"}`, string(response))
}

func TestAlphaSearchHTTPFlatRequestRejectionStripsReviewDetails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ginContext, _ := gin.CreateTestContext(recorder)
	gateway := &OpenAIGatewayService{}
	body := []byte(`{"code":"invalid_prompt","type":"invalid_request_error","param":"prompt","message":"Request rejected","misalignment":{"detailed_explanation":"private search review"}}`)

	gateway.writeAlphaSearchRequestRejection(ginContext, http.StatusBadRequest, make(http.Header), body)

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.JSONEq(t, `{"code":"invalid_prompt","type":"invalid_request_error","param":"prompt","message":"Request rejected"}`, recorder.Body.String())
}

func TestAlphaSearchUnknownHTTPErrorPreservesRawBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ginContext, _ := gin.CreateTestContext(recorder)
	gateway := &OpenAIGatewayService{}
	body := []byte(`{"error":{"code":"unknown_search_error","message":"Search unavailable","misalignment":{"detail":"unchanged upstream extension"}}}`)

	gateway.WriteAlphaSearchResponse(ginContext, http.StatusBadRequest, make(http.Header), body)

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, string(body), recorder.Body.String())
}

func TestInputTokensRequestRejectionPrecedesEstimationAndAccountWrites(t *testing.T) {
	gin.SetMode(gin.TestMode)
	testCases := []struct {
		name           string
		endpoint       string
		upstreamStatus int
		upstreamBody   string
	}{
		{
			name:           "native missing endpoint is an explicit refusal",
			endpoint:       "responses",
			upstreamStatus: http.StatusNotFound,
			upstreamBody:   `{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"input_tokens endpoint not found","misalignment":{"detailed_explanation":"private token review"}}}`,
		},
		{
			name:           "native authentication status is a request refusal",
			endpoint:       "responses",
			upstreamStatus: http.StatusUnauthorized,
			upstreamBody:   `{"error":{"type":"invalid_request_error","code":"inference_hook_denied","message":"Request rejected"}}`,
		},
		{
			name:           "messages missing scope text cannot start estimation",
			endpoint:       "messages",
			upstreamStatus: http.StatusForbidden,
			upstreamBody:   `{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"Missing scopes: api.responses.write"}}`,
		},
		{
			name:           "messages missing endpoint cannot replace refusal",
			endpoint:       "messages",
			upstreamStatus: http.StatusNotFound,
			upstreamBody:   `{"error":{"type":"invalid_request_error","code":"content_policy_violation","message":"input_tokens endpoint not found"}}`,
		},
		{
			name:           "messages rate status cannot write account limit",
			endpoint:       "messages",
			upstreamStatus: http.StatusTooManyRequests,
			upstreamBody:   `{"error":{"type":"invalid_request_error","code":"cyber_policy","message":"Request rejected"}}`,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			headers := make(http.Header)
			headers.Set("Content-Type", "application/json")
			headers.Set("X-Request-ID", "req_count_rejection")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: testCase.upstreamStatus,
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(testCase.upstreamBody)),
			}}
			repository := &rateLimitAccountRepoStub{}
			gateway := &OpenAIGatewayService{
				cfg:              &config.Config{},
				httpUpstream:     upstream,
				rateLimitService: NewRateLimitService(repository, nil, &config.Config{}, nil, nil),
			}
			account := &Account{
				ID:          44,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "token-count-fixture"},
			}
			recorder := httptest.NewRecorder()
			ginContext, _ := gin.CreateTestContext(recorder)
			var err error
			switch testCase.endpoint {
			case "responses":
				requestBody := []byte(`{"model":"gpt-5.5","input":"hello"}`)
				ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", bytes.NewReader(requestBody))
				err = gateway.ForwardResponsesInputTokens(context.Background(), ginContext, account, requestBody)
			case "messages":
				requestBody := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hello"}]}`)
				ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(requestBody))
				err = gateway.ForwardCountTokensAsAnthropic(context.Background(), ginContext, account, requestBody, "")
			default:
				t.Fatalf("unexpected endpoint %q", testCase.endpoint)
			}

			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "/v1/responses/input_tokens", upstream.lastReq.URL.Path)
			require.Equal(t, testCase.upstreamStatus, recorder.Code)
			require.Equal(t, "application/json; charset=utf-8", recorder.Header().Get("Content-Type"))
			var upstreamError struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(testCase.upstreamBody), &upstreamError))
			expected := map[string]any{"error": map[string]string{
				"type":    upstreamError.Error.Type,
				"message": upstreamError.Error.Message,
			}}
			if testCase.endpoint == "messages" {
				expected["type"] = "error"
			}
			expectedJSON, marshalErr := json.Marshal(expected)
			require.NoError(t, marshalErr)
			require.JSONEq(t, string(expectedJSON), recorder.Body.String())
			require.Zero(t, repository.setErrorCalls)
			require.Zero(t, repository.tempCalls)
			require.Zero(t, repository.rateLimitedCalls)
			require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
			assertSearchCountUpstreamFact(t, ginContext, testCase.upstreamStatus, "req_count_rejection")
		})
	}
}

func TestNativeInputTokensUnsupportedAndLocalEstimationRemainAvailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, testCase := range []struct {
		name         string
		baseURL      string
		wantRequests int
	}{
		{name: "real endpoint unsupported", wantRequests: 1},
		{name: "custom relay uses local estimate", baseURL: "https://relay.example", wantRequests: 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			requestBody := []byte(`{"model":"gpt-5.5","input":"hello"}`)
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"input_tokens endpoint not found"}}`)),
			}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{
				ID:       45,
				Platform: PlatformOpenAI,
				Type:     AccountTypeAPIKey,
				Credentials: map[string]any{
					"api_key":  "token-count-fixture-key",
					"base_url": testCase.baseURL,
				},
			}
			recorder := httptest.NewRecorder()
			ginContext, _ := gin.CreateTestContext(recorder)
			ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", bytes.NewReader(requestBody))

			err := gateway.ForwardResponsesInputTokens(context.Background(), ginContext, account, requestBody)

			require.NoError(t, err)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Len(t, upstream.requests, testCase.wantRequests)
			var response struct {
				Object      string `json:"object"`
				InputTokens int    `json:"input_tokens"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			require.Equal(t, "response.input_tokens", response.Object)
			require.Positive(t, response.InputTokens)
		})
	}
}

func TestSearchAndCountRequestRejectionsCleanAgentIdentityValues(t *testing.T) {
	gin.SetMode(gin.TestMode)
	testCases := []struct {
		endpoint    string
		requestPath string
		requestBody string
	}{
		{
			endpoint:    "standalone search",
			requestPath: "/v1/alpha/search",
			requestBody: `{"model":"gpt-5.5","commands":{"search_query":[{"q":"example"}]}}`,
		},
		{
			endpoint:    "native input tokens",
			requestPath: "/v1/responses/input_tokens",
			requestBody: `{"model":"gpt-5.5","input":"hello"}`,
		},
		{
			endpoint:    "messages count tokens",
			requestPath: "/v1/messages/count_tokens",
			requestBody: `{"model":"gpt-5.5","messages":[{"role":"user","content":"hello"}]}`,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.endpoint, func(t *testing.T) {
			identity, privateKey := newTestAgentIdentityKey(t)
			account := &Account{
				ID:       46,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Credentials: map[string]any{
					"auth_mode":          OpenAIAuthModeAgentIdentity,
					"agent_runtime_id":   identity.runtimeID,
					"agent_private_key":  privateKey,
					"task_id":            identity.taskID,
					"chatgpt_account_id": "search-count-agent-fixture",
				},
			}
			upstreamMessage := "Request rejected for " + identity.taskID + " at " + identity.runtimeID
			upstreamBody, marshalErr := json.Marshal(map[string]any{
				"error": map[string]any{
					"type":         "invalid_request_error",
					"code":         "invalid_prompt",
					"param":        "input",
					"message":      upstreamMessage,
					"misalignment": map[string]string{"detail": "private search count review"},
				},
				"diagnostic": map[string]string{
					"runtime":     identity.runtimeID,
					"assertion":   "AgentAssertion upstream-fixture-assertion",
					"private_key": privateKey,
				},
				"request_tag": "preserved upstream extension",
			})
			require.NoError(t, marshalErr)
			headers := make(http.Header)
			headers.Set("Content-Type", "application/json")
			headers.Set("X-Request-ID", "req_agent_search_count_rejection")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     headers,
				Body:       io.NopCloser(bytes.NewReader(upstreamBody)),
			}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			gateway.cfg.Gateway.LogUpstreamErrorBody = true
			gateway.cfg.Gateway.LogUpstreamErrorBodyMaxBytes = 4096
			recorder := httptest.NewRecorder()
			ginContext, _ := gin.CreateTestContext(recorder)
			requestBody := []byte(testCase.requestBody)
			ginContext.Request = httptest.NewRequest(http.MethodPost, testCase.requestPath, bytes.NewReader(requestBody))

			switch testCase.requestPath {
			case "/v1/alpha/search":
				result, _, err := gateway.ForwardAlphaSearch(context.Background(), ginContext, account, requestBody)
				require.NoError(t, err)
				require.Nil(t, result)
				require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"invalid_prompt","param":"input","message":"Request rejected for [redacted] at [redacted]"},"diagnostic":{"runtime":"[redacted]","assertion":"AgentAssertion [redacted]","private_key":"[redacted]"},"request_tag":"preserved upstream extension"}`, recorder.Body.String())
			case "/v1/responses/input_tokens":
				err := gateway.ForwardResponsesInputTokens(context.Background(), ginContext, account, requestBody)
				require.ErrorContains(t, err, "Request rejected for [redacted] at [redacted]")
				require.JSONEq(t, `{"error":{"type":"invalid_request_error","message":"Request rejected for [redacted] at [redacted]"}}`, recorder.Body.String())
			case "/v1/messages/count_tokens":
				err := gateway.ForwardCountTokensAsAnthropic(context.Background(), ginContext, account, requestBody, "")
				require.ErrorContains(t, err, "Request rejected for [redacted] at [redacted]")
				require.JSONEq(t, `{"type":"error","error":{"type":"invalid_request_error","message":"Request rejected for [redacted] at [redacted]"}}`, recorder.Body.String())
			default:
				t.Fatalf("unexpected request path %q", testCase.requestPath)
			}

			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusUnauthorized, recorder.Code)
			require.NotContains(t, recorder.Body.String(), "private search count review")
			require.NotContains(t, recorder.Body.String(), privateKey)
			require.NotContains(t, recorder.Body.String(), "upstream-fixture-assertion")
			assertSearchCountUpstreamFact(t, ginContext, http.StatusUnauthorized, "req_agent_search_count_rejection")
			value, exists := ginContext.Get(OpsUpstreamErrorsKey)
			require.True(t, exists)
			events, ok := value.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.NotEmpty(t, events[0].Detail)
			require.NotContains(t, events[0].Detail, privateKey)
			require.NotContains(t, events[0].Detail, "upstream-fixture-assertion")
			require.Equal(t, "Request rejected for [redacted] at [redacted]", events[0].Message)
		})
	}
}

func assertSearchCountUpstreamFact(t *testing.T, ginContext *gin.Context, wantStatus int, wantRequestID string) {
	t.Helper()
	status, exists := ginContext.Get(OpsUpstreamStatusCodeKey)
	require.True(t, exists)
	require.Equal(t, wantStatus, status)
	value, exists := ginContext.Get(OpsUpstreamErrorsKey)
	require.True(t, exists)
	events, ok := value.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.Equal(t, wantStatus, events[0].UpstreamStatusCode)
	require.Equal(t, wantRequestID, events[0].UpstreamRequestID)
}
