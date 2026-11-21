//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIHTTPAPIKeyTurnStateKeepsOfficialSessionSemantics(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		name := "forward"
		if passthrough {
			name = "passthrough"
		}
		t.Run(name, func(t *testing.T) {
			const state = "soft-upstream-state"
			response := encodingHTTP(http.StatusOK, `{"id":"resp-soft","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`)
			response.Header.Set(openAICodexTurnStateHeader, state)
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			a := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "synthetic-soft-token"}, Extra: map[string]any{"openai_passthrough": passthrough}}
			b := snapshotOAuthRefreshAccount(a)
			b.ID++
			forward := func(account *Account, session, echo string) string {
				t.Helper()
				c, recorder := newTurnStateTestContext(t, 7, session)
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
				c.Request.Header.Set(openAICodexTurnStateHeader, echo)
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				_, err := gateway.Forward(context.Background(), c, account, []byte(`{"model":"gpt-6-sol","stream":false,"input":"hello"}`))
				require.NoError(t, err)
				require.Equal(t, state, recorder.Result().Header.Get(openAICodexTurnStateHeader))
				return receiveDeviceHeaderRequest(t, received).headers.Get(openAICodexTurnStateHeader)
			}

			require.Empty(t, forward(a, "session", ""))
			require.Equal(t, state, forward(a, "session", state), "the client's normal continuation keeps the delivered header")
			require.Empty(t, forward(b, "session", state), "a known session crossing rows strips its old state")
			require.Equal(t, state, forward(b, "session", state), "B's delivered response updates the session before its next continuation")
			require.Equal(t, "unknown-state", forward(b, "unknown-session", "unknown-state"))
			if !passthrough {
				gateway.cfg.Gateway.OpenAIWS.StickySessionTTLSeconds = 1
				require.Empty(t, forward(a, "expired-session", ""))
				time.Sleep(1100 * time.Millisecond)
				require.Equal(t, state, forward(b, "expired-session", state), "expired session provenance retains official forwarding behavior")
				require.Equal(t, state, forward(b, "", state), "requests without a session keep the upstream header")
			}
		})
	}
}

func TestOpenAIHTTPDeviceDeliveryKeepsSessionCrossRowProtection(t *testing.T) {
	const state = "device-to-soft-state"
	response := encodingHTTP(http.StatusOK, `{"id":"resp-switch","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`)
	response.Header.Set(openAICodexTurnStateHeader, state)
	gateway, _, received := newDeviceHeaderSocketGateway(t, response)
	device := deviceHeaderAccount(42, "11111111-1111-4111-8111-111111111111")
	apiKey := &Account{ID: 43, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "synthetic-switch-token"}}
	for _, account := range []*Account{device, apiKey} {
		c, recorder := newTurnStateTestContext(t, 7, "same-session")
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
		SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
		if account == apiKey {
			c.Request.Header.Set(openAICodexTurnStateHeader, state)
		}
		_, err := gateway.Forward(context.Background(), c, account, []byte(`{"model":"gpt-6-sol","stream":false,"input":"hello"}`))
		require.NoError(t, err)
		require.Equal(t, state, recorder.Result().Header.Get(openAICodexTurnStateHeader))
		require.Empty(t, receiveDeviceHeaderRequest(t, received).headers.Get(openAICodexTurnStateHeader))
	}
}
