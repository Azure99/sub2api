package service

import (
	"context"
	"fmt"
	"reflect"
	"strings"
)

// OpenAIResultSource binds a selected local row to the credentials actually
// returned by the token provider for an upstream attempt.
type OpenAIResultSource struct {
	Selected   *Account
	Credential *Account
}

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

// Confirmed owner facts remain valid across normal token rotation. An unknown
// owner continues to require the complete authentication tuple.
func matchOpenAIResultOwnerFact(before, after *Account) bool {
	if confirmedOpenAIRefreshUser(before) == "" || confirmedOpenAIRefreshUser(after) == "" {
		return matchOpenAIResultTuple(before, after)
	}
	if strings.TrimSpace(before.GetChatGPTAccountID()) == "" || strings.TrimSpace(after.GetChatGPTAccountID()) == "" {
		return matchOpenAIResultTuple(before, after)
	}
	return sameOpenAIRefreshOwnerAndProxy(before, after)
}

func (s *OpenAIGatewayService) getOpenAIResultToken(ctx context.Context, selected *Account) (string, *OpenAIResultSource, error) {
	if selected.Platform != PlatformOpenAI || selected.GetCodexFingerprintMode() != codexFingerprintDevice || !selected.IsOpenAIOAuth() {
		token, _, err := s.GetAccessToken(ctx, selected)
		return token, nil, err
	}
	credential, err := resolveCredentialAccount(ctx, s.accountRepo, selected)
	if err != nil {
		return "", nil, err
	}
	if selected.IsShadow() && openAIAttemptCredentials(ctx, selected) == nil {
		ctx = withOpenAIAttemptCredentials(ctx, selected, credential)
	}
	if credential.IsOpenAIAgentIdentity() {
		token, _, err := s.GetAccessToken(ctx, selected)
		return token, nil, err
	}
	actual := credential
	token := credential.GetOpenAIAccessToken()
	if s.openAITokenProvider == nil && token == "" {
		return "", nil, fmt.Errorf("access_token not found in credentials")
	}
	if s.openAITokenProvider != nil {
		token, actual, err = s.openAITokenProvider.GetAccessTokenWithSource(ctx, credential)
		if err != nil {
			return "", nil, err
		}
	}
	source := &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(selected),
		Credential: snapshotOAuthRefreshAccount(actual),
	}
	return token, source, nil
}
