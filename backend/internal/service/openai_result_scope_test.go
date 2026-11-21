package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIResultSourcesRespectEffectiveQuotaWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name, change    string
		primary         bool
		ownerFact, auth bool
	}{
		{"confirmed owner rotation", "token", true, true, false},
		{"organization-only rotation", "token", false, false, false},
		{"irrelevant organization", "organization", true, true, true},
		{"organization-only replacement", "organization", false, false, false},
		{"raw primary change", "primary whitespace", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := &Account{ID: 91, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "access-A", "refresh_token": "refresh-A", "chatgpt_user_id": "owner", "organization_id": "organization-A"},
				Extra:       map[string]any{"codex_fingerprint_mode": "device"}}
			if tc.primary {
				before.Credentials["chatgpt_account_id"] = "workspace"
			}
			after := snapshotOAuthRefreshAccount(before)
			switch tc.change {
			case "token":
				after.Credentials["access_token"], after.Credentials["refresh_token"] = "access-B", "refresh-B"
			case "organization":
				after.Credentials["organization_id"] = "organization-B"
			case "primary whitespace":
				after.Credentials["chatgpt_account_id"] = " workspace "
			}
			expected := &OpenAIResultSource{Selected: before, Credential: before}
			current := &OpenAIResultSource{Selected: after, Credential: after}
			require.Equal(t, tc.ownerFact, MatchOpenAIResultSource(expected, after, after, true))
			require.Equal(t, tc.auth, MatchOpenAIResultSource(expected, after, after, false))
			require.Equal(t, tc.ownerFact, OpenAIResultScope(expected) == OpenAIResultScope(current))
			require.Equal(t, tc.auth, OpenAIResultCredentialScope(expected) == OpenAIResultCredentialScope(current))
			require.Equal(t, tc.auth, openAIAutoResetSourceScope(expected) == openAIAutoResetSourceScope(current))
		})
	}
}
