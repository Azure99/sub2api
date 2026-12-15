package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIQuotaObservationsOrderBalancesIndependently(t *testing.T) {
	currentAt := time.Date(2026, time.December, 16, 12, 0, 0, 0, time.UTC)
	for _, scenario := range []struct {
		name           string
		windowAt       time.Time
		balanceAt      time.Time
		unknownBalance bool
		keepWindow     bool
		keepBalance    bool
	}{
		{
			name:       "new window cannot authorize an older balance",
			windowAt:   currentAt.Add(time.Second),
			balanceAt:  currentAt.Add(-time.Second),
			keepWindow: true,
		},
		{
			name:        "old window cannot discard a newer balance",
			windowAt:    currentAt.Add(-time.Second),
			balanceAt:   currentAt.Add(time.Second),
			keepBalance: true,
		},
		{
			name:        "equal balance second retains the original overwrite behavior",
			windowAt:    currentAt,
			balanceAt:   currentAt,
			keepBalance: true,
		},
		{
			name:           "missing credits are a new unknown balance",
			windowAt:       currentAt,
			balanceAt:      currentAt.Add(time.Second),
			unknownBalance: true,
			keepBalance:    true,
		},
		{
			name:        "missing balance timestamp retains the original overwrite behavior",
			windowAt:    currentAt,
			keepBalance: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			current := map[string]any{
				"codex_usage_updated_at": currentAt.Format(time.RFC3339Nano),
				openaiQuotaCreditsKey: map[string]any{
					"fetched_at": float64(currentAt.Unix()),
				},
			}
			balance := "22.50"
			snapshot := openAICreditsSnapshot{
				Credits: &OpenAICredits{HasCredits: true, Balance: &balance},
			}
			if !scenario.balanceAt.IsZero() {
				snapshot.FetchedAt = scenario.balanceAt.Unix()
			}
			if scenario.unknownBalance {
				snapshot.Credits = nil
			}
			updates := map[string]any{
				"codex_usage_updated_at":   scenario.windowAt.Format(time.RFC3339Nano),
				"codex_5h_used_percent":    7,
				openaiQuotaCreditsKey:      snapshot,
				openaiQuotaResetCreditsKey: &OpenAIRateLimitResetCredits{AvailableCount: 0},
				"openai_compact_supported": true,
			}

			filtered := FilterOpenAIQuotaObservationUpdates(current, updates)

			if scenario.keepWindow {
				require.Equal(t, 7, filtered["codex_5h_used_percent"])
			} else {
				require.NotContains(t, filtered, "codex_5h_used_percent")
			}
			if scenario.keepBalance {
				require.Equal(t, snapshot, filtered[openaiQuotaCreditsKey])
			} else {
				require.NotContains(t, filtered, openaiQuotaCreditsKey)
			}
			require.Equal(t, updates[openaiQuotaResetCreditsKey], filtered[openaiQuotaResetCreditsKey])
			require.Equal(t, true, filtered["openai_compact_supported"])
			require.Contains(t, updates, openaiQuotaCreditsKey, "filtering must not mutate the caller's observation")
		})
	}
}
