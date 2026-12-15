//go:build unit

package service

import (
	"context"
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
