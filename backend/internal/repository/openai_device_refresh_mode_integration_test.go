//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIDeviceRefreshRejectsAgentIdentityReplacement(t *testing.T) {
	for _, operation := range []string{"tokens", "metadata", "error", "cooldown", "clear"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			tx := testEntTx(t)
			repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
			account := mustCreateAccount(t, tx.Client(), &service.Account{
				Name: "device-refresh-agent-mode", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "observed-at", "refresh_token": "observed-rt", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"},
				Extra:       map[string]any{"codex_fingerprint_mode": "device"},
			})
			if operation == "clear" {
				require.NoError(t, repo.SetTempUnschedulable(ctx, account.ID, time.Now().Add(time.Hour), "observed cooldown"))
			}
			expected, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			replacement := service.MergeCredentials(expected.Credentials, map[string]any{"auth_mode": service.OpenAIAuthModeAgentIdentity, "agent_runtime_id": "replacement-runtime"})
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, replacement))
			before, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.True(t, before.IsOpenAIAgentIdentity())
			var applied bool
			switch operation {
			case "tokens":
				applied, err = repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, account.ID, expected.Credentials, expected.ProxyID, map[string]any{"access_token": "late-at", "refresh_token": "late-rt"}, nil)
			case "metadata":
				applied, err = repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, account.ID, expected.Credentials, expected.ProxyID, map[string]any{"plan_type": "late-plan"}, map[string]any{"privacy_mode": service.PrivacyModeTrainingOff})
			case "error":
				applied, err = repo.SetOpenAIDeviceRefreshErrorIfUnchanged(ctx, expected, "old OAuth invalid_grant")
			case "cooldown":
				applied, err = repo.SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx, expected, time.Now().Add(time.Hour), "old OAuth retries exhausted")
			case "clear":
				applied, err = repo.ClearOpenAIDeviceRefreshCooldownIfUnchanged(ctx, expected)
			}
			require.NoError(t, err)
			after, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			t.Logf("old OAuth write after auth_mode replacement: applied=%v mode=%s access=%s status=%s plan=%s privacy=%s cooldown=%v", applied, after.GetCredential("auth_mode"), after.GetOpenAIAccessToken(), after.Status, after.GetCredential("plan_type"), after.GetExtraString("privacy_mode"), after.TempUnschedulableUntil)
			require.False(t, applied, "an OAuth refresh result must not mutate the replacement authentication mode")
		})
	}
}

func TestOpenAIDeviceRefreshModeNormalizationAndReverseTransition(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		before    string
		after     string
		wantApply bool
	}{
		{"equivalent_agent_identity", "\u2009AgEnTiDeNtItY\u3000", service.OpenAIAuthModeAgentIdentity, true},
		{"agent_identity_to_oauth", service.OpenAIAuthModeAgentIdentity, "oauth", false},
		{"equivalent_ordinary_oauth", "", "oauth", true},
		{"non_equivalent_dotted_i_to_agent", "agentİdentity", service.OpenAIAuthModeAgentIdentity, false},
		{"agent_to_non_equivalent_dotted_i", service.OpenAIAuthModeAgentIdentity, "agentİdentity", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			tx := testEntTx(t)
			repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
			account := mustCreateAccount(t, tx.Client(), &service.Account{
				Name: "device-refresh-normalized-mode", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"auth_mode": scenario.before, "access_token": "observed-at", "refresh_token": "observed-rt", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"},
				Extra:       map[string]any{"codex_fingerprint_mode": "device"},
			})
			expected, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, service.MergeCredentials(expected.Credentials, map[string]any{"auth_mode": scenario.after})))
			applied, err := repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, account.ID, expected.Credentials, expected.ProxyID, map[string]any{"access_token": "refreshed-at", "refresh_token": "refreshed-rt"}, nil)
			require.NoError(t, err)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			t.Logf("before_mode=%q after_mode=%q applied=%v current_at=%s", scenario.before, scenario.after, applied, current.GetOpenAIAccessToken())
			require.Equal(t, scenario.wantApply, applied, "refresh CAS compares the established Agent Identity semantic, not raw mode spelling")
			wantAT := "observed-at"
			if scenario.wantApply {
				wantAT = "refreshed-at"
			}
			require.Equal(t, wantAT, current.GetOpenAIAccessToken())
			require.Equal(t, scenario.after, current.GetCredential("auth_mode"))
		})
	}
}

func TestOpenAIDeviceRefreshFingerprintModeUsesTrimSpace(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		mode         string
		replaceToken bool
		wantApply    bool
	}{
		{name: "canonical_device", mode: "device", wantApply: true},
		{name: "ascii_whitespace", mode: "\t\r\n device \v\f", wantApply: true},
		{name: "unicode_whitespace", mode: "\u0085\u00a0\u2009device\u202f\u3000", wantApply: true},
		{name: "different_mode", mode: "\t session\u3000"},
		{name: "different_case", mode: " Device "},
		{name: "changed_bearer", mode: "\tdevice\u3000", replaceToken: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			tx := testEntTx(t)
			repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
			account := mustCreateAccount(t, tx.Client(), &service.Account{
				Name: "device-refresh-fingerprint-whitespace", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "observed-at", "refresh_token": "observed-rt", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"},
				Extra:       map[string]any{"codex_fingerprint_mode": scenario.mode},
			})
			expected, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.wantApply || scenario.replaceToken, expected.IsOpenAIDeviceRefresh())
			wantAT, wantRT := "observed-at", "observed-rt"
			if scenario.replaceToken {
				wantAT = "replacement-at"
				require.NoError(t, repo.UpdateCredentials(ctx, account.ID, service.MergeCredentials(expected.Credentials, map[string]any{"access_token": wantAT})))
			}

			applied, err := repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, account.ID, expected.Credentials, expected.ProxyID,
				map[string]any{"access_token": "refreshed-at", "refresh_token": "refreshed-rt"}, nil)

			require.NoError(t, err)
			require.Equal(t, scenario.wantApply, applied, "refresh CAS must use the established fingerprint TrimSpace semantic and retain source checks")
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if scenario.wantApply {
				wantAT, wantRT = "refreshed-at", "refreshed-rt"
			}
			require.Equal(t, wantAT, current.GetOpenAIAccessToken())
			require.Equal(t, wantRT, current.GetOpenAIRefreshToken())
			require.Equal(t, scenario.mode, current.GetExtraString("codex_fingerprint_mode"), "refresh does not normalize stored configuration")
		})
	}
}
