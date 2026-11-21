package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestResetCreditTargetedRequiresStableQuerySource(t *testing.T) {
	for _, scenario := range []string{"unchanged", "token_rotation", "owner_change", "workspace_change", "proxy_change", "unknown_owner_rotation", "device_to_legacy", "legacy_to_device", "both_legacy", "manual_device"} {
		t.Run(scenario, func(t *testing.T) {
			account := &Account{
				ID: 203, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Credentials: map[string]any{
					"access_token": "access-A", "refresh_token": "refresh-A",
					"chatgpt_account_id": "workspace-A", "chatgpt_user_id": "owner-A",
					"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
				},
				Extra: map[string]any{"codex_fingerprint_mode": "device"},
			}
			if scenario == "legacy_to_device" || scenario == "both_legacy" {
				account.Extra["codex_fingerprint_mode"] = "off"
			}
			if scenario == "unknown_owner_rotation" {
				delete(account.Credentials, "chatgpt_user_id")
			}
			expected := openAIAuxResultSource(account, account)
			switch scenario {
			case "token_rotation", "unknown_owner_rotation":
				account.Credentials["access_token"] = "access-B"
				account.Credentials["refresh_token"] = "refresh-B"
			case "owner_change", "both_legacy":
				account.Credentials["chatgpt_user_id"] = "owner-B"
			case "workspace_change":
				account.Credentials["chatgpt_account_id"] = "workspace-B"
			case "proxy_change":
				proxyID := int64(9)
				account.ProxyID = &proxyID
				account.Proxy = &Proxy{ID: proxyID, Protocol: "http", Host: "127.0.0.1", Port: 8888}
			case "device_to_legacy":
				account.Extra["codex_fingerprint_mode"] = "off"
			case "legacy_to_device":
				account.Extra["codex_fingerprint_mode"] = "device"
			}
			repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
			calls := 0
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":"ok","windows_reset":1}`))
			}))
			t.Cleanup(peer.Close)
			quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, nil, nil), newQuotaRedirectingFactory(peer), nil)
			var result *OpenAIQuotaResetResult
			var err error
			if scenario == "manual_device" {
				result, err = quota.ResetCredit(context.Background(), account.ID)
			} else {
				result, err = quota.ResetCreditTargeted(context.Background(), account.ID, "credit", "redeem", expected)
			}
			switch scenario {
			case "unchanged", "token_rotation", "both_legacy", "manual_device":
				require.NoError(t, err)
				require.Equal(t, "ok", result.Code)
				require.Equal(t, 1, calls)
			default:
				require.Equal(t, "OPENAI_AUTO_RESET_QUERY_SOURCE_CHANGED", infraerrors.Reason(err))
				require.Nil(t, result)
				require.Zero(t, calls, "a changed source must stop before consumption")
			}
		})
	}
}

type changedAutoResetSourceQuota struct{ *autoResetTestQuota }

func (q *changedAutoResetSourceQuota) ResetCreditTargeted(_ context.Context, _ int64, _, _ string, _ *OpenAIResultSource) (*OpenAIQuotaResetResult, error) {
	return nil, infraerrors.Conflict("OPENAI_AUTO_RESET_QUERY_SOURCE_CHANGED", "the quota query no longer matches the prepared account source")
}

func TestOpenAIAutoResetMissingQuerySourceDoesNotWriteFailure(t *testing.T) {
	svc, repo, quota := newResetThresholdTestFixture(t, nil, 1)
	quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit", ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339)}}
	svc.quota = &changedAutoResetSourceQuota{quota}
	err := svc.evaluateAccount(context.Background(), repo.account.ID)
	require.Equal(t, "OPENAI_AUTO_RESET_QUERY_SOURCE_CHANGED", infraerrors.Reason(err))
	require.Equal(t, OpenAIAutoResetStatusResetting, repo.stateForTest().Status)
	require.Empty(t, repo.stateForTest().ErrorCode)
}
