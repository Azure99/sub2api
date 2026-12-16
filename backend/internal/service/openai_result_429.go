package service

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// OpenAI429State carries the three existing persistent 429 effects. Each call
// retains its original write point while matching the response's source.
type OpenAI429State struct {
	ClearError  bool
	ResetAt     *time.Time
	PlanType    string
	WindowStart *time.Time
	WindowEnd   *time.Time
}

type openAIResult429Repository interface {
	ApplyOpenAIResult429State(
		ctx context.Context,
		source *OpenAIResultSource,
		state OpenAI429State,
	) (OpenAIResultWrite, bool, error)
}

func mustOpenAIResult429Repository(repository AccountRepository) openAIResult429Repository {
	resultRepository, supportsSourceWrites := repository.(openAIResult429Repository)
	if !supportsSourceWrites {
		panic("account repository does not support OpenAI result 429 writes")
	}
	return resultRepository
}

type openAIResult429RuntimeChecker interface {
	ShouldRetryOpenAIOAuth429ForSource(
		source *OpenAIResultSource,
		account *Account,
		headers http.Header,
		responseBody []byte,
	) bool
}

func mustOpenAIResult429RuntimeChecker(blocker AccountRuntimeBlocker) openAIResult429RuntimeChecker {
	checker, supportsSourceChecks := blocker.(openAIResult429RuntimeChecker)
	if !supportsSourceChecks {
		panic("account runtime blocker does not support OpenAI result 429 checks")
	}
	return checker
}

func (s *RateLimitService) applyOpenAIResult429State(ctx context.Context, source *OpenAIResultSource, state OpenAI429State) bool {
	result, _, err := mustOpenAIResult429Repository(s.accountRepo).ApplyOpenAIResult429State(ctx, source, state)
	if err != nil {
		slog.Warn("openai_result_429_write_failed", "account_id", source.Selected.ID, "error", err)
		return false
	}
	return result.Matched
}

func (s *RateLimitService) setOpenAI429RateLimited(ctx context.Context, source *OpenAIResultSource, account *Account, until time.Time, reason string) bool {
	if source != nil {
		if OpenAIStrictResultSource(source) != nil {
			notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, until, reason, OpenAIResultMatchOwnerFact)
		}
		matched := s.applyOpenAIResult429State(ctx, source, OpenAI429State{ResetAt: &until})
		if matched && OpenAIStrictResultSource(source) == nil {
			notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, until, reason, OpenAIResultMatchOwnerFact)
		}
		return matched
	}
	s.notifyAccountSchedulingBlocked(account, until, reason)
	if err := s.accountRepo.SetRateLimited(ctx, account.ID, until); err != nil {
		slog.Warn("rate_limit_set_failed", "account_id", account.ID, "error", err)
		return false
	}
	return true
}

func persistOpenAI429PlanTypeForSource(ctx context.Context, repo AccountRepository, source *OpenAIResultSource, account *Account, body []byte) bool {
	if source == nil {
		persistOpenAI429PlanType(ctx, repo, account, body)
		return true
	}
	plan := parseOpenAIRateLimitPlanType(body)
	if plan == "" || strings.EqualFold(strings.TrimSpace(account.GetCredential("plan_type")), plan) {
		return true
	}
	result, _, err := mustOpenAIResult429Repository(repo).ApplyOpenAIResult429State(ctx, source, OpenAI429State{PlanType: plan})
	if err != nil {
		slog.Warn("openai_429_plan_type_sync_failed", "account_id", account.ID, "plan_type", plan, "error", err)
		return true
	}
	if !result.Matched {
		return false
	}
	account.Credentials["plan_type"] = plan
	return true
}

func (s *RateLimitService) persistOpenAICodexSnapshotForSource(ctx context.Context, source *OpenAIResultSource, account *Account, headers http.Header) bool {
	if source == nil {
		s.persistOpenAICodexSnapshot(ctx, account, headers)
		return true
	}
	snapshot := parseCodexRateLimitHeadersForResponse(ctx, headers)
	if snapshot == nil {
		return true
	}
	updates := buildCodexUsageExtraUpdates(snapshot, time.Now())
	if len(updates) == 0 {
		return true
	}
	result, err := mustOpenAIResultRepository(s.accountRepo).UpdateOpenAIResultUsage(ctx, source, updates)
	if err != nil {
		slog.Warn("openai_codex_snapshot_persist_failed", "account_id", account.ID, "error", err)
		return true
	}
	if result.Matched {
		notifyOpenAIAutoReset(account.ID)
	}
	return result.Matched
}

func (s *RateLimitService) setOpenAI429SessionWindow(ctx context.Context, source *OpenAIResultSource, account *Account, start, end *time.Time) {
	if source != nil {
		s.applyOpenAIResult429State(ctx, source, OpenAI429State{
			WindowStart: start,
			WindowEnd:   end,
		})
		return
	}
	if err := s.accountRepo.UpdateSessionWindow(ctx, account.ID, start, end, "rejected"); err != nil {
		slog.Warn("rate_limit_update_session_window_failed", "account_id", account.ID, "error", err)
	}
}
