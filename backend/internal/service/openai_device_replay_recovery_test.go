package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDeviceReplayRecoveryPreservesPlaintextAndOpaqueFields(t *testing.T) {
	input := []byte(`{"input":[
		{"type":"message","encrypted_content":"message-replay","content":[{"type":"output_text","text":"keep message"}]},
		{"type":"function_call","encrypted_content":"function-replay","arguments":"{}","encrypted_function_args":["opaque-arguments"]},
		{"type":"custom_tool_call","encrypted_content":"custom-replay","input":"keep input"},
		{"type":"context_compaction","encrypted_content":"checkpoint","content":"history"},
		{"type":"message","encrypted_content":"opaque-message","content":[{"type":"image","image_url":"image"}]},
		{"type":"task","encrypted_content":"opaque-task","task":{"encrypted_content":"nested"}}
	]}`)
	var body map[string]any
	require.NoError(t, json.Unmarshal(input, &body))
	count, err := stripOpenAIDeviceReplayItems(body, nil, false)
	require.NoError(t, err)
	require.Equal(t, 4, count)
	next, err := json.Marshal(body)
	require.NoError(t, err)
	require.Len(t, gjson.GetBytes(next, "input").Array(), 5)
	for i := 0; i < 3; i++ {
		require.False(t, gjson.GetBytes(next, "input").Array()[i].Get("encrypted_content").Exists())
	}
	require.Equal(t, "keep message", gjson.GetBytes(next, "input.0.content.0.text").String())
	require.Equal(t, "{}", gjson.GetBytes(next, "input.1.arguments").String())
	require.JSONEq(t, `["opaque-arguments"]`, gjson.GetBytes(next, "input.1.encrypted_function_args").Raw)
	require.Equal(t, "keep input", gjson.GetBytes(next, "input.2.input").String())
	require.Equal(t, "opaque-message", gjson.GetBytes(next, "input.3.encrypted_content").String())
	require.Equal(t, "opaque-task", gjson.GetBytes(next, "input.4.encrypted_content").String())
	require.Equal(t, "nested", gjson.GetBytes(next, "input.4.task.encrypted_content").String())
}

func TestDeviceHTTPReplayRecoveryIsBoundedAndOwnerScoped(t *testing.T) {
	for _, rejection := range []string{"http", "sse", "generic"} {
		t.Run(rejection, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t}
			upstream.reply = func(call int) (*http.Response, error) {
				if call > 1 {
					return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
				}
				switch rejection {
				case "http":
					return encodingHTTP(http.StatusBadRequest, `{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`), nil
				case "sse":
					response := encodingHTTP(http.StatusOK, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_error\",\"status\":\"failed\",\"error\":{\"type\":\"invalid_request_error\",\"code\":\"invalid_encrypted_content\",\"message\":\"The encrypted content could not be verified.\"}}}\n\n")
					response.Header.Set("Content-Type", "text/event-stream")
					return response, nil
				default:
					return encodingHTTP(http.StatusBadRequest, `{"detail":"Bad Request"}`), nil
				}
			}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := newTestOAuthAccount(41, map[string]any{codexFingerprintModeExtraKey: "device"})
			account.Credentials = map[string]any{"access_token": "synthetic-token", "chatgpt_account_id": "workspace-A", "chatgpt_user_id": "user-A"}
			body := []byte(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"message","role":"assistant","encrypted_content":"rejected-replay","content":[{"type":"output_text","text":"keep text"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)
			forward := func() error {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
				c.Request.Header.Set("session-id", "one-session")
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				_, err := svc.Forward(context.Background(), c, account, body)
				return err
			}
			if rejection == "generic" {
				require.Error(t, forward())
				require.Len(t, upstream.raw, 1)
				return
			}
			require.NoError(t, forward())
			require.Len(t, upstream.raw, 2)
			require.Equal(t, "rejected-replay", gjson.GetBytes(upstream.raw[0], "input.0.encrypted_content").String())
			require.False(t, gjson.GetBytes(upstream.raw[1], "input.0.encrypted_content").Exists())
			require.Equal(t, "keep text", gjson.GetBytes(upstream.raw[1], "input.0.content.0.text").String())
			require.NoError(t, forward())
			require.Len(t, upstream.raw, 3)
			require.False(t, gjson.GetBytes(upstream.raw[2], "input.0.encrypted_content").Exists(), "subsequent requests preclear the specifically rejected replay")
			account.Credentials["access_token"] = "rotated-token"
			require.NoError(t, forward())
			require.False(t, gjson.GetBytes(upstream.raw[3], "input.0.encrypted_content").Exists(), "rotation retains stable owner lineage")
			account.Credentials["chatgpt_user_id"] = "user-B"
			require.NoError(t, forward())
			require.Equal(t, "rejected-replay", gjson.GetBytes(upstream.raw[4], "input.0.encrypted_content").String(), "reauthorization cannot inherit another owner's invalid history")
		})
	}
}
