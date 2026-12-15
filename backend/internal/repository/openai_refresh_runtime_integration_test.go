//go:build integration

package repository

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type refreshRuntime429Upstream struct{}

func (upstream *refreshRuntime429Upstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"rate limited"}}`)),
		Request:    request,
	}, nil
}

func (upstream *refreshRuntime429Upstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func TestOpenAIRefreshRuntimeClearMatchesPostgresTextDeadline(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repository := newAccountRepositoryWithSQL(client, integrationDB, nil)
	for _, scenario := range []struct {
		name                  string
		runtimeFraction       time.Duration
		storedFraction        time.Duration
		observedDeadlineShift time.Duration
		expectedBlockCleared  bool
	}{
		{
			name:                 "decimal fraction rounds below half a microsecond",
			runtimeFraction:      125*time.Microsecond + 500*time.Nanosecond,
			storedFraction:       125 * time.Microsecond,
			expectedBlockCleared: true,
		},
		{
			name:                 "decimal fraction rounds above half a microsecond",
			runtimeFraction:      126*time.Microsecond + 500*time.Nanosecond,
			storedFraction:       127 * time.Microsecond,
			expectedBlockCleared: true,
		},
		{
			name:                  "a deadline one microsecond away is not observed",
			runtimeFraction:       125*time.Microsecond + 500*time.Nanosecond,
			storedFraction:        125 * time.Microsecond,
			observedDeadlineShift: time.Microsecond,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := &service.Account{
				Name:        "refresh-runtime-postgres-precision",
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Extra:       map[string]any{"codex_fingerprint_mode": "device"},
				Credentials: map[string]any{
					"access_token":       "observed-access-token",
					"refresh_token":      "synthetic-refresh-token",
					"chatgpt_account_id": "current-workspace",
					"chatgpt_user_id":    "same-owner",
				},
			}
			require.NoError(t, repository.Create(ctx, account))
			t.Cleanup(func() {
				_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
				require.NoError(t, err)
			})
			deadlineSecond := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
			runtimeUntil := deadlineSecond.Add(scenario.runtimeFraction)
			applied, err := repository.SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx, account, runtimeUntil, "refresh cooldown")
			require.NoError(t, err)
			require.True(t, applied)
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.TempUnschedulableUntil)
			require.Equal(t, deadlineSecond.Add(scenario.storedFraction), *stored.TempUnschedulableUntil)
			t.Logf("lib/pq deadline input=%s, PostgreSQL readback=%s", runtimeUntil.Format(time.RFC3339Nano), stored.TempUnschedulableUntil.Format(time.RFC3339Nano))

			gateway := service.NewOpenAIGatewayService(
				repository,
				nil, // usage logs
				nil, // usage billing
				nil, // users
				nil, // subscriptions
				nil, // user group rates
				nil, // gateway cache
				&config.Config{},
				nil, // scheduler snapshots
				nil, // concurrency
				nil, // billing
				nil, // rate limits
				nil, // billing cache
				&refreshRuntime429Upstream{},
				nil, // deferred work
				nil, // OpenAI token provider
				nil, // Grok token provider
				nil, // pricing resolver
				nil, // channels
				nil, // balance notifications
				nil, // settings
				nil, // platform quota
			)
			gateway.BlockOpenAIRefreshScheduling(stored, runtimeUntil)
			// Keep workspace blocking separate so the retry-producing request
			// below can run while this runtime verifies workspace preservation.
			workspaceGateway := &service.OpenAIGatewayService{}
			workspaceGateway.BlockOpenAIRefreshScheduling(stored, runtimeUntil)
			workspaceGateway.BlockOpenAITeamTargetScheduling(stored, runtimeUntil)
			observed := *stored
			observedUntil := stored.TempUnschedulableUntil.Add(scenario.observedDeadlineShift)
			observed.TempUnschedulableUntil = &observedUntil
			clearObserved := gateway.PrepareOpenAIRefreshSchedulingClear(&observed)
			clearObservedWithWorkspace := workspaceGateway.PrepareOpenAIRefreshSchedulingClear(&observed)
			applied, err = repository.ClearOpenAIDeviceRefreshCooldownIfUnchanged(ctx, stored)
			require.NoError(t, err)
			require.True(t, applied)

			// A later normal rotation can start an owner-scoped retry window
			// after SQL cleanup but before the earlier runtime callback.
			rotatedCredentials := map[string]any{}
			for key, value := range stored.Credentials {
				rotatedCredentials[key] = value
			}
			rotatedCredentials["access_token"] = "rotated-access-token"
			require.NoError(t, repository.UpdateCredentials(ctx, account.ID, rotatedCredentials))
			current, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			forwardSearchAndReadRetryDeadline := func() time.Time {
				body := []byte(`{"id":"refresh-clear-search","model":"gpt-5.4","commands":{}}`)
				recorder := httptest.NewRecorder()
				requestContext, _ := gin.CreateTestContext(recorder)
				requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))
				_, source, err := gateway.ForwardAlphaSearch(ctx, requestContext, current, body)
				require.NotNil(t, source)
				var failure *service.UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.RetryableOnSameAccount)
				require.False(t, failure.SameAccountRetryDeadline.IsZero())
				return failure.SameAccountRetryDeadline
			}
			retryDeadline := forwardSearchAndReadRetryDeadline()

			clearObserved()
			clearObservedWithWorkspace()

			oldSource := &service.OpenAIResultSource{Selected: stored, Credential: stored}
			require.Equal(t, scenario.expectedBlockCleared, gateway.ShouldRetryOpenAIOAuth429ForSource(oldSource, stored, nil, nil))
			require.Equal(t, retryDeadline, forwardSearchAndReadRetryDeadline(), "the delayed callback preserves the later owner retry window")
			require.False(t, workspaceGateway.ShouldRetryOpenAIOAuth429ForSource(oldSource, stored, nil, nil), "refresh preserves workspace notifications")
			final, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Nil(t, final.TempUnschedulableUntil)
			require.Equal(t, "rotated-access-token", final.GetOpenAIAccessToken())
		})
	}
}
