package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type autoResetMemoryQuota struct {
	*autoResetTestQuota
	code           string
	guardedQueries int
	expectedSource *OpenAIResultSource
}

func (q *autoResetMemoryQuota) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemID string, expectedSource *OpenAIResultSource) (*OpenAIQuotaResetResult, error) {
	q.expectedSource = expectedSource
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
	tests := []struct {
		Name                       string
		ResultCode                 string
		ChangeBeforeReplay         string
		ExpectError                bool
		ExpectedFirstRecoveryCalls int
		ExpectedFirstPostQueries   int
		ExpectedRecoveryIncrement  int
		ExpectedPostQueryIncrement int
		ExpectedState              string
	}{
		{
			Name:                       "same_source",
			ResultCode:                 "ok",
			ExpectedFirstRecoveryCalls: 1,
			ExpectedFirstPostQueries:   1,
			ExpectedRecoveryIncrement:  1,
			ExpectedPostQueryIncrement: 1,
		},
		{
			Name:                       "changed_access_token",
			ResultCode:                 "ok",
			ExpectedFirstRecoveryCalls: 1,
			ExpectedFirstPostQueries:   1,
			ChangeBeforeReplay:         "access_token",
			ExpectError:                true,
		},
		{
			Name:                       "cleared_memory",
			ResultCode:                 "ok",
			ExpectedFirstRecoveryCalls: 1,
			ExpectedFirstPostQueries:   1,
			ChangeBeforeReplay:         "clear_memory",
			ExpectError:                true,
		},
		{
			Name:                       "new_service",
			ResultCode:                 "ok",
			ExpectedFirstRecoveryCalls: 1,
			ExpectedFirstPostQueries:   1,
			ChangeBeforeReplay:         "new_service",
			ExpectError:                true,
		},
		{
			Name:          "no_credit",
			ResultCode:    "no_credit",
			ExpectedState: OpenAIAutoResetStatusNoCredit,
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			_, baseRepo, baseQuota := newResetThresholdTestFixture(t, nil, 1)
			baseRepo.account.Extra["codex_fingerprint_mode"] = "device"
			baseRepo.account.Credentials = map[string]any{
				"access_token":       "access-A",
				"refresh_token":      "refresh-A",
				"chatgpt_account_id": "workspace",
				"chatgpt_user_id":    "owner",
			}
			baseQuota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{
				{
					ID:        "credit",
					ExpiresAt: time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				},
			}
			baseQuota.usage.resultSource = openAIAuxResultSource(baseRepo.account, baseRepo.account)
			quota := &autoResetMemoryQuota{
				autoResetTestQuota: baseQuota,
				code:               test.ResultCode,
			}

			recoverer := &autoResetMemoryRecoverer{}
			store := newInMemoryIdempotencyRepo()
			coordinator := NewIdempotencyCoordinator(store, DefaultIdempotencyConfig())
			newService := func() *OpenAIQuotaAutoResetService {
				return NewOpenAIQuotaAutoResetService(baseRepo, quota, recoverer, coordinator, nil, nil, nil)
			}
			svc := newService()
			require.NoError(t, svc.evaluateAccount(context.Background(), baseRepo.account.ID))
			require.Equal(t, test.ExpectedFirstRecoveryCalls, recoverer.calls)
			require.Equal(t, test.ExpectedFirstPostQueries, quota.guardedQueries)
			firstRecoveryCalls := recoverer.calls
			firstPostQueries := quota.guardedQueries
			require.Len(t, store.data, 1)
			for _, record := range store.data {
				require.Equal(t, IdempotencyStatusSucceeded, record.Status)
				require.JSONEq(t, `{
					"code": "***",
					"windows_reset": 2
				}`, *record.ResponseBody)
			}

			switch test.ChangeBeforeReplay {
			case "access_token":
				baseRepo.account.Credentials["access_token"] = "access-B"
				baseQuota.usage.resultSource = openAIAuxResultSource(baseRepo.account, baseRepo.account)
			case "clear_memory":
				svc.consumedResults.Flush()
			case "new_service":
				svc = newService()
			}
			// Force a normal assessment to reach the existing durable result again.
			baseRepo.setExtraForTest("codex_usage_updated_at", time.Now().Add(-2*openAIAutoResetSnapshotTTL).Format(time.RFC3339))
			err := svc.evaluateAccount(context.Background(), baseRepo.account.ID)
			if test.ExpectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, firstRecoveryCalls+test.ExpectedRecoveryIncrement, recoverer.calls)
			require.Equal(t, firstPostQueries+test.ExpectedPostQueryIncrement, quota.guardedQueries)
			if test.ExpectedState != "" {
				require.Equal(t, test.ExpectedState, baseRepo.stateForTest().Status)
			}
			require.Equal(t, int32(1), quota.resetCalls.Load(), "recovery must not consume the credit again")
		})
	}
}

type autoResetLegacyRecoverer struct {
	autoResetTestRecoverer
	calls  int
	source *OpenAIResultSource
}

func (recoverer *autoResetLegacyRecoverer) RecoverAccountAfterSuccessfulTestForSource(ctx context.Context, accountID int64, source *OpenAIResultSource, options AccountRecoveryOptions) (*OpenAIResultRecovery, error) {
	recoverer.calls++
	recoverer.source = source
	return recoverer.autoResetTestRecoverer.RecoverAccountAfterSuccessfulTestForSource(ctx, accountID, source, options)
}

func (recoverer *autoResetLegacyRecoverer) RecoverAccountState(context.Context, int64, AccountRecoveryOptions) (*SuccessfulTestRecoveryResult, error) {
	recoverer.calls++
	return &SuccessfulTestRecoveryResult{}, nil
}

func TestOpenAIAutoResetNonDeviceReplayStopsPostProcess(t *testing.T) {
	_, repo, baseQuota := newResetThresholdTestFixture(t, nil, 1)
	baseQuota.usage.resultSource = openAIResultSourceForAttempt(repo.account, repo.account)
	baseQuota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{
		{
			ID:        "synthetic-legacy-credit",
			ExpiresAt: time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	}
	quota := &autoResetMemoryQuota{autoResetTestQuota: baseQuota, code: "ok"}
	recoverer := &autoResetLegacyRecoverer{}
	store := newInMemoryIdempotencyRepo()
	coordinator := NewIdempotencyCoordinator(store, DefaultIdempotencyConfig())
	svc := NewOpenAIQuotaAutoResetService(repo, quota, recoverer, coordinator, nil, nil, nil)
	require.NoError(t, svc.evaluateAccount(context.Background(), repo.account.ID))
	require.Equal(t, 1, recoverer.calls)
	require.NotNil(t, recoverer.source)
	require.Nil(t, OpenAIStrictResultSource(recoverer.source))
	require.NotNil(t, quota.expectedSource)
	require.Nil(t, OpenAIStrictResultSource(quota.expectedSource), "a legacy result guard does not add a strict consume preflight")
	require.Zero(t, quota.guardedQueries, "a fresh legacy result keeps its ordinary post-consumption query")
	require.Equal(t, int32(1), quota.resetCalls.Load())
	firstQueries := quota.queryCalls.Load()

	repo.setExtraForTest("codex_usage_updated_at", time.Now().Add(-2*openAIAutoResetSnapshotTTL).Format(time.RFC3339))
	err := svc.evaluateAccount(context.Background(), repo.account.ID)
	require.Error(t, err)
	require.Equal(t, 1, recoverer.calls, "stops recovery for a replay without a remembered device result")
	require.Equal(t, firstQueries+1, quota.queryCalls.Load(), "only the assessment query runs; no post-consumption query")
	require.Equal(t, int32(1), quota.resetCalls.Load())
}
