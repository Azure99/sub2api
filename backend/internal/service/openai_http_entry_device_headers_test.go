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

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDeviceHTTPBridgeHeadersAtSocket(t *testing.T) {
	for _, entry := range []struct {
		name string
		path string
		body string
	}{
		{"chat", "/v1/chat/completions", `{"model":"gpt-6-sol","stream":false,"messages":[{"role":"user","content":"hello"}]}`},
		{"messages", "/v1/messages", `{"model":"gpt-6-sol","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"draw a dot","size":"1024x1024","n":1}`},
	} {
		t.Run(entry.name, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-device-header", "gpt-6-sol")
			if entry.name == "images" {
				require.NoError(t, response.Body.Close())
				response.Body = io.NopCloser(strings.NewReader("data: " + `{"type":"response.completed","response":{"id":"resp-image","status":"completed","created_at":1710000000,"usage":{"input_tokens":1,"output_tokens":1},"output":[{"type":"image_generation_call","status":"completed","result":"aW1hZ2U=","output_format":"png","size":"1024x1024"}]}}` + "\n\ndata: [DONE]\n\n"))
			}
			gateway, upstream, received := newDeviceHeaderSocketGateway(t, response)
			rowA := deviceHeaderAccount(101, "11111111-1111-4111-8111-111111111111")
			rowB := deviceHeaderAccount(102, "22222222-2222-4222-8222-222222222222")
			var c *gin.Context
			var firstInstallation string
			for index, account := range []*Account{rowA, rowA, rowB} {
				client := "client-one"
				if index > 0 {
					client = "client-two"
				}
				headers := http.Header{
					"User-Agent":        {client + "/1.0"},
					"Accept-Language":   {"zh-CN,en;q=0.8"},
					"X-Codex-Window-Id": {client + "-window"},
				}
				metadata := map[string]any{
					"session_id": client + "-session", "thread_id": client + "-thread",
					"turn_id": client + "-turn", "window_id": client + "-window",
					"sandbox": map[string]any{"mode": "workspace-write"},
				}
				if index == 0 {
					headers.Set("X-Codex-Installation-Id", "client-flat-installation")
					metadata["installation_id"] = "client-embedded-installation"
					metadata["x-codex-installation-id"] = "client-embedded-alias"
				}
				if index < 2 {
					raw, err := json.Marshal(metadata)
					require.NoError(t, err)
					headers.Set("X-Codex-Turn-Metadata", string(raw))
				}
				var recorder *httptest.ResponseRecorder
				c, recorder = deviceHeaderContext(c, entry.path, entry.body, headers)
				forwardDeviceHeaderEntry(t, gateway, c, account, entry.name, entry.body)
				require.Equal(t, http.StatusOK, recorder.Code)
				wire := receiveDeviceHeaderRequest(t, received)
				require.Equal(t, tlsfingerprint.Codex0170, upstream.lastProfile)
				require.Equal(t, "POST", wire.method)
				require.Equal(t, "chatgpt.com", wire.host)
				require.Equal(t, "/backend-api/codex/responses", wire.path)
				require.Equal(t, "Bearer test-access-token", wire.headers.Get("Authorization"))
				require.Equal(t, "acc-123", wire.headers.Get("ChatGPT-Account-ID"))
				require.Equal(t, CodexCanonicalUserAgent(), wire.headers.Get("User-Agent"))
				require.Empty(t, wire.headers.Get("Accept-Language"))
				require.Equal(t, client+"-window", wire.headers.Get("X-Codex-Window-ID"))
				installation := resolveConvergedInstallationID(account, account.Extra[codexFingerprintSeedExtraKey].(string))
				require.Equal(t, installation, wire.headers.Get("X-Codex-Installation-ID"))
				if index == 0 {
					firstInstallation = installation
				} else if index == 1 {
					require.Equal(t, firstInstallation, installation)
				} else {
					require.NotEqual(t, firstInstallation, installation)
				}
				if index < 2 {
					metadata["installation_id"] = installation
					if index == 0 {
						metadata["x-codex-installation-id"] = installation
					}
					expected, err := json.Marshal(metadata)
					require.NoError(t, err)
					require.JSONEq(t, string(expected), wire.headers.Get("X-Codex-Turn-Metadata"))
				} else {
					require.Empty(t, wire.headers.Get("X-Codex-Turn-Metadata"))
				}
				if entry.name == "messages" {
					require.NotEmpty(t, wire.headers.Get("Originator"))
					require.Equal(t, "responses=experimental", wire.headers.Get("OpenAI-Beta"))
				}
				require.False(t, gjson.GetBytes(wire.body, "client_metadata.installation_id").Exists(), "header projection must not add body installation metadata")
			}

			// Same-row device -> off must behave like a fresh off request, even
			// when the handler still holds that row's previous staged device IDs.
			rowB.Extra[codexFingerprintModeExtraKey] = "off"
			offHeaders := http.Header{"User-Agent": {"client-two/1.0"}, "X-Codex-Installation-Id": {"legacy-client-installation"}}
			c, _ = deviceHeaderContext(c, entry.path, entry.body, offHeaders)
			forwardDeviceHeaderEntry(t, gateway, c, rowB, entry.name, entry.body)
			reused := receiveDeviceHeaderRequest(t, received)
			fresh, _ := deviceHeaderContext(nil, entry.path, entry.body, offHeaders)
			forwardDeviceHeaderEntry(t, gateway, fresh, rowB, entry.name, entry.body)
			baseline := receiveDeviceHeaderRequest(t, received)
			require.Equal(t, baseline.headers.Get("X-Codex-Installation-ID"), reused.headers.Get("X-Codex-Installation-ID"))
			if entry.name == "chat" {
				c, _ = deviceHeaderContext(c, entry.path, entry.body, http.Header{
					"User-Agent": {"client-two/1.0"}, "X-Codex-Installation-Id": {"returning-client-installation"},
				})
				forwardDeviceHeaderEntry(t, gateway, c, rowA, entry.name, entry.body)
				returned := receiveDeviceHeaderRequest(t, received)
				require.Equal(t, firstInstallation, returned.headers.Get("X-Codex-Installation-ID"), "returning to row A must retain its installation identity")
			}
		})
	}
}

func TestDeviceHTTPAgentIdentityKeepsLegacyHeadersAtSocket(t *testing.T) {
	gateway, upstream, received := newDeviceHeaderSocketGateway(t, openAICompatSSECompletedResponse("resp-agent-identity", "gpt-6-sol"))
	account := deviceHeaderAccount(105, "55555555-5555-4555-8555-555555555555")
	key, privateKey := newTestAgentIdentityKey(t)
	account.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
	account.Credentials["agent_runtime_id"] = key.runtimeID
	account.Credentials["agent_private_key"] = privateKey
	account.Credentials["task_id"] = key.taskID
	body := `{"model":"gpt-6-sol","stream":false,"prompt_cache_key":"anthropic-cache-probe","messages":[{"role":"user","content":"hello"}]}`
	metadata := `{"installation_id":"client-embedded-installation","session_id":"native-session","thread_id":"native-thread","turn_id":"native-turn","window_id":"native-window"}`
	c, _ := deviceHeaderContext(nil, "/v1/chat/completions", body, http.Header{
		"User-Agent": {"agent-client/7.0"}, "X-Codex-Installation-Id": {"client-flat-installation"}, "X-Codex-Turn-Metadata": {metadata},
		"Originator": {"client-originator"}, "Openai-Beta": {"responses=experimental"}, "X-Codex-Window-Id": {"native-window"},
	})
	promptCacheKey := gateway.ExtractSessionID(c, []byte(body))
	require.Equal(t, "anthropic-cache-probe", promptCacheKey)
	result, err := gateway.ForwardAsChatCompletions(c.Request.Context(), c, account, []byte(body), promptCacheKey, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	wire := receiveDeviceHeaderRequest(t, received)
	require.Nil(t, upstream.lastProfile, "AgentIdentity must retain the existing sender path")
	require.True(t, strings.HasPrefix(wire.headers.Get("Authorization"), "AgentAssertion "))
	require.Equal(t, "agent-client/7.0", wire.headers.Get("User-Agent"))
	require.Equal(t, "client-flat-installation", wire.headers.Get("X-Codex-Installation-ID"))
	require.JSONEq(t, metadata, wire.headers.Get("X-Codex-Turn-Metadata"))
	require.Equal(t, "native-window", wire.headers.Get("X-Codex-Window-ID"))
	require.Empty(t, wire.headers.Get("Originator"))
	require.Empty(t, wire.headers.Get("OpenAI-Beta"))
	require.Equal(t, "anthropic-cache-probe", gjson.GetBytes(wire.body, "prompt_cache_key").String())
	require.Equal(t, "user", gjson.GetBytes(wire.body, "input.0.role").String())
	require.Equal(t, "hello", gjson.GetBytes(wire.body, "input.0.content").String())
	require.False(t, gjson.GetBytes(wire.body, "messages").Exists())
}

func TestDeviceHTTPChatMarkerHeadersAtSocket(t *testing.T) {
	gateway, _, received := newDeviceHeaderSocketGateway(t, openAICompatSSECompletedResponse("resp-marker", "gpt-6-sol"))
	account := deviceHeaderAccount(103, "33333333-3333-4333-8333-333333333333")
	body := `{"model":"gpt-6-sol","stream":false,"prompt_cache_key":"anthropic-cache-probe","messages":[{"role":"user","content":"hello"}]}`
	metadata := map[string]string{
		"installation_id": "client-embedded-installation", "session_id": "native-session",
		"thread_id": "native-thread", "turn_id": "native-turn", "window_id": "native-window",
	}
	metadataJSON, err := json.Marshal(metadata)
	require.NoError(t, err)
	c, _ := deviceHeaderContext(nil, "/v1/chat/completions", body, http.Header{
		"User-Agent": {"unrelated-client/7.0"}, "Originator": {"client-originator"}, "Openai-Beta": {"responses=experimental"},
		"X-Codex-Installation-Id": {"client-flat-installation"}, "X-Codex-Turn-Metadata": {string(metadataJSON)}, "X-Codex-Window-Id": {"native-window"},
	})
	promptCacheKey := gateway.ExtractSessionID(c, []byte(body))
	require.Equal(t, "anthropic-cache-probe", promptCacheKey)
	result, err := gateway.ForwardAsChatCompletions(c.Request.Context(), c, account, []byte(body), promptCacheKey, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	wire := receiveDeviceHeaderRequest(t, received)
	require.Equal(t, CodexCanonicalUserAgent(), wire.headers.Get("User-Agent"))
	require.Empty(t, wire.headers.Get("Originator"))
	require.Empty(t, wire.headers.Get("OpenAI-Beta"))
	installation := resolveConvergedInstallationID(account, account.Extra[codexFingerprintSeedExtraKey].(string))
	require.Equal(t, installation, wire.headers.Get("X-Codex-Installation-ID"))
	metadata["installation_id"] = installation
	expectedMetadata, err := json.Marshal(metadata)
	require.NoError(t, err)
	require.JSONEq(t, string(expectedMetadata), wire.headers.Get("X-Codex-Turn-Metadata"))
	require.Equal(t, "native-window", wire.headers.Get("X-Codex-Window-ID"))
	require.Equal(t, "anthropic-cache-probe", gjson.GetBytes(wire.body, "prompt_cache_key").String())
	require.Equal(t, "user", gjson.GetBytes(wire.body, "input.0.role").String())
	require.Equal(t, "hello", gjson.GetBytes(wire.body, "input.0.content").String())
	require.False(t, gjson.GetBytes(wire.body, "messages").Exists())
}

func TestDeviceHTTPCountTokenHeadersAtSocket(t *testing.T) {
	for _, entry := range []struct {
		path string
		body string
	}{
		{"/v1/responses/input_tokens", `{"model":"gpt-6-sol","input":"hello","client_metadata":{"installation_id":"body-installation","session_id":"native-session"}}`},
		{"/v1/messages/count_tokens", `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hello"}]}`},
	} {
		t.Run(entry.path, func(t *testing.T) {
			response := encodingHTTP(http.StatusOK, `{"object":"response.input_tokens","input_tokens":42}`)
			gateway, upstream, received := newDeviceHeaderSocketGateway(t, response)
			account := deviceHeaderAccount(104, "44444444-4444-4444-8444-444444444444")
			for _, userAgent := range []string{"unrelated-client/7.0", ""} {
				c, recorder := deviceHeaderContext(nil, entry.path, entry.body, http.Header{
					"User-Agent": {userAgent}, "Accept-Language": {"fr-FR,en;q=0.7"},
					"X-Codex-Installation-Id": {"client-installation"}, "X-Codex-Turn-Metadata": {`{"installation_id":"client-installation"}`},
				})
				if userAgent == "" {
					c.Request.Header.Del("User-Agent")
				}
				var err error
				if entry.path == "/v1/responses/input_tokens" {
					err = gateway.ForwardResponsesInputTokens(context.Background(), c, account, []byte(entry.body))
				} else {
					err = gateway.ForwardCountTokensAsAnthropic(context.Background(), c, account, []byte(entry.body), "")
				}
				require.NoError(t, err)
				require.Equal(t, int64(42), gjson.Get(recorder.Body.String(), "input_tokens").Int())
				wire := receiveDeviceHeaderRequest(t, received)
				require.Equal(t, tlsfingerprint.Codex0170, upstream.lastProfile)
				require.Equal(t, "api.openai.com", wire.host)
				require.Equal(t, "/v1/responses/input_tokens", wire.path)
				require.Equal(t, "Bearer test-access-token", wire.headers.Get("Authorization"))
				require.Equal(t, CodexCanonicalUserAgent(), wire.headers.Get("User-Agent"))
				require.Empty(t, wire.headers.Get("Accept-Language"))
				for _, header := range []string{"Originator", "Version", "ChatGPT-Account-ID", "OpenAI-Beta", "X-Codex-Installation-ID", "X-Codex-Turn-Metadata", "Content-Encoding"} {
					require.Empty(t, wire.headers.Get(header), header)
				}
				if entry.path == "/v1/responses/input_tokens" {
					require.JSONEq(t, entry.body, string(wire.body))
				} else {
					require.True(t, bytes.Contains(wire.body, []byte("hello")))
					require.False(t, gjson.GetBytes(wire.body, "client_metadata").Exists())
				}
			}
		})
	}
}
