//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCachePostResetSnapshotWithoutWindowsKeepsIndependentFacts(t *testing.T) {
	account := quotaSourceTestAccount()
	observedAt := time.Now().UTC()
	source := openAIAuxResultSource(account, account)
	repository := &accountUsageQuotaQueryRepository{
		stubQuotaAccountRepo: &stubQuotaAccountRepo{
			accounts: map[int64]*Account{account.ID: account},
		},
		SnapshotWrites: make(chan accountUsageQuotaSnapshotWrite, 1),
	}
	balance := "27.5"
	credits := &OpenAIRateLimitResetCredits{
		AvailableCount: 0,
		resultSource:   source,
	}
	usage := &OpenAIQuotaUsage{
		RateLimit: &OpenAIRateLimit{},
		Credits: &OpenAICredits{
			HasCredits: true,
			Balance:    &balance,
		},
		RateLimitResetCredits: credits,
		FetchedAt:             observedAt.Unix(),
		observedAt:            observedAt,
		resultSource:          source,
	}
	quota := NewOpenAIQuotaService(repository, nil, nil, nil, nil)

	require.NoError(t, quota.CachePostResetSnapshot(context.Background(), account.ID, usage))

	require.Len(t, repository.SnapshotWrites, 1)
	write := <-repository.SnapshotWrites
	require.NotNil(t, write.Source)
	require.Equal(t, account.ID, write.Source.Selected.ID)
	require.NotContains(t, write.Updates, "codex_usage_updated_at")
	require.NotContains(t, write.Updates, "codex_5h_used_percent")
	require.NotContains(t, write.Updates, "codex_7d_used_percent")
	require.Len(t, write.Updates, 2, "an empty envelope publishes only its independent credits and card facts")
	require.Equal(t, credits, write.Updates[openaiQuotaResetCreditsKey])
	require.Equal(t, openAICreditsSnapshot{
		Credits:   usage.Credits,
		FetchedAt: observedAt.Unix(),
	}, write.Updates[openaiQuotaCreditsKey])
}

func TestAccountUsageQuotaDisplayUsesTimeAfterCardDetails(t *testing.T) {
	const resetAfter = time.Second
	const cardDetailsDelay = 2 * time.Second
	account := quotaSourceTestAccount()
	mainRequestTime := make(chan time.Time, 1)
	cardRequestTime := make(chan time.Time, 1)
	cardReplyTime := make(chan time.Time, 1)
	fixture := newAccountUsageQuotaQueryFixture(t, account, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/backend-api/wham/usage":
			mainRequestAt := time.Now()
			mainRequestTime <- mainRequestAt
			_ = json.NewEncoder(writer).Encode(OpenAIQuotaUsage{
				RateLimit: &OpenAIRateLimit{
					PrimaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        100,
						LimitWindowSeconds: 5 * 60 * 60,
						ResetAfterSeconds:  int64(resetAfter / time.Second),
						ResetAt:            mainRequestAt.Add(resetAfter).Unix(),
					},
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        80,
						LimitWindowSeconds: 7 * 24 * 60 * 60,
						ResetAfterSeconds:  int64(resetAfter / time.Second),
						ResetAt:            mainRequestAt.Add(resetAfter).Unix(),
					},
				},
			})
		case manualResetCreditsPath:
			cardRequestTime <- time.Now()
			time.Sleep(cardDetailsDelay)
			cardReplyTime <- time.Now()
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"available_count": 0,
				"credits":         []any{},
			})
		default:
			http.NotFound(writer, request)
		}
	})
	statistics := &windowCostRepo{}
	fixture.Service.usageLogRepo = statistics

	usage, err := fixture.Service.GetUsage(context.Background(), account.ID, true)
	returnedAt := time.Now()

	require.NoError(t, err)
	require.Equal(t, "active", usage.Source)
	require.Len(t, mainRequestTime, 1, "the main quota request must have completed")
	require.Len(t, cardRequestTime, 1, "the card detail request must have started")
	require.Len(t, cardReplyTime, 1, "the card detail response must have completed")
	mainRequestAt := <-mainRequestTime
	cardRequestAt := <-cardRequestTime
	cardReplyAt := <-cardReplyTime
	require.NotNil(t, usage.FiveHour)
	require.NotNil(t, usage.SevenDay)
	require.Zero(t, usage.FiveHour.Utilization)
	require.Zero(t, usage.FiveHour.RemainingSeconds)
	require.Zero(t, usage.SevenDay.Utilization)
	require.Zero(t, usage.SevenDay.RemainingSeconds)
	require.NotNil(t, usage.UpdatedAt)
	require.False(t, usage.UpdatedAt.Before(mainRequestAt))
	require.False(t, usage.UpdatedAt.After(cardRequestAt))
	write := receiveAccountUsageQuotaSnapshot(t, fixture)
	observedAt, err := time.Parse(time.RFC3339Nano, write.Updates["codex_usage_updated_at"].(string))
	require.NoError(t, err)
	require.True(t, usage.UpdatedAt.Equal(observedAt), "display age stays bound to the main quota observation")
	requireAccountUsageQuotaRequests(t, fixture)
	require.Len(t, statistics.starts, 2)
	fiveHourDecisionAt := statistics.starts[0].Add(5 * time.Hour)
	sevenDayDecisionAt := statistics.starts[1].Add(7 * 24 * time.Hour)
	require.False(t, fiveHourDecisionAt.Before(cardReplyAt))
	require.False(t, fiveHourDecisionAt.After(returnedAt))
	require.False(t, sevenDayDecisionAt.Before(cardReplyAt))
	require.False(t, sevenDayDecisionAt.After(returnedAt))
}
