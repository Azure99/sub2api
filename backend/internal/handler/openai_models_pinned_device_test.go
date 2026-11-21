package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func newPinnedDeviceModelsAccounts() []service.Account {
	parent := newPinnedCodexAccount(1, service.StatusActive, false, true)
	parent.Type = service.AccountTypeOAuth
	parent.Credentials = map[string]any{"access_token": "test-parent-token", "chatgpt_account_id": "test-parent-workspace"}
	parent.Extra = map[string]any{"codex_fingerprint_mode": "device"}
	shadow := newPinnedCodexAccount(2, service.StatusActive, true, false)
	shadow.Type = service.AccountTypeOAuth
	shadow.Credentials = nil
	shadow.ParentAccountID = &parent.ID
	shadow.Extra = map[string]any{"codex_fingerprint_mode": "device"}
	return []service.Account{parent, shadow}
}

func performPinnedModelsRequest(t *testing.T, h *OpenAIGatewayHandler, group *service.Group, codex bool) *httptest.ResponseRecorder {
	t.Helper()
	if codex {
		return performPinnedCodexModelsRequest(t, h, group, "")
	}
	return performOrdinaryPinnedModelsRequest(t, h, group, "/v1/models", "")
}

func TestPinnedModelsDeviceShadowParentStates(t *testing.T) {
	for _, codex := range []bool{false, true} {
		for _, state := range []string{"error", "disabled", "temporary cooldown", "local account expiry", "direct temporary cooldown"} {
			name := "ordinary/" + state
			if codex {
				name = "codex/" + state
			}
			t.Run(name, func(t *testing.T) {
				accounts := newPinnedDeviceModelsAccounts()
				future, past := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
				accounts[0].OverloadUntil = &future
				switch state {
				case "error":
					accounts[0].Status = service.StatusError
				case "disabled":
					accounts[0].Status = service.StatusDisabled
				case "temporary cooldown":
					accounts[0].TempUnschedulableUntil = &future
				case "local account expiry":
					accounts[0].ExpiresAt, accounts[0].AutoPauseOnExpired = &past, true
				case "direct temporary cooldown":
					accounts[1].ParentAccountID = nil
					accounts[1].Credentials = accounts[0].Credentials
					accounts[1].TempUnschedulableUntil = &future
				}
				upstream := &codexModelsPinnedHTTPUpstream{bodies: map[int64]string{2: `{"models":[{"slug":"parent-model"}]}`}}
				h := newPinnedCodexTestHandler(accounts, upstream, 3)
				group := &service.Group{ID: 97, Platform: service.PlatformOpenAI,
					CodexModelsManifestConfig: service.GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{2}}}
				got := performPinnedModelsRequest(t, h, group, codex)
				if state == "error" || state == "disabled" {
					require.Equal(t, http.StatusServiceUnavailable, got.Code, got.Body.String())
					require.JSONEq(t, `{"error":{"type":"upstream_error","message":"pinned model catalog credentials are unavailable"}}`, got.Body.String())
					require.Empty(t, upstream.accountIDs(), "an inactive parent must be rejected before sending its token")
					accounts[0].Status = service.StatusActive
					got = performPinnedModelsRequest(t, h, group, codex)
				}
				require.Equal(t, http.StatusOK, got.Code, got.Body.String())
				require.Contains(t, got.Body.String(), "parent-model")
				require.Equal(t, []int64{2}, upstream.accountIDs())
			})
		}
	}
}

func TestPinnedModelsDeviceShadowFailureKeepsPartialSuccessAndFallback(t *testing.T) {
	for _, codex := range []bool{false, true} {
		for _, partial := range []bool{false, true} {
			name := "ordinary/fallback"
			if codex {
				name = "codex/fallback"
			}
			if partial {
				name += "/partial success"
			}
			t.Run(name, func(t *testing.T) {
				accounts := newPinnedDeviceModelsAccounts()
				accounts[0].Status = service.StatusError
				accounts = append(accounts, newPinnedCodexAccount(3, service.StatusActive, true, false))
				body := `{"data":[{"id":"available-model"}]}`
				if codex {
					body = `{"models":[{"slug":"available-model"}]}`
				}
				upstream := &codexModelsPinnedHTTPUpstream{bodies: map[int64]string{3: body}}
				h := newPinnedCodexTestHandler(accounts, upstream, 3)
				group := &service.Group{ID: 98, Platform: service.PlatformOpenAI,
					CodexModelsManifestConfig: service.GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{2}, FallbackToScheduler: !partial}}
				if partial {
					group.CodexModelsManifestConfig.AccountIDs = []int64{2, 3}
				}
				got := performPinnedModelsRequest(t, h, group, codex)
				require.Equal(t, http.StatusOK, got.Code, got.Body.String())
				require.Contains(t, got.Body.String(), "available-model")
				require.Equal(t, []int64{3}, upstream.accountIDs())
			})
		}
	}
}
