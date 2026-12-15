package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// compatCyberOAuthAccount 是 compat cyber 测试共用的 OAuth 账号。
func compatCyberOAuthAccount() *Account {
	return &Account{
		ID:          1,
		Name:        "openai-oauth",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
	}
}

// compatCyberUpstreamSSE 构造上游 responses SSE：response.created 后 response.failed(cyber_policy)。
func compatCyberUpstreamSSE() string {
	return strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_cyber","model":"gpt-5.5","status":"in_progress","output":[]}}`,
		"",
		`event: response.failed`,
		`data: {"type":"response.failed","response":{"id":"resp_cyber","object":"response","model":"gpt-5.5","status":"failed","output":[],"error":{"code":"cyber_policy","message":"flagged for cyber policy"}}}`,
		"",
	}, "\n")
}

func compatCyberUpstreamRecorder() *httpUpstreamRecorder {
	return &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_cyber"}},
		Body:       io.NopCloser(strings.NewReader(compatCyberUpstreamSSE())),
	}}
}

// Buffered Chat 拒绝沿错误格式返回，用量由捕获的 cyber 标记交给 handler 记录。
func TestForwardAsChatCompletions_BufferedCyberPolicyNoFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	svc := &OpenAIGatewayService{httpUpstream: compatCyberUpstreamRecorder()}

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, compatCyberOAuthAccount(), body, "", "gpt-5.5")
	require.Error(t, err)
	require.Nil(t, result, "buffered refusal leaves accounting to the captured cyber mark")
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "cyber must NOT trigger failover")
	mark := GetOpsCyberPolicy(c)
	require.NotNil(t, mark, "cyber mark must be set for handler-side recording")
	require.Equal(t, "cyber_policy", mark.Code)
	require.True(t, c.Writer.Written(), "cyber error must be written to client (passthrough)")
}

// 流式 Chat 拒绝保留已有的零用量结果，同时返回错误并正常结束流。
func TestForwardAsChatCompletions_StreamCyberPolicyPreservesResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	svc := &OpenAIGatewayService{httpUpstream: compatCyberUpstreamRecorder()}

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, compatCyberOAuthAccount(), body, "", "gpt-5.5")
	require.Error(t, err)
	require.NotNil(t, result)
	require.Zero(t, result.Usage)
	require.True(t, result.Stream)
	require.Equal(t, "gpt-5.5", result.Model)
	require.Equal(t, "/v1/responses", result.UpstreamEndpoint)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "cyber must NOT trigger failover")
	require.NotNil(t, GetOpsCyberPolicy(c), "cyber mark must be set")
	require.Contains(t, rec.Body.String(), "data: [DONE]", "stream must terminate with [DONE]")
}

// Buffered Anthropic 拒绝沿错误格式返回，用量由捕获的 cyber 标记交给 handler 记录。
func TestForwardAsAnthropic_BufferedCyberPolicyNoFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-5.5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"stream":false}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	svc := &OpenAIGatewayService{httpUpstream: compatCyberUpstreamRecorder()}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, compatCyberOAuthAccount(), body, "", "gpt-5.5")
	require.Error(t, err)
	require.Nil(t, result, "buffered refusal leaves accounting to the captured cyber mark")
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "cyber must NOT trigger failover")
	mark := GetOpsCyberPolicy(c)
	require.NotNil(t, mark, "cyber mark must be set")
	require.Equal(t, "cyber_policy", mark.Code)
	require.True(t, c.Writer.Written(), "anthropic cyber error must be written to client")
	require.Contains(t, rec.Body.String(), `"type":"error"`, "must use anthropic error envelope")
}

// 流式 Anthropic 拒绝保留已有的零用量结果，并下发 SSE error 事件。
func TestForwardAsAnthropic_StreamCyberPolicyPreservesResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-5.5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	svc := &OpenAIGatewayService{httpUpstream: compatCyberUpstreamRecorder()}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, compatCyberOAuthAccount(), body, "", "gpt-5.5")
	require.Error(t, err)
	require.NotNil(t, result)
	require.False(t, result.ClientDisconnect)
	require.Zero(t, result.Usage)
	require.True(t, result.Stream)
	require.Equal(t, "gpt-5.5", result.Model)
	require.Equal(t, "/v1/responses", result.UpstreamEndpoint)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "cyber must NOT trigger failover")
	require.NotNil(t, GetOpsCyberPolicy(c), "cyber mark must be set")
	require.Contains(t, rec.Body.String(), "event: error", "must emit anthropic SSE error event")
	require.Equal(t, 1, strings.Count(rec.Body.String(), "event: error"))
	require.NotContains(t, rec.Body.String(), "event: message_stop")
}

func TestForwardAsAnthropic_StreamTerminalErrorWriteFailureMarksDisconnected(t *testing.T) {
	for _, failure := range []struct {
		name    string
		code    string
		message string
	}{
		{
			name:    "cyber policy",
			code:    "cyber_policy",
			message: "flagged for cyber policy",
		},
		{
			name:    "ordinary terminal failure",
			code:    "server_error",
			message: "failed after partial output",
		},
	} {
		t.Run(failure.name, func(t *testing.T) {
			terminal, err := json.Marshal(map[string]any{
				"type": "response.failed",
				"response": map[string]any{
					"id":     "resp_terminal_write_failure",
					"status": "failed",
					"error": map[string]any{
						"code":    failure.code,
						"message": failure.message,
					},
					"usage": map[string]any{
						"input_tokens":  1,
						"output_tokens": 1,
					},
				},
			})
			require.NoError(t, err)
			upstreamWire := strings.Join([]string{
				`data: {"type":"response.created","response":{"id":"resp_terminal_write_failure","model":"gpt-5.5","status":"in_progress","output":[]}}`,
				"",
				`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"partial"}`,
				"",
				"data: " + string(terminal),
				"",
				"",
			}, "\n")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(upstreamWire)),
			}}
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			requestContext.Writer = &openAIChatFailingWriter{
				ResponseWriter: requestContext.Writer,
				failAfter:      1,
			}
			body := []byte(`{
			  "model": "gpt-5.5",
			  "max_tokens": 1024,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hi"
			    }
			  ],
			  "stream": true
			}`)
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			gateway := &OpenAIGatewayService{httpUpstream: upstream}

			result, err := gateway.ForwardAsAnthropic(context.Background(), requestContext, compatCyberOAuthAccount(), body, "", "gpt-5.5")

			require.Error(t, err)
			require.NotNil(t, result)
			require.True(t, result.ClientDisconnect)
			require.Equal(t, 1, result.Usage.InputTokens)
			require.Equal(t, 1, result.Usage.OutputTokens)
			require.Contains(t, recorder.Body.String(), "partial")
			require.NotContains(t, recorder.Body.String(), "event: message_stop")
			require.Len(t, upstream.requests, 1)
		})
	}
}
