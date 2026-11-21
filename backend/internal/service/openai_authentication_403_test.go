//go:build unit

package service

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIAuthentication403SourceDoesNotChangeRequestFacts(t *testing.T) {
	account := &Account{ID: 91, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "access-A", "chatgpt_account_id": "workspace", "chatgpt_user_id": "owner"},
		Extra:       map[string]any{"codex_fingerprint_mode": "device"}}
	source := &OpenAIResultSource{Selected: account, Credential: account}
	originalScope := OpenAIResultScope(source)
	body := []byte(`{"error":{"type":"authentication_error","code":"invalid_api_key"}}`)
	authentication := openAIResultSourceForError(source, http.StatusForbidden, body)
	rotated := snapshotOAuthRefreshAccount(account)
	rotated.Credentials["access_token"] = "access-B"

	require.False(t, source.RequireCurrentAccessToken, "classifying one error must not change the shared request source")
	require.True(t, MatchOpenAIResultSource(source, rotated, rotated, true))
	require.False(t, MatchOpenAIResultSource(authentication, rotated, rotated, true))
	require.True(t, MatchOpenAIResultSource(authentication, account, account, true))
	require.Equal(t, originalScope, OpenAIResultScope(source))
	require.NotEqual(t, originalScope, OpenAIResultScope(authentication))
	require.Equal(t, source, openAIResultSourceForError(source, http.StatusForbidden, []byte(`{"error":{"type":"permission_error","code":"forbidden"}}`)))
	require.Equal(t, source, openAIResultSourceForError(source, http.StatusTooManyRequests, body))

	parentID := account.ID
	shadow := &Account{ID: 92, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parentID, Extra: account.Extra}
	shadowSource := &OpenAIResultSource{Selected: shadow, Credential: account, RequireCurrentAccessToken: true}
	otherShadow := *shadow
	otherShadow.ID = 93
	otherSource := &OpenAIResultSource{Selected: &otherShadow, Credential: account, RequireCurrentAccessToken: true}
	require.NotEqual(t, OpenAIResultScope(shadowSource), OpenAIResultScope(otherSource), "403 effects must retain the selected shadow boundary")
	require.Equal(t, OpenAIResultCredentialScope(shadowSource), OpenAIResultCredentialScope(otherSource), "the existing 401 target remains the credential account")
}

func TestOpenAIAuthentication403RuntimeReadsAndClearsBearerScope(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		name := "direct"
		if shadow {
			name = "shadow"
		}
		t.Run(name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			t.Cleanup(gateway.CloseOpenAIWSPool)
			credential := &Account{ID: 101, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "access-A", "chatgpt_account_id": "workspace", "chatgpt_user_id": "owner"},
				Extra:       map[string]any{"codex_fingerprint_mode": "device"}}
			selected := credential
			if shadow {
				selected = &Account{ID: 102, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &credential.ID, Extra: credential.Extra}
			}
			source := &OpenAIResultSource{Selected: selected, Credential: credential}
			authentication := openAIResultSourceForError(source, http.StatusForbidden, []byte(`{"error":{"code":"invalid_token"}}`))
			until := time.Now().Add(time.Hour).Truncate(time.Microsecond)
			gateway.BlockOpenAIResultScheduling(authentication, selected, until, "authentication 403", false)
			require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, selected), "normal scheduling reads must see the bearer-specific block")
			if !shadow {
				require.NotEmpty(t, gateway.peekOpenAIResultSchedulingBlocks(selected))
				selected.TempUnschedulableUntil = &until
				clear := gateway.PrepareOpenAIRefreshSchedulingClear(selected)
				clear()
				require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, selected))
				gateway.BlockOpenAIResultScheduling(authentication, selected, until, "authentication 403", false)
			}
			rotated := snapshotOAuthRefreshAccount(credential)
			rotated.Credentials["access_token"] = "access-B"
			currentSelected := selected
			if !shadow {
				currentSelected = rotated
			}
			current := &OpenAIResultSource{Selected: currentSelected, Credential: rotated}
			require.False(t, gateway.isOpenAIResultRuntimeBlocked(current, currentSelected), "a late authentication failure must not block the new bearer")
			clear := gateway.PrepareOpenAIResultSchedulingClear(source)
			currentAuthentication := openAIResultSourceForError(current, http.StatusForbidden, []byte(`{"error":{"code":"invalid_token"}}`))
			gateway.BlockOpenAIResultScheduling(currentAuthentication, currentSelected, until, "new bearer failure", false)
			clear()
			require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, selected))
			require.True(t, gateway.isOpenAIResultRuntimeBlocked(current, currentSelected), "recovering the old source must preserve the new source's block")
		})
	}
}
