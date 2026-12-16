//go:build unit

package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Decode the actual wire data using SSE field joining, independently of the
// gateway's compatibility reader, then require one complete JSON per dispatch.
func decodeCompatRejectionDispatches(t *testing.T, body string) []map[string]any {
	t.Helper()
	var dispatches []map[string]any
	var dataLines []string
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(dataLines) > 0 {
				data := strings.Join(dataLines, "\n")
				if data != "[DONE]" {
					var value map[string]any
					require.NoError(t, json.Unmarshal([]byte(data), &value), "invalid dispatch: %q", data)
					dispatches = append(dispatches, value)
				}
			}
			dataLines = nil
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if found && field == "data" {
			dataLines = append(dataLines, strings.TrimPrefix(value, " "))
		}
	}
	require.NoError(t, scanner.Err())
	require.Empty(t, dataLines, "terminal dispatch must end with an empty line")
	return dispatches
}

func bindCompatRejectionDisplayRule(c *gin.Context) {
	status := http.StatusServiceUnavailable
	message := "The administrator declined this request"
	rules := &ErrorPassthroughService{}
	rules.setLocalCache([]*model.ErrorPassthroughRule{{
		ID:              1,
		Enabled:         true,
		Platforms:       []string{PlatformOpenAI},
		ErrorCodes:      []int{http.StatusUnprocessableEntity},
		Keywords:        []string{"invalid_prompt"},
		MatchMode:       model.MatchModeAll,
		ResponseCode:    &status,
		CustomMessage:   &message,
		SkipMonitoring:  true,
		PassthroughBody: false,
	}})
	BindErrorPassthroughService(c, rules)
}

func TestCCRequestRejectionPrecedesCustomCooldown(t *testing.T) {
	for _, test := range []struct {
		name         string
		payload      string
		wantCooldown bool
	}{
		{name: "flat request rejection", payload: `{"code":"invalid_prompt","message":"reject this input"}`},
		{name: "ordinary validation still matches account policy", payload: `{"error":{"code":"validation_error","type":"invalid_request_error","message":"reject this input"}}`, wantCooldown: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := rawChatCompletionsTestAccount()
			account.Credentials["temp_unschedulable_enabled"] = true
			account.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
				"error_code":       float64(http.StatusUnprocessableEntity),
				"keywords":         []any{"reject this input"},
				"duration_minutes": float64(5),
				"scope":            "account",
			}}
			repository := &epAccountRepo{}
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				return nativeHTTPJSONResponse(http.StatusUnprocessableEntity, test.payload)
			}}
			gateway := &OpenAIGatewayService{
				cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream,
				rateLimitService: NewRateLimitService(repository, nil, &config.Config{}, nil, nil),
			}
			body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":false}`)
			c, recorder := nativeHTTPContext(body)
			_, err := gateway.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			var failover *UpstreamFailoverError
			require.Equal(t, test.wantCooldown, errors.As(err, &failover))
			if test.wantCooldown {
				require.Equal(t, 1, repository.tempCalls)
			} else {
				require.Zero(t, repository.tempCalls)
				require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
				require.Equal(t, "reject this input", gjson.Get(recorder.Body.String(), "error.message").String())
			}
			require.Zero(t, repository.setErrCalls)
		})
	}
}

func TestCompatBufferedRejectionUsesOriginalFrameWithoutDeviceRecovery(t *testing.T) {
	for _, protocol := range []string{"chat", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":false}`)
			c, recorder := nativeHTTPContext(body)
			account := rawChatCompletionsTestAccount()
			gateway := &OpenAIGatewayService{cfg: &config.Config{}}
			payload := "event: error\n" +
				`data: {"type":"response.output_text.delta","delta":"partial","code":"invalid_prompt"}` + "\n" +
				`data: {"type":"policy_error","code":"invalid_prompt","status":422,"message":"reject this input","misalignment":{"private":"secret"},"usage":{"input_tokens":9,"output_tokens":2}}` + "\n\n"
			response := nativeHTTPSSEReply(payload)
			response.Header.Set("x-request-id", "compat-buffered-rejection")
			if protocol == "messages" {
				bindCompatRejectionDisplayRule(c)
			}
			var err error
			if protocol == "chat" {
				_, err = gateway.handleChatBufferedStreamingResponse(response, c, account, "gpt-5.4", "gpt-5.4", "gpt-5.4", time.Now())
			} else {
				_, err = gateway.handleAnthropicBufferedStreamingResponse(response, c, account, "gpt-5.4", "gpt-5.4", "gpt-5.4", time.Now())
			}
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			if protocol == "chat" {
				require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
				require.Equal(t, "policy_error", gjson.Get(recorder.Body.String(), "error.type").String())
			} else {
				require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				require.Equal(t, "The administrator declined this request", gjson.Get(recorder.Body.String(), "error.message").String())
				require.True(t, c.GetBool(OpsSkipPassthroughKey))
			}
			require.False(t, gjson.Get(recorder.Body.String(), "error.code").Exists())
			require.NotContains(t, recorder.Body.String(), "misalignment")
			require.NotContains(t, recorder.Body.String(), "secret")
			status, exists := c.Get(OpsUpstreamStatusCodeKey)
			require.True(t, exists)
			require.Equal(t, http.StatusOK, status)
		})
	}
}

func TestCompatLiveNamedMultilineRejectionAfterHeartbeat(t *testing.T) {
	for _, protocol := range []string{"chat", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			c, recorder := nativeHTTPContext(nil)
			c.Header("Content-Type", "text/event-stream")
			_, err := c.Writer.WriteString(": waiting\n\n")
			require.NoError(t, err)
			c.Writer.Flush()
			payload := "event: error\r\n" +
				"data: {\r\n" +
				`data: "code":"inference_hook_denied",` + "\r\n" +
				`data: "message":"request denied", "misalignment":{"private":"secret"}` + "\r\n" +
				"data: }\r\n\r\n"
			response := nativeHTTPSSEReply(payload)
			gateway := &OpenAIGatewayService{cfg: &config.Config{}}
			account := rawChatCompletionsTestAccount()
			var result *OpenAIForwardResult
			if protocol == "chat" {
				result, err = gateway.handleChatStreamingResponse(response, c, account, "gpt-5.4", "gpt-5.4", "gpt-5.4", time.Now(), 0)
			} else {
				result, err = gateway.handleAnthropicStreamingResponseForSource(context.Background(), nil, response, c, account, "gpt-5.4", "gpt-5.4", "gpt-5.4", time.Now())
			}
			require.Error(t, err)
			require.Nil(t, result, "an explicit rejection without a usage object has no accounting result")
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			dispatches := decodeCompatRejectionDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1)
			require.Equal(t, "request denied", dispatches[0]["error"].(map[string]any)["message"])
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
			require.NotContains(t, recorder.Body.String(), "secret")
			require.True(t, IsResponseCommitted(c))
		})
	}
}

func TestRawChatRejectionIsTerminalWithoutDone(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload string
	}{
		{name: "nested error", payload: `data: {"error":{"code":"invalid_prompt","message":"request denied"}}` + "\n\n"},
		{name: "named multiline error", payload: "event: error\ndata: {\ndata: \"code\":\"inference_hook_denied\",\ndata: \"message\":\"request denied\"\ndata: }\n\n"},
		{name: "flat error declared after data", payload: `data: {"type":"policy_error","code":"invalid_prompt","message":"request denied"}` + "\nevent: error\n\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response { return nativeHTTPSSEReply(test.payload) }}
			gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
			c, recorder := nativeHTTPContext(body)
			result, err := gateway.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
			require.Error(t, err)
			require.Nil(t, result, "an explicit rejection without a usage object has no accounting result")
			require.Len(t, upstream.requests, 1)
			require.NotContains(t, err.Error(), "truncated")
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Equal(t, "request denied", gjson.Get(recorder.Body.String(), "error.message").String())
		})
	}
}

func TestCCConversionDoesNotFinalizeRejectionAsSuccess(t *testing.T) {
	for _, protocol := range []string{"responses", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			payload := `data: {"id":"chat_partial","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}` + "\n\n" +
				"event: error\n" +
				`data: {"error":{"code":"invalid_prompt","status":422,"message":"request denied"},"usage":{"prompt_tokens":9,"completion_tokens":2}}` + "\n\n"
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response { return nativeHTTPSSEReply(payload) }}
			gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			if protocol == "messages" {
				body = []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
			}
			c, recorder := nativeHTTPContext(body)
			var result *OpenAIForwardResult
			var err error
			if protocol == "responses" {
				result, err = gateway.forwardResponsesViaRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, time.Now())
			} else {
				result, err = gateway.forwardAnthropicViaRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
			}
			require.Error(t, err)
			require.NotNil(t, result)
			require.Equal(t, 9, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
			require.Len(t, upstream.requests, 1)
			require.NotContains(t, recorder.Body.String(), "response.completed")
			require.NotContains(t, recorder.Body.String(), "event: message_stop")
			require.Contains(t, recorder.Body.String(), "partial")
			dispatches := decodeCompatRejectionDispatches(t, recorder.Body.String())
			require.NotEmpty(t, dispatches)
			last, err := json.Marshal(dispatches[len(dispatches)-1])
			require.NoError(t, err)
			require.Contains(t, string(last), "request denied")
		})
	}
}

func TestRawChatOrdinaryFramesKeepOriginalWireBytes(t *testing.T) {
	payload := ": heartbeat\n\n" +
		`data: {"id":"chat_ok","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":2}}` + "\n\n" +
		"data: [DONE]\n\n"
	upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response { return nativeHTTPSSEReply(payload) }}
	gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	c, recorder := nativeHTTPContext(body)
	result, err := gateway.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, payload, recorder.Body.String())
	require.Equal(t, 9, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)
}

func TestCompatNamedCyberRejectionKeepsSourceTransportAndUsage(t *testing.T) {
	account := rawChatCompletionsTestAccount()
	source := &OpenAIResultSource{Selected: account, Credential: account}
	response := nativeHTTPSSEReply("event: error\n" +
		`data: {"code":"cyber_policy","message":"request denied","usage":{"input_tokens":9,"output_tokens":2}}` + "\n\n")
	c, recorder := nativeHTTPContext(nil)
	gateway := &OpenAIGatewayService{cfg: &config.Config{}}
	_, err := gateway.handleChatStreamingResponseForSource(context.Background(), source, response, c, account, "gpt-5.4", "gpt-5.4", "gpt-5.4", time.Now(), 0)
	require.Error(t, err)
	mark := GetOpsCyberPolicy(c)
	require.NotNil(t, mark)
	require.NotNil(t, mark.ResultSource)
	require.Equal(t, source.Selected, mark.ResultSource.Selected)
	require.Equal(t, source.Credential, mark.ResultSource.Credential)
	require.Equal(t, http.StatusOK, mark.UpstreamStatus)
	require.Equal(t, 9, mark.UpstreamInTok)
	require.Equal(t, 2, mark.UpstreamOutTok)
	dispatches := decodeCompatRejectionDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "cyber_policy", dispatches[0]["error"].(map[string]any)["code"])
	require.Contains(t, recorder.Body.String(), "data: [DONE]")
}

func TestRawChatIndependentDataValuesKeepPartialAndDispatchRejection(t *testing.T) {
	payload := "event: error\n" +
		`data: {"id":"chat_partial","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}` + "\n" +
		": terminal metadata\nunknown: preserved\nretry: 700\n" +
		`data: {"type":"policy_error","code":"invalid_prompt","status":422,"message":"request denied","misalignment":{"private":"secret"},"usage":{"prompt_tokens":9,"completion_tokens":2}}` + "\n" +
		"id: refusal-id\nevent: error\n\n"
	upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response { return nativeHTTPSSEReply(payload) }}
	gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	c, recorder := nativeHTTPContext(body)
	bindCompatRejectionDisplayRule(c)
	result, err := gateway.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	require.Error(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, 9, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)
	dispatches := decodeCompatRejectionDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 2)
	require.Equal(t, "partial", dispatches[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["content"])
	require.Equal(t, "request denied", dispatches[1]["error"].(map[string]any)["message"])
	require.NotContains(t, recorder.Body.String(), "secret")
	require.NotContains(t, recorder.Body.String(), "administrator")
	require.Contains(t, recorder.Body.String(), "id: refusal-id\n")
	require.Contains(t, recorder.Body.String(), ": terminal metadata\n")
	wireDispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, wireDispatches, 2)
	require.Equal(t, "error", wireDispatches[0].eventName)
	require.Equal(t, "message", wireDispatches[1].eventName)
	for _, dispatch := range wireDispatches {
		require.Equal(t, "refusal-id", dispatch.eventID)
		require.True(t, json.Valid([]byte(dispatch.data)))
	}
	require.Equal(t, 1, strings.Count(recorder.Body.String(), ": terminal metadata\n"))
	require.Equal(t, 1, strings.Count(recorder.Body.String(), "unknown: preserved\n"))
	require.Equal(t, 1, strings.Count(recorder.Body.String(), "retry: 700\n"))
}

func TestCCBufferedErrorEnvelopeCannotBecomeEmptySuccess(t *testing.T) {
	for _, protocol := range []string{"raw chat", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				return nativeHTTPJSONResponse(http.StatusOK, `{"error":{"code":"inference_hook_denied","message":"request denied"},"usage":{"prompt_tokens":9,"completion_tokens":2}}`)
			}}
			gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":false}`)
			c, recorder := nativeHTTPContext(body)
			var err error
			if protocol == "raw chat" {
				_, err = gateway.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
			} else {
				_, err = gateway.forwardAnthropicViaRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
			}
			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusForbidden, recorder.Code)
			require.Equal(t, "request denied", gjson.Get(recorder.Body.String(), "error.message").String())
			require.False(t, gjson.Get(recorder.Body.String(), "choices").Exists())
			require.False(t, gjson.Get(recorder.Body.String(), "content").Exists())
		})
	}
}

func TestCompatHTTPFlatRejectionKeepsSelectedErrorThroughFormatting(t *testing.T) {
	for _, protocol := range []string{"chat", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				return nativeHTTPJSONResponse(http.StatusNotFound, `{"code":"inference_hook_denied","message":"request denied","status":503}`)
			}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":false}`)
			c, recorder := nativeHTTPContext(body)
			account := openAITokenSourceAccount()
			var err error
			if protocol == "chat" {
				_, err = gateway.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
			} else {
				_, err = gateway.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			}
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusNotFound, recorder.Code)
			require.Equal(t, "invalid_request_error", gjson.Get(recorder.Body.String(), "error.type").String())
			require.Equal(t, "request denied", gjson.Get(recorder.Body.String(), "error.message").String())
			require.True(t, IsResponseCommitted(c))
		})
	}
}

func TestCompatLiveFlatBusinessTypeKeepsDeltaAndTerminatesOnce(t *testing.T) {
	for _, protocol := range []string{"chat", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			payload := `data: {"type":"response.created","response":{"id":"resp_partial","model":"gpt-5.4","status":"in_progress"}}` + "\n\n" +
				"event: error\n" +
				`data: {"type":"response.output_text.delta","delta":"partial","code":"invalid_prompt"}` + "\n" +
				`data: {"type":"policy_error","code":"invalid_prompt","status":422,"message":"request denied","usage":{"input_tokens":9,"output_tokens":2}}` + "\n\n"
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response { return nativeHTTPSSEReply(payload) }}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
			c, recorder := nativeHTTPContext(body)
			var result *OpenAIForwardResult
			var err error
			if protocol == "chat" {
				result, err = gateway.ForwardAsChatCompletions(context.Background(), c, openAITokenSourceAccount(), body, "", "")
			} else {
				result, err = gateway.ForwardAsAnthropic(context.Background(), c, openAITokenSourceAccount(), body, "", "")
			}
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.NotNil(t, result)
			require.Equal(t, 9, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
			require.Contains(t, recorder.Body.String(), "partial")
			require.NotContains(t, recorder.Body.String(), "event: message_stop")
			require.NotContains(t, recorder.Body.String(), "[DONE]")
			dispatches := decodeCompatRejectionDispatches(t, recorder.Body.String())
			errorCount := 0
			for _, dispatch := range dispatches {
				if errorFields, present := dispatch["error"].(map[string]any); present {
					errorCount++
					require.Equal(t, "policy_error", errorFields["type"])
					require.Equal(t, "request denied", errorFields["message"])
				}
			}
			require.Equal(t, 1, errorCount)
			require.Equal(t, http.StatusOK, c.GetInt(OpsUpstreamStatusCodeKey))
		})
	}
}

func TestResponsesCC200RejectionPreservesFieldsWithoutAddingDisplayRules(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		stream bool
	}{
		{name: "JSON"},
		{name: "SSE after partial", stream: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				if testCase.stream {
					return nativeHTTPSSEReply(`data: {"id":"chat_partial","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}` + "\n\n" +
						"event: error\n" + `data: {"type":"policy_error","code":"invalid_prompt","param":"input","status":422,"message":"request denied","usage":{"prompt_tokens":9,"completion_tokens":2}}` + "\n\n")
				}
				return nativeHTTPJSONResponse(http.StatusOK, `{"error":{"type":"policy_error","code":"invalid_prompt","param":"input","status":422,"message":"request denied"},"usage":{"prompt_tokens":9,"completion_tokens":2}}`)
			}}
			gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			account := rawChatCompletionsTestAccount()
			account.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}
			body, err := json.Marshal(map[string]any{"model": "gpt-5.4", "input": "hello", "stream": testCase.stream})
			require.NoError(t, err)
			c, recorder := nativeHTTPContext(body)
			bindCompatRejectionDisplayRule(c)
			result, err := gateway.Forward(context.Background(), c, account, body)
			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.False(t, c.GetBool(OpsSkipPassthroughKey))
			require.NotContains(t, recorder.Body.String(), "administrator")
			var errorFields gjson.Result
			if testCase.stream {
				require.NotNil(t, result)
				require.Equal(t, 9, result.Usage.InputTokens)
				require.Equal(t, 2, result.Usage.OutputTokens)
				require.Contains(t, recorder.Body.String(), "partial")
				require.NotContains(t, recorder.Body.String(), "response.completed")
				dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
				require.NotEmpty(t, dispatches)
				terminal := decodeImagesRejectionJSON(t, dispatches[len(dispatches)-1].data)
				require.Equal(t, "response.failed", terminal.Get("type").String())
				errorFields = terminal.Get("response.error")
			} else {
				require.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
				errorFields = decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error")
			}
			require.Equal(t, "invalid_prompt", errorFields.Get("code").String())
			require.Equal(t, "input", errorFields.Get("param").String())
			require.Equal(t, "policy_error", errorFields.Get("type").String())
			require.Equal(t, "request denied", errorFields.Get("message").String())
			require.Equal(t, http.StatusOK, c.GetInt(OpsUpstreamStatusCodeKey))
		})
	}
}

func TestCompatAgentRejectionCleansWholeDiagnosticBody(t *testing.T) {
	for _, code := range []string{"invalid_prompt", "cyber_policy"} {
		t.Run(code, func(t *testing.T) {
			identity, privateKey := newTestAgentIdentityKey(t)
			account := &Account{
				ID:          23,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 1,
				Credentials: map[string]any{
					"auth_mode":          OpenAIAuthModeAgentIdentity,
					"agent_runtime_id":   identity.runtimeID,
					"agent_private_key":  privateKey,
					"task_id":            identity.taskID,
					"chatgpt_account_id": "compat-agent-fixture",
				},
			}
			message := "Request denied for " + identity.taskID
			if code == "cyber_policy" {
				message = ""
			}
			payload, err := json.Marshal(map[string]any{
				"error": map[string]any{"code": code, "type": "policy_error", "message": message},
				"diagnostic": map[string]string{
					"private_key": privateKey, "runtime": identity.runtimeID,
					"assertion": "AgentAssertion compat-fixture-assertion",
				},
			})
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				response := nativeHTTPJSONResponse(http.StatusForbidden, string(payload))
				response.Header.Set("X-Request-ID", "compat-agent-rejection")
				return response
			}}
			gateway := &OpenAIGatewayService{
				cfg:         &config.Config{Gateway: config.GatewayConfig{LogUpstreamErrorBody: true, LogUpstreamErrorBodyMaxBytes: 4096}},
				accountRepo: &agentIdentityForwardRepo{account: account}, httpUpstream: upstream,
			}
			body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":false}`)
			c, recorder := nativeHTTPContext(body)
			_, err = gateway.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusForbidden, recorder.Code)
			value, exists := c.Get(OpsUpstreamErrorsKey)
			require.True(t, exists)
			events, ok := value.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.Len(t, events, 1)
			require.Equal(t, "compat-agent-rejection", events[0].UpstreamRequestID)
			require.NotEmpty(t, events[0].Detail)
			for _, secret := range []string{privateKey, identity.runtimeID, identity.taskID, "compat-fixture-assertion"} {
				require.NotContains(t, recorder.Body.String(), secret)
				require.NotContains(t, events[0].Detail, secret)
			}
			if code == "cyber_policy" {
				mark := GetOpsCyberPolicy(c)
				require.NotNil(t, mark)
				require.Empty(t, mark.Message)
				require.Contains(t, mark.Body, "diagnostic")
				require.NotContains(t, mark.Body, privateKey)
				require.NotContains(t, mark.Body, identity.runtimeID)
				require.NotContains(t, mark.Body, "compat-fixture-assertion")
				require.Equal(t, "Request blocked by upstream cyber-security policy", gjson.Get(recorder.Body.String(), "error.message").String())
			}
		})
	}
}

func TestCompatUnnamedBusinessTypeIsNotARequestRejection(t *testing.T) {
	payload := `data: {"type":"policy_error","code":"invalid_prompt","message":"diagnostic only"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp_ok","object":"response","model":"gpt-5.4","status":"completed","output":[{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"output_text","text":"ordinary success"}]}],"usage":{"input_tokens":9,"output_tokens":2,"total_tokens":11}}}` + "\n\n"
	upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response { return nativeHTTPSSEReply(payload) }}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":false}`)
	c, recorder := nativeHTTPContext(body)
	result, err := gateway.ForwardAsChatCompletions(context.Background(), c, openAITokenSourceAccount(), body, "", "")
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), "ordinary success")
	require.False(t, gjson.Get(recorder.Body.String(), "error").Exists())
}

func TestRawChatHeldFrameExplicitEmptyIDResetsEarlierID(t *testing.T) {
	payload := "id: earlier-id\n" +
		`data: {"id":"chat_partial","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"before"}}]}` + "\n\n" +
		"event: error\n" +
		`data: {"id":"chat_partial","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n" +
		`data: {"type":"policy_error","code":"invalid_prompt","message":"request denied"}` + "\n" +
		"id:\n\n"
	upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response { return nativeHTTPSSEReply(payload) }}
	gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	c, recorder := nativeHTTPContext(body)
	_, err := gateway.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 3)
	require.Equal(t, "earlier-id", dispatches[0].eventID)
	require.Empty(t, dispatches[1].eventID)
	require.Empty(t, dispatches[2].eventID)
	require.Equal(t, "error", dispatches[1].eventName)
	require.Equal(t, "message", dispatches[2].eventName)
	for _, dispatch := range dispatches {
		require.True(t, json.Valid([]byte(dispatch.data)))
	}
}

const ccRejectedResponseWithCompleteUsage = `{
  "id": "chat_rejected",
  "model": "gpt-5.4",
  "service_tier": "default",
  "error": {
    "code": "invalid_prompt",
    "type": "invalid_request_error",
    "message": "request denied"
  },
  "usage": {
    "prompt_tokens": 100,
    "completion_tokens": 40,
    "prompt_tokens_details": {
      "cached_tokens": 30,
      "cache_write_tokens": 20,
      "cache_write_tokens_details": {
        "ttl_30m_tokens": 8,
        "ttl_12h_tokens": 12
      },
      "image_tokens": 10
    },
    "completion_tokens_details": {
      "image_tokens": 15
    }
  }
}`

func TestCCBufferedRejectionRetainsCompleteUsageAndRequestMetadata(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		requestPath string
		requestBody string
	}{
		{
			name:        "Responses",
			requestPath: "/v1/responses",
			requestBody: `{
			  "model": "gpt-5.4",
			  "input": "hello",
			  "reasoning": {
			    "effort": "high"
			  },
			  "stream": false
			}`,
		},
		{
			name:        "Messages",
			requestPath: "/v1/messages",
			requestBody: `{
			  "model": "gpt-5.4",
			  "max_tokens": 128,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "output_config": {
			    "effort": "high"
			  },
			  "stream": false
			}`,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					response := nativeHTTPJSONResponse(http.StatusOK, ccRejectedResponseWithCompleteUsage)
					response.Header.Set("X-Request-ID", "cc-rejected-usage")
					return response
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          rawChatCompletionsTestConfig(),
				httpUpstream: upstream,
			}
			account := rawChatCompletionsTestAccount()
			account.Extra = map[string]any{
				openai_compat.ExtraKeyResponsesSupported: false,
			}
			body := []byte(testCase.requestBody)
			c, recorder := nativeHTTPContext(body)
			c.Request.URL.Path = testCase.requestPath
			var result *OpenAIForwardResult
			var err error
			switch testCase.requestPath {
			case "/v1/responses":
				result, err = gateway.Forward(context.Background(), c, account, body)
			case "/v1/messages":
				result, err = gateway.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			default:
				t.Fatalf("unexpected request path %q", testCase.requestPath)
			}

			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Equal(t, "request denied", gjson.Get(recorder.Body.String(), "error.message").String())
			require.False(t, gjson.Get(recorder.Body.String(), "output").Exists())
			require.False(t, gjson.Get(recorder.Body.String(), "content").Exists())
			require.NotNil(t, result)
			require.Equal(t, OpenAIUsage{
				InputTokens:                 100,
				OutputTokens:                40,
				CacheReadInputTokens:        30,
				CacheCreationInputTokens:    20,
				CacheCreation30mInputTokens: 8,
				CacheCreation12hInputTokens: 12,
				ImageInputTokens:            10,
				ImageOutputTokens:           15,
			}, result.Usage)
			require.Equal(t, "cc-rejected-usage", result.RequestID)
			require.Equal(t, "cc-rejected-usage", result.UpstreamHeaders.Get("X-Request-ID"))
			require.Equal(t, "gpt-5.4", result.Model)
			require.Equal(t, "gpt-5.4", result.BillingModel)
			require.Equal(t, "gpt-5.4", result.UpstreamModel)
			require.Equal(t, "gpt-5.4", result.UpstreamResponseModel)
			require.False(t, result.UpstreamResponseModelConflict)
			require.Equal(t, "default", result.UpstreamResponseServiceTier)
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, "high", *result.ReasoningEffort)
			require.False(t, result.Stream)
			require.Nil(t, GetOpsCyberPolicy(c))
		})
	}
}

func TestRawChatRejectionRetainsObservedResponseMetadata(t *testing.T) {
	var compactResponse bytes.Buffer
	require.NoError(t, json.Compact(&compactResponse, []byte(ccRejectedResponseWithCompleteUsage)))
	earlierDeclaration, err := json.Marshal(map[string]any{
		"model":   "gpt-5.4-earlier",
		"choices": []any{},
	})
	require.NoError(t, err)
	for _, testCase := range []struct {
		name         string
		stream       bool
		upstreamBody string
		wantModel    string
		wantConflict bool
	}{
		{
			name:         "buffered JSON",
			upstreamBody: ccRejectedResponseWithCompleteUsage,
			wantModel:    "gpt-5.4",
		},
		{
			name:         "live rejection after a different model declaration",
			stream:       true,
			upstreamBody: "data: " + string(earlierDeclaration) + "\n\n" + "event: error\ndata: " + compactResponse.String() + "\n\n",
			wantModel:    "gpt-5.4-earlier",
			wantConflict: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if testCase.stream {
						return nativeHTTPSSEReply(testCase.upstreamBody)
					}
					return nativeHTTPJSONResponse(http.StatusOK, testCase.upstreamBody)
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          rawChatCompletionsTestConfig(),
				httpUpstream: upstream,
			}
			body, err := json.Marshal(map[string]any{
				"model": "gpt-5.4",
				"messages": []map[string]string{{
					"role":    "user",
					"content": "hello",
				}},
				"service_tier": "priority",
				"stream":       testCase.stream,
			})
			require.NoError(t, err)
			c, recorder := nativeHTTPContext(body)
			c.Request.URL.Path = "/v1/chat/completions"
			account := rawChatCompletionsTestAccount()
			account.Extra = map[string]any{
				openai_compat.ExtraKeyResponsesSupported: false,
			}

			result, err := gateway.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")

			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.Contains(t, recorder.Body.String(), "request denied")
			require.NotNil(t, result)
			require.Equal(t, testCase.wantModel, result.UpstreamResponseModel)
			require.Equal(t, testCase.wantConflict, result.UpstreamResponseModelConflict)
			require.Equal(t, "default", result.UpstreamResponseServiceTier)
			require.NotNil(t, result.ServiceTier)
			require.Equal(t, "priority", *result.ServiceTier)
			require.Equal(t, 100, result.Usage.InputTokens)
			require.Equal(t, 40, result.Usage.OutputTokens)
		})
	}
}

func TestCompatCyberFailurePreservesCompleteUsageAndRequestMetadata(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		requestPath   string
		requestBody   string
		anthropicBeta string
	}{
		{
			name:        "Chat Completions",
			requestPath: "/v1/chat/completions",
			requestBody: `{
			  "model": "gpt-5.4",
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "reasoning_effort": "high",
			  "service_tier": "priority",
			  "stream": true
			}`,
		},
		{
			name:        "Messages",
			requestPath: "/v1/messages",
			requestBody: `{
			  "model": "gpt-5.4",
			  "max_tokens": 128,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "output_config": {
			    "effort": "high"
			  },
			  "stream": true
			}`,
			anthropicBeta: claude.BetaFastMode,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			const terminalPayload = `{
			  "type": "response.failed",
			  "response": {
			    "id": "resp_cyber_usage",
			    "model": "gpt-5.4",
			    "service_tier": "default",
			    "status": "failed",
			    "error": {
			      "code": "cyber_policy",
			      "message": "request denied"
			    },
			    "usage": {
			      "input_tokens": 1200,
			      "output_tokens": 30,
			      "total_tokens": 1230,
			      "input_tokens_details": {
			        "cached_tokens": 400,
			        "cache_write_tokens": 600,
			        "cache_write_tokens_details": {
			          "ttl_30m_tokens": 250,
			          "ttl_12h_tokens": 350
			        }
			      }
			    }
			  }
			}`
			var compactTerminal bytes.Buffer
			require.NoError(t, json.Compact(&compactTerminal, []byte(terminalPayload)))
			payload := "event: response.failed\ndata: " + compactTerminal.String() + "\n\n"
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				response := nativeHTTPSSEReply(payload)
				response.Header.Set("X-Request-ID", "compat-cyber-usage")
				return response
			}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := openAITokenSourceAccount()
			body := []byte(testCase.requestBody)
			c, recorder := nativeHTTPContext(body)
			c.Request.URL.Path = testCase.requestPath
			if testCase.anthropicBeta != "" {
				c.Request.Header.Set("anthropic-beta", testCase.anthropicBeta)
			}
			var result *OpenAIForwardResult
			var err error
			switch testCase.requestPath {
			case "/v1/chat/completions":
				result, err = gateway.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
			case "/v1/messages":
				result, err = gateway.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			default:
				t.Fatalf("unexpected request path %q", testCase.requestPath)
			}
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.NotNil(t, result)
			require.Equal(t, OpenAIUsage{
				InputTokens:                 1200,
				OutputTokens:                30,
				CacheReadInputTokens:        400,
				CacheCreationInputTokens:    600,
				CacheCreation30mInputTokens: 250,
				CacheCreation12hInputTokens: 350,
			}, result.Usage)
			require.Equal(t, "compat-cyber-usage", result.RequestID)
			require.Equal(t, openAIResponsesUpstreamEndpoint, result.UpstreamEndpoint)
			require.NotNil(t, result.ServiceTier)
			require.Equal(t, "priority", *result.ServiceTier)
			require.Equal(t, "default", result.UpstreamResponseServiceTier)
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, "high", *result.ReasoningEffort)
			require.Equal(t, "priority", gjson.GetBytes(upstream.requests[0].body, "service_tier").String())
			require.Equal(t, "high", gjson.GetBytes(upstream.requests[0].body, "reasoning.effort").String())
			dispatches := decodeCompatRejectionDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1)
			errorFields, ok := dispatches[0]["error"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "request denied", errorFields["message"])
			mark := GetOpsCyberPolicy(c)
			require.NotNil(t, mark)
			require.Equal(t, "cyber_policy", mark.Code)
			require.Equal(t, 1200, mark.UpstreamInTok)
			require.Equal(t, 30, mark.UpstreamOutTok)
			require.Equal(t, http.StatusOK, mark.UpstreamStatus)
			require.NotNil(t, result.ResultSource)
			require.NotNil(t, mark.ResultSource)
			require.Equal(t, *result.ResultSource, *mark.ResultSource)
			value, exists := c.Get(OpsUpstreamErrorsKey)
			require.True(t, exists)
			events, ok := value.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.Len(t, events, 1)
			require.Equal(t, "compat-cyber-usage", events[0].UpstreamRequestID)
			require.True(t, IsResponseCommitted(c))
		})
	}
}
