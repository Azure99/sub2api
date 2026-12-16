package service

import (
	"context"
	"fmt"
)

// resolveCredentialAccount reuses this attempt's captured credential source.
// Without a snapshot, direct accounts use themselves and shadows load their
// OAuth parent. Local row settings and routing remain on the selected account.
func resolveCredentialAccount(ctx context.Context, repo AccountRepository, account *Account) (*Account, error) {
	if attempt := openAIAttemptCredentials(ctx, account); attempt != nil {
		return attempt, nil
	}
	if account == nil || !account.IsShadow() {
		return account, nil
	}
	parent, err := repo.GetByID(ctx, *account.ParentAccountID)
	if err != nil {
		return nil, wrapOpenAIHTTPRecoveryReadError(ctx, fmt.Errorf("resolve spark shadow parent %d: %w", *account.ParentAccountID, err))
	}
	if parent == nil {
		if openAIHTTPRecoveryExpectedSource(ctx) != nil {
			return nil, errOpenAIDeviceRefreshStateChanged
		}
		return nil, fmt.Errorf("spark shadow parent %d not found", *account.ParentAccountID)
	}
	// 防御:创建路径已禁二级影子(G6),此处再挡一层——畸形数据/手工 DB 写出的影子→影子链
	// 会让凭据解析停在无凭据的一级影子(只解一层),fail-closed 比静默返回坏母更安全(外审第6轮)。
	if parent.IsShadow() {
		if openAIHTTPRecoveryExpectedSource(ctx) != nil {
			return nil, errOpenAIDeviceRefreshStateChanged
		}
		return nil, fmt.Errorf("spark shadow parent %d is itself a shadow", parent.ID)
	}
	if !parent.IsOpenAIOAuth() {
		if openAIHTTPRecoveryExpectedSource(ctx) != nil {
			return nil, errOpenAIDeviceRefreshStateChanged
		}
		return nil, fmt.Errorf("spark shadow parent %d is not OpenAI OAuth", parent.ID)
	}
	return parent, nil
}

// Device HTTP attempts share their actual credential snapshot across token,
// identity headers and replay ownership. Both the selected row and credential
// row must match so failover or parent rebinding cannot reuse another source.
type openAIAttemptCredentialsKey struct{}

type openAICredentialsSnapshot struct {
	selectedID int64
	credential *Account
}

func withOpenAIAttemptCredentials(ctx context.Context, selected, credential *Account) context.Context {
	return context.WithValue(ctx, openAIAttemptCredentialsKey{}, openAICredentialsSnapshot{
		selectedID: selected.ID,
		credential: credential,
	})
}

func openAIAttemptCredentials(ctx context.Context, account *Account) *Account {
	attempt, ok := ctx.Value(openAIAttemptCredentialsKey{}).(openAICredentialsSnapshot)
	if !ok || account == nil || attempt.selectedID != account.ID {
		return nil
	}
	credentialID := account.ID
	if account.IsShadow() {
		credentialID = *account.ParentAccountID
	}
	if attempt.credential.ID != credentialID {
		return nil
	}
	return attempt.credential
}

func (s *OpenAIGatewayService) validateOpenAIShadowAttemptCredentials(ctx context.Context, shadow *Account) error {
	if !shadow.IsShadow() {
		return nil
	}
	observed := openAIAttemptCredentials(ctx, shadow)
	if observed == nil {
		return nil
	}
	// Read directly: resolveCredentialAccount deliberately returns the staged
	// parent, and token-provider cache hits do not perform a durable owner check.
	current, err := s.accountRepo.GetByID(ctx, observed.ID)
	if err != nil {
		return wrapOpenAIHTTPRecoveryReadError(ctx, err)
	}
	if current == nil || current.IsShadow() || !current.IsOpenAIOAuth() {
		return errOpenAIDeviceRefreshStateChanged
	}
	if current.IsOpenAIPersonalAccessToken() != observed.IsOpenAIPersonalAccessToken() {
		return errOpenAIDeviceRefreshStateChanged
	}
	if !sameOpenAIRefreshOwnerAndProxy(observed, current) {
		return errOpenAIDeviceRefreshStateChanged
	}
	if !matchOpenAIResultOwnerFact(observed, current) {
		return errOpenAIDeviceRefreshStateChanged
	}
	return nil
}
