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
