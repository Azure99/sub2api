package service

import (
	"context"
	"log/slog"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// Only the digest and the fields needed after consumption survive in memory.
// The deadline starts before Execute, so publishing cannot outlive its DB record.
type openAIAutoResetMemoryResult struct {
	SourceScope  string
	Code         string
	WindowsReset int
	ExpiresAt    time.Time
}

func openAIAutoResetSourceScope(source *OpenAIResultSource) string {
	source = OpenAIStrictResultSource(source)
	if source == nil {
		return ""
	}
	return openAIResultAccessTokenScope(source)
}

func openAIAutoResetSourceUnavailable() error {
	return infraerrors.Conflict("OPENAI_AUTO_RESET_RESULT_SOURCE_UNAVAILABLE", "the consumed result has no account source for automatic recovery")
}

func checkOpenAIAutoResetSource(expectedScope string, source *OpenAIResultSource) error {
	if expectedScope != "" && openAIAutoResetSourceScope(source) != expectedScope {
		return infraerrors.Conflict("OPENAI_AUTO_RESET_RESULT_SOURCE_CHANGED", "the consumed result no longer matches the current account credentials")
	}
	return nil
}

func (s *OpenAIQuotaAutoResetService) rememberConsumedResult(key string, result *OpenAIQuotaResetResult, expiresAt time.Time) {
	remaining := time.Until(expiresAt)
	source := OpenAIStrictResultSource(result.resultSource)
	if source == nil || remaining <= 0 {
		return
	}
	entry := openAIAutoResetMemoryResult{
		SourceScope:  openAIAutoResetSourceScope(source),
		Code:         result.Code,
		WindowsReset: result.WindowsReset,
		ExpiresAt:    expiresAt,
	}
	if err := s.consumedResults.Add(key, entry, remaining); err != nil {
		slog.Warn("openai_auto_reset_result_not_cached", "account_id", result.resultSource.Selected.ID, "error", err)
	}
}

func (s *OpenAIQuotaAutoResetService) readCurrentAccountAndReplayConsumedResult(ctx context.Context, key string, accountID int64) (*OpenAIQuotaResetResult, error) {
	value, found := s.consumedResults.Get(key)
	if !found {
		return nil, openAIAutoResetSourceUnavailable()
	}
	entry, hasExpectedType := value.(openAIAutoResetMemoryResult)
	if !hasExpectedType {
		panic("consumedResults contains a value of the wrong type")
	}
	if !entry.ExpiresAt.After(time.Now()) {
		return nil, openAIAutoResetSourceUnavailable()
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	source := openAIAuxResultSource(account, account)
	if err := checkOpenAIAutoResetSource(entry.SourceScope, source); err != nil {
		return nil, err
	}
	return &OpenAIQuotaResetResult{
		Code:         entry.Code,
		WindowsReset: entry.WindowsReset,
		resultSource: source,
	}, nil
}

type openAIAutoResetPostQuota struct {
	openAIAutoResetQuota
	expectedScope string
}

func (q openAIAutoResetPostQuota) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return q.QueryUsageForAutoReset(ctx, accountID, q.expectedScope)
}
