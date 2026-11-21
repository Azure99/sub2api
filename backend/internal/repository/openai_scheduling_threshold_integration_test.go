//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type thresholdRuntimeRecorder struct {
	gateway     service.OpenAIGatewayService
	sources     []*service.OpenAIResultSource
	legacyCalls int
}

func (r *thresholdRuntimeRecorder) BlockAccountScheduling(a *service.Account, until time.Time, reason string) {
	r.legacyCalls++
	r.gateway.BlockAccountScheduling(a, until, reason)
}
func (r *thresholdRuntimeRecorder) ClearAccountSchedulingBlock(id int64) {
	r.gateway.ClearAccountSchedulingBlock(id)
}
func (r *thresholdRuntimeRecorder) BlockOpenAIResultScheduling(source *service.OpenAIResultSource, a *service.Account, until time.Time, reason string, authentication bool) {
	r.sources = append(r.sources, source)
	r.gateway.BlockOpenAIResultScheduling(source, a, until, reason, authentication)
}

func newThresholdTestAccount(t *testing.T, shadow bool) (*accountRepository, *service.Account, *service.Account) {
	t.Helper()
	ctx := context.Background()
	repo, parent := newOpenAIResultTestAccount(t)
	selected := parent
	if shadow {
		_, selected = newOpenAIResultTestAccount(t)
		_, err := integrationDB.ExecContext(ctx, "UPDATE accounts SET parent_account_id=$1, quota_dimension='spark', credentials='{}'::jsonb WHERE id=$2", parent.ID, selected.ID)
		require.NoError(t, err)
		selected, err = repo.GetByID(ctx, selected.ID)
		require.NoError(t, err)
	}
	selected.Credentials["account_scheduling_threshold"] = 80
	require.NoError(t, repo.UpdateCredentials(ctx, selected.ID, selected.Credentials))
	require.NoError(t, repo.UpdateExtra(ctx, selected.ID, map[string]any{
		"codex_5h_used_percent": 95.0,
		"codex_5h_reset_at":     time.Now().UTC().Add(time.Hour).Truncate(time.Second).Format(time.RFC3339),
	}))
	selected, err := repo.GetByID(ctx, selected.ID)
	require.NoError(t, err)
	if !shadow {
		parent = selected
	}
	return repo, selected, parent
}

func thresholdCandidate(t *testing.T, account *service.Account, projection bool) *service.Account {
	t.Helper()
	if !projection {
		return account
	}
	ctx := context.Background()
	cache := NewSchedulerCache(testRedis(t))
	bucket := service.SchedulerBucket{GroupID: account.ID, Platform: service.PlatformOpenAI, Mode: service.SchedulerModeSingle}
	token, err := cache.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(ctx, bucket, token, []service.Account{*account}))
	list, hit, err := cache.GetSnapshot(ctx, bucket)
	require.NoError(t, err)
	require.True(t, hit)
	require.Len(t, list, 1)
	require.NotContains(t, list[0].Credentials, "access_token")
	require.NotContains(t, list[0].Credentials, "chatgpt_account_id")
	return list[0]
}

func thresholdLimiter(t *testing.T, repo service.AccountRepository) (*service.RateLimitService, *thresholdRuntimeRecorder, service.TempUnschedCache) {
	t.Helper()
	cache := NewTempUnschedCache(testRedis(t))
	limiter := service.NewRateLimitService(repo, nil, &config.Config{}, nil, cache)
	limiter.SetSettingService(service.NewSettingService(nil, &config.Config{}))
	recorder := &thresholdRuntimeRecorder{}
	limiter.SetAccountRuntimeBlocker(recorder)
	return limiter, recorder, cache
}

func TestOpenAIDeviceThresholdUsesCurrentPersistedQuota(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		for _, projection := range []bool{false, true} {
			for _, change := range []string{"unchanged_high", "owner_replaced_low", "owner_replaced_retained_high", "same_owner_rotation", "unknown_owner_rotation", "current_low", "current_override_disabled", "current_expired_window", "current_identity_conflict", "current_other_cooldown"} {
				t.Run(fmt.Sprintf("shadow_%t/projection_%t/%s", shadow, projection, change), func(t *testing.T) {
					ctx := context.Background()
					repo, selected, parent := newThresholdTestAccount(t, shadow)
					candidate := thresholdCandidate(t, selected, projection)
					wantPause := change == "unchanged_high" || change == "owner_replaced_retained_high" || change == "same_owner_rotation" || change == "unknown_owner_rotation"
					if change == "owner_replaced_low" || change == "owner_replaced_retained_high" || change == "same_owner_rotation" || change == "unknown_owner_rotation" {
						parent.Credentials["access_token"] = "access-B"
						parent.Credentials["refresh_token"] = "refresh-B"
						if change == "unknown_owner_rotation" {
							delete(parent.Credentials, "chatgpt_user_id")
						}
						if change == "owner_replaced_low" || change == "owner_replaced_retained_high" {
							parent.Credentials["chatgpt_user_id"] = "owner-B"
							parent.Credentials["chatgpt_account_id"] = "workspace-B"
						}
						require.NoError(t, repo.UpdateCredentials(ctx, parent.ID, parent.Credentials))
					}
					switch change {
					case "owner_replaced_low", "current_low":
						require.NoError(t, repo.UpdateExtra(ctx, selected.ID, map[string]any{"codex_5h_used_percent": 10.0}))
					case "current_override_disabled":
						selected.Credentials["account_scheduling_threshold"] = 100
						require.NoError(t, repo.UpdateCredentials(ctx, selected.ID, selected.Credentials))
					case "current_expired_window":
						require.NoError(t, repo.UpdateExtra(ctx, selected.ID, map[string]any{"codex_5h_reset_at": time.Now().Add(-time.Minute).Format(time.RFC3339)}))
					case "current_identity_conflict":
						selected.Credentials["chatgpt_account_id"] = "workspace"
						require.NoError(t, repo.UpdateCredentials(ctx, selected.ID, selected.Credentials))
						require.NoError(t, repo.UpdateExtra(ctx, selected.ID, map[string]any{"chatgpt_account_id": "conflicting-workspace"}))
					case "current_other_cooldown":
						require.NoError(t, repo.SetOverloaded(ctx, selected.ID, time.Now().Add(time.Hour)))
					}
					limiter, runtime, cache := thresholdLimiter(t, repo)
					require.Equal(t, wantPause, limiter.ApplyAccountSchedulingThreshold(ctx, candidate))
					current, err := repo.GetByID(ctx, selected.ID)
					require.NoError(t, err)
					require.Equal(t, wantPause, current.TempUnschedulableUntil != nil)
					state, err := cache.GetTempUnsched(ctx, selected.ID)
					require.NoError(t, err)
					require.Nil(t, state, "device threshold results must not publish an owner-free Redis pause")
					require.Zero(t, runtime.legacyCalls)
					if wantPause {
						require.Len(t, runtime.sources, 1)
						actualParent, err := repo.GetByID(ctx, parent.ID)
						require.NoError(t, err)
						require.Equal(t, service.OpenAIResultScope(&service.OpenAIResultSource{Selected: current, Credential: actualParent}), service.OpenAIResultScope(runtime.sources[0]))
						var outboxCount int
						require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM scheduler_outbox WHERE account_id=$1", selected.ID).Scan(&outboxCount))
						require.True(t, limiter.ApplyAccountSchedulingThreshold(ctx, candidate), "an existing same pause remains filtered")
						require.Len(t, runtime.sources, 1, "an existing pause does not publish another block")
						var afterCount int
						require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM scheduler_outbox WHERE account_id=$1", selected.ID).Scan(&afterCount))
						require.Equal(t, outboxCount, afterCount)
					} else {
						require.Empty(t, runtime.sources)
					}
				})
			}
		}
	}
}

func TestOpenAIDeviceThresholdBindingChangeDoesNotPause(t *testing.T) {
	ctx := context.Background()
	repo, selected, _ := newThresholdTestAccount(t, true)
	_, replacement := newOpenAIResultTestAccount(t)
	candidate := thresholdCandidate(t, selected, true)
	_, err := integrationDB.ExecContext(ctx, "UPDATE accounts SET parent_account_id=$1 WHERE id=$2", replacement.ID, selected.ID)
	require.NoError(t, err)
	// The child must be removed before its newly linked parent's cleanup.
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(ctx, "UPDATE accounts SET parent_account_id=NULL, quota_dimension='global' WHERE id=$1", selected.ID)
		require.NoError(t, err)
	})
	limiter, runtime, cache := thresholdLimiter(t, repo)
	require.True(t, limiter.ApplyAccountSchedulingThreshold(ctx, candidate), "a changed binding retains only this stale candidate's filter")
	current, err := repo.GetByID(ctx, selected.ID)
	require.NoError(t, err)
	require.Nil(t, current.TempUnschedulableUntil)
	state, err := cache.GetTempUnsched(ctx, selected.ID)
	require.NoError(t, err)
	require.Nil(t, state)
	require.Empty(t, runtime.sources)
	require.Zero(t, runtime.legacyCalls)
}

type thresholdPostCommitRepository struct {
	*accountRepository
	afterCommit func()
}

func (r *thresholdPostCommitRepository) ApplyOpenAIDeviceSchedulingThreshold(ctx context.Context, id int64, parentID *int64, thresholds map[string]int) (*service.OpenAIResultSource, bool, error) {
	source, blocked, err := r.accountRepository.ApplyOpenAIDeviceSchedulingThreshold(ctx, id, parentID, thresholds)
	if err == nil && source != nil {
		r.afterCommit()
	}
	return source, blocked, err
}

func TestOpenAIDeviceThresholdLateRuntimeKeepsCommittedSource(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		t.Run(fmt.Sprintf("shadow_%t", shadow), func(t *testing.T) {
			ctx := context.Background()
			repo, selected, parent := newThresholdTestAccount(t, shadow)
			before := &service.OpenAIResultSource{Selected: selected, Credential: parent}
			wrapper := &thresholdPostCommitRepository{accountRepository: repo, afterCommit: func() {
				current, err := repo.GetByID(ctx, parent.ID)
				require.NoError(t, err)
				current.Credentials["chatgpt_user_id"] = "owner-B"
				current.Credentials["access_token"] = "access-B"
				require.NoError(t, repo.UpdateCredentials(ctx, parent.ID, current.Credentials))
			}}
			limiter, runtime, cache := thresholdLimiter(t, wrapper)
			require.True(t, limiter.ApplyAccountSchedulingThreshold(ctx, selected))
			require.Len(t, runtime.sources, 1)
			require.Zero(t, runtime.legacyCalls)
			require.Equal(t, service.OpenAIResultScope(before), service.OpenAIResultScope(runtime.sources[0]))
			currentParent, err := repo.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			require.NotEqual(t, service.OpenAIResultScope(&service.OpenAIResultSource{Selected: selected, Credential: currentParent}), service.OpenAIResultScope(runtime.sources[0]))
			state, err := cache.GetTempUnsched(ctx, selected.ID)
			require.NoError(t, err)
			require.Nil(t, state)
		})
	}
}

func TestOpenAIDeviceThresholdWaitsForCurrentQuota(t *testing.T) {
	ctx := context.Background()
	repo, selected, _ := newThresholdTestAccount(t, false)
	candidate := thresholdCandidate(t, selected, true)
	tx, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var pid int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid() FROM accounts WHERE id=$1 FOR UPDATE", selected.ID).Scan(&pid))
	limiter, runtime, cache := thresholdLimiter(t, repo)
	result := make(chan bool, 1)
	go func() { result <- limiter.ApplyAccountSchedulingThreshold(ctx, candidate) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := integrationDB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))", pid).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond, "threshold must wait for the current selected row")
	_, err = tx.ExecContext(ctx, "UPDATE accounts SET extra=jsonb_set(extra, '{codex_5h_used_percent}', '10'::jsonb) WHERE id=$1", selected.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	select {
	case blocked := <-result:
		require.False(t, blocked)
	case <-time.After(5 * time.Second):
		t.Fatal("threshold did not complete after releasing the row")
	}
	current, err := repo.GetByID(ctx, selected.ID)
	require.NoError(t, err)
	require.Nil(t, current.TempUnschedulableUntil)
	state, err := cache.GetTempUnsched(ctx, selected.ID)
	require.NoError(t, err)
	require.Nil(t, state)
	require.Empty(t, runtime.sources)
	require.Zero(t, runtime.legacyCalls)
}

func TestOpenAIDeviceThresholdDoesNotBridgeExpiredWindow(t *testing.T) {
	for _, phase := range []string{"waiting_for_row_lock", "after_commit"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			repo, selected, _ := newThresholdTestAccount(t, false)
			resetAt := time.Now().UTC().Add(2 * time.Second).Truncate(time.Second)
			require.NoError(t, repo.UpdateExtra(ctx, selected.ID, map[string]any{"codex_5h_reset_at": resetAt.Format(time.RFC3339)}))
			selected, err := repo.GetByID(ctx, selected.ID)
			require.NoError(t, err)
			candidate := thresholdCandidate(t, selected, true)
			waitForReset := func() {
				require.Eventually(t, func() bool { return !time.Now().Before(resetAt) }, 3*time.Second, 10*time.Millisecond)
			}
			var limiter *service.RateLimitService
			var runtime *thresholdRuntimeRecorder
			var cache service.TempUnschedCache
			if phase == "waiting_for_row_lock" {
				tx, err := integrationDB.BeginTx(ctx, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = tx.Rollback() })
				var pid int
				require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid() FROM accounts WHERE id=$1 FOR UPDATE", selected.ID).Scan(&pid))
				limiter, runtime, cache = thresholdLimiter(t, repo)
				result := make(chan bool, 1)
				go func() { result <- limiter.ApplyAccountSchedulingThreshold(ctx, candidate) }()
				require.Eventually(t, func() bool {
					var waiting bool
					err := integrationDB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))", pid).Scan(&waiting)
					return err == nil && waiting
				}, time.Second, 10*time.Millisecond)
				waitForReset()
				require.NoError(t, tx.Commit())
				select {
				case blocked := <-result:
					require.False(t, blocked, "a window that expired while waiting for its row must not create a pause")
				case <-time.After(5 * time.Second):
					t.Fatal("threshold did not complete after releasing the row")
				}
			} else {
				wrapper := &thresholdPostCommitRepository{accountRepository: repo, afterCommit: waitForReset}
				limiter, runtime, cache = thresholdLimiter(t, wrapper)
				require.True(t, limiter.ApplyAccountSchedulingThreshold(ctx, candidate), "the committed threshold retains this call's filter")
			}
			current, err := repo.GetByID(ctx, selected.ID)
			require.NoError(t, err)
			if phase == "waiting_for_row_lock" {
				require.Nil(t, current.TempUnschedulableUntil)
			} else {
				require.NotNil(t, current.TempUnschedulableUntil)
				require.False(t, current.TempUnschedulableUntil.After(time.Now()))
			}
			state, err := cache.GetTempUnsched(ctx, selected.ID)
			require.NoError(t, err)
			require.Nil(t, state)
			if phase == "waiting_for_row_lock" {
				require.Empty(t, runtime.sources)
			}
			require.Zero(t, runtime.legacyCalls)
		})
	}
}
