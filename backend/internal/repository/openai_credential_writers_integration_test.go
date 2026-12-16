//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAgentTaskCASRejectsChangedCredentialsAndFingerprintMode(t *testing.T) {
	for _, scenario := range []string{"stable", "private key changed", "mode changed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := &service.Account{
				Name: "Agent task writer", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true, Concurrency: 1,
				Credentials: map[string]any{
					"auth_mode":         service.OpenAIAuthModeAgentIdentity,
					"agent_private_key": "original-key-fixture",
					"agent_runtime_id":  "original-runtime-fixture",
				},
				Extra: map[string]any{"codex_fingerprint_mode": "off"},
			}
			require.NoError(t, repository.Create(ctx, account))
			t.Cleanup(func() { require.NoError(t, repository.Delete(context.Background(), account.ID)) })
			expected := *account
			expected.Credentials = copyJSONMap(account.Credentials)
			credentials := copyJSONMap(expected.Credentials)
			credentials["task_id"] = "registered-task-fixture"
			if scenario == "private key changed" {
				account.Credentials["agent_private_key"] = "replacement-key-fixture"
				require.NoError(t, repository.UpdateCredentials(ctx, account.ID, account.Credentials))
			}
			if scenario == "mode changed" {
				require.NoError(t, repository.UpdateExtra(ctx, account.ID, map[string]any{"codex_fingerprint_mode": "device"}))
			}

			applied, err := repository.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, &expected, credentials)

			require.NoError(t, err)
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if scenario == "stable" {
				require.True(t, applied)
				require.Equal(t, credentials, stored.Credentials)
			} else {
				require.False(t, applied)
				require.Equal(t, account.Credentials, stored.Credentials)
			}
		})
	}
}
