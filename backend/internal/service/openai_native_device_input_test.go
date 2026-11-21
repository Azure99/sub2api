package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestScopeNativeDeviceInput(t *testing.T) {
	for _, tc := range []struct {
		name, accountType, mode, ua, path string
		want                              bool
	}{
		{"native device", AccountTypeOAuth, "device", "codex_cli_rs/0.170.0", "/v1/responses", true},
		{"native off", AccountTypeOAuth, "off", "codex_cli_rs/0.170.0", "/v1/responses", false},
		{"native session", AccountTypeOAuth, "session", "codex_cli_rs/0.170.0", "/v1/responses", false},
		{"compat device", AccountTypeOAuth, "device", "scope-client/1.0", "/v1/responses", false},
		{"apikey", AccountTypeAPIKey, "device", "codex_cli_rs/0.170.0", "/v1/responses", false},
		{"setup token", AccountTypeSetupToken, "device", "codex_cli_rs/0.170.0", "/v1/responses", false},
		{"legacy compact", AccountTypeOAuth, "device", "codex_cli_rs/0.170.0", "/v1/responses/compact", false},
		{"messages bridge", AccountTypeOAuth, "device", "codex_cli_rs/0.170.0", "/v1/messages", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", tc.path, nil)
			c.Request.Header.Set("User-Agent", tc.ua)
			account := &Account{Platform: PlatformOpenAI, Type: tc.accountType, Extra: map[string]any{"codex_fingerprint_mode": tc.mode}}
			require.Equal(t, tc.want, PreserveOpenAINativeDeviceInput(c, account))
		})
	}
}

func TestScopeNamedOutputValidationDoesNotRelaxUnrelatedOutputs(t *testing.T) {
	body := []byte(`{"input":[{"type":"function_call_output","name":"untrusted_context","output":"context"}]}`)
	require.True(t, ValidateFunctionCallOutputContextBytes(body).HasFunctionCallOutputMissingCallID)
	require.False(t, ValidateFunctionCallOutputContextBytesWithNativeInput(body, true).HasFunctionCallOutput)
	malformed := []byte(`{"input":[{"type":"function_call_output","name":42,"output":"invalid name type"}]}`)
	require.True(t, ValidateFunctionCallOutputContextBytesWithNativeInput(malformed, true).HasFunctionCallOutputMissingCallID)
	mixed := []byte(`{"input":[{"type":"function_call_output","name":"untrusted_context","output":"context"},{"type":"function_call_output","output":"missing call and name"}]}`)
	require.True(t, ValidateFunctionCallOutputContextBytesWithNativeInput(mixed, true).HasFunctionCallOutputMissingCallID)
}

func TestForwardPreservesNativeNamedOutputOnlyOutsidePassthrough(t *testing.T) {
	for _, tc := range []struct {
		name, passthroughFlag string
		preserveNamespace     bool
	}{
		{name: "ordinary device HTTP", preserveNamespace: true},
		{name: "passthrough", passthroughFlag: "openai_passthrough"},
		{name: "legacy passthrough flag", passthroughFlag: "openai_oauth_passthrough"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
				return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}
			extra := map[string]any{codexFingerprintModeExtraKey: "device"}
			if tc.passthroughFlag != "" {
				extra[tc.passthroughFlag] = true
			}
			account := newTestOAuthAccount(91, extra)
			account.Credentials = map[string]any{"access_token": "synthetic-at", "chatgpt_account_id": "owner-A", "chatgpt_user_id": "user-A"}
			c, _ := newTurnStateTestContext(t, 7, "named-output-session")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			_, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"function_call_output","name":"send_message_to_thread","namespace":"codex_app","output":"delegation"}]}`))
			require.NoError(t, err)
			require.Len(t, upstream.raw, 1)
			require.Equal(t, tc.preserveNamespace, gjson.GetBytes(upstream.raw[0], "input.0.namespace").Exists(), "native namespace preservation belongs to ordinary device HTTP")
		})
	}
}

func TestForwardLocalValidationAfterHeartbeatUsesSSEFailure(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
	c.Request.Header.Set(responsesLiteHeader, "true")
	stop := startOpenAISSEKeepalive(c, time.Hour)
	defer stop()
	value, ok := c.Get(openAICompactSSEKeepaliveKey)
	require.True(t, ok)
	require.True(t, value.(*openAICompactSSEKeepalive).beat())
	account := &Account{ID: 31, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Extra: map[string]any{"codex_fingerprint_mode": "device"}}
	_, err := (&OpenAIGatewayService{}).Forward(context.Background(), c, account,
		[]byte(`{"model":"gpt-6-sol","stream":true,"parallel_tool_calls":"bad","input":[{"type":"compaction_trigger"}]}`))
	require.Error(t, err)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
	body := recorder.Body.String()
	require.Contains(t, body, "event: response.failed\n")
	_, data, ok := strings.Cut(body, "data: ")
	require.True(t, ok)
	payload := gjson.Parse(strings.TrimSpace(data))
	require.Equal(t, "failed", payload.Get("response.status").String())
	require.Equal(t, "invalid_request_error", payload.Get("response.error.type").String())
	require.Equal(t, "parallel_tool_calls", payload.Get("response.error.param").String())
	require.NotEmpty(t, payload.Get("response.error.message").String())
}
