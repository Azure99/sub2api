//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type queuedCiphertextUpstream struct {
	service.HTTPUpstream
	t       *testing.T
	bodies  [][]byte
	respond func(int) *http.Response
}

func (u *queuedCiphertextUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	require.Same(u.t, tlsfingerprint.Codex0170, profile)
	require.Equal(u.t, "zstd", req.Header.Get("Content-Encoding"))
	wire, err := io.ReadAll(req.Body)
	require.NoError(u.t, err)
	require.NoError(u.t, req.Body.Close())
	decoder, err := zstd.NewReader(nil)
	require.NoError(u.t, err)
	defer decoder.Close()
	body, err := decoder.DecodeAll(wire, nil)
	require.NoError(u.t, err)
	u.bodies = append(u.bodies, body)
	return u.respond(len(u.bodies)), nil
}

func newQueuedCiphertextContext(t *testing.T, queued bool) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
	c.Request.Header.Set("session-id", "queued-ciphertext-session")
	service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
	if queued {
		cache := &helperConcurrencyCacheStub{accountSeq: []bool{true}}
		helper := NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, 10*time.Millisecond)
		started := false
		// Use the production queue writer and recorder before the slot is granted.
		release, err := helper.waitForSlotWithPingTimeout(c, "account", 91, 1, time.Second, true, &started, false)
		require.NoError(t, err)
		t.Cleanup(release)
		require.True(t, started)
		require.True(t, rec.Flushed)
		require.True(t, gatewayStreamHasOnlyHeartbeats(c))
	}
	status, message := http.StatusUnprocessableEntity, "Configured queue operator diagnostic"
	rule := &model.ErrorPassthroughRule{
		ID: 1, Enabled: true, Platforms: []string{service.PlatformOpenAI}, MatchMode: model.MatchModeAny,
		Keywords: []string{"invalid_encrypted_content"}, ResponseCode: &status, CustomMessage: &message,
	}
	service.BindErrorPassthroughService(c, service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil))
	return c, rec
}

func TestDeviceCiphertextRecoveryAfterProductionQueueHeartbeat(t *testing.T) {
	const rejection = `{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"queue cipher rejected"}`
	const failed = "event: response.failed\ndata: " + `{"type":"response.failed","response":{"id":"resp_queue","status":"failed","error":` + rejection + "}}\n\n"
	const delta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"visible answer"}` + "\n\n"
	for _, scenario := range []struct {
		name    string
		sse     bool
		replay  bool
		visible bool
	}{
		{name: "SSE with replay", sse: true, replay: true},
		{name: "SSE without replay", sse: true},
		{name: "HTTP with replay", replay: true},
		{name: "HTTP without replay"},
		{name: "SSE after visible delta", sse: true, replay: true, visible: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			upstream := &queuedCiphertextUpstream{t: t}
			upstream.respond = func(int) *http.Response {
				resp := &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}, "X-Codex-Turn-State": {"late-upstream-turn-state"}}, Body: io.NopCloser(strings.NewReader(`{"error":` + rejection + `}`))}
				if scenario.sse {
					body := failed
					if scenario.visible {
						body = delta + body
					}
					resp.StatusCode = http.StatusOK
					resp.Header.Set("Content-Type", "text/event-stream")
					resp.Body = io.NopCloser(strings.NewReader(body))
				}
				return resp
			}
			gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, &config.Config{}, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
			t.Cleanup(gateway.CloseOpenAIWSPool)
			account := &service.Account{ID: 91, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "synthetic-queue-at", "chatgpt_account_id": "owner-A", "chatgpt_user_id": "user-A"},
				Extra:       map[string]any{"codex_fingerprint_mode": "device"}}
			input := `{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}`
			if scenario.replay {
				input = `{"type":"message","role":"assistant","encrypted_content":"queue-rejected-replay","content":[{"type":"output_text","text":"retained plaintext"}]},` + input
			}
			body := []byte(`{"model":"gpt-6-sol","stream":true,"input":[` + input + `]}`)
			c, rec := newQueuedCiphertextContext(t, true)
			_, err := gateway.Forward(context.Background(), c, account, body)
			require.Error(t, err)
			attempts := 1
			if scenario.replay && !scenario.visible {
				attempts = 2
			}
			require.Len(t, upstream.bodies, attempts)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
			require.Empty(t, rec.Result().Header.Get("X-Codex-Turn-State"), "queue heartbeat committed headers before the upstream turn-state arrived")
			require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed\n"))
			require.False(t, gatewayStreamHasOnlyHeartbeats(c), "the failure terminal is semantic output")
			if scenario.visible {
				require.Contains(t, rec.Body.String(), "visible answer")
				require.Contains(t, rec.Body.String(), "queue cipher rejected")
				require.NotContains(t, rec.Body.String(), "Configured queue operator diagnostic")
				upstream.respond = func(int) *http.Response {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_next","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"))}
				}
				next, nextRec := newQueuedCiphertextContext(t, false)
				_, err := gateway.Forward(context.Background(), next, account, body)
				require.NoError(t, err)
				require.Len(t, upstream.bodies, 2)
				require.False(t, gjson.GetBytes(upstream.bodies[1], "input.0.encrypted_content").Exists(), "the next request preclears the rejected replay without repeating the previous output")
				require.Contains(t, nextRec.Body.String(), "response.completed")
			} else {
				require.Contains(t, rec.Body.String(), "Configured queue operator diagnostic")
				require.NotContains(t, rec.Body.String(), "queue cipher rejected")
				if scenario.replay {
					require.Equal(t, "queue-rejected-replay", gjson.GetBytes(upstream.bodies[0], "input.0.encrypted_content").String())
					require.False(t, gjson.GetBytes(upstream.bodies[1], "input.0.encrypted_content").Exists())
				}
			}
			if scenario.replay {
				require.Equal(t, "retained plaintext", gjson.GetBytes(upstream.bodies[len(upstream.bodies)-1], "input.0.content.0.text").String())
			}
		})
	}
}

func TestOpenAIQueueHeartbeatDoesNotPreventPreOutputFailover(t *testing.T) {
	c, _ := newQueuedCiphertextContext(t, true)
	require.Equal(t, -1, service.OpenAICompactKeepaliveAdjustedWrittenSize(c))
	require.True(t, openAIForwardMayFailover(c, -1, &service.UpstreamFailoverError{}))
	const semantic = "event: response.output_text.delta\ndata: {\"delta\":\"visible\"}\n\n"
	_, err := c.Writer.WriteString(semantic)
	require.NoError(t, err)
	c.Writer.Flush()
	require.Equal(t, len(semantic), service.OpenAICompactKeepaliveAdjustedWrittenSize(c))
	require.False(t, gatewayStreamHasOnlyHeartbeats(c))
	require.False(t, openAIForwardMayFailover(c, -1, &service.UpstreamFailoverError{}))
}
