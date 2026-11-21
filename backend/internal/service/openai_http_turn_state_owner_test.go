//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeviceMessagesTurnStateOwnerAtSocket(t *testing.T) {
	for _, scenario := range []string{"same_owner_token_rotation", "new_owner", "unknown_owner"} {
		t.Run(scenario, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-owner", "gpt-5.4")
			response.Header.Set("x-codex-turn-state", "owner-A-state")
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			account := deviceHeaderAccount(501, "11111111-1111-4111-8111-111111111111")
			account.Credentials["chatgpt_account_id"] = "workspace-A"
			account.Credentials["chatgpt_user_id"] = "user-A"
			body := `{"model":"gpt-5.4","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`
			forward := func() deviceHeaderWireRequest {
				c, _ := deviceHeaderContext(nil, "/v1/messages", body, http.Header{"User-Agent": {"bridge-client/1.0"}})
				result, err := gateway.ForwardAsAnthropic(context.Background(), c, account, []byte(body), "owner-cache-key", "gpt-5.4")
				require.NoError(t, err)
				require.NotNil(t, result)
				return receiveDeviceHeaderRequest(t, received)
			}
			require.Empty(t, forward().headers.Get("x-codex-turn-state"))
			account.Credentials["access_token"] = "rotated-synthetic-token"
			if scenario == "new_owner" {
				account.Credentials["chatgpt_user_id"] = "user-B"
			} else if scenario == "unknown_owner" {
				delete(account.Credentials, "chatgpt_user_id")
			}
			wire := forward()
			if scenario == "same_owner_token_rotation" {
				require.Equal(t, "owner-A-state", wire.headers.Get("x-codex-turn-state"))
			} else {
				require.Empty(t, wire.headers.Get("x-codex-turn-state"), "a cached blob must not cross stable OAuth owner boundaries")
			}
		})
	}
}

func TestDeviceHTTPEntriesRejectUnknownTurnStateAtSocket(t *testing.T) {
	for _, entry := range []struct{ name, path, body string }{
		{"chat", "/v1/chat/completions", `{"model":"gpt-6-sol","stream":false,"messages":[{"role":"user","content":"hello"}]}`},
		{"messages", "/v1/messages", `{"model":"gpt-6-sol","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`},
		{"images", "/v1/images/generations", `{"model":"gpt-image-1","prompt":"draw a dot","size":"1024x1024","n":1}`},
		{"input_tokens", "/v1/responses/input_tokens", `{"model":"gpt-6-sol","input":"hello"}`},
		{"count_tokens", "/v1/messages/count_tokens", `{"model":"gpt-6-sol","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`},
	} {
		t.Run(entry.name, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-unknown", "gpt-6-sol")
			if entry.name == "images" {
				require.NoError(t, response.Body.Close())
				response.Body = io.NopCloser(strings.NewReader("data: " + `{"type":"response.completed","response":{"id":"resp-image","status":"completed","created_at":1710000000,"usage":{"input_tokens":1,"output_tokens":1},"output":[{"type":"image_generation_call","status":"completed","result":"aW1hZ2U=","output_format":"png","size":"1024x1024"}]}}` + "\n\ndata: [DONE]\n\n"))
			} else if entry.name == "input_tokens" || entry.name == "count_tokens" {
				require.NoError(t, response.Body.Close())
				response.Header.Set("Content-Type", "application/json")
				response.Body = io.NopCloser(strings.NewReader(`{"input_tokens":3}`))
			}
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			account := deviceHeaderAccount(502, "11111111-1111-4111-8111-111111111111")
			account.Credentials["chatgpt_account_id"] = "workspace-A"
			account.Credentials["chatgpt_user_id"] = "user-A"
			c, _ := deviceHeaderContext(nil, entry.path, entry.body, http.Header{"X-Codex-Turn-State": {"never-delivered-blob"}})
			switch entry.name {
			case "input_tokens":
				require.NoError(t, gateway.ForwardResponsesInputTokens(context.Background(), c, account, []byte(entry.body)))
			case "count_tokens":
				require.NoError(t, gateway.ForwardCountTokensAsAnthropic(context.Background(), c, account, []byte(entry.body), ""))
			default:
				forwardDeviceHeaderEntry(t, gateway, c, account, entry.name, entry.body)
			}
			wire := receiveDeviceHeaderRequest(t, received)
			require.Empty(t, wire.headers.Get("x-codex-turn-state"), "unknown downstream turn-state must be stripped before the device HTTP request")
		})
	}
}

func TestDeviceShadowMessagesTurnStateOwnerAtSocket(t *testing.T) {
	for _, scenario := range []string{"same_parent_rotated_token", "parent_new_owner", "parent_rebound"} {
		t.Run(scenario, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-shadow-owner", "gpt-5.4")
			response.Header.Set("x-codex-turn-state", "parent-A-state")
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			parent := deviceHeaderAccount(601, "11111111-1111-4111-8111-111111111111")
			parent.Credentials["chatgpt_account_id"] = "workspace-A"
			parent.Credentials["chatgpt_user_id"] = "user-A"
			repo := &codexAccountIdentityRepoStub{account: parent}
			gateway.accountRepo = repo
			shadow := deviceHeaderAccount(602, "22222222-2222-4222-8222-222222222222")
			parentID := parent.ID
			shadow.ParentAccountID = &parentID
			shadow.Credentials = nil
			body := `{"model":"gpt-5.4","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`
			forward := func() deviceHeaderWireRequest {
				c, _ := deviceHeaderContext(nil, "/v1/messages", body, http.Header{})
				result, err := gateway.ForwardAsAnthropic(context.Background(), c, shadow, []byte(body), "owner-shadow-key", "gpt-5.4")
				require.NoError(t, err)
				require.NotNil(t, result)
				return receiveDeviceHeaderRequest(t, received)
			}
			require.Empty(t, forward().headers.Get("x-codex-turn-state"))
			current := snapshotOAuthRefreshAccount(parent)
			current.Credentials["access_token"] = "current-parent-synthetic-token"
			if scenario != "same_parent_rotated_token" {
				current.Credentials["chatgpt_user_id"] = "user-B"
			}
			if scenario == "parent_rebound" {
				current.ID = 603
				parentID = current.ID
			}
			repo.account = current
			wire := forward()
			require.Equal(t, "Bearer current-parent-synthetic-token", wire.headers.Get("Authorization"))
			if scenario == "same_parent_rotated_token" {
				require.Equal(t, "parent-A-state", wire.headers.Get("x-codex-turn-state"))
			} else {
				require.Empty(t, wire.headers.Get("x-codex-turn-state"), "shadow state must be checked against the actual parent owner used by this request")
			}
		})
	}
}

func TestDeviceMessagesInternalTurnStateDoesNotAuthorizeClientEcho(t *testing.T) {
	response := openAICompatSSECompletedResponse("resp-internal-state", "gpt-5.4")
	response.Header.Set(openAICodexTurnStateHeader, "internal-only-state")
	gateway, _, received := newDeviceHeaderSocketGateway(t, response)
	account := deviceHeaderAccount(701, "11111111-1111-4111-8111-111111111111")
	account.Credentials["chatgpt_account_id"] = "workspace-A"
	account.Credentials["chatgpt_user_id"] = "user-A"
	body := `{"model":"gpt-5.4","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`
	c, _ := deviceHeaderContext(nil, "/v1/messages", body, http.Header{})
	_, err := gateway.ForwardAsAnthropic(context.Background(), c, account, []byte(body), "internal-state-session", "gpt-5.4")
	require.NoError(t, err)
	require.Empty(t, receiveDeviceHeaderRequest(t, received).headers.Get(openAICodexTurnStateHeader))

	chatBody := `{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":"hello"}]}`
	c, _ = deviceHeaderContext(nil, "/v1/chat/completions", chatBody, http.Header{"X-Codex-Turn-State": {"internal-only-state"}})
	forwardDeviceHeaderEntry(t, gateway, c, account, "chat", chatBody)
	require.Empty(t, receiveDeviceHeaderRequest(t, received).headers.Get(openAICodexTurnStateHeader), "bridge-internal state was never delivered to a native client")
}

func TestDeviceMessagesTurnStateKeepsOwnerAcrossBindingUpdates(t *testing.T) {
	for _, operation := range []string{"response ID", "disable continuation", "delete response ID"} {
		t.Run(operation, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			t.Cleanup(gateway.CloseOpenAIWSPool)
			account := deviceHeaderAccount(801, "11111111-1111-4111-8111-111111111111")
			account.Credentials["chatgpt_account_id"] = "workspace-A"
			account.Credentials["chatgpt_user_id"] = "user-A"
			c, _ := deviceHeaderContext(nil, "/v1/messages", "", http.Header{})
			ctx := context.Background()
			gateway.bindOpenAICompatSessionTurnState(ctx, c, account, "merged-session", "owner-A-state")
			replacement := snapshotOAuthRefreshAccount(account)
			replacement.Credentials["chatgpt_user_id"] = "user-B"
			switch operation {
			case "response ID":
				gateway.bindOpenAICompatSessionResponseID(ctx, c, replacement, "merged-session", "new-response")
			case "disable continuation":
				gateway.disableOpenAICompatSessionContinuation(ctx, c, replacement, "merged-session")
			case "delete response ID":
				gateway.deleteOpenAICompatSessionResponseID(ctx, c, replacement, "merged-session")
			}
			require.Empty(t, gateway.getOpenAICompatSessionTurnState(ctx, c, replacement, "merged-session"), "updating another binding field must not reassign an old blob")
			require.Equal(t, "owner-A-state", gateway.getOpenAICompatSessionTurnState(ctx, c, account, "merged-session"))
		})
	}
}

func TestDeviceHTTPBridgeAcceptsDeliveredTurnStateFromSameOwner(t *testing.T) {
	response := openAICompatSSECompletedResponse("resp-delivered-state", "gpt-5.4")
	response.Header.Set(openAICodexTurnStateHeader, "delivered-state")
	gateway, _, received := newDeviceHeaderSocketGateway(t, response)
	account := deviceHeaderAccount(901, "11111111-1111-4111-8111-111111111111")
	account.Credentials["chatgpt_account_id"] = "workspace-A"
	account.Credentials["chatgpt_user_id"] = "user-A"
	nativeBody := `{"model":"gpt-5.4","stream":false,"input":"hello"}`
	c, recorder := deviceHeaderContext(nil, "/v1/responses", nativeBody, http.Header{"User-Agent": {"codex_cli_rs/0.170.0"}})
	_, err := gateway.Forward(context.Background(), c, account, []byte(nativeBody))
	require.NoError(t, err)
	require.Equal(t, "delivered-state", recorder.Header().Get(openAICodexTurnStateHeader))
	receiveDeviceHeaderRequest(t, received)

	account.Credentials["access_token"] = "rotated-owner-A-token"
	body := `{"model":"gpt-5.4","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`
	c, _ = deviceHeaderContext(nil, "/v1/messages", body, http.Header{"X-Codex-Turn-State": {"delivered-state"}})
	forwardDeviceHeaderEntry(t, gateway, c, account, "messages", body)
	require.Equal(t, "delivered-state", receiveDeviceHeaderRequest(t, received).headers.Get(openAICodexTurnStateHeader))
}

func TestHTTPBridgeTurnStateGuardKeepsExistingOtherModes(t *testing.T) {
	for _, scenario := range []string{"non-device", "passthrough", "websocket"} {
		t.Run(scenario, func(t *testing.T) {
			gateway, _, received := newDeviceHeaderSocketGateway(t, openAICompatSSECompletedResponse("resp-existing-mode", "gpt-5.4"))
			account := deviceHeaderAccount(1001, "11111111-1111-4111-8111-111111111111")
			account.Credentials["chatgpt_account_id"] = "workspace-A"
			account.Credentials["chatgpt_user_id"] = "user-A"
			if scenario == "non-device" {
				account.Extra[codexFingerprintModeExtraKey] = "off"
			} else if scenario == "passthrough" {
				account.Extra["openai_passthrough"] = true
			}
			body := `{"model":"gpt-5.4","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hello"}]}`
			c, _ := deviceHeaderContext(nil, "/v1/messages", body, http.Header{"X-Codex-Turn-State": {"existing-untracked-state"}})
			if scenario == "websocket" {
				SetOpenAIClientTransport(c, OpenAIClientTransportWS)
			}
			forwardDeviceHeaderEntry(t, gateway, c, account, "messages", body)
			require.Equal(t, "existing-untracked-state", receiveDeviceHeaderRequest(t, received).headers.Get(openAICodexTurnStateHeader))
		})
	}
}
