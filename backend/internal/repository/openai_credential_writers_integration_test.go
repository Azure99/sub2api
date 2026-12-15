//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIAuthMetadataMergePreservesConcurrentConfiguration(t *testing.T) {
	for _, scenario := range []string{"stable", "configuration edited", "reauthorized", "mode changed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := &service.Account{
				Name: "PAT metadata writer", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true, Concurrency: 1,
				Credentials: map[string]any{"auth_mode": service.OpenAIAuthModePersonalAccessToken, "access_token": "at-original-pat"},
				Extra:       map[string]any{"codex_fingerprint_mode": "off"},
			}
			require.NoError(t, repository.Create(ctx, account))
			t.Cleanup(func() { require.NoError(t, repository.Delete(context.Background(), account.ID)) })
			selected := *account
			selected.Credentials = copyJSONMap(account.Credentials)
			credential := selected
			credential.Credentials = copyJSONMap(account.Credentials)
			source := &service.OpenAIResultSource{Selected: &selected, Credential: &credential}
			switch scenario {
			case "configuration edited":
				account.Credentials["model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4-mini"}
				require.NoError(t, repository.UpdateCredentials(ctx, account.ID, account.Credentials))
			case "reauthorized":
				account.Credentials = map[string]any{"access_token": "new-authorization-access", "refresh_token": "new-authorization-refresh"}
				require.NoError(t, repository.UpdateCredentials(ctx, account.ID, account.Credentials))
			case "mode changed":
				require.NoError(t, repository.UpdateExtra(ctx, account.ID, map[string]any{"codex_fingerprint_mode": "device"}))
			}
			// Account-change events are deduplicated; isolate this write from setup.
			_, err := integrationDB.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE account_id=$1", account.ID)
			require.NoError(t, err)

			write, err := repository.MergeOpenAIResultPATMetadata(ctx, source, map[string]any{
				"access_token": "at-original-pat", "chatgpt_account_id": "validated-workspace", "chatgpt_user_id": "validated-user",
			})

			require.NoError(t, err)
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			var eventsAfter int
			require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM scheduler_outbox WHERE account_id=$1", account.ID).Scan(&eventsAfter))
			if scenario == "reauthorized" || scenario == "mode changed" {
				require.False(t, write.Matched)
				require.Equal(t, account.Credentials, stored.Credentials)
				require.Zero(t, eventsAfter)
				return
			}
			if scenario == "configuration edited" {
				require.Equal(t, account.Credentials["model_mapping"], stored.Credentials["model_mapping"])
			}
			require.True(t, write.Matched)
			require.Equal(t, "validated-workspace", stored.GetChatGPTAccountID())
			require.Equal(t, "at-original-pat", stored.GetOpenAIAccessToken())
			require.Equal(t, 1, eventsAfter)
		})
	}
}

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
