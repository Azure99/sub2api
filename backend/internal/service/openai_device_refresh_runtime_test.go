//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type deviceRefreshRuntimeRepo struct {
	*deviceRefreshRepo
	afterCooldown  func()
	fallbackWrites int
}

func (r *deviceRefreshRuntimeRepo) SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx context.Context, snapshot *Account, until time.Time, reason string) (bool, error) {
	applied, err := r.deviceRefreshRepo.SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx, snapshot, until, reason)
	if applied && err == nil && r.afterCooldown != nil {
		// The CAS has completed, but refreshWithRetry has not yet published
		// its runtime notification. Run the intervening admin/request steps.
		r.afterCooldown()
	}
	return applied, err
}

func (r *deviceRefreshRuntimeRepo) ClearError(_ context.Context, id int64) error {
	r.accountsByID[id].Status = StatusActive
	r.accountsByID[id].ErrorMessage = ""
	return nil
}

func (r *deviceRefreshRuntimeRepo) ClearRateLimit(_ context.Context, id int64) error {
	r.accountsByID[id].RateLimitedAt = nil
	r.accountsByID[id].RateLimitResetAt = nil
	return nil
}

func (r *deviceRefreshRuntimeRepo) ClearAntigravityQuotaScopes(context.Context, int64) error {
	return nil
}

func (r *deviceRefreshRuntimeRepo) ClearModelRateLimits(context.Context, int64) error {
	return nil
}

func (r *deviceRefreshRuntimeRepo) ClearTempUnschedulable(_ context.Context, id int64) error {
	r.accountsByID[id].TempUnschedulableUntil = nil
	r.accountsByID[id].TempUnschedulableReason = ""
	return nil
}

func (r *deviceRefreshRuntimeRepo) ApplyOpenAIResult429State(_ context.Context, source *OpenAIResultSource, state OpenAI429State) (OpenAIResultWrite, bool, error) {
	current := r.accountsByID[source.Selected.ID]
	matched := MatchOpenAIResultSource(source, current, current, true)
	if matched && state.ResetAt != nil {
		r.fallbackWrites++
		current.RateLimitResetAt = state.ResetAt
	}
	return OpenAIResultWrite{Matched: matched}, false, nil
}

func TestDeviceLateRefreshNotificationPreservesReplacement429Window(t *testing.T) {
	for _, tc := range []struct {
		name                string
		primary             bool
		rotateAccessToken   bool
		publishNotification bool
		wantRetry           bool
	}{
		{name: "org_only_without_late_notification", wantRetry: true},
		{name: "org_only_late_notification", publishNotification: true, wantRetry: true},
		{name: "primary_ignores_unrelated_org_change", primary: true, publishNotification: true},
		{name: "same_owner_access_token_rotation", primary: true, rotateAccessToken: true, publishNotification: true, wantRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			original := deviceRefreshAccount()
			original.Credentials["expires_at"] = time.Now().Add(10 * time.Minute).Format(time.RFC3339)
			original.Credentials["organization_id"] = "org-A"
			if !tc.primary {
				delete(original.Credentials, "chatgpt_account_id")
			}
			repo := &deviceRefreshRuntimeRepo{
				deviceRefreshRepo: newDeviceRefreshRepo(snapshotOAuthRefreshAccount(original)),
			}
			limits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
			gateway := &OpenAIGatewayService{
				accountRepo:         repo,
				rateLimitService:    limits,
				openAITokenProvider: NewOpenAITokenProvider(repo, newOpenAITokenCacheStub(), nil),
			}
			limits.SetAccountRuntimeBlocker(gateway)
			refresh := &TokenRefreshService{
				accountRepo:   repo,
				refreshAPI:    NewOAuthRefreshAPI(repo, nil),
				refreshPolicy: DefaultBackgroundRefreshPolicy(),
				cfg:           &config.TokenRefreshConfig{MaxRetries: 1},
			}
			if tc.publishNotification {
				refresh.SetAccountRuntimeBlocker(gateway)
			}

			var selected *Account
			var source *OpenAIResultSource
			repo.afterCooldown = func() {
				current := repo.accountsByID[original.ID]
				require.NotNil(t, current.TempUnschedulableUntil)
				current.Credentials["organization_id"] = "org-B"
				if tc.rotateAccessToken {
					current.Credentials["access_token"] = "same-owner-new-at"
				}
				admin := &adminServiceImpl{accountRepo: repo, runtimeBlocker: gateway}
				var err error
				selected, err = admin.ClearAccountError(ctx, original.ID)
				require.NoError(t, err)
				require.Nil(t, selected.TempUnschedulableUntil)
				require.Nil(t, selected.RateLimitResetAt)
				_, source, err = gateway.getOpenAIResultToken(ctx, selected)
				require.NoError(t, err)
				require.NotNil(t, source)
			}
			executor := &refreshAPIExecutorStub{needsRefresh: true, err: errors.New("upstream status 500")}
			require.ErrorContains(t, refresh.refreshWithRetry(ctx, original, executor, executor, time.Hour), "upstream status 500")

			// The request source was fixed before the old refresh notification.
			// Exercise the same transient 429 handling used by the gateway.
			body := []byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Please try again later"}}`)
			responseAt := time.Now()
			disabled := gateway.handleOpenAIAccountUpstreamErrorForSource(ctx, source, selected, http.StatusTooManyRequests, http.Header{}, body)
			retry := gateway.ShouldRetryOpenAIOAuth429ForSource(source, selected, http.Header{}, body)
			require.False(t, disabled)
			current, err := repo.GetByID(ctx, original.ID)
			require.NoError(t, err)
			if tc.wantRetry {
				require.True(t, retry, "a different refresh source must retain its transient-429 retry window")
				require.Zero(t, repo.fallbackWrites)
				require.Nil(t, current.RateLimitResetAt)
			} else {
				require.False(t, retry, "an unrelated org edit keeps the same primary-workspace refresh block")
				require.Equal(t, 1, repo.fallbackWrites)
				require.NotNil(t, current.RateLimitResetAt)
				require.WithinDuration(t, responseAt.Add(5*time.Second), *current.RateLimitResetAt, time.Second)
			}
		})
	}
}
