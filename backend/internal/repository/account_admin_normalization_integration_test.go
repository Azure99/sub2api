//go:build integration

package repository

import (
	"context"
	"net/http"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAdminAccountTypeChangeClearsIneligibleAutoResetCredit(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	for _, nextType := range []string{service.AccountTypeAPIKey, service.AccountTypeSetupToken} {
		t.Run(nextType, func(t *testing.T) {
			account := createPartialCredentialAccount(t, repo, "device")
			managed := map[string]any{
				service.OpenAIAutoResetCreditEnabledExtraKey:     true,
				service.OpenAIAutoResetCredit5hThresholdExtraKey: 0.2,
				service.OpenAIAutoResetCredit7dThresholdExtraKey: 0.3,
				service.OpenAIAutoResetCredit5hDisabledExtraKey:  true,
				service.OpenAIAutoResetCredit7dDisabledExtraKey:  false,
				service.OpenAIAutoResetCreditStateExtraKey:       map[string]any{"status": "waiting"},
				"base_rpm": 45,
			}
			require.NoError(t, repo.UpdateExtra(ctx, account.ID, managed))
			response := putPartialCredentialAccount(t, repo, account.ID, map[string]any{"type": nextType})
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			for key := range managed {
				if key != "base_rpm" {
					require.NotContains(t, stored.Extra, key)
				}
			}
			require.EqualValues(t, 45, stored.Extra["base_rpm"])
			response = putPartialCredentialAccount(t, repo, account.ID, map[string]any{"type": service.AccountTypeOAuth})
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			stored, err = repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.NotContains(t, stored.Extra, service.OpenAIAutoResetCreditEnabledExtraKey)
		})
	}
}

func TestAdminAccountFixedQuotaNormalizesLockedLatestUsage(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	for _, currentWindow := range []bool{false, true} {
		name := "expired rolling window"
		if currentWindow {
			name = "current fixed window"
		}
		t.Run(name, func(t *testing.T) {
			account := &service.Account{
				Name:        "admin-fixed-quota",
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Credentials: map[string]any{"api_key": "synthetic-key"},
			}
			require.NoError(t, repo.Create(ctx, account))
			t.Cleanup(func() {
				_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
				require.NoError(t, err)
			})
			stale, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			start := time.Now().UTC().Add(-14 * 24 * time.Hour).Format(time.RFC3339)
			if currentWindow {
				start = time.Now().UTC().Format(time.RFC3339)
			}
			require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{
				"quota_daily_used":   17.0,
				"quota_daily_start":  start,
				"quota_weekly_used":  39.0,
				"quota_weekly_start": start,
			}))
			input := &service.UpdateAccountInput{Extra: map[string]any{
				"quota_daily_reset_mode":  "fixed",
				"quota_daily_limit":       100.0,
				"quota_daily_reset_hour":  0,
				"quota_weekly_reset_mode": "fixed",
				"quota_weekly_limit":      500.0,
				"quota_weekly_reset_hour": 0,
				"quota_weekly_reset_day":  1,
				"quota_reset_timezone":    "UTC",
				"quota_daily_used":        999.0,
				"quota_weekly_used":       999.0,
			}}
			stale.Extra = copyJSONMap(input.Extra)
			service.ComputeQuotaResetAt(stale.Extra)
			require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, stale, service.AccountBillingSettingsUpdate{AdminInput: input}))
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if currentWindow {
				require.EqualValues(t, 17, stored.Extra["quota_daily_used"])
				require.EqualValues(t, 39, stored.Extra["quota_weekly_used"])
				require.Equal(t, start, stored.Extra["quota_daily_start"])
				require.Equal(t, start, stored.Extra["quota_weekly_start"])
			} else {
				require.EqualValues(t, 0, stored.Extra["quota_daily_used"])
				require.EqualValues(t, 0, stored.Extra["quota_weekly_used"])
				require.NotEqual(t, start, stored.Extra["quota_daily_start"])
				require.NotEqual(t, start, stored.Extra["quota_weekly_start"])
			}
			require.Contains(t, stored.Extra, "quota_daily_reset_at")
			require.Contains(t, stored.Extra, "quota_weekly_reset_at")
		})
	}
}
