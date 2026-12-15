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
	"github.com/tidwall/gjson"
)

func TestCompatResponsesAdditionalToolsKeepExactFunctionChoice(t *testing.T) {
	for _, selectedName := range []string{"lookup", "Lookup", "missing"} {
		t.Run(selectedName, func(t *testing.T) {
			requestBody := map[string]any{
				"model":  "gpt-6.3-astra",
				"stream": false,
				"tools": []any{map[string]any{
					"type":       "function",
					"name":       "other",
					"parameters": map[string]any{"type": "object"},
				}},
				"input": []any{
					map[string]any{
						"type": "additional_tools",
						"role": "developer",
						"tools": []any{map[string]any{
							"type":       "function",
							"name":       "lookup",
							"parameters": map[string]any{"type": "object"},
						}},
					},
					map[string]any{
						"role":    "user",
						"content": "hello",
					},
				},
				"tool_choice": map[string]any{
					"type": "function",
					"name": selectedName,
				},
			}
			body, err := json.Marshal(requestBody)
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(bufferedItemsSSE(
					`{"type":"response.completed","response":{"id":"resp_choice","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
				))),
			}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{
				ID:          601,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Concurrency: 1,
				Credentials: map[string]any{
					"access_token":       "additional-tool-fixture",
					"chatgpt_account_id": "workspace",
				},
			}

			_, err = gateway.Forward(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			if selectedName == "lookup" {
				require.JSONEq(t, `{"type":"function","name":"lookup"}`, gjson.GetBytes(upstream.lastBody, "tool_choice").Raw)
				return
			}
			require.Equal(t, "auto", gjson.GetBytes(upstream.lastBody, "tool_choice").String())
		})
	}
}
