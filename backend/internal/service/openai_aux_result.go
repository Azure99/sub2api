package service

import (
	"context"
	"log/slog"
	"net/http"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

func openAIAuxResultSource(selected, credential *Account) *OpenAIResultSource {
	if selected == nil || credential == nil {
		return nil
	}
	if !selected.IsOpenAIOAuth() || selected.GetCodexFingerprintMode() != codexFingerprintDevice {
		return nil
	}
	if credential.IsOpenAIAgentIdentity() {
		return nil
	}
	return &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(selected),
		Credential: snapshotOAuthRefreshAccount(credential),
	}
}

func openAIResultSourceForAttempt(selected, credential *Account) *OpenAIResultSource {
	if source := openAIAuxResultSource(selected, credential); source != nil {
		return source
	}
	if selected == nil || credential == nil {
		return nil
	}
	if selected.Platform != PlatformOpenAI {
		return nil
	}
	return &OpenAIResultSource{
		Selected:   snapshotOAuthRefreshAccount(selected),
		Credential: snapshotOAuthRefreshAccount(credential),
		Protection: OpenAIResultProtectDeviceTarget,
	}
}

func updateOpenAIAuxResultExtra(ctx context.Context, repo AccountRepository, source *OpenAIResultSource, accountID int64, updates map[string]any) (bool, error) {
	if source == nil {
		err := repo.UpdateExtra(ctx, accountID, updates)
		return err == nil, err
	}
	write, err := mustOpenAIResultRepository(repo).UpdateOpenAIResultUsage(ctx, source, updates)
	return write.Matched, err
}

func persistOpenAIQuotaResultExtra(ctx context.Context, repo AccountRepository, source *OpenAIResultSource, accountID int64, updates map[string]any) error {
	matched, err := updateOpenAIAuxResultExtra(ctx, repo, source, accountID, updates)
	if err == nil && !matched {
		err = infraerrors.New(http.StatusConflict, "OPENAI_QUOTA_RESULT_SOURCE_CHANGED", "the quota result no longer belongs to the current account credentials")
	}
	return err
}

func (s *AccountTestService) persistOpenAITestExtra(ctx context.Context, source *OpenAIResultSource, account *Account, updates map[string]any) {
	matched, err := updateOpenAIAuxResultExtra(ctx, s.accountRepo, source, account.ID, updates)
	if err != nil {
		slog.Warn("openai_test_extra_write_failed", "account_id", account.ID, "error", err)
		return
	}
	if matched {
		mergeAccountExtra(account, updates)
	}
}

func (s *AccountTestService) persistOpenAITest401(ctx context.Context, source *OpenAIResultSource, accountID int64, reason string) {
	var err error
	if source == nil {
		err = s.accountRepo.SetError(ctx, accountID, reason)
	} else {
		_, err = mustOpenAIResultRepository(s.accountRepo).SetOpenAIResultError(ctx, source, reason, OpenAIResultMatchAccessToken)
	}
	if err != nil {
		slog.Warn("openai_test_401_write_failed", "account_id", accountID, "error", err)
	}
}
