//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type requestRejection403Counter struct {
	countingOpenAI403CounterCache
}

func (counter *requestRejection403Counter) IncrementOpenAI403CountForScope(ctx context.Context, accountID int64, _ string, window int) (int64, error) {
	return counter.IncrementOpenAI403Count(ctx, accountID, window)
}

func (counter *requestRejection403Counter) ResetOpenAI403CountForScope(ctx context.Context, accountID int64, _ string) error {
	return counter.ResetOpenAI403Count(ctx, accountID)
}

func terminalRejectionSSE(t *testing.T, eventType, code, message string) string {
	t.Helper()
	errorFields := map[string]any{"code": code}
	if message != "" {
		errorFields["message"] = message
	}
	event := map[string]any{"type": eventType}
	if eventType == "response.failed" {
		event["response"] = map[string]any{
			"id":     "resp_rejected",
			"status": "failed",
			"error":  errorFields,
			"output": []any{},
		}
	} else {
		event["error"] = errorFields
	}
	payload, err := json.Marshal(event)
	require.NoError(t, err)
	return fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, payload)
}

func TestForwardExplicitRequestRejectionStopsReplay(t *testing.T) {
	tests := []struct {
		name            string
		eventType       string
		message         string
		expectedMessage string
	}{
		{
			name:            "failed response without message",
			eventType:       "response.failed",
			expectedMessage: "Upstream rejected the request",
		},
		{
			name:            "bare retry advice followed by EOF",
			eventType:       "error",
			message:         "Selected model is at capacity; please retry",
			expectedMessage: "Selected model is at capacity; please retry",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			repository := &bridgeTerminalAccountRepository{current: snapshotOAuthRefreshAccount(account)}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(terminalRejectionSSE(t, test.eventType, "invalid_prompt", test.message))
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:              &config.Config{},
				accountRepo:      repository,
				rateLimitService: &RateLimitService{accountRepo: repository},
				httpUpstream:     upstream,
			}
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			ginContext, recorder := nativeHTTPContext(body)
			ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
			_, err := gateway.Forward(ctx, ginContext, account, body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover), "explicit rejection must stop the handler's failover loop: %v", err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1)
			require.Equal(t, "response.failed", dispatches[0].eventName)
			terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
			require.Equal(t, "response.failed", terminal.Get("type").String())
			require.Equal(t, "invalid_prompt", terminal.Get("response.error.code").String())
			require.Equal(t, test.expectedMessage, terminal.Get("response.error.message").String())
			require.Equal(t, StatusActive, repository.current.Status)
			require.Nil(t, repository.current.TempUnschedulableUntil)
			source := &OpenAIResultSource{Selected: account, Credential: account}
			require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
		})
	}
}

func TestForwardHTTPInvalidPromptIsNotCapacity(t *testing.T) {
	account := openAITokenSourceAccount()
	repository := &bridgeTerminalAccountRepository{current: snapshotOAuthRefreshAccount(account)}
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"invalid_prompt","type":"invalid_request_error","message":"Selected model is at capacity; please retry"}}`)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:              &config.Config{},
		accountRepo:      repository,
		rateLimitService: &RateLimitService{accountRepo: repository},
		httpUpstream:     upstream,
	}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
	ginContext, recorder := nativeHTTPContext(body)
	ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
	_, err := gateway.Forward(ctx, ginContext, account, body)
	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "%v", err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	response := decodeImagesRejectionJSON(t, recorder.Body.String())
	require.Equal(t, "invalid_prompt", response.Get("error.code").String())
	require.Equal(t, StatusActive, repository.current.Status)
	require.Nil(t, repository.current.TempUnschedulableUntil)
}

func TestForwardAccessProgramRefusalKeepsSelectionAndAccountState(t *testing.T) {
	account := openAITokenSourceAccount()
	repository := &bridgeTerminalAccountRepository{current: snapshotOAuthRefreshAccount(account)}
	counter := &requestRejection403Counter{}
	const upstreamError = `{"error":{"code":"access_program_not_enabled","type":"invalid_request_error","message":"The selected program is not enabled; try again later","param":"access_programs.cyber"}}`
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusForbidden, upstreamError)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:              &config.Config{},
		httpUpstream:     upstream,
		accountRepo:      repository,
		rateLimitService: &RateLimitService{accountRepo: repository, openAI403CounterCache: counter},
	}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false,"access_programs":{"cyber":"daybreak_blue"}}`)
	ginContext, recorder := nativeHTTPContext(body)
	ctx := WithOpenAIHTTPAttempt(context.Background(), &OpenAIHTTPAttempt{}, nil)
	_, err := gateway.Forward(ctx, ginContext, account, body)

	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.Len(t, upstream.requests, 1)
	sentBody := decodeImagesRejectionJSON(t, string(upstream.requests[0].body))
	require.JSONEq(t, `{"cyber":"daybreak_blue"}`, sentBody.Get("access_programs").Raw)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "application/json")
	require.JSONEq(t, upstreamError, recorder.Body.String())
	require.Equal(t, StatusActive, repository.current.Status)
	require.Empty(t, repository.current.ErrorMessage)
	require.Nil(t, repository.current.TempUnschedulableUntil)
	require.Empty(t, repository.current.TempUnschedulableReason)
	require.Zero(t, counter.increments)
	source := &OpenAIResultSource{Selected: account, Credential: account}
	require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
}

func TestForwardExplicitCompactRejectionStopsModelFallback(t *testing.T) {
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"invalid_prompt","type":"invalid_request_error","message":"Model not found; try again"}}`)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{
			OpenAICompactModel: "gpt-5.3-codex",
		}},
		httpUpstream: upstream,
	}
	body := []byte(`{"model":"gpt-5.4","stream":true,"input":[{"type":"message","role":"user","content":"hello"},{"type":"compaction_trigger"}]}`)
	ginContext, recorder := nativeHTTPContext(body)
	MarkOpenAINativeCompactionV2(ginContext)
	_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "%v", err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, "gpt-5.4", gjson.GetBytes(upstream.requests[0].body, "model").String())
	response := decodeImagesRejectionJSON(t, recorder.Body.String())
	require.Equal(t, "invalid_prompt", response.Get("error.code").String())
	require.Equal(t, "Model not found; try again", response.Get("error.message").String())
}

func TestForwardExplicitRejectionStopsFieldRepair(t *testing.T) {
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"invalid_prompt","type":"invalid_request_error","param":"truncation","message":"Unknown parameter: truncation"}}`)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","stream":false,"input":"hello","truncation":"auto"}`)
	ginContext, recorder := nativeHTTPContext(body)
	account := compatStreamSideEffectsAccount()
	_, err := gateway.Forward(context.Background(), ginContext, &account, body)
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, "auto", gjson.GetBytes(upstream.requests[0].body, "truncation").String())
	response := decodeImagesRejectionJSON(t, recorder.Body.String())
	require.Equal(t, "invalid_prompt", response.Get("error.code").String())
	require.Equal(t, "truncation", response.Get("error.param").String())
}

func TestForwardGenericResponsesExplicitRejection(t *testing.T) {
	account := compatStreamSideEffectsAccount()
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPSSEReply(terminalRejectionSSE(t, "response.failed", "invalid_prompt", "Server is overloaded; try again"))
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
	ginContext, recorder := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), ginContext, &account, body)

	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "%v", err)
	require.Len(t, upstream.requests, 1)
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "response.failed", dispatches[0].eventName)
	terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
	require.Equal(t, "invalid_prompt", terminal.Get("response.error.code").String())
}

func TestForwardChatExplicitRejectionStopsEndpointFallback(t *testing.T) {
	account := compatStreamSideEffectsAccount()
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusNotFound, `{"error":{"code":"invalid_prompt","message":"Request refused"}}`)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":false}`)
	ginContext, recorder := nativeHTTPContext(body)
	ginContext.Request.URL.Path = "/v1/chat/completions"
	_, err := gateway.ForwardAsChatCompletions(context.Background(), ginContext, &account, body, "", "")
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
	response := decodeImagesRejectionJSON(t, recorder.Body.String())
	require.Equal(t, "Request refused", response.Get("error.message").String())
}

func TestForwardMessagesExplicitRejectionKeepsContinuation(t *testing.T) {
	account := compatStreamSideEffectsAccount()
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"invalid_prompt","type":"invalid_request_error","message":"Unsupported parameter: previous_response_id"}}`)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":false}`)
	ginContext, recorder := nativeHTTPContext(body)
	ginContext.Request.URL.Path = "/v1/messages"
	const promptCacheKey = "explicit-refusal-continuation"
	const responseID = "resp_existing_continuation"
	gateway.bindOpenAICompatSessionResponseID(context.Background(), ginContext, &account, promptCacheKey, responseID)
	_, err := gateway.ForwardAsAnthropic(context.Background(), ginContext, &account, body, promptCacheKey, "gpt-5.4")
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, responseID, gjson.GetBytes(upstream.requests[0].body, "previous_response_id").String())
	require.Equal(t, responseID, gateway.getOpenAICompatSessionResponseID(context.Background(), ginContext, &account, promptCacheKey))
	response := decodeImagesRejectionJSON(t, recorder.Body.String())
	require.Equal(t, "Unsupported parameter: previous_response_id", response.Get("error.message").String())
}
