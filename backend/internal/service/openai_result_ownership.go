package service

import (
	"reflect"
	"strings"
)

func openAIQuotaWorkspaceID(account *Account) string {
	if workspace := strings.TrimSpace(account.GetCredential("chatgpt_account_id")); workspace != "" {
		return workspace
	}
	return strings.TrimSpace(account.GetCredential("organization_id"))
}

func matchOpenAIResultTuple(before, after *Account) bool {
	for _, key := range []string{"access_token", "refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		if !reflect.DeepEqual(before.Credentials[key], after.Credentials[key]) {
			return false
		}
	}
	return openAIQuotaWorkspaceID(before) == openAIQuotaWorkspaceID(after)
}
