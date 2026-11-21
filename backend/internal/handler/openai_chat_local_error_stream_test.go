//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestChatLocalErrorsAfterProductionQueueHeartbeat(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		request   string
		codexOnly bool
		status    int
		errorType string
		message   string
	}{
		{
			name:    "flex policy",
			request: `{"model":"gpt-6-sol","stream":true,"messages":[{"role":"user","content":"hello"}],"service_tier":"flex"}`,
			status:  http.StatusForbidden, errorType: "permission_error", message: "The administrator blocked this service tier",
		},
		{
			name:      "Codex client restriction",
			request:   `{"model":"gpt-6-sol","stream":true,"messages":[{"role":"user","content":"hello"}]}`,
			codexOnly: true, status: http.StatusForbidden, errorType: "forbidden_error", message: "This account only allows Codex official clients",
		},
		{
			name:    "tool alias collision",
			request: `{"model":"gpt-6-sol","stream":true,"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"python","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"python__sub2api","parameters":{"type":"object","properties":{}}}}]}`,
			status:  http.StatusBadRequest, errorType: "invalid_request_error", message: `tool names "python" and "python__sub2api" both normalize to "python__sub2api"`,
		},
	} {
		for _, queued := range []bool{false, true} {
			name := scenario.name + "/uncommitted"
			if queued {
				name = scenario.name + "/queued"
			}
			t.Run(name, func(t *testing.T) {
				settings := service.NewSettingService(&contentModerationHandlerSettingRepo{values: map[string]string{}}, &config.Config{})
				require.NoError(t, settings.SetOpenAIFastPolicySettings(context.Background(), &service.OpenAIFastPolicySettings{
					Rules: []service.OpenAIFastPolicyRule{{ServiceTier: service.OpenAIFastTierFlex, Action: service.BetaPolicyActionBlock, Scope: service.BetaPolicyScopeOAuth, ErrorMessage: "The administrator blocked this service tier"}},
				}))
				upstream := &fastPolicyBlockedUpstream{}
				gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, &config.Config{}, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, settings, nil)
				t.Cleanup(gateway.CloseOpenAIWSPool)
				account := &service.Account{ID: 91, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "synthetic-chat-at", "chatgpt_account_id": "owner-A", "chatgpt_user_id": "user-A"},
					Extra:       map[string]any{"codex_fingerprint_mode": "device", "codex_cli_only": scenario.codexOnly}}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(scenario.request))
				c.Request.Header.Set("User-Agent", "chat-client/1.0")
				service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
				started := false
				if queued {
					cache := &helperConcurrencyCacheStub{accountSeq: []bool{true}}
					helper := NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, 10*time.Millisecond)
					release, err := helper.waitForSlotWithPingTimeout(c, "account", account.ID, 1, time.Second, true, &started, false)
					require.NoError(t, err)
					t.Cleanup(release)
					require.True(t, started)
					require.True(t, rec.Flushed)
					require.True(t, gatewayStreamHasOnlyHeartbeats(c))
				}
				before := service.OpenAICompactKeepaliveAdjustedWrittenSize(c)

				_, err := gateway.ForwardAsChatCompletions(context.Background(), c, account, []byte(scenario.request), "", "")

				require.Error(t, err)
				// Follow the Chat handler's error completion path, including duplicate suppression.
				h := &OpenAIGatewayHandler{gatewayService: gateway}
				if !openAIForwardErrorAlreadyCommunicated(c, before, err) {
					if !h.ensureOpenAIStreamReadErrorResponse(c, err, started) {
						h.ensureForwardErrorResponse(c, started)
					}
				}
				t.Logf("status=%d upstream_calls=%d body=%q", rec.Code, upstream.calls, rec.Body.String())
				require.Zero(t, upstream.calls, "local rejection must happen before upstream dispatch")
				payload := rec.Body.String()
				if queued {
					require.Equal(t, http.StatusOK, rec.Code)
					require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
					var events []string
					for _, block := range strings.Split(strings.TrimSpace(payload), "\n\n") {
						if !strings.HasPrefix(block, ":") {
							events = append(events, block)
						}
					}
					require.Len(t, events, 1, "the stream must contain one semantic error without a handler fallback")
					require.True(t, strings.HasPrefix(events[0], "data:"), "Chat errors must be SSE data frames, not bare JSON")
					payload = strings.TrimSpace(strings.TrimPrefix(events[0], "data:"))
				} else {
					require.Equal(t, scenario.status, rec.Code)
					require.Equal(t, "application/json; charset=utf-8", rec.Result().Header.Get("Content-Type"))
				}
				require.True(t, gjson.Valid(payload), "the client must receive one parseable Chat error object")
				require.Equal(t, scenario.errorType, gjson.Get(payload, "error.type").String())
				require.Equal(t, scenario.message, gjson.Get(payload, "error.message").String())
			})
		}
	}
}
