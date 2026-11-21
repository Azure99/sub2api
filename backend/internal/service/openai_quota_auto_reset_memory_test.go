package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type autoResetMemoryAccountRepo struct {
	*autoResetTestAccountRepo
	OpenAIResultRepository
}

func (r *autoResetMemoryAccountRepo) UpdateOpenAIResultUsage(ctx context.Context, _ *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	err := r.UpdateExtra(ctx, r.account.ID, updates)
	return OpenAIResultWrite{Matched: err == nil}, err
}

type autoResetMemoryQuota struct {
	*autoResetTestQuota
	code           string
	guardedQueries int
}

func (q *autoResetMemoryQuota) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemID string, expectedSource *OpenAIResultSource) (*OpenAIQuotaResetResult, error) {
	result, err := q.autoResetTestQuota.ResetCreditTargeted(ctx, accountID, creditID, redeemID, expectedSource)
	if err == nil {
		result.Code = q.code
		result.resultSource = q.usage.resultSource
	}
	return result, err
}

func (q *autoResetMemoryQuota) QueryUsageForAutoReset(ctx context.Context, accountID int64, expectedScope string) (*OpenAIQuotaUsage, error) {
	q.guardedQueries++
	if err := checkOpenAIAutoResetSource(expectedScope, q.usage.resultSource); err != nil {
		return nil, err
	}
	return q.QueryUsage(ctx, accountID)
}

type autoResetMemoryRecoverer struct {
	autoResetTestRecoverer
	calls int
}

func (r *autoResetMemoryRecoverer) RecoverAccountAfterSuccessfulTestForSource(context.Context, int64, *OpenAIResultSource, AccountRecoveryOptions) (*OpenAIResultRecovery, error) {
	r.calls++
	return &OpenAIResultRecovery{OpenAIResultWrite: OpenAIResultWrite{Matched: true}}, nil
}

func TestOpenAIAutoResetReplaysOnlyRememberedDeviceResults(t *testing.T) {
	for _, scenario := range []string{"same_source", "changed_access_token", "cleared_memory", "new_service", "no_credit"} {
		t.Run(scenario, func(t *testing.T) {
			_, baseRepo, baseQuota := newResetThresholdTestFixture(t, nil, 1)
			baseRepo.account.Extra["codex_fingerprint_mode"] = "device"
			baseRepo.account.Credentials = map[string]any{
				"access_token": "access-A", "refresh_token": "refresh-A",
				"chatgpt_account_id": "workspace", "chatgpt_user_id": "owner",
			}
			baseQuota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "credit", ExpiresAt: time.Now().Add(24 * time.Hour).Format(time.RFC3339)}}
			baseQuota.usage.resultSource = openAIAuxResultSource(baseRepo.account, baseRepo.account)
			repo := &autoResetMemoryAccountRepo{autoResetTestAccountRepo: baseRepo}
			quota := &autoResetMemoryQuota{autoResetTestQuota: baseQuota, code: "ok"}
			if scenario == "no_credit" {
				quota.code = "no_credit"
			}
			recoverer := &autoResetMemoryRecoverer{}
			store := newInMemoryIdempotencyRepo()
			coordinator := NewIdempotencyCoordinator(store, DefaultIdempotencyConfig())
			newService := func() *OpenAIQuotaAutoResetService {
				return NewOpenAIQuotaAutoResetService(repo, quota, recoverer, coordinator, nil, nil, nil)
			}
			svc := newService()
			require.NoError(t, svc.evaluateAccount(context.Background(), baseRepo.account.ID))
			firstRecoveryCalls := recoverer.calls
			firstPostQueries := quota.guardedQueries
			require.Len(t, store.data, 1)
			for _, record := range store.data {
				require.Equal(t, IdempotencyStatusSucceeded, record.Status)
				require.JSONEq(t, `{"code":"***","windows_reset":2}`, *record.ResponseBody)
			}

			switch scenario {
			case "changed_access_token":
				baseRepo.account.Credentials["access_token"] = "access-B"
				baseQuota.usage.resultSource = openAIAuxResultSource(baseRepo.account, baseRepo.account)
			case "cleared_memory":
				svc.consumedResults.Flush()
			case "new_service":
				svc = newService()
			}
			// Force a normal assessment to reach the existing durable result again.
			baseRepo.setExtraForTest("codex_usage_updated_at", time.Now().Add(-2*openAIAutoResetSnapshotTTL).Format(time.RFC3339))
			err := svc.evaluateAccount(context.Background(), baseRepo.account.ID)
			switch scenario {
			case "same_source":
				require.NoError(t, err)
				require.Equal(t, firstRecoveryCalls+1, recoverer.calls)
				require.Equal(t, firstPostQueries+1, quota.guardedQueries)
			case "no_credit":
				require.NoError(t, err)
				require.Zero(t, recoverer.calls)
				require.Zero(t, quota.guardedQueries)
				require.Equal(t, OpenAIAutoResetStatusNoCredit, baseRepo.stateForTest().Status)
			default:
				require.Error(t, err)
				require.Equal(t, firstRecoveryCalls, recoverer.calls)
				require.Equal(t, firstPostQueries, quota.guardedQueries)
			}
			require.Equal(t, int32(1), quota.resetCalls.Load(), "recovery must not consume the credit again")
		})
	}
}
