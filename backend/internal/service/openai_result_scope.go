package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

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
