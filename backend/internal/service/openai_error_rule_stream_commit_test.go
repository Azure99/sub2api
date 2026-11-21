//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestErrorRulesAfterHeartbeatKeepSSETerminal(t *testing.T) {
	for _, upstreamSSE := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP error", true: "SSE failure"}[upstreamSSE], func(t *testing.T) {
			c, rec := newTurnStateTestContext(t, 7, "session")
			c.Header("Content-Type", "text/event-stream")
			n, err := c.Writer.WriteString(":\n\n")
			require.NoError(t, err)
			recordOpenAIStreamKeepaliveBytes(c, n)
			c.Writer.Flush()
			bindPassthroughRule(c, PlatformOpenAI, []string{"context_length_exceeded"}, http.StatusBadRequest)
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			account := &Account{ID: 51, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{"codex_fingerprint_mode": "device"}}
			if upstreamSSE {
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(buildContextLengthFailedSSE()))}
				_, err = svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-6-sol", "gpt-6-sol")
			} else {
				resp := newOpenAIUpstreamErrorResponse(http.StatusBadRequest, `{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)
				_, err = svc.handleErrorResponse(context.Background(), resp, c, account, nil)
			}
			require.Error(t, err)
			require.True(t, IsResponseCommitted(c))
			require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed\n"))
			require.Contains(t, rec.Body.String(), "event: response.failed\ndata: ", "heartbeat has committed SSE, so the terminal response must be an SSE event")
		})
	}
}

func TestDeviceForwardTerminalHTTPErrorsRespectCommittedSSE(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		body    string
		message string
	}{
		{name: "cyber policy", status: http.StatusBadRequest, body: `{"error":{"code":"cyber_policy","message":"flagged for cyber policy","extra":"preserved"}}`, message: "flagged for cyber policy"},
		{name: "ordinary 404 mapping", status: http.StatusNotFound, body: `{"error":{"code":"model_not_found","message":"model missing"}}`, message: "Upstream request failed"},
	} {
		for _, heartbeat := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: "/JSON", true: "/SSE"}[heartbeat], func(t *testing.T) {
				c, rec := newTurnStateTestContext(t, 7, "session")
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				if heartbeat {
					c.Header("Content-Type", "text/event-stream")
					n, err := c.Writer.WriteString(":\n\n")
					require.NoError(t, err)
					recordOpenAIStreamKeepaliveBytes(c, n)
					c.Writer.Flush()
				}
				account := &Account{ID: 51, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "synthetic-test-at", "chatgpt_account_id": "owner-A", "chatgpt_user_id": "user-A"},
					Extra:       map[string]any{codexFingerprintModeExtraKey: "device"}}
				upstream := &httpUpstreamRecorder{resp: newOpenAIUpstreamErrorResponse(test.status, test.body)}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}
				_, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-6-sol","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`))
				require.Error(t, err)
				require.NotNil(t, upstream.lastReq)
				require.True(t, IsResponseCommitted(c))
				require.Contains(t, rec.Body.String(), test.message)
				if heartbeat {
					require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
					require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed\n"))
					if test.status == http.StatusBadRequest {
						require.Contains(t, rec.Body.String(), `"code":"cyber_policy"`)
					}
				} else if test.status == http.StatusBadRequest {
					require.Equal(t, http.StatusBadRequest, rec.Code)
					require.Equal(t, test.body, rec.Body.String(), "uncommitted cyber policy errors preserve the raw upstream body")
				} else {
					require.Equal(t, http.StatusBadGateway, rec.Code)
				}
			})
		}
	}
}

func TestDeviceCiphertextRejectionKeepsErrorPolicy(t *testing.T) {
	for _, test := range []struct {
		name        string
		upstreamSSE bool
		replay      bool
	}{
		{name: "HTTP after recovery", replay: true},
		{name: "SSE after recovery", upstreamSSE: true, replay: true},
		{name: "HTTP without replay"},
		{name: "SSE without replay", upstreamSSE: true},
	} {
		for _, heartbeat := range []bool{false, true} {
			for _, mapped := range []bool{false, true} {
				name := test.name + map[bool]string{false: "/JSON", true: "/SSE"}[heartbeat] + map[bool]string{false: "/upstream diagnostic", true: "/configured diagnostic"}[mapped]
				t.Run(name, func(t *testing.T) {
					c, rec := newTurnStateTestContext(t, 7, "session")
					c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
					SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
					if heartbeat {
						c.Header("Content-Type", "text/event-stream")
						n, err := c.Writer.WriteString(": keepalive\n\n")
						require.NoError(t, err)
						recordOpenAIStreamKeepaliveBytes(c, n)
						c.Writer.Flush()
					}
					status, message := http.StatusBadRequest, "cipher rejected"
					if mapped {
						status, message = http.StatusUnprocessableEntity, "Configured operator diagnostic"
						rule := &cachedPassthroughRule{ErrorPassthroughRule: &model.ErrorPassthroughRule{
							ID: 1, Enabled: true, Platforms: []string{PlatformOpenAI}, MatchMode: model.MatchModeAny,
							Keywords: []string{"invalid_encrypted_content"}, ResponseCode: &status, CustomMessage: &message,
						}, lowerKeywords: []string{"invalid_encrypted_content"}, lowerPlatforms: []string{PlatformOpenAI}}
						BindErrorPassthroughService(c, &ErrorPassthroughService{localCache: []*cachedPassthroughRule{rule}})
					}
					const rejection = `{"type":"invalid_request_error","code":"invalid_encrypted_content","param":"input[0].encrypted_content","message":"cipher rejected"}`
					upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
						if !test.upstreamSSE {
							return encodingHTTP(http.StatusBadRequest, `{"error":`+rejection+`}`), nil
						}
						resp := encodingHTTP(http.StatusOK, "event: response.failed\ndata: "+`{"type":"response.failed","response":{"id":"resp_reject","status":"failed","error":`+rejection+"}}\n\n")
						resp.Header.Set("Content-Type", "text/event-stream")
						return resp, nil
					}}
					account := newTestOAuthAccount(91, map[string]any{codexFingerprintModeExtraKey: "device"})
					account.Credentials = map[string]any{
						"access_token": "synthetic-test-at", "chatgpt_account_id": "owner-A", "chatgpt_user_id": "user-A",
						// API-key custom status exclusions do not activate on OAuth rows.
						"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(http.StatusTeapot)},
					}
					input := `{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}`
					if test.replay {
						input = `{"type":"message","role":"assistant","encrypted_content":"rejected-replay","content":[{"type":"output_text","text":"retained plaintext"}]},` + input
					}
					svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}
					_, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-6-sol","stream":true,"input":[`+input+`]}`))
					require.Error(t, err)
					attempts := 1
					if test.replay {
						attempts = 2
					}
					require.Len(t, upstream.raw, attempts)
					for _, encoding := range upstream.ce {
						require.Equal(t, "zstd", encoding)
					}
					if test.replay {
						require.Equal(t, "rejected-replay", gjson.GetBytes(upstream.raw[0], "input.0.encrypted_content").String())
						require.False(t, gjson.GetBytes(upstream.raw[1], "input.0.encrypted_content").Exists())
						require.Equal(t, "retained plaintext", gjson.GetBytes(upstream.raw[1], "input.0.content.0.text").String())
					}
					require.True(t, IsResponseCommitted(c))
					require.Contains(t, rec.Body.String(), message)
					if mapped {
						require.NotContains(t, rec.Body.String(), "cipher rejected")
						require.Contains(t, rec.Body.String(), `"type":"upstream_error"`)
					} else {
						require.Contains(t, rec.Body.String(), `"code":"invalid_encrypted_content"`)
						require.Contains(t, rec.Body.String(), `"param":"input[0].encrypted_content"`)
					}
					if heartbeat {
						require.Equal(t, http.StatusOK, rec.Code)
						require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
						require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed\n"))
					} else {
						require.Equal(t, status, rec.Code)
						require.True(t, gjson.ValidBytes(rec.Body.Bytes()), "uncommitted errors must contain one complete JSON response")
						require.Contains(t, rec.Result().Header.Get("Content-Type"), "application/json")
					}
				})
			}
		}
	}
}
