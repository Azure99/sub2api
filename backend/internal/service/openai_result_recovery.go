package service

import (
	"context"
	"fmt"
	"log/slog"
)

type OpenAIResultRecovery struct {
	OpenAIResultWrite
	SuccessfulTestRecoveryResult
}

type openAIResultRecoveryRepository interface {
	RecoverOpenAIResultState(context.Context, *OpenAIResultSource) (OpenAIResultRecovery, error)
}

func mustOpenAIResultRecoveryRepository(repository AccountRepository) openAIResultRecoveryRepository {
	resultRepository, supportsSourceRecovery := repository.(openAIResultRecoveryRepository)
	if !supportsSourceRecovery {
		panic("account repository does not support OpenAI result recovery")
	}
	return resultRepository
}

func (s *RateLimitService) RecoverAccountAfterSuccessfulTestForSource(ctx context.Context, accountID int64, source *OpenAIResultSource, options AccountRecoveryOptions) (*OpenAIResultRecovery, error) {
	if source == nil {
		recovered, err := s.RecoverAccountState(ctx, accountID, options)
		if err != nil {
			return nil, err
		}
		return &OpenAIResultRecovery{
			OpenAIResultWrite: OpenAIResultWrite{
				Matched: true,
			},
			SuccessfulTestRecoveryResult: *recovered,
		}, nil
	}
	if source.Selected.ID != accountID {
		return nil, fmt.Errorf("successful result source must identify the recovered account")
	}
	var clearRuntime func()
	if blocker, ok := s.runtimeBlocker.(interface {
		PrepareOpenAIResultSchedulingClear(*OpenAIResultSource) func()
	}); ok {
		clearRuntime = blocker.PrepareOpenAIResultSchedulingClear(source)
	}
	result, err := mustOpenAIResultRecoveryRepository(s.accountRepo).RecoverOpenAIResultState(ctx, source)
	if err != nil {
		return nil, err
	}
	if !result.Matched {
		return &result, nil
	}
	if options.InvalidateToken && result.ClearedError && s.tokenCacheInvalidator != nil {
		invalidator, ok := s.tokenCacheInvalidator.(interface {
			InvalidateOpenAITokenIfCurrent(context.Context, *Account) error
		})
		if !ok {
			return nil, fmt.Errorf("OpenAI result recovery requires conditional token invalidation")
		}
		if err := invalidator.InvalidateOpenAITokenIfCurrent(ctx, source.Credential); err != nil {
			slog.Warn("openai_result_recovery_token_invalidation_failed", "account_id", accountID, "error", err)
		}
	}
	if result.ClearedError || result.ClearedRateLimit {
		s.resetOpenAI403CounterForSource(ctx, accountID, source)
		if clearRuntime != nil {
			clearRuntime()
		}
	}
	return &result, nil
}

func (s *OpenAIGatewayService) PrepareOpenAIResultSchedulingClear(source *OpenAIResultSource) func() {
	id := source.Selected.ID
	mu := s.openAIAccountRuntimeBlockLock(id)
	mu.Lock()
	entries := s.openAIResultRuntimeEntriesLocked(id)
	observed := make(openAIResultRuntimeEntries)
	for _, scope := range openAIResultSchedulingScopes(source, source.Selected) {
		if entry, exists := entries[scope]; exists {
			observed[scope] = entry
		}
	}
	mu.Unlock()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		entries := s.openAIResultRuntimeEntriesLocked(id)
		entries.clearObservedFields(observed)
	}
}
