//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestForwardNativeCustomOutputIDUsesEffectiveDeviceCredentials(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		agentIdentity, shadow bool
	}{
		{name: "OAuth device"},
		{name: "AgentIdentity device", agentIdentity: true},
		{name: "OAuth shadow device", shadow: true},
		{name: "AgentIdentity shadow device", agentIdentity: true, shadow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, repo := newNativeCustomOutputAccount(t, tc.agentIdentity, tc.shadow)
			upstream := &httpUpstreamRecorder{resp: encodingHTTP(http.StatusOK, `{"id":"resp_scope","usage":{"input_tokens":1,"output_tokens":1}}`)}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			body := []byte(`{"model":"gpt-5.5","stream":false,"reasoning":{"effort":"minimal"},"input":[
    {"type":"reasoning","id":"rs_scope","encrypted_content":"scope-replay","summary":[]},
    {"type":"custom_tool_call","id":"ctc_patch","call_id":"call_patch","name":"apply_patch","input":"patch"},
    {"type":"custom_tool_call_output","id":"ctco_native","call_id":"call_patch","output":"done"},
    {"type":"function_call_output","name":"send_message_to_thread","namespace":"codex_app","output":"delegation"}
   ]}`)
			_, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			forwarded := upstream.lastBody
			if tc.agentIdentity {
				require.Empty(t, upstream.lastReq.Header.Get("Content-Encoding"))
				require.Contains(t, upstream.lastReq.Header.Get("Authorization"), "AgentAssertion ")
			} else {
				require.Equal(t, "zstd", upstream.lastReq.Header.Get("Content-Encoding"))
				decoder, err := zstd.NewReader(nil)
				require.NoError(t, err)
				defer decoder.Close()
				forwarded, err = decoder.DecodeAll(forwarded, nil)
				require.NoError(t, err)
				require.Equal(t, "Bearer synthetic-access-token", upstream.lastReq.Header.Get("Authorization"))
			}
			output := gjson.GetBytes(forwarded, `input.#(type=="custom_tool_call_output")`)
			require.Equal(t, !tc.agentIdentity, output.Get("id").Exists(), "only the actual device transport receives the new ctco allowance")
			if !tc.agentIdentity {
				require.Equal(t, "ctco_native", output.Get("id").String())
			}
			require.Equal(t, "call_patch", output.Get("call_id").String())
			require.Equal(t, "done", output.Get("output").String())
			require.Equal(t, "scope-replay", gjson.GetBytes(forwarded, `input.#(type=="reasoning").encrypted_content`).String())
			require.Equal(t, "rs_scope", gjson.GetBytes(forwarded, `input.#(type=="reasoning").id`).String())
			require.Equal(t, "minimal", gjson.GetBytes(forwarded, "reasoning.effort").String())
			require.Equal(t, "codex_app", gjson.GetBytes(forwarded, `input.#(name=="send_message_to_thread").namespace`).String())
		})
	}
}

func newNativeCustomOutputAccount(t *testing.T, agentIdentity, shadow bool) (*Account, *sparkShadowRepoStub) {
	t.Helper()
	ctx := context.Background()
	repo := newSparkShadowRepoStub()
	admin := &adminServiceImpl{accountRepo: repo}
	credentials := map[string]any{
		"access_token":       "synthetic-access-token",
		"chatgpt_account_id": "scope-owner",
		"chatgpt_user_id":    "scope-user",
	}
	if agentIdentity {
		key, privateKey := newTestAgentIdentityKey(t)
		credentials = map[string]any{
			"auth_mode":          OpenAIAuthModeAgentIdentity,
			"agent_runtime_id":   key.runtimeID,
			"agent_private_key":  privateKey,
			"task_id":            key.taskID,
			"chatgpt_account_id": "scope-owner",
			"chatgpt_user_id":    "scope-user",
		}
	}
	account, err := admin.CreateAccount(ctx, &CreateAccountInput{
		Name: "scope-parent", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: credentials, Concurrency: 1, SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	account, err = admin.UpdateAccount(ctx, account.ID, &UpdateAccountInput{
		Extra: map[string]any{codexFingerprintModeExtraKey: "device"},
	})
	require.NoError(t, err)
	require.Equal(t, codexFingerprintDevice, account.GetCodexFingerprintMode())
	if shadow {
		account, err = admin.CreateShadow(ctx, account.ID, ShadowOptions{Name: "scope-shadow", Concurrency: 1})
		require.NoError(t, err)
		account, err = admin.UpdateAccount(ctx, account.ID, &UpdateAccountInput{
			Extra: map[string]any{codexFingerprintModeExtraKey: "device"},
		})
		require.NoError(t, err)
		require.Equal(t, codexFingerprintDevice, account.GetCodexFingerprintMode())
		parent, err := repo.GetByID(ctx, *account.ParentAccountID)
		require.NoError(t, err)
		require.Equal(t, codexFingerprintDevice, parent.GetCodexFingerprintMode(), "supported shadow configuration requires both rows to use device mode")
	}
	return account, repo
}

func TestNativeDeviceToolInputSchemaUsesExistingStrictAccountScope(t *testing.T) {
	const schema = `{"anyOf":[{"type":"object"},{"type":"object","properties":{"value":{"type":"string"}}}]}`
	for _, tc := range []struct {
		name                  string
		agentIdentity, shadow bool
		personalAccessToken   bool
	}{
		{name: "OAuth"},
		{name: "PAT", personalAccessToken: true},
		{name: "AgentIdentity", agentIdentity: true},
		{name: "OAuth shadow", shadow: true},
		{name: "AgentIdentity shadow", agentIdentity: true, shadow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, repo := newNativeCustomOutputAccount(t, tc.agentIdentity, tc.shadow)
			if tc.personalAccessToken {
				account.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			}
			upstream := &httpUpstreamRecorder{resp: encodingHTTP(http.StatusOK, `{"id":"resp_schema_scope","usage":{"input_tokens":1,"output_tokens":1}}`)}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-6-sol","stream":false,"tools":[{"type":"function","name":"schema_probe","parameters":` + schema + `}],"input":[{"role":"user","content":"continue"}]}`)
			_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), account, body)
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			forwarded := upstream.lastBody
			if upstream.lastReq.Header.Get("Content-Encoding") == "zstd" {
				decoder, err := zstd.NewReader(nil)
				require.NoError(t, err)
				defer decoder.Close()
				forwarded, err = decoder.DecodeAll(forwarded, nil)
				require.NoError(t, err)
			}
			require.JSONEq(t, schema, gjson.GetBytes(forwarded, "tools.0.parameters").Raw)
		})
	}
}
