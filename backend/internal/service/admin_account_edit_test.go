package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAdminAccountPreviewDoesNotMutateNestedRequestOrCurrentState(t *testing.T) {
	limits := map[string]any{creditsExhaustedKey: map[string]any{"reason": "previous credit limit"}}
	current := &Account{
		Platform:    PlatformAntigravity,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "current-access", "_token_version": int64(2)},
		Extra:       map[string]any{"allow_overages": true, modelRateLimitsKey: limits},
	}
	input := &UpdateAccountInput{Extra: map[string]any{"allow_overages": false, modelRateLimitsKey: limits}}
	edited := *current
	require.NoError(t, MergeAdminAccountEditWithCurrent(current, &edited, input))
	require.Contains(t, limits, creditsExhaustedKey)
	require.Contains(t, current.Extra[modelRateLimitsKey], creditsExhaustedKey)
	require.Contains(t, input.Extra[modelRateLimitsKey], creditsExhaustedKey)
	require.NotContains(t, edited.Extra[modelRateLimitsKey], creditsExhaustedKey)
	require.Equal(t, int64(2), edited.Credentials["_token_version"])
}

func TestCodexImportChecksRawOwnerBeforeInheritingCurrentAuthentication(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		credentials map[string]any
		wantError   bool
	}{
		{
			name: "new bearer without confirmed raw owner is rejected",
			credentials: map[string]any{
				"access_token": "imported-access",
			},
			wantError: true,
		},
		{
			name: "same access token only can be imported again",
			credentials: map[string]any{
				"access_token": "current-access",
			},
		},
		{
			name: "confirmed owner inherits the current refresh token",
			credentials: map[string]any{
				"access_token":       "imported-access",
				"chatgpt_account_id": "workspace",
				"chatgpt_user_id":    "user",
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			current := adminEditOAuthAccount()
			current.Status = StatusError
			current.ErrorMessage = "current authentication error"
			current.Credentials["client_id"] = "current-client"
			edited := *current
			input := &UpdateAccountInput{
				codexImport: true,
				Credentials: scenario.credentials,
				Extra: map[string]any{
					"import_source": "codex_session",
				},
			}
			err := MergeAdminAccountEditWithCurrent(current, &edited, input)
			if scenario.wantError {
				require.ErrorIs(t, err, ErrOpenAIPartialCredentialOwnerUnconfirmed)
				return
			}
			require.NoError(t, err)
			require.Equal(t, scenario.credentials["access_token"], edited.GetCredential("access_token"))
			require.Equal(t, "current-refresh", edited.GetCredential("refresh_token"))
			require.Equal(t, "current-client", edited.GetCredential("client_id"))
			require.Equal(t, "current-id", edited.GetCredential("id_token"))
			require.Equal(t, StatusError, edited.Status)
			require.Equal(t, current.ErrorMessage, edited.ErrorMessage)
			require.Equal(t, "user", edited.GetCredential("chatgpt_user_id"))
			require.NotContains(t, input.Credentials, "refresh_token")
		})
	}
}

func adminEditOAuthAccount() *Account {
	return &Account{
		ID:          202,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":         "current-access",
			"refresh_token":        "current-refresh",
			"id_token":             "current-id",
			"chatgpt_account_id":   "workspace",
			"chatgpt_user_id":      "user",
			"expires_at":           "current-expiry",
			"workspace_id":         "workspace",
			"chatgpt_workspace_id": "workspace",
			"org_id":               "organization",
			"_token_version":       int64(2),
			"plan_type":            "pro",
			"model_mapping":        map[string]any{"old": "old"},
		},
		Extra: map[string]any{
			"privacy_mode":  PrivacyModeTrainingOff,
			"base_rpm":      40,
			"email_address": "current@example.invalid",
			"workspace_id":  "workspace",
		},
	}
}

func TestAdminAccountConfigurationRetainsCurrentAuthenticationAndRuntime(t *testing.T) {
	current := adminEditOAuthAccount()
	current.Status = StatusError
	current.ErrorMessage = "new authentication failure"
	current.Schedulable = false
	cooldown := time.Now().Add(time.Hour)
	current.RateLimitResetAt = &cooldown
	current.Extra[modelRateLimitsKey] = map[string]any{"model": "new cooldown"}
	current.Extra["openai_compact_supported"] = true
	current.Extra["openai_compact_checked_at"] = "current-check"
	current.Extra["openai_compact_last_status"] = 200
	current.Extra["openai_compact_last_error"] = ""
	edited := *current
	edited.Status = StatusActive
	edited.ErrorMessage = ""
	edited.RateLimitResetAt = nil
	edited.Extra = map[string]any{"privacy_mode": PrivacyModeFailed, "base_rpm": 20}
	notes := "new notes"
	input := &UpdateAccountInput{
		Notes:                 &notes,
		CredentialsUpdateMode: AccountCredentialsConfiguration,
		Credentials: map[string]any{
			"chatgpt_account_id": "old workspace",
			"chatgpt_user_id":    "old user",
			"expires_at":         "old-expiry",
			"_token_version":     int64(1),
		},
		Extra: edited.Extra,
	}
	edited.Notes = &notes
	require.NoError(t, MergeAdminAccountEditWithCurrent(current, &edited, input))
	for _, key := range openAIAuthenticationCredentialKeys {
		require.Equal(t, current.Credentials[key], edited.Credentials[key], key)
	}
	require.NotContains(t, edited.Credentials, "model_mapping", "configuration deletion remains effective")
	require.Equal(t, current.Status, edited.Status)
	require.Equal(t, current.ErrorMessage, edited.ErrorMessage)
	require.False(t, edited.Schedulable)
	require.Equal(t, current.RateLimitResetAt, edited.RateLimitResetAt)
	require.Equal(t, current.Extra["privacy_mode"], edited.Extra["privacy_mode"])
	require.Equal(t, current.Extra["email_address"], edited.Extra["email_address"])
	require.Equal(t, current.Extra["workspace_id"], edited.Extra["workspace_id"])
	require.Equal(t, current.Extra[modelRateLimitsKey], edited.Extra[modelRateLimitsKey])
	for _, key := range []string{"openai_compact_supported", "openai_compact_checked_at", "openai_compact_last_status", "openai_compact_last_error"} {
		require.Equal(t, current.Extra[key], edited.Extra[key], key)
	}
	require.Equal(t, 20, edited.Extra["base_rpm"])
}

func TestAdminAccountConfigurationPlanOverrideAndLegacyMetadataEdit(t *testing.T) {
	for _, plan := range []any{"plus", nil} {
		current := adminEditOAuthAccount()
		edited := *current
		require.NoError(t, MergeAdminAccountEditWithCurrent(current, &edited, &UpdateAccountInput{
			CredentialsUpdateMode: AccountCredentialsConfiguration,
			Credentials:           map[string]any{"plan_type": plan},
		}))
		if plan == nil {
			require.NotContains(t, edited.Credentials, "plan_type")
		} else {
			require.Equal(t, plan, edited.Credentials["plan_type"])
		}
	}
	current := adminEditOAuthAccount()
	edited := *current
	require.NoError(t, MergeAdminAccountEditWithCurrent(current, &edited, &UpdateAccountInput{
		Credentials: map[string]any{"chatgpt_account_id": "explicit workspace", "expires_at": "explicit expiry"},
	}))
	require.Equal(t, "explicit workspace", edited.GetCredential("chatgpt_account_id"))
	require.Equal(t, "explicit expiry", edited.GetCredential("expires_at"))
	require.Equal(t, "current-refresh", edited.GetCredential("refresh_token"))
	edited.Extra = map[string]any{"privacy_mode": "explicit privacy", "email": "explicit@example.invalid"}
	require.NoError(t, MergeAdminAccountEditWithCurrent(current, &edited, &UpdateAccountInput{Extra: edited.Extra}))
	require.Equal(t, "explicit privacy", edited.Extra["privacy_mode"])
	require.Equal(t, "explicit@example.invalid", edited.Extra["email"])
}

func TestAdminAccountConfigurationEmptyAndConcurrentTypeChange(t *testing.T) {
	current := adminEditOAuthAccount()
	edited := *current
	input := &UpdateAccountInput{CredentialsUpdateMode: AccountCredentialsConfiguration, Credentials: map[string]any{}}
	require.NoError(t, MergeAdminAccountEditWithCurrent(current, &edited, input))
	require.NotContains(t, edited.Credentials, "model_mapping")
	require.Equal(t, "current-access", edited.GetCredential("access_token"))
	current.Type = AccountTypeAPIKey
	require.Error(t, MergeAdminAccountEditWithCurrent(current, &edited, input))
}

func TestAdminAccountReauthorizationDoesNotMixUnconfirmedAuthentication(t *testing.T) {
	for _, owner := range []string{"different", "unknown", "same"} {
		t.Run(owner, func(t *testing.T) {
			current := adminEditOAuthAccount()
			incoming := map[string]any{"access_token": "new-access"}
			if owner != "unknown" {
				incoming["chatgpt_account_id"] = "workspace"
				incoming["chatgpt_user_id"] = "user"
			}
			if owner == "different" {
				incoming["chatgpt_user_id"] = "another-user"
			}
			credentials := mergeAdminAccountCredentials(current, &UpdateAccountInput{
				Type:                  AccountTypeOAuth,
				Credentials:           incoming,
				CredentialsUpdateMode: AccountCredentialsOAuthReauthorization,
			})
			require.Equal(t, "new-access", credentials["access_token"])
			require.Equal(t, current.Credentials["model_mapping"], credentials["model_mapping"])
			if owner == "same" {
				require.Equal(t, "current-refresh", credentials["refresh_token"])
				require.Equal(t, "current-id", credentials["id_token"])
			} else {
				require.NotContains(t, credentials, "refresh_token")
				require.NotContains(t, credentials, "id_token")
			}
			if owner == "unknown" {
				require.NotContains(t, credentials, "chatgpt_account_id")
				require.NotContains(t, credentials, "chatgpt_user_id")
				require.NotContains(t, credentials, "workspace_id")
				require.NotContains(t, credentials, "chatgpt_workspace_id")
				require.NotContains(t, credentials, "org_id")
			}
			replacement := *current
			replacement.Credentials = credentials
			require.Equal(t, owner != "same", OpenAIOwnerFactsInvalidated(current, &replacement, incoming))
		})
	}
}

func TestAdminAccountOwnerFactsUseOriginalCredentialInput(t *testing.T) {
	current := adminEditOAuthAccount()
	replacement := *current
	replacement.Credentials = shallowCopyMap(current.Credentials)
	replacement.Credentials["access_token"] = "replacement-access"
	require.True(t, OpenAIOwnerFactsInvalidated(current, &replacement, map[string]any{"access_token": "replacement-access"}))
	require.False(t, OpenAIOwnerFactsInvalidated(current, &replacement, replacement.Credentials))
	replacement = *current
	proxyID := int64(50)
	replacement.ProxyID = &proxyID
	require.False(t, OpenAIOwnerFactsInvalidated(current, &replacement, nil))
}

func TestReauthorizationRuntimeClearKeepsNewResultGeneration(t *testing.T) {
	account := adminEditOAuthAccount()
	source := &OpenAIResultSource{Selected: account, Credential: account}
	gateway := &OpenAIGatewayService{}
	until := time.Now().Add(time.Hour)
	gateway.BlockOpenAIResultScheduling(source, account, until, "old", OpenAIResultMatchOwnerFact)
	gateway.BlockAccountScheduling(account, until, "old")
	clearOld := gateway.PrepareAccountReauthorizationSchedulingClear(account)
	gateway.BlockOpenAIResultScheduling(source, account, until, "new", OpenAIResultMatchOwnerFact)
	gateway.BlockAccountScheduling(account, until, "new")
	clearOld()
	require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
	require.True(t, gateway.isOpenAIAccountRuntimeBlocked(account))
	clearCurrent := gateway.PrepareAccountReauthorizationSchedulingClear(account)
	clearCurrent()
	require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
	require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
}

func TestReauthorizationRuntimeClearObservesRetryWindowSeparately(t *testing.T) {
	account := adminEditOAuthAccount()
	source := &OpenAIResultSource{Selected: account, Credential: account}
	for _, path := range []struct {
		name   string
		source *OpenAIResultSource
	}{
		{name: "legacy"},
		{name: "scoped", source: source},
	} {
		t.Run(path.name+" clears old window without block", func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			require.True(t, gateway.openAIOAuth429RetryWindowActiveForSource(path.source, account))
			clear := gateway.PrepareAccountReauthorizationSchedulingClear(account)
			clear()
			require.True(t, gateway.openAIOAuth429RetryDeadlineForSource(path.source, account).IsZero())
		})
		t.Run(path.name+" preserves window started after snapshot", func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			until := time.Now().Add(time.Hour)
			gateway.BlockOpenAIResultScheduling(path.source, account, until, "old block", OpenAIResultMatchOwnerFact)
			clear := gateway.PrepareAccountReauthorizationSchedulingClear(account)
			require.True(t, gateway.openAIOAuth429RetryWindowActiveForSource(path.source, account))
			deadline := gateway.openAIOAuth429RetryDeadlineForSource(path.source, account)
			clear()
			require.Equal(t, deadline, gateway.openAIOAuth429RetryDeadlineForSource(path.source, account))
			require.False(t, gateway.isOpenAIResultRuntimeBlocked(path.source, account), "the unchanged old block is still cleared")
		})
	}
}
