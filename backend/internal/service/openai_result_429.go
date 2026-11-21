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
	ApplyOpenAIResult429State(context.Context, *OpenAIResultSource, OpenAI429State) (OpenAIResultWrite, bool, error)
}

func (s *RateLimitService) applyOpenAIResult429State(ctx context.Context, source *OpenAIResultSource, state OpenAI429State) bool {
	result, _, err := s.accountRepo.(openAIResult429Repository).ApplyOpenAIResult429State(ctx, source, state)
	if err != nil {
		slog.Warn("openai_result_429_write_failed", "account_id", source.Selected.ID, "error", err)
		return false
	}
	return result.Matched
}

func (s *RateLimitService) setOpenAI429RateLimited(ctx context.Context, source *OpenAIResultSource, account *Account, until time.Time, reason string) bool {
	if source != nil {
		notifyOpenAIResultSchedulingBlocked(s.runtimeBlocker, source, account, until, reason, false)
		if !s.applyOpenAIResult429State(ctx, source, OpenAI429State{ResetAt: &until}) {
			return false
		}
		return true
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
	result, _, err := repo.(openAIResult429Repository).ApplyOpenAIResult429State(ctx, source, OpenAI429State{PlanType: plan})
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
	snapshot := ParseCodexRateLimitHeaders(headers)
	if snapshot == nil {
		return true
	}
	updates := buildCodexUsageExtraUpdates(snapshot, time.Now())
	if len(updates) == 0 {
		return true
	}
	result, err := s.accountRepo.(OpenAIResultRepository).UpdateOpenAIResultUsage(ctx, source, updates)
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
		s.applyOpenAIResult429State(ctx, source, OpenAI429State{WindowStart: start, WindowEnd: end})
		return
	}
	if err := s.accountRepo.UpdateSessionWindow(ctx, account.ID, start, end, "rejected"); err != nil {
		slog.Warn("rate_limit_update_session_window_failed", "account_id", account.ID, "error", err)
	}
}
