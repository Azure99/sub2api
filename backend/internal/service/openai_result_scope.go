package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// OpenAIResultScope binds cached effects to the same route and owner policy as SQL writes.
// A nil source retains the existing account-ID-only cache key.
func OpenAIResultScope(source *OpenAIResultSource) string {
	source = OpenAIStrictResultSource(source)
	if source == nil {
		return ""
	}
	if source.RequireCurrentAccessToken {
		return openAIResultAccessTokenScope(source)
	}
	return openAIResultScope(source, openAIResultOwnerScope(source.Credential))
}

// OpenAIResultCredentialScope binds authentication effects to the actual sent AT.
func OpenAIResultCredentialScope(source *OpenAIResultSource) string {
	source = OpenAIStrictResultSource(source)
	if source == nil {
		return ""
	}
	credential := source.Credential
	target := *source
	target.Selected = credential
	return openAIResultAccessTokenScope(&target)
}

// Unlike the 401 credential scope, this retains the selected row as the target.
func openAIResultAccessTokenScope(source *OpenAIResultSource) string {
	credential := source.Credential
	return openAIResultScope(source, []string{
		credential.GetOpenAIAccessToken(),
		credential.GetChatGPTAccountID(),
		confirmedOpenAIRefreshUser(credential),
		openAIQuotaWorkspaceID(credential),
	})
}

func openAIResultScope(source *OpenAIResultSource, credentialScope []string) string {
	route := func(account *Account) []any {
		return []any{
			account.ID,
			account.Platform,
			account.Type,
			account.GetCodexFingerprintMode(),
			account.ProxyID,
			account.ParentAccountID,
			account.IsOpenAIAgentIdentity(),
			account.IsOpenAIPersonalAccessToken(),
		}
	}
	payload, _ := json.Marshal([]any{
		route(source.Selected),
		route(source.Credential),
		credentialScope,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func openAIResultOwnerScope(account *Account) []string {
	if strings.TrimSpace(account.GetChatGPTAccountID()) != "" && confirmedOpenAIRefreshUser(account) != "" {
		return []string{account.GetChatGPTAccountID(), confirmedOpenAIRefreshUser(account)}
	}
	return openAIResultAuthenticationTupleScope(account)
}

// Preserve the existing ordered JSON fields and raw workspace suffix used by
// unknown-owner and refresh counter keys.
func openAIResultAuthenticationTupleScope(account *Account) []string {
	scope := make([]string, 0, 6)
	for _, key := range []string{"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		value, _ := json.Marshal(account.Credentials[key])
		scope = append(scope, string(value))
	}
	return append(scope, openAIQuotaWorkspaceID(account))
}
