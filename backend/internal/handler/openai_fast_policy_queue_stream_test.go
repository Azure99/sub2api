//go:build unit

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type fastPolicyBlockedUpstream struct {
	calls int
}

func (u *fastPolicyBlockedUpstream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	u.calls++
	return nil, errors.New("blocked request reached upstream")
}

func (u *fastPolicyBlockedUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

func TestResponsesFastPolicyBlockAfterProductionQueueHeartbeat(t *testing.T) {
	for _, tier := range []string{service.OpenAIFastTierFlex, service.OpenAIFastTierPriority} {
		for _, queued := range []bool{false, true} {
			name := tier + "/uncommitted"
			if queued {
				name = tier + "/queued"
			}
			t.Run(name, func(t *testing.T) {
				const message = "The administrator blocked this service tier"
				settings := service.NewSettingService(&contentModerationHandlerSettingRepo{values: map[string]string{}}, &config.Config{})
				require.NoError(t, settings.SetOpenAIFastPolicySettings(context.Background(), &service.OpenAIFastPolicySettings{
					Rules: []service.OpenAIFastPolicyRule{{ServiceTier: tier, Action: service.BetaPolicyActionBlock, Scope: service.BetaPolicyScopeOAuth, ErrorMessage: message}},
				}))
				upstream := &fastPolicyBlockedUpstream{}
				gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, &config.Config{}, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, settings, nil)
				t.Cleanup(gateway.CloseOpenAIWSPool)
				account := &service.Account{ID: 91, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "synthetic-policy-at", "chatgpt_account_id": "owner-A", "chatgpt_user_id": "user-A"},
					Extra:       map[string]any{"codex_fingerprint_mode": "device"}}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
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
				body := []byte(`{"model":"gpt-6-sol","stream":true,"input":"hello","service_tier":"` + tier + `"}`)

				_, err := gateway.Forward(context.Background(), c, account, body)
				require.ErrorContains(t, err, message)
				h := &OpenAIGatewayHandler{gatewayService: gateway}
				h.ensureForwardErrorResponse(c, started)

				require.Zero(t, upstream.calls)
				require.True(t, service.HasOpsClientBusinessLimited(c))
				if !queued {
					require.Equal(t, http.StatusForbidden, rec.Code)
					require.Equal(t, "application/json; charset=utf-8", rec.Result().Header.Get("Content-Type"))
					require.True(t, gjson.Valid(rec.Body.String()), "the client must receive one JSON error response")
					require.Equal(t, "permission_error", gjson.Get(rec.Body.String(), "error.type").String())
					require.Equal(t, message, gjson.Get(rec.Body.String(), "error.message").String())
					return
				}
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
				var events []string
				for _, block := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n") {
					if !strings.HasPrefix(block, ":") {
						events = append(events, block)
					}
				}
				require.Len(t, events, 1, "the client must receive one semantic terminal event")
				lines := strings.Split(events[0], "\n")
				require.Len(t, lines, 2, "the SSE stream must not contain a bare JSON response")
				require.Equal(t, "event: response.failed", lines[0])
				require.True(t, strings.HasPrefix(lines[1], "data: "))
				payload := strings.TrimPrefix(lines[1], "data: ")
				require.True(t, gjson.Valid(payload))
				require.Equal(t, "response.failed", gjson.Get(payload, "type").String())
				require.True(t, gjson.Get(payload, "sequence_number").Exists())
				require.NotEmpty(t, gjson.Get(payload, "response.id").String())
				require.Positive(t, gjson.Get(payload, "response.created_at").Int())
				require.Equal(t, "failed", gjson.Get(payload, "response.status").String())
				require.Equal(t, "permission_error", gjson.Get(payload, "response.error.type").String())
				require.Equal(t, message, gjson.Get(payload, "response.error.message").String())
			})
		}
	}
}
