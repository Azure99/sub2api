//go:build integration

package repository

import (
	"context"
	"strconv"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAILegacy401UsesActualCredentialTargetAndLockedRefreshState(t *testing.T) {
	for _, scenario := range []struct {
		name                string
		initialMode         string
		currentMode         string
		initialRefreshToken string
		currentRefreshToken string
		currentAccessToken  string
		sentBearer          string
		shadow              bool
		captureAfterUpdate  bool
		expectMatched       bool
		expectPermanent     bool
	}{
		{
			name:                "legacy refresh token added before result",
			initialMode:         "off",
			currentRefreshToken: "current-refresh",
			sentBearer:          "initial-access",
			expectMatched:       true,
		},
		{
			name:                "legacy refresh token removed before result",
			initialMode:         "off",
			initialRefreshToken: "source-refresh",
			sentBearer:          "initial-access",
			expectMatched:       true,
			expectPermanent:     true,
		},
		{
			name:                "off credential sent before entering device",
			initialMode:         "off",
			currentMode:         "device",
			initialRefreshToken: "source-refresh",
			currentRefreshToken: "current-refresh",
			sentBearer:          "initial-access",
		},
		{
			name:                "off shadow uses unchanged device parent",
			initialMode:         "device",
			initialRefreshToken: "source-refresh",
			currentRefreshToken: "current-refresh",
			sentBearer:          "initial-access",
			shadow:              true,
			expectMatched:       true,
		},
		{
			name:                "cache bearer matching new AT cannot prove old raw owner",
			initialMode:         "device",
			initialRefreshToken: "source-refresh",
			currentRefreshToken: "current-refresh",
			currentAccessToken:  "current-access",
			sentBearer:          "current-access",
			shadow:              true,
		},
		{
			name:                "getter adopted actual device row before sending",
			initialMode:         "off",
			currentMode:         "device",
			initialRefreshToken: "source-refresh",
			currentRefreshToken: "current-refresh",
			currentAccessToken:  "current-access",
			sentBearer:          "current-access",
			shadow:              true,
			captureAfterUpdate:  true,
			expectMatched:       true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			parent := createPartialCredentialAccount(t, repository, scenario.initialMode)
			initialCredentials := copyJSONMap(parent.Credentials)
			delete(initialCredentials, "refresh_token")
			if scenario.initialRefreshToken != "" {
				initialCredentials["refresh_token"] = scenario.initialRefreshToken
			}
			require.NoError(t, repository.UpdateCredentials(ctx, parent.ID, initialCredentials))
			credential, err := repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			selected := credential
			admin := newAdminAccountWriteTestService(repository, repository.client)
			if scenario.shadow {
				shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
				require.NoError(t, err)
				t.Cleanup(func() {
					_, err := repository.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
					require.NoError(t, err)
				})
				require.NoError(t, repository.UpdateExtra(ctx, shadow.ID, map[string]any{"codex_fingerprint_mode": "off"}))
				selected, err = repository.GetByID(ctx, shadow.ID)
				require.NoError(t, err)
			}
			currentCredentials := copyJSONMap(credential.Credentials)
			delete(currentCredentials, "refresh_token")
			if scenario.currentRefreshToken != "" {
				currentCredentials["refresh_token"] = scenario.currentRefreshToken
			}
			if scenario.currentAccessToken != "" {
				currentCredentials["access_token"] = scenario.currentAccessToken
			}
			require.NoError(t, repository.UpdateCredentials(ctx, parent.ID, currentCredentials))
			if scenario.currentMode != "" {
				_, err := admin.UpdateAccount(ctx, parent.ID, &service.UpdateAccountInput{
					Extra: map[string]any{"codex_fingerprint_mode": scenario.currentMode},
				})
				require.NoError(t, err)
			}
			if scenario.captureAfterUpdate {
				credential, err = repository.GetByID(ctx, parent.ID)
				require.NoError(t, err)
			}
			source := &service.OpenAIResultSource{
				Selected:   selected,
				Credential: credential,
				SentBearer: scenario.sentBearer,
				Protection: service.OpenAIResultProtectDeviceTarget,
			}
			effect, err := repository.SetOpenAIResult401(ctx, source, service.OpenAI401Diagnosis{
				MissingRefreshReason: "refresh token missing for actual credential",
				CooldownReason:       "actual credential can refresh",
				Until:                time.Now().Add(time.Hour),
			})
			require.NoError(t, err)
			require.Equal(t, scenario.expectMatched, effect.Matched)
			stored, err := repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			if !scenario.expectMatched {
				require.Equal(t, service.StatusActive, stored.Status)
				require.Empty(t, stored.ErrorMessage)
				require.Nil(t, stored.TempUnschedulableUntil)
			} else if scenario.expectPermanent {
				require.True(t, effect.Permanent)
				require.Equal(t, service.StatusError, stored.Status)
				require.Equal(t, "refresh token missing for actual credential", stored.ErrorMessage)
			} else {
				require.False(t, effect.Permanent)
				require.Equal(t, service.StatusActive, stored.Status)
				require.NotNil(t, stored.TempUnschedulableUntil)
			}
			if scenario.shadow {
				storedSelected, err := repository.GetByID(ctx, selected.ID)
				require.NoError(t, err)
				require.Equal(t, service.StatusActive, storedSelected.Status)
				require.Nil(t, storedSelected.TempUnschedulableUntil)
			}
		})
	}
}

func TestOpenAILegacyTeamFactKeepsOnlyCurrentWorkspaceTargets(t *testing.T) {
	for _, mode := range []string{"off", "device"} {
		for _, workspace := range []string{"owner-workspace", "replacement-workspace"} {
			t.Run(mode+"/"+workspace, func(t *testing.T) {
				ctx := context.Background()
				repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
				account := createPartialCredentialAccount(t, repository, mode)
				credentials := copyJSONMap(account.Credentials)
				credentials["chatgpt_account_id"] = workspace
				require.NoError(t, repository.UpdateCredentials(ctx, account.ID, credentials))
				applied, err := repository.SetOpenAITeamLinkedError(ctx, account.ID, "owner-workspace", "workspace fact from legacy response")
				require.NoError(t, err)
				require.Equal(t, workspace == "owner-workspace", applied)
				stored, err := repository.GetByID(ctx, account.ID)
				require.NoError(t, err)
				if applied {
					require.Equal(t, service.StatusError, stored.Status)
					require.Equal(t, "workspace fact from legacy response", stored.ErrorMessage)
				} else {
					require.Equal(t, service.StatusActive, stored.Status)
					require.Empty(t, stored.ErrorMessage)
				}
			})
		}
	}
}

func TestOpenAILegacyAPIKeyPenaltyWritersProtectReauthorizedDevice(t *testing.T) {
	for _, writer := range []string{"health breaker cooldown", "images balance model limit"} {
		for _, replaceAuthorization := range []bool{false, true} {
			t.Run(writer+"/replace="+strconv.FormatBool(replaceAuthorization), func(t *testing.T) {
				ctx := context.Background()
				repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
				account := createLegacyManagementTypedAccount(t, repository, service.AccountTypeAPIKey)
				source := &service.OpenAIResultSource{
					Selected: account, Credential: account,
					Protection: service.OpenAIResultProtectDeviceTarget,
					SentBearer: account.GetOpenAIProtocolAPIKey(),
				}
				if replaceAuthorization {
					replaceLegacyManagementAuthorizationThroughHandler(t, repository, account)
				}
				until := time.Now().Add(time.Hour)
				var write service.OpenAIResultWrite
				var err error
				if writer == "health breaker cooldown" {
					write, err = repository.SetOpenAIResultPenaltyCooldown(ctx, source, until, "APIkey health failure")
				} else {
					write, err = repository.SetOpenAIResultModelRateLimit(ctx, source, "gpt-image-2", until, "APIkey balance exhausted")
				}
				require.NoError(t, err)
				require.Equal(t, !replaceAuthorization, write.Matched)
				stored, err := repository.GetByID(ctx, account.ID)
				require.NoError(t, err)
				if replaceAuthorization {
					require.Nil(t, stored.TempUnschedulableUntil)
					require.NotContains(t, stored.Extra, "model_rate_limits")
				} else if writer == "health breaker cooldown" {
					require.NotNil(t, stored.TempUnschedulableUntil)
					require.WithinDuration(t, until, *stored.TempUnschedulableUntil, time.Microsecond)
				} else {
					require.Contains(t, stored.Extra, "model_rate_limits")
				}
			})
		}
	}
}
