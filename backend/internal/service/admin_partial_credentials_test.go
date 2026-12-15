package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIPartialCredentialPolicyScopeAndInput(t *testing.T) {
	tests := []struct {
		name       string
		prepare    func(*Account)
		incoming   map[string]any
		wantReject bool
	}{
		{
			name:       "new bearer inherits old refresh",
			incoming:   map[string]any{"access_token": "new-access"},
			wantReject: true,
		},
		{
			name:     "same bearer is unchanged",
			incoming: map[string]any{"access_token": "current-access"},
		},
		{
			name:     "configuration has no new token",
			incoming: map[string]any{"model_mapping": map[string]any{"model": "model"}},
		},
		{
			name:     "mode only has no new token",
			incoming: map[string]any{"auth_mode": OpenAIAuthModePersonalAccessToken},
		},
		{
			name: "same owner may retain refresh",
			incoming: map[string]any{
				"access_token":       "new-access",
				"chatgpt_account_id": "workspace",
				"chatgpt_user_id":    "user",
			},
		},
		{
			name: "same owner text cannot confirm a mode switch",
			incoming: map[string]any{
				"access_token":       "new-access",
				"chatgpt_account_id": "workspace",
				"chatgpt_user_id":    "user",
				"auth_mode":          OpenAIAuthModePersonalAccessToken,
			},
			wantReject: true,
		},
		{
			name: "unknown previous owner cannot lend refresh",
			prepare: func(account *Account) {
				delete(account.Credentials, "chatgpt_user_id")
			},
			incoming:   map[string]any{"access_token": "new-access"},
			wantReject: true,
		},
		{
			name: "email alone is not inherited authorization",
			prepare: func(account *Account) {
				account.Credentials = map[string]any{
					"access_token": "current-access",
					"email":        "old@example.invalid",
				}
			},
			incoming: map[string]any{"access_token": "new-access"},
		},
		{
			name: "PAT has bearer policy",
			prepare: func(account *Account) {
				account.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			},
			incoming:   map[string]any{"access_token": "new-access"},
			wantReject: true,
		},
		{
			name: "pure agent stays outside bearer policy",
			prepare: func(account *Account) {
				account.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
			},
			incoming: map[string]any{"access_token": "new-access"},
		},
		{
			name: "other platform retains old contract",
			prepare: func(account *Account) {
				account.Platform = PlatformAnthropic
			},
			incoming: map[string]any{"access_token": "new-access"},
		},
		{
			name: "setup token retains old contract",
			prepare: func(account *Account) {
				account.Type = AccountTypeSetupToken
			},
			incoming: map[string]any{"access_token": "new-access"},
		},
		{
			name: "API key retains old contract",
			prepare: func(account *Account) {
				account.Type = AccountTypeAPIKey
			},
			incoming: map[string]any{"access_token": "new-access"},
		},
		{
			name: "shadow configuration stays outside bearer policy",
			prepare: func(account *Account) {
				parentID := int64(20)
				account.ParentAccountID = &parentID
			},
			incoming: map[string]any{"access_token": "new-access"},
		},
	}
	for _, scenario := range tests {
		t.Run(scenario.name, func(t *testing.T) {
			current := adminEditOAuthAccount()
			if scenario.prepare != nil {
				scenario.prepare(current)
			}
			replacement := *current
			replacement.Credentials = mergeMap(current.Credentials, scenario.incoming)
			err := ValidateOpenAIPartialCredentialReplacement(current, &replacement, scenario.incoming)
			if scenario.wantReject {
				require.ErrorContains(t, err, "OPENAI_PARTIAL_CREDENTIAL_OWNER_UNCONFIRMED")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestOpenAIPartialCredentialPolicyAllowsExplicitIndependentUnknownAuthorization(t *testing.T) {
	current := adminEditOAuthAccount()
	incoming := map[string]any{
		"access_token":       "independent-access",
		"refresh_token":      nil,
		"id_token":           nil,
		"chatgpt_account_id": nil,
		"chatgpt_user_id":    nil,
	}
	replacement := *current
	replacement.Credentials = mergeMap(current.Credentials, incoming)
	require.NoError(t, ValidateOpenAIPartialCredentialReplacement(current, &replacement, incoming))
}

func TestOpenAIPartialCredentialPolicyUsesEffectiveAuthenticationMetadata(t *testing.T) {
	tests := []struct {
		name       string
		previous   map[string]any
		incoming   map[string]any
		wantReject bool
	}{
		{
			name: "explicit PAT mode makes the old identical alias redundant",
			previous: map[string]any{
				"access_token":     "old",
				"openai_auth_mode": "personal_access_token",
			},
			incoming: map[string]any{
				"access_token": "new",
				"auth_mode":    OpenAIAuthModePersonalAccessToken,
			},
		},
		{
			name: "old PAT alias is still effective without a new mode",
			previous: map[string]any{
				"access_token":     "old",
				"openai_auth_mode": "personal_access_token",
			},
			incoming:   map[string]any{"access_token": "new"},
			wantReject: true,
		},
		{
			name: "false FedRAMP and snapshot aliases do not supply authorization",
			previous: map[string]any{
				"access_token":               "old",
				"chatgpt_account_is_fedramp": false,
				"workspace_id":               "snapshot-only",
			},
			incoming: map[string]any{"access_token": "new"},
		},
		{
			name: "true FedRAMP is an inherited outgoing header",
			previous: map[string]any{
				"access_token":               "old",
				"chatgpt_account_is_fedramp": true,
			},
			incoming:   map[string]any{"access_token": "new"},
			wantReject: true,
		},
		{
			name: "old organization still selects metadata despite a new primary workspace",
			previous: map[string]any{
				"access_token":    "old",
				"organization_id": "old-organization",
			},
			incoming: map[string]any{
				"access_token":       "new",
				"chatgpt_account_id": "new-workspace",
				"chatgpt_user_id":    "new-user",
			},
			wantReject: true,
		},
		{
			name: "explicit organization belongs to the new authorization input",
			previous: map[string]any{
				"access_token":    "old",
				"organization_id": "old-organization",
			},
			incoming: map[string]any{
				"access_token":       "new",
				"chatgpt_account_id": "new-workspace",
				"chatgpt_user_id":    "new-user",
				"organization_id":    "new-organization",
			},
		},
		{
			name: "old client ID without refresh is unused",
			previous: map[string]any{
				"access_token": "old",
				"client_id":    "different-client",
			},
			incoming: map[string]any{"access_token": "new"},
		},
		{
			name: "ordinary bearer ignores residual agent task identity",
			previous: map[string]any{
				"access_token":      "old",
				"agent_private_key": "unused-private",
				"agent_runtime_id":  "unused-runtime",
				"task_id":           "unused-task",
			},
			incoming: map[string]any{"access_token": "new"},
		},
		{
			name: "new refresh must not silently borrow a nondefault client",
			previous: map[string]any{
				"access_token": "old",
				"client_id":    "different-client",
			},
			incoming: map[string]any{
				"access_token":  "new",
				"refresh_token": "new-refresh",
			},
			wantReject: true,
		},
	}
	for _, scenario := range tests {
		t.Run(scenario.name, func(t *testing.T) {
			current := &Account{
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Credentials: scenario.previous,
			}
			replacement := *current
			replacement.Credentials = mergeMap(current.Credentials, scenario.incoming)
			err := ValidateOpenAIPartialCredentialReplacement(current, &replacement, scenario.incoming)
			if scenario.wantReject {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
