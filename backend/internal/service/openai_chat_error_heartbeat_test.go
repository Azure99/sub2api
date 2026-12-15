package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestChatCompletionsHTTPErrorAfterQueueHeartbeat(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		errorType string
		message   string
		cyberCode string
	}{
		{
			name:      "invalid request",
			status:    http.StatusBadRequest,
			errorType: "invalid_request_error",
			message:   "invalid \"tool\"\nselect another tool",
		},
		{
			name:      "not found",
			status:    http.StatusNotFound,
			errorType: "not_found_error",
			message:   "requested endpoint was not found",
		},
		{
			name:      "HTTP cyber rejection",
			status:    http.StatusBadRequest,
			errorType: "invalid_request_error",
			message:   "flagged for cyber policy",
			cyberCode: "cyber_policy",
		},
	}
	for _, test := range tests {
		for _, queued := range []bool{false, true} {
			name := test.name + "/before heartbeat"
			if queued {
				name = test.name + "/after heartbeat"
			}
			t.Run(name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				ginContext, _ := gin.CreateTestContext(recorder)
				ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				const heartbeat = ": queued\n\n"
				if queued {
					ginContext.Header("Content-Type", "text/event-stream; charset=utf-8")
					_, err := io.WriteString(ginContext.Writer, heartbeat)
					require.NoError(t, err)
					ginContext.Writer.Flush()
				}
				upstreamError := gin.H{"message": test.message}
				if test.cyberCode != "" {
					upstreamError["code"] = test.cyberCode
				}
				upstreamBody, err := json.Marshal(gin.H{"error": upstreamError})
				require.NoError(t, err)
				response := &http.Response{
					StatusCode: test.status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(string(upstreamBody))),
				}
				gateway := &OpenAIGatewayService{cfg: &config.Config{}}
				account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

				_, err = gateway.handleChatCompletionsErrorResponse(response, ginContext, account)

				require.Error(t, err)
				require.True(t, IsResponseCommitted(ginContext))
				payload := recorder.Body.String()
				if queued {
					require.Equal(t, http.StatusOK, recorder.Code)
					require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
					require.True(t, strings.HasPrefix(payload, heartbeat), "body: %q", payload)
					require.True(t, strings.HasSuffix(payload, "\n\n"), "SSE error frame must be complete: %q", payload)
					frames := strings.Split(strings.TrimSuffix(strings.TrimPrefix(payload, heartbeat), "\n\n"), "\n\n")
					require.Len(t, frames, 1)
					require.True(t, strings.HasPrefix(frames[0], "data:"), "error must be a Chat SSE data frame: %q", frames[0])
					payload = strings.TrimSpace(strings.TrimPrefix(frames[0], "data:"))
				} else {
					require.Equal(t, test.status, recorder.Code)
					require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
				}
				var result map[string]map[string]string
				require.NoError(t, json.Unmarshal([]byte(payload), &result))
				require.Equal(t, map[string]string{"type": test.errorType, "message": test.message}, result["error"])
				require.NotContains(t, recorder.Body.String(), "[DONE]")
			})
		}
	}
}

func TestForwardAsChatCompletionsLocalErrorsRespectQueueHeartbeat(t *testing.T) {
	for _, failure := range []struct {
		name             string
		body             string
		codexClientsOnly bool
		statusCode       int
		errorType        string
		message          string
		returnedError    string
	}{
		{
			name: "client family denied",
			body: `{
			  "model": "gpt-5.4",
			  "stream": true,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ]
			}`,
			codexClientsOnly: true,
			statusCode:       http.StatusForbidden,
			errorType:        "forbidden_error",
			message:          "This account only allows Codex official clients",
			returnedError:    "codex_cli_only restriction: only codex official clients are allowed",
		},
		{
			name: "tool names collide",
			body: `{
			  "model": "gpt-5.4",
			  "stream": true,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "tools": [
			    {
			      "type": "function",
			      "function": {
			        "name": "python"
			      }
			    },
			    {
			      "type": "function",
			      "function": {
			        "name": "python__sub2api"
			      }
			    }
			  ]
			}`,
			codexClientsOnly: false,
			statusCode:       http.StatusBadRequest,
			errorType:        "invalid_request_error",
			message:          `tool names "python" and "python__sub2api" both normalize to "python__sub2api"`,
			returnedError:    `tool names "python" and "python__sub2api" both normalize to "python__sub2api"`,
		},
	} {
		for _, responseState := range []struct {
			name      string
			heartbeat string
		}{
			{
				name:      "before heartbeat",
				heartbeat: "",
			},
			{
				name:      "after heartbeat",
				heartbeat: ": queued\n\n",
			},
		} {
			t.Run(failure.name+"/"+responseState.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				ginContext, _ := gin.CreateTestContext(recorder)
				ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(failure.body))
				ginContext.Request.Header.Set("User-Agent", "unlisted-app-server/0.177.4")
				if responseState.heartbeat != "" {
					ginContext.Header("Content-Type", "text/event-stream; charset=utf-8")
					_, err := io.WriteString(ginContext.Writer, responseState.heartbeat)
					require.NoError(t, err)
					ginContext.Writer.Flush()
				}
				account := &Account{
					ID:       1,
					Platform: PlatformOpenAI,
					Type:     AccountTypeOAuth,
					Extra: map[string]any{
						"codex_cli_only": failure.codexClientsOnly,
					},
				}
				upstream := &httpUpstreamRecorder{err: errors.New("unexpected upstream request")}
				gateway := &OpenAIGatewayService{
					cfg:          &config.Config{},
					httpUpstream: upstream,
				}

				result, err := gateway.ForwardAsChatCompletions(context.Background(), ginContext, account, []byte(failure.body), "", "")

				require.EqualError(t, err, failure.returnedError)
				require.Nil(t, result)
				require.Empty(t, upstream.requests)
				require.True(t, IsResponseCommitted(ginContext))
				payload := recorder.Body.String()
				if responseState.heartbeat != "" {
					require.Equal(t, http.StatusOK, recorder.Code)
					require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
					require.True(t, strings.HasPrefix(payload, responseState.heartbeat), "body: %q", payload)
					require.True(t, strings.HasSuffix(payload, "\n\n"), "SSE error frame must be complete: %q", payload)
					frames := strings.Split(strings.TrimSuffix(strings.TrimPrefix(payload, responseState.heartbeat), "\n\n"), "\n\n")
					require.Len(t, frames, 1)
					require.True(t, strings.HasPrefix(frames[0], "data:"), "error must be a Chat SSE data frame: %q", frames[0])
					payload = strings.TrimSpace(strings.TrimPrefix(frames[0], "data:"))
				} else {
					require.Equal(t, failure.statusCode, recorder.Code)
					require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
				}
				var errorResponse map[string]map[string]string
				require.NoError(t, json.Unmarshal([]byte(payload), &errorResponse))
				require.Equal(t, map[string]string{
					"type":    failure.errorType,
					"message": failure.message,
				}, errorResponse["error"])
				require.NotContains(t, recorder.Body.String(), "[DONE]")
			})
		}
	}
}

func TestNativeHTTPDeterministic400PreservesMetadataAfterQueueHeartbeat(t *testing.T) {
	ginContext, recorder := newOpenAIUpstreamErrorTestContext(t)
	const heartbeat = ": queued\n\n"
	ginContext.Header("Content-Type", "text/event-stream; charset=utf-8")
	_, err := io.WriteString(ginContext.Writer, heartbeat)
	require.NoError(t, err)
	ginContext.Writer.Flush()
	gateway := &OpenAIGatewayService{cfg: &config.Config{}}

	result, err := gateway.handleErrorResponse(
		context.Background(),
		newOpenAIUpstreamErrorResponse(http.StatusBadRequest, openAIInvalidFunctionParametersBody),
		ginContext,
		newOpenAIUpstreamErrorTestAccount(),
		nil,
	)

	require.Error(t, err)
	require.Nil(t, result)
	require.True(t, IsResponseCommitted(ginContext))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
	payload := recorder.Body.String()
	require.True(t, strings.HasPrefix(payload, heartbeat), "body: %q", payload)
	require.True(t, strings.HasSuffix(payload, "\n\n"), "SSE error frame must be complete: %q", payload)
	frames := strings.Split(strings.TrimSuffix(strings.TrimPrefix(payload, heartbeat), "\n\n"), "\n\n")
	require.Len(t, frames, 1)
	require.True(t, strings.HasPrefix(frames[0], "event: response.failed\ndata:"), "body: %q", frames[0])
	errorJSON := strings.TrimSpace(strings.TrimPrefix(frames[0], "event: response.failed\ndata:"))
	var response struct {
		Type     string `json:"type"`
		Response struct {
			Status string            `json:"status"`
			Error  map[string]string `json:"error"`
		} `json:"response"`
	}
	require.NoError(t, json.Unmarshal([]byte(errorJSON), &response))
	require.Equal(t, "response.failed", response.Type)
	require.Equal(t, "failed", response.Response.Status)
	var upstreamResponse map[string]map[string]string
	require.NoError(t, json.Unmarshal([]byte(openAIInvalidFunctionParametersBody), &upstreamResponse))
	require.Equal(t, upstreamResponse["error"], response.Response.Error)
	require.NotContains(t, recorder.Body.String(), "[DONE]")
}
