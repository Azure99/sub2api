package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"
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
		if strictSource := OpenAIStrictResultSource(source); strictSource != nil {
			invalidator, ok := s.tokenCacheInvalidator.(interface {
				InvalidateOpenAITokenIfCurrent(context.Context, *Account) error
			})
			if !ok {
				return nil, fmt.Errorf("OpenAI result recovery requires conditional token invalidation")
			}
			if err := invalidator.InvalidateOpenAITokenIfCurrent(ctx, strictSource.Credential); err != nil {
				slog.Warn("openai_result_recovery_token_invalidation_failed", "account_id", accountID, "error", err)
			}
		} else {
			if err := s.invalidateOpenAIResultToken(ctx, source); err != nil {
				slog.Warn("openai_result_recovery_token_invalidation_failed", "account_id", accountID, "error", err)
			}
		}
	}
	if result.ClearedError || result.ClearedRateLimit {
		if source.Protection == OpenAIResultProtectDeviceTarget {
			s.resetOpenAI403CounterForSource(ctx, accountID, nil)
			if result.ClearedRateLimit && s.tempUnschedCache != nil {
				if err := s.tempUnschedCache.DeleteTempUnsched(ctx, accountID); err != nil {
					slog.Warn("temp_unsched_cache_delete_failed", "account_id", accountID, "error", err)
				}
			}
		} else {
			s.resetOpenAI403CounterForSource(ctx, accountID, source)
		}
		if clearRuntime != nil {
			clearRuntime()
		}
	}
	return &result, nil
}

func (s *OpenAIGatewayService) PrepareOpenAIResultSchedulingClear(source *OpenAIResultSource) func() {
	id := source.Selected.ID
	_, hasScopedState := s.openaiResultRuntime.Load(id)
	hasLegacyState := false
	if source.Protection == OpenAIResultProtectDeviceTarget {
		_, hasLegacyBlock := s.openaiAccountRuntimeBlockUntil.Load(id)
		_, hasLegacyRetry := s.openaiOAuth429RetryStartedAt.Load(id)
		hasLegacyState = hasLegacyBlock || hasLegacyRetry
	}
	if !hasScopedState && !hasLegacyState {
		return nil
	}
	mu := s.openAIAccountRuntimeBlockLock(id)
	mu.Lock()
	var legacyBlock openAIAccountRuntimeBlockSnapshot
	var legacyRetryStartedAt time.Time
	if source.Protection == OpenAIResultProtectDeviceTarget {
		if value, exists := s.openaiAccountRuntimeBlockUntil.Load(id); exists {
			if until, isTime := value.(time.Time); isTime {
				value, _ := s.openaiAccountRuntimeBlockGeneration.Load(id)
				generation, _ := value.(uint64)
				legacyBlock = openAIAccountRuntimeBlockSnapshot{
					until:      until,
					generation: generation,
					blocked:    true,
				}
			}
		}
		if value, exists := s.openaiOAuth429RetryStartedAt.Load(id); exists {
			legacyRetryStartedAt, _ = value.(time.Time)
		}
	}
	var observed openAIResultRuntimeEntries
	if value, exists := s.openaiResultRuntime.Load(id); exists {
		entries := mustOpenAIResultRuntimeEntries(value)
		scopes := openAIResultSchedulingScopes(source, source.Selected)
		observedBearerMatchesCredential := source.SentBearer != "" && source.SentBearer == source.Credential.GetOpenAIAccessToken()
		if source.Protection == OpenAIResultProtectDeviceTarget && observedBearerMatchesCredential {
			credentialSource := &OpenAIResultSource{
				Selected:   source.Credential,
				Credential: source.Credential,
			}
			scopes = append(scopes, "auth:"+OpenAIResultCredentialScope(credentialSource))
		}
		for _, scope := range scopes {
			if entry, exists := entries[scope]; exists {
				if observed == nil {
					observed = make(openAIResultRuntimeEntries)
				}
				observed[scope] = entry
			}
		}
	}
	mu.Unlock()
	if len(observed) == 0 && !legacyBlock.blocked && legacyRetryStartedAt.IsZero() {
		return nil
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if value, exists := s.openaiResultRuntime.Load(id); exists {
			entries := mustOpenAIResultRuntimeEntries(value)
			entries.clearObservedFields(observed)
		}
		if legacyBlock.blocked {
			value, _ := s.openaiAccountRuntimeBlockGeneration.Load(id)
			generation, _ := value.(uint64)
			if generation == legacyBlock.generation && s.openaiAccountRuntimeBlockUntil.CompareAndDelete(id, legacyBlock.until) {
				s.openaiAccountRuntimeBlockGeneration.Store(id, s.openaiAccountRuntimeBlockSequence.Add(1))
			}
		}
		if !legacyRetryStartedAt.IsZero() {
			s.openaiOAuth429RetryStartedAt.CompareAndDelete(id, legacyRetryStartedAt)
		}
	}
}
