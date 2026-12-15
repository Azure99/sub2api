//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type observedRecoveryBlocker struct {
	service.AccountRuntimeBlocker
	clears int
}

func (blocker *observedRecoveryBlocker) PrepareOpenAIResultSchedulingClear(*service.OpenAIResultSource) func() {
	return func() {
		blocker.clears++
	}
}

func TestOpenAIResultRecoveryConsumerRequiresMatchingRecoverableDatabaseState(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repository := newAccountRepositoryWithSQL(client, integrationDB, nil)
	for _, scenario := range []struct {
		name             string
		status           string
		currentToken     string
		expectedMatched  bool
		expectedRecovery bool
	}{
		{
			name:             "matching recoverable state",
			status:           service.StatusError,
			currentToken:     "observed-access-token",
			expectedMatched:  true,
			expectedRecovery: true,
		},
		{
			name:            "matching active account",
			status:          service.StatusActive,
			currentToken:    "observed-access-token",
			expectedMatched: true,
		},
		{
			name:         "replacement token keeps current error and cooldown",
			status:       service.StatusError,
			currentToken: "replacement-access-token",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := &service.Account{
				Name:        "source-recovery-runtime-callback",
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      scenario.status,
				Schedulable: true,
				Credentials: map[string]any{
					"access_token":  "observed-access-token",
					"refresh_token": "synthetic-refresh-token",
				},
			}
			require.NoError(t, repository.Create(ctx, account))
			t.Cleanup(func() {
				_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
				require.NoError(t, err)
			})
			observed, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			source := &service.OpenAIResultSource{Selected: observed, Credential: observed}
			cooldown := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
			if scenario.status == service.StatusError {
				require.NoError(t, repository.SetError(ctx, account.ID, "current authentication error"))
				require.NoError(t, repository.SetRateLimited(ctx, account.ID, cooldown))
			}
			require.NoError(t, repository.UpdateCredentials(ctx, account.ID, map[string]any{
				"access_token":  scenario.currentToken,
				"refresh_token": "synthetic-refresh-token",
			}))
			blocker := &observedRecoveryBlocker{}
			rateLimits := service.NewRateLimitService(repository, nil, nil, nil, nil)
			rateLimits.SetAccountRuntimeBlocker(blocker)

			result, err := rateLimits.RecoverAccountAfterSuccessfulTestForSource(ctx, account.ID, source, service.AccountRecoveryOptions{})

			require.NoError(t, err)
			require.Equal(t, scenario.expectedMatched, result.Matched)
			require.Equal(t, scenario.expectedRecovery, result.ClearedError)
			require.Equal(t, scenario.expectedRecovery, result.ClearedRateLimit)
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if scenario.expectedRecovery {
				require.Equal(t, 1, blocker.clears)
				require.Equal(t, service.StatusActive, stored.Status)
				require.Empty(t, stored.ErrorMessage)
				require.Nil(t, stored.RateLimitResetAt)
			} else {
				require.Zero(t, blocker.clears)
				require.Equal(t, scenario.status, stored.Status)
				if scenario.status == service.StatusError {
					require.Equal(t, "current authentication error", stored.ErrorMessage)
					require.NotNil(t, stored.RateLimitResetAt)
					require.Equal(t, cooldown, *stored.RateLimitResetAt)
				}
			}
		})
	}
}
