package service

import (
	"context"
	"fmt"
)

// resolveCredentialAccount 解析影子账号到其母账号，用于凭据/Token 透传。
// - 普通账号（非影子）：直接返回自身。
// - 影子账号：通过 repo 取母账号，校验母账号存在且为 OpenAI OAuth 类型，否则返回错误。
// 设计为包级函数（非任何 service 的方法），以便 OpenAIGatewayService / OpenAIQuotaService /
// AccountUsageService 等不同接收者共享同一实现。
func resolveCredentialAccount(ctx context.Context, repo AccountRepository, account *Account) (*Account, error) {
	if account == nil || !account.IsShadow() {
		return account, nil
	}
	if attempt := openAIShadowAttemptCredentials(ctx, account); attempt != nil {
		return attempt, nil
	}
	parent, err := repo.GetByID(ctx, *account.ParentAccountID)
	if err != nil {
		return nil, fmt.Errorf("resolve spark shadow parent %d: %w", *account.ParentAccountID, err)
	}
	if parent == nil {
		return nil, fmt.Errorf("spark shadow parent %d not found", *account.ParentAccountID)
	}
	// 防御:创建路径已禁二级影子(G6),此处再挡一层——畸形数据/手工 DB 写出的影子→影子链
	// 会让凭据解析停在无凭据的一级影子(只解一层),fail-closed 比静默返回坏母更安全(外审第6轮)。
	if parent.IsShadow() {
		return nil, fmt.Errorf("spark shadow parent %d is itself a shadow", parent.ID)
	}
	if !parent.IsOpenAIOAuth() {
		return nil, fmt.Errorf("spark shadow parent %d is not OpenAI OAuth", parent.ID)
	}
	return parent, nil
}

// A selected device HTTP attempt shares one parent snapshot across token,
// identity headers and replay ownership. The local shadow still selects egress
// and row identity. The key is scoped to that shadow so failover cannot reuse it.
type openAIShadowAttemptCredentialsKey struct{}

type openAIShadowCredentials struct {
	shadowID int64
	parent   *Account
}

func withOpenAIShadowAttemptCredentials(ctx context.Context, shadow, parent *Account) context.Context {
	return context.WithValue(ctx, openAIShadowAttemptCredentialsKey{}, openAIShadowCredentials{shadow.ID, parent})
}

func openAIShadowAttemptCredentials(ctx context.Context, account *Account) *Account {
	attempt, ok := ctx.Value(openAIShadowAttemptCredentialsKey{}).(openAIShadowCredentials)
	if !ok || account == nil || !account.IsShadow() || attempt.shadowID != account.ID || attempt.parent.ID != *account.ParentAccountID {
		return nil
	}
	return attempt.parent
}

func (s *OpenAIGatewayService) validateOpenAIShadowAttemptCredentials(ctx context.Context, shadow *Account) error {
	observed := openAIShadowAttemptCredentials(ctx, shadow)
	if observed == nil {
		return nil
	}
	// Read directly: resolveCredentialAccount deliberately returns the staged
	// parent, and token-provider cache hits do not perform a durable owner check.
	current, err := s.accountRepo.GetByID(ctx, observed.ID)
	if err != nil {
		return err
	}
	if current == nil || current.IsShadow() || !current.IsOpenAIOAuth() || !sameOpenAIRefreshOwnerAndProxy(observed, current) {
		return errOpenAIDeviceRefreshStateChanged
	}
	return nil
}
