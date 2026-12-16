package repository

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *accountRepository) ApplyOpenAIResult429State(ctx context.Context, source *service.OpenAIResultSource, state service.OpenAI429State) (result service.OpenAIResultWrite, errorCleared bool, err error) {
	if state.PlanType != "" {
		result, err = r.setOpenAIResult429PlanType(ctx, source, state.PlanType)
		return result, false, err
	}
	if state.ResetAt == nil && !state.ClearError && state.WindowStart == nil && state.WindowEnd == nil {
		return result, false, nil
	}
	tx, current, matched, err := r.beginOpenAIResultWrite(ctx, source, service.OpenAIResultSelectedTarget, service.OpenAIResultMatchOwnerFact)
	if err != nil {
		return result, false, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, false, nil
	}
	clearError := state.ClearError && current.Selected.Status == service.StatusError &&
		service.MatchOpenAIResultWrite(source, current.Selected, current.Credential, service.OpenAIResultSelectedTarget, service.OpenAIResultMatchAccessToken)
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET
 status=CASE WHEN $5 AND status='error' THEN 'active' ELSE status END,
 error_message=CASE WHEN $5 AND status='error' THEN '' ELSE error_message END,
 rate_limit_reset_at = CASE WHEN $2::timestamptz IS NULL THEN rate_limit_reset_at ELSE $2 END,
 rate_limited_at = CASE WHEN $2::timestamptz IS NULL THEN rate_limited_at ELSE NOW() END,
 session_window_start = CASE WHEN $3::timestamptz IS NULL THEN session_window_start ELSE $3 END,
 session_window_end = CASE WHEN $4::timestamptz IS NULL THEN session_window_end ELSE $4 END,
 session_window_status = CASE WHEN $4::timestamptz IS NULL THEN session_window_status ELSE 'rejected' END,
 updated_at=NOW() WHERE id=$1`, source.Selected.ID, state.ResetAt, state.WindowStart, state.WindowEnd, clearError)
	if err != nil {
		return result, false, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return result, false, err
	}
	if state.ResetAt != nil || state.ClearError {
		result, err = r.commitOpenAIResultWrite(ctx, tx, source.Selected.ID, count > 0)
		return result, clearError && count > 0 && err == nil, err
	}
	// The original session-window writer enqueues a change without synchronous snapshot publication.
	if err := tx.Commit(); err != nil {
		return result, false, err
	}
	if count > 0 {
		id := source.Selected.ID
		if err := enqueueSchedulerOutbox(ctx, r.sql, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
			logger.LegacyPrintf("repository.account", "[SchedulerOutbox] enqueue result session window failed: account=%d err=%v", id, err)
		}
	}
	return service.OpenAIResultWrite{Matched: true}, false, nil
}

func (r *accountRepository) setOpenAIResult429PlanType(ctx context.Context, source *service.OpenAIResultSource, plan string) (result service.OpenAIResultWrite, err error) {
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, service.OpenAIResultSelectedTarget, service.OpenAIResultMatchOwnerFact)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	updated, err := tx.ExecContext(ctx, `UPDATE accounts SET credentials=credentials || jsonb_build_object('plan_type',$2::text), updated_at=NOW() WHERE id=$1`, source.Selected.ID, plan)
	if err != nil {
		return result, err
	}
	count, err := updated.RowsAffected()
	if err != nil {
		return result, err
	}
	if count > 0 {
		payload := map[string]any{"account_ids": []int64{source.Selected.ID}}
		if err := enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountBulkChanged, nil, nil, payload); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	return service.OpenAIResultWrite{Matched: true}, nil
}
