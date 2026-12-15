package repository

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *accountRepository) ApplyOpenAIResult429State(ctx context.Context, source *service.OpenAIResultSource, state service.OpenAI429State) (result service.OpenAIResultWrite, err error) {
	if state.PlanType != "" {
		result, err = r.setOpenAIResult429PlanType(ctx, source, state.PlanType)
		return result, err
	}
	if state.ResetAt == nil && state.WindowStart == nil && state.WindowEnd == nil {
		return result, nil
	}
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, service.OpenAIResultMatchOwnerFact)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET
 rate_limit_reset_at = CASE WHEN $2::timestamptz IS NULL THEN rate_limit_reset_at ELSE $2 END,
 rate_limited_at = CASE WHEN $2::timestamptz IS NULL THEN rate_limited_at ELSE NOW() END,
 session_window_start = CASE WHEN $3::timestamptz IS NULL THEN session_window_start ELSE $3 END,
 session_window_end = CASE WHEN $4::timestamptz IS NULL THEN session_window_end ELSE $4 END,
 session_window_status = CASE WHEN $4::timestamptz IS NULL THEN session_window_status ELSE 'rejected' END,
 updated_at=NOW() WHERE id=$1`, source.Selected.ID, state.ResetAt, state.WindowStart, state.WindowEnd)
	if err != nil {
		return result, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return result, err
	}
	if state.ResetAt != nil {
		result, err = r.commitOpenAIResultWrite(ctx, tx, source.Selected.ID, count > 0)
		return result, err
	}
	// The original session-window writer enqueues a change without synchronous snapshot publication.
	if err := tx.Commit(); err != nil {
		return result, err
	}
	if count > 0 {
		id := source.Selected.ID
		if err := enqueueSchedulerOutbox(ctx, r.sql, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
			logger.LegacyPrintf("repository.account", "[SchedulerOutbox] enqueue result session window failed: account=%d err=%v", id, err)
		}
	}
	return service.OpenAIResultWrite{Matched: true}, nil
}

func (r *accountRepository) setOpenAIResult429PlanType(ctx context.Context, source *service.OpenAIResultSource, plan string) (result service.OpenAIResultWrite, err error) {
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, service.OpenAIResultMatchOwnerFact)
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
