package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func nativeDevicePreferenceContext(t *testing.T, native bool) *gin.Context {
	t.Helper()
	c, _ := newTurnStateTestContext(t, 7, "native-preferences")
	if native {
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
	} else {
		c.Request.Header.Set("User-Agent", "compat-client/1.0")
	}
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	return c
}

func nativeDevicePreferenceAccount() *Account {
	account := newTestOAuthAccount(91, map[string]any{codexFingerprintModeExtraKey: "device"})
	account.Credentials = map[string]any{"access_token": "synthetic-token", "chatgpt_account_id": "workspace-A", "chatgpt_user_id": "owner-A"}
	return account
}

func TestNativeDeviceReasoningRetainsContentAndCipherID(t *testing.T) {
	for _, native := range []bool{true, false} {
		for _, content := range []string{`[{"type":"reasoning_text","text":"visible reasoning"}]`, `null`} {
			for _, cipher := range []string{"cipher", ""} {
				t.Run(fmt.Sprintf("native=%v/content=%s/cipher=%s", native, content, cipher), func(t *testing.T) {
					upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
						return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
					}}
					svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
					account := nativeDevicePreferenceAccount()
					body := []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"reasoning","id":"rs_replay","summary":[],"encrypted_content":%q,"content":%s},{"type":"message","role":"user","content":"continue"}]}`, cipher, content))
					_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, native), account, body)
					require.NoError(t, err)
					require.Len(t, upstream.raw, 1)
					item := gjson.GetBytes(upstream.raw[0], "input.0")
					require.Equal(t, native && cipher != "", item.Get("id").Exists())
					require.Equal(t, cipher, item.Get("encrypted_content").String())
					if native || content == "null" {
						require.JSONEq(t, content, item.Get("content").Raw)
					} else {
						require.False(t, item.Get("content").Exists())
					}
				})
			}
		}
	}
}

// Synthetic errors verify the selected failure contract, not a claim about
// whether normal OpenAI-produced reasoning triggers either rejection.
func TestNativeDeviceReasoningContentRejectionDoesNotRetry(t *testing.T) {
	for _, tc := range []struct{ name, content, rejection string }{
		{"array", `[{"type":"reasoning_text","text":"visible reasoning"}]`, `{"error":{"code":"array_above_max_length","message":"Invalid 'input[0].content': array too long. Expected an array with maximum length 0, but got an array with length 1 instead.","param":"input[0].content"}}`},
		{"null", `null`, `{"error":{"code":"invalid_type","message":"Invalid type for 'input[0].content': expected one of a string or a list of input items, but got null instead.","param":"input[0].content"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
				return encodingHTTP(http.StatusBadRequest, tc.rejection), nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := nativeDevicePreferenceAccount()
			body := []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"reasoning","id":"rs_replay","summary":[],"encrypted_content":"cipher","content":%s},{"role":"user","content":"continue"}]}`, tc.content))
			_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), account, body)
			require.Error(t, err)
			require.Len(t, upstream.raw, 1)
			require.JSONEq(t, tc.content, gjson.GetBytes(upstream.raw[0], "input.0.content").Raw)
		})
	}
}

func TestNativeDeviceReasoningKeepsUnrelatedFieldRepair(t *testing.T) {
	upstream := &encodingContractUpstream{t: t, reply: func(call int) (*http.Response, error) {
		if call == 1 {
			return encodingHTTP(http.StatusBadRequest, `{"error":{"code":"unknown_parameter","message":"Unknown parameter: 'input[0].status'.","param":"input[0].status"}}`), nil
		}
		return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := nativeDevicePreferenceAccount()
	body := []byte(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"reasoning","status":"completed","summary":[],"content":null},{"role":"user","content":"continue"}]}`)
	_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), account, body)
	require.NoError(t, err)
	require.Len(t, upstream.raw, 2)
	require.False(t, gjson.GetBytes(upstream.raw[1], "input.0.status").Exists())
	require.Equal(t, "null", gjson.GetBytes(upstream.raw[1], "input.0.content").Raw)
}

func TestNativeDeviceReasoningD2ClearsCipherAndIDTogether(t *testing.T) {
	for _, rejection := range []string{"http", "sse"} {
		t.Run(rejection, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(call int) (*http.Response, error) {
				if call == 1 {
					const failure = `{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}`
					if rejection == "http" {
						return encodingHTTP(http.StatusBadRequest, `{"error":`+failure+`}`), nil
					}
					response := encodingHTTP(http.StatusOK, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":"+failure+"}}\n\n")
					response.Header.Set("Content-Type", "text/event-stream")
					return response, nil
				}
				if rejection == "sse" {
					response := encodingHTTP(http.StatusOK, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n")
					response.Header.Set("Content-Type", "text/event-stream")
					return response, nil
				}
				return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := nativeDevicePreferenceAccount()
			const content = `[{"type":"reasoning_text","text":"retained reasoning"}]`
			body := []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":%v,"input":[
                {"type":"reasoning","id":"rs_replay","summary":[],"encrypted_content":"cipher","content":%s},
                {"type":"custom_tool_call","id":"ctc_patch","call_id":"call_patch","name":"apply_patch","input":"patch"},
                {"type":"custom_tool_call_output","id":"ctco_native","call_id":"call_patch","output":"done"},
                {"role":"user","content":"continue"}
            ]}`, rejection == "sse", content))
			_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), account, body)
			require.NoError(t, err)
			require.Len(t, upstream.raw, 2)
			require.Equal(t, "rs_replay", gjson.GetBytes(upstream.raw[0], "input.0.id").String())
			require.Equal(t, "cipher", gjson.GetBytes(upstream.raw[0], "input.0.encrypted_content").String())
			_, err = svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), account, body)
			require.NoError(t, err)
			require.Len(t, upstream.raw, 3)
			for _, sent := range upstream.raw {
				output := gjson.GetBytes(sent, `input.#(type=="custom_tool_call_output")`)
				require.Equal(t, "ctco_native", output.Get("id").String())
				require.Equal(t, "call_patch", output.Get("call_id").String())
				require.Equal(t, "done", output.Get("output").String())
			}
			for _, sent := range upstream.raw[1:] {
				require.False(t, gjson.GetBytes(sent, "input.0.id").Exists())
				require.False(t, gjson.GetBytes(sent, "input.0.encrypted_content").Exists())
				require.JSONEq(t, content, gjson.GetBytes(sent, "input.0.content").Raw)
			}
		})
	}
}
