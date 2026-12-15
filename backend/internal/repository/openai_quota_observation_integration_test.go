//go:build integration

package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type quotaObservationFixture struct {
	repository *accountRepository
	account    *service.Account
	source     *service.OpenAIResultSource
}

func createQuotaObservationFixture(t *testing.T, extra map[string]any) quotaObservationFixture {
	t.Helper()
	client := testEntClient(t)
	repository := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := &service.Account{
		Name:        "quota-observation-order",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "observation-access",
			"refresh_token":      "observation-refresh",
			"chatgpt_account_id": "observation-workspace",
			"chatgpt_user_id":    "observation-owner",
		},
		Extra: extra,
	}
	require.NoError(t, repository.Create(context.Background(), account))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	stored, err := repository.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	return quotaObservationFixture{
		repository: repository,
		account:    stored,
		source: &service.OpenAIResultSource{
			Selected:   stored,
			Credential: stored,
		},
	}
}

func quotaObservationWindow(observedAt any, usedPercent float64) map[string]any {
	return map[string]any{
		"codex_usage_updated_at":               observedAt,
		"codex_primary_used_percent":           usedPercent,
		"codex_primary_reset_after_seconds":    1800,
		"codex_primary_window_minutes":         300,
		"codex_secondary_used_percent":         usedPercent,
		"codex_secondary_reset_after_seconds":  86400,
		"codex_secondary_window_minutes":       10080,
		"codex_primary_over_secondary_percent": 1.0,
		"codex_5h_used_percent":                usedPercent,
		"codex_5h_reset_after_seconds":         1800,
		"codex_5h_window_minutes":              300,
		"codex_5h_reset_at":                    "2030-01-01T00:30:00Z",
		"codex_7d_used_percent":                usedPercent,
		"codex_7d_reset_after_seconds":         86400,
		"codex_7d_window_minutes":              10080,
		"codex_7d_reset_at":                    "2030-01-02T00:00:00Z",
	}
}

func TestOpenAIQuotaObservationKeepsNewestCommittedWindow(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		storedAt       any
		incomingAt     string
		acceptIncoming bool
	}{
		{
			name:       "older observation finishes later",
			storedAt:   "2030-01-01T00:00:02Z",
			incomingAt: "2030-01-01T00:00:01Z",
		},
		{
			name:       "same second preserves later nanoseconds",
			storedAt:   "2030-01-01T00:00:00.900000001Z",
			incomingAt: "2030-01-01T00:00:00.100000001Z",
		},
		{
			name:           "same second accepts later nanoseconds",
			storedAt:       "2030-01-01T00:00:00.100000001Z",
			incomingAt:     "2030-01-01T00:00:00.900000001Z",
			acceptIncoming: true,
		},
		{
			name:       "equal observation cannot replace its window",
			storedAt:   "2030-01-01T00:00:00.900000001Z",
			incomingAt: "2030-01-01T00:00:00.900000001Z",
		},
		{
			name:           "legacy second precision accepts newer observation",
			storedAt:       "2030-01-01T00:00:00Z",
			incomingAt:     "2030-01-01T00:00:00.000000001Z",
			acceptIncoming: true,
		},
		{
			name:       "offset is compared as an instant",
			storedAt:   "2030-01-01T08:00:02+08:00",
			incomingAt: "2030-01-01T00:00:01Z",
		},
		{
			name:           "unknown old text permits a valid observation",
			storedAt:       "unknown",
			incomingAt:     "2030-01-01T00:00:01Z",
			acceptIncoming: true,
		},
		{
			name:           "unknown old type permits a valid observation",
			storedAt:       42,
			incomingAt:     "2030-01-01T00:00:01Z",
			acceptIncoming: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := createQuotaObservationFixture(t, quotaObservationWindow(scenario.storedAt, 90))
			updates := quotaObservationWindow(scenario.incomingAt, 20)
			incomingTime, err := time.Parse(time.RFC3339Nano, scenario.incomingAt)
			require.NoError(t, err)
			updates["codex_primary_reset_after_seconds"] = 600
			updates["codex_secondary_reset_after_seconds"] = 3600
			updates["codex_primary_over_secondary_percent"] = 0.25
			updates["codex_5h_reset_after_seconds"] = 600
			updates["codex_5h_reset_at"] = incomingTime.Add(10 * time.Minute).Format(time.RFC3339)
			updates["codex_7d_reset_after_seconds"] = 3600
			updates["codex_7d_reset_at"] = incomingTime.Add(time.Hour).Format(time.RFC3339)
			updates["openai_compact_supported"] = true
			updates["codex_reset_credit_snapshot"] = map[string]any{
				"available_count": 1,
			}
			updates["codex_credits_snapshot"] = map[string]any{
				"fetched_at": 1893456001,
				"credits": map[string]any{
					"balance": "27.5",
				},
			}
			result, err := fixture.repository.UpdateOpenAIResultUsage(context.Background(), fixture.source, updates)
			require.NoError(t, err)
			require.True(t, result.Matched, "window age does not reject independent source-matched facts")
			stored, err := fixture.repository.GetByID(context.Background(), fixture.account.ID)
			require.NoError(t, err)
			for key := range quotaObservationWindow(scenario.incomingAt, 20) {
				if scenario.acceptIncoming {
					require.EqualValues(t, updates[key], stored.Extra[key], key)
				} else {
					require.Equal(t, fixture.account.Extra[key], stored.Extra[key], key)
				}
			}
			require.Equal(t, true, stored.Extra["openai_compact_supported"])
			require.EqualValues(t, 1, stored.Extra["codex_reset_credit_snapshot"].(map[string]any)["available_count"])
			require.Equal(t, "27.5", stored.Extra["codex_credits_snapshot"].(map[string]any)["credits"].(map[string]any)["balance"])
		})
	}
}

func TestOpenAIQuotaObservationSerializesConcurrentWriters(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		firstObservedAt  string
		firstUsedPercent float64
		lastObservedAt   string
		lastUsedPercent  float64
	}{
		{
			name:             "new observation commits before waiting old writer",
			firstObservedAt:  "2030-01-01T00:00:00.900000001Z",
			firstUsedPercent: 20,
			lastObservedAt:   "2030-01-01T00:00:00.100000001Z",
			lastUsedPercent:  90,
		},
		{
			name:             "old observation commits before waiting new writer",
			firstObservedAt:  "2030-01-01T00:00:00.100000001Z",
			firstUsedPercent: 90,
			lastObservedAt:   "2030-01-01T00:00:00.900000001Z",
			lastUsedPercent:  20,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			fixture := createQuotaObservationFixture(t, quotaObservationWindow("2029-12-31T23:59:59Z", 50))
			holder, err := integrationDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback() }()
			var holderPID int
			require.NoError(t, holder.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&holderPID))
			var lockedID int64
			require.NoError(t, holder.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=$1 FOR UPDATE", fixture.account.ID).Scan(&lockedID))
			completed := make(chan error, 2)
			var writers sync.WaitGroup
			defer func() {
				cancel()
				_ = holder.Rollback()
				writers.Wait()
			}()
			startWrite := func(observedAt string, usedPercent float64) {
				writers.Add(1)
				go func() {
					defer writers.Done()
					_, writeErr := fixture.repository.UpdateOpenAIResultUsage(ctx, fixture.source, quotaObservationWindow(observedAt, usedPercent))
					completed <- writeErr
				}()
			}
			waitForWriter := func(blockerPID int) int {
				var writerPID int
				require.Eventually(t, func() bool {
					err := integrationDB.QueryRowContext(ctx, "SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", blockerPID).Scan(&writerPID)
					return err == nil
				}, 5*time.Second, 10*time.Millisecond, "actual result transactions must queue behind the preceding row lock")
				return writerPID
			}
			startWrite(scenario.firstObservedAt, scenario.firstUsedPercent)
			firstWriterPID := waitForWriter(holderPID)
			startWrite(scenario.lastObservedAt, scenario.lastUsedPercent)
			waitForWriter(firstWriterPID)
			require.NoError(t, holder.Commit())
			require.NoError(t, <-completed)
			require.NoError(t, <-completed)
			stored, err := fixture.repository.GetByID(ctx, fixture.account.ID)
			require.NoError(t, err)
			require.Equal(t, "2030-01-01T00:00:00.900000001Z", stored.Extra["codex_usage_updated_at"])
			require.EqualValues(t, 20, stored.Extra["codex_5h_used_percent"])
		})
	}
}

func TestOpenAIQuotaObservationRetainsRowHistoryAcrossReauthorization(t *testing.T) {
	ctx := context.Background()
	observedAt := "2030-01-01T00:00:00.900000001Z"
	observationTime, err := time.Parse(time.RFC3339Nano, observedAt)
	require.NoError(t, err)
	initialExtra := quotaObservationWindow(observedAt, 90)
	initialExtra["codex_credits_snapshot"] = map[string]any{
		"fetched_at": observationTime.Unix(),
		"credits":    map[string]any{"balance": "27.50"},
	}
	fixture := createQuotaObservationFixture(t, initialExtra)
	admin := newAdminAccountWriteTestService(fixture.repository, testEntClient(t))
	_, err = admin.UpdateAccount(ctx, fixture.account.ID, &service.UpdateAccountInput{
		CredentialsUpdateMode: service.AccountCredentialsOAuthReauthorization,
		Credentials: map[string]any{
			"access_token":       "replacement-access",
			"refresh_token":      "replacement-refresh",
			"chatgpt_account_id": "replacement-workspace",
			"chatgpt_user_id":    "replacement-owner",
		},
	})
	require.NoError(t, err)
	current, err := fixture.repository.GetByID(ctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, observedAt, current.Extra["codex_usage_updated_at"])
	require.EqualValues(t, 90, current.Extra["codex_5h_used_percent"])
	require.Equal(t, fixture.account.Extra["codex_credits_snapshot"], current.Extra["codex_credits_snapshot"])

	staleWrite := quotaObservationWindow("2030-01-01T00:00:02Z", 70)
	staleWrite["openai_compact_supported"] = true
	staleWrite["codex_credits_snapshot"] = map[string]any{
		"fetched_at": observationTime.Add(2 * time.Second).Unix(),
		"credits":    map[string]any{"balance": "11.25"},
	}
	result, err := fixture.repository.UpdateOpenAIResultUsage(ctx, fixture.source, staleWrite)
	require.NoError(t, err)
	require.False(t, result.Matched, "a later timestamp cannot authorize a replaced owner")
	stored, err := fixture.repository.GetByID(ctx, fixture.account.ID)
	require.NoError(t, err)
	require.NotContains(t, stored.Extra, "openai_compact_supported")
	require.Equal(t, observedAt, stored.Extra["codex_usage_updated_at"])
	require.Equal(t, fixture.account.Extra["codex_credits_snapshot"], stored.Extra["codex_credits_snapshot"])

	newSource := &service.OpenAIResultSource{
		Selected:   current,
		Credential: current,
	}
	result, err = fixture.repository.UpdateOpenAIResultUsage(ctx, newSource, quotaObservationWindow("2030-01-01T00:00:03Z", 10))
	require.NoError(t, err)
	require.True(t, result.Matched)
	stored, err = fixture.repository.GetByID(ctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, "2030-01-01T00:00:03Z", stored.Extra["codex_usage_updated_at"])
	require.EqualValues(t, 10, stored.Extra["codex_5h_used_percent"])
}
