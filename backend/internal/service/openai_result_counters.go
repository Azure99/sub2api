package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

func (s *RateLimitService) currentOpenAIResultSource(ctx context.Context, selected *Account) (*OpenAIResultSource, error) {
	if selected.Platform != PlatformOpenAI || selected.GetCodexFingerprintMode() != codexFingerprintDevice || !selected.IsOpenAIOAuth() {
		return nil, nil
	}
	credential, err := resolveCredentialAccount(ctx, s.accountRepo, selected)
	if err != nil {
		return nil, err
	}
	if credential.IsOpenAIAgentIdentity() {
		return nil, nil
	}
	return &OpenAIResultSource{
		Selected:   selected,
		Credential: credential,
	}, nil
}

func (s *RateLimitService) resetOpenAI403CounterForAccount(ctx context.Context, account *Account) {
	source, err := s.currentOpenAIResultSource(ctx, account)
	if err != nil {
		slog.Warn("openai_403_reset_source_failed", "account_id", account.ID, "error", err)
		return
	}
	s.resetOpenAI403CounterForSource(ctx, account.ID, source)
}

func (s *RateLimitService) setOpenAIResultPenaltyError(ctx context.Context, source *OpenAIResultSource, account *Account, reason, runtimeReason string) bool {
	if source == nil {
		s.handleAuthError(ctx, account, reason)
		return true
	}
	if OpenAIStrictResultSource(source) != nil {
		notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, time.Time{}, runtimeReason, OpenAIResultMatchOwnerFact)
	}
	write, err := mustOpenAIResultRepository(s.accountRepo).SetOpenAIResultError(ctx, source, reason, OpenAIResultMatchOwnerFact)
	if err != nil {
		slog.Warn("openai_result_penalty_error_failed", "account_id", account.ID, "error", err)
		return false
	}
	if !write.Matched {
		return false
	}
	if OpenAIStrictResultSource(source) == nil {
		notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, time.Time{}, runtimeReason, OpenAIResultMatchOwnerFact)
	}
	return true
}

func (s *RateLimitService) resetOpenAI403CounterForSource(ctx context.Context, accountID int64, source *OpenAIResultSource) {
	source = OpenAIStrictResultSource(source)
	if s == nil || s.openAI403CounterCache == nil || accountID <= 0 {
		return
	}
	var err error
	if source == nil {
		err = s.openAI403CounterCache.ResetOpenAI403Count(ctx, accountID)
	} else if cache, ok := s.openAI403CounterCache.(OpenAIResult403CounterCache); ok {
		for _, scope := range []string{OpenAIResultScope(source), openAIResultAccessTokenScope(source)} {
			if err := cache.ResetOpenAI403CountForScope(ctx, accountID, scope); err != nil {
				slog.Warn("openai_403_reset_failed", "account_id", accountID, "scope", scope, "error", err)
			}
		}
		return
	} else {
		err = fmt.Errorf("OpenAI result counter requires source scope support")
	}
	if err != nil {
		slog.Warn("openai_403_reset_failed", "account_id", accountID, "error", err)
	}
}

func (s *RateLimitService) resetTimeoutCounterForSource(ctx context.Context, accountID int64, source *OpenAIResultSource) {
	source = OpenAIStrictResultSource(source)
	if s.timeoutCounterCache == nil {
		return
	}
	var err error
	if source == nil {
		err = s.timeoutCounterCache.ResetTimeoutCount(ctx, accountID)
	} else if cache, ok := s.timeoutCounterCache.(OpenAIResultTimeoutCounterCache); ok {
		err = cache.ResetTimeoutCountForScope(ctx, accountID, OpenAIResultScope(source))
	} else {
		err = fmt.Errorf("OpenAI result timeout counter requires source scope support")
	}
	if err != nil {
		slog.Warn("stream_timeout_reset_count_failed", "account_id", accountID, "error", err)
	}
}
