//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestForwardHTTPExplicitRefusalPreservesError(t *testing.T) {
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusForbidden, `{"error":{"code":"inference_hook_denied","type":"invalid_request_error","message":"Request refused","param":"input[0].content"}}`)
		},
	}
	repository := &compatStreamSideEffectsRepo{}
	gateway := &OpenAIGatewayService{
		cfg:              &config.Config{},
		httpUpstream:     upstream,
		rateLimitService: &RateLimitService{accountRepo: repository},
	}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
	ginContext, recorder := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "application/json")
	decodeImagesRejectionJSON(t, recorder.Body.String())
	require.JSONEq(t, `{"error":{"code":"inference_hook_denied","type":"invalid_request_error","message":"Request refused","param":"input[0].content"}}`, recorder.Body.String())
	require.Empty(t, repository.errorCalls)
	require.Empty(t, repository.rateLimitCalls)
}

func TestForwardTopLevelExplicitRefusalStopsReplay(t *testing.T) {
	tests := []struct {
		name         string
		upstreamBody string
		expectedType string
	}{
		{
			name: "event name supplies missing JSON type across data lines",
			upstreamBody: "event: error\r\n" +
				"data: {\r\n" +
				`data: "code":"invalid_prompt","message":"Temporary failure; try again",` + "\r\n" +
				`data: "param":"input","misalignment":{"detail":"private review detail"}` + "\r\n" +
				"data: }\r\n\r\n",
			expectedType: "invalid_request_error",
		},
		{
			name:         "event name and actual error type have distinct roles",
			upstreamBody: "event: error\ndata: {\"type\":\"policy_error\",\"code\":\"invalid_prompt\",\"message\":\"Temporary failure; try again\",\"param\":\"input\",\"misalignment\":{\"detail\":\"private review detail\"}}\n\n",
			expectedType: "policy_error",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(test.upstreamBody)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			ginContext, recorder := nativeHTTPContext(body)
			_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.NotContains(t, recorder.Body.String(), "private review detail")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1)
			require.Equal(t, "response.failed", dispatches[0].eventName)
			terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
			require.Equal(t, "response.failed", terminal.Get("type").String())
			require.Equal(t, "invalid_prompt", terminal.Get("response.error.code").String())
			require.Equal(t, test.expectedType, terminal.Get("response.error.type").String())
			require.Equal(t, "Temporary failure; try again", terminal.Get("response.error.message").String())
			require.Equal(t, "input", terminal.Get("response.error.param").String())
			require.False(t, terminal.Get("response.error.misalignment").Exists())
		})
	}
}

func TestForwardExplicitRefusalAfterOutputKeepsCode(t *testing.T) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"partial output\"}\n\n"
	const failed = "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"invalid_prompt\",\"message\":\"Context window exceeded\",\"status_code\":503,\"param\":\"input\",\"misalignment\":{\"detail\":\"private review detail\"}}}}\n\n"
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPSSEReply(delta + failed)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
	ginContext, recorder := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 2)
	output := decodeImagesRejectionJSON(t, dispatches[0].data)
	require.Equal(t, "partial output", output.Get("delta").String())
	require.Equal(t, "response.failed", dispatches[1].eventName)
	terminal := decodeImagesRejectionJSON(t, dispatches[1].data)
	require.Equal(t, "invalid_prompt", terminal.Get("response.error.code").String())
	require.Equal(t, int64(503), terminal.Get("response.error.status_code").Int())
	require.Equal(t, "input", terminal.Get("response.error.param").String())
	require.False(t, terminal.Get("response.error.misalignment").Exists())
}

func TestForwardHTTPCyberRefusalRemovesReviewDetails(t *testing.T) {
	for _, test := range []struct {
		name               string
		heartbeatCommitted bool
	}{
		{name: "before heartbeat"},
		{name: "after SSE heartbeat", heartbeatCommitted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			ginContext, recorder := nativeHTTPContext(body)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if test.heartbeatCommitted {
						ginContext.Header("Content-Type", "text/event-stream")
						written, err := io.WriteString(ginContext.Writer, ": queued\n\n")
						require.NoError(t, err)
						recordOpenAIStreamKeepaliveBytes(ginContext, written)
						ginContext.Writer.Flush()
					}
					return nativeHTTPJSONResponse(http.StatusBadRequest, `{"request_id":"public-request","error":{"code":"cyber_policy","type":"invalid_request_error","message":"Request refused","param":"input","misalignment":{"detail":"private review detail","unknown":{"nested":"private review detail"}}}}`)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.NotContains(t, recorder.Body.String(), "private review detail")
			var errorPayload string
			if test.heartbeatCommitted {
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
				dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
				require.Len(t, dispatches, 1)
				require.Equal(t, "response.failed", dispatches[0].eventName)
				terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
				errorPayload = terminal.Get("response.error").Raw
			} else {
				require.Equal(t, http.StatusBadRequest, recorder.Code)
				require.Contains(t, recorder.Result().Header.Get("Content-Type"), "application/json")
				response := decodeImagesRejectionJSON(t, recorder.Body.String())
				require.Equal(t, "public-request", response.Get("request_id").String())
				errorPayload = response.Get("error").Raw
			}
			require.JSONEq(t, `{"code":"cyber_policy","type":"invalid_request_error","message":"Request refused","param":"input"}`, errorPayload)
			require.True(t, IsResponseCommitted(ginContext))
			mark := GetOpsCyberPolicy(ginContext)
			require.NotNil(t, mark)
			require.Equal(t, http.StatusBadRequest, mark.UpstreamStatus)
		})
	}
}

func TestForwardExplicitRefusalDoesNotRecoverAgentTask(t *testing.T) {
	key, privateKey := newTestAgentIdentityKey(t)
	account := &Account{
		ID:          23,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"auth_mode":          OpenAIAuthModeAgentIdentity,
			"agent_runtime_id":   key.runtimeID,
			"agent_private_key":  privateKey,
			"task_id":            "task-refused",
			"chatgpt_account_id": "workspace-refused",
		},
	}
	registerCalls := 0
	registerServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		registerCalls++
		_, _ = io.WriteString(writer, `{"task_id":"task-replacement"}`)
	}))
	defer registerServer.Close()
	previousBaseURL := openAIAgentIdentityAuthAPIBaseURL
	openAIAgentIdentityAuthAPIBaseURL = registerServer.URL
	t.Cleanup(func() { openAIAgentIdentityAuthAPIBaseURL = previousBaseURL })
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusUnauthorized, `{"error":{"code":"invalid_prompt","message":"Request refused: invalid task_id"}}`)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		accountRepo:  &agentIdentityForwardRepo{account: account},
		httpUpstream: upstream,
	}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
	ginContext, _ := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), ginContext, account, body)

	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
	require.Zero(t, registerCalls)
	require.Equal(t, "task-refused", account.Credentials["task_id"])
}
