package repository

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *accountRepository) RecoverOpenAIResultState(ctx context.Context, source *service.OpenAIResultSource) (result service.OpenAIResultRecovery, err error) {
	tx, locked, matched, err := r.beginOpenAIResultWrite(ctx, source, service.OpenAIResultSelectedTarget, service.OpenAIResultMatchAccessToken)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	current := locked.Selected
	result.ClearedError = current.Status == service.StatusError
	result.ClearedRateLimit = current.RateLimitedAt != nil || current.RateLimitResetAt != nil || current.OverloadUntil != nil || current.TempUnschedulableUntil != nil
	for _, key := range []string{"model_rate_limits", "antigravity_quota_scopes"} {
		if value, exists := current.Extra[key]; exists && value != nil {
			if entries, ok := value.(map[string]any); !ok || len(entries) > 0 {
				result.ClearedRateLimit = true
			}
		}
	}
	changed := result.ClearedError || result.ClearedRateLimit
	if changed {
		_, err = tx.ExecContext(ctx, `UPDATE accounts SET
 status=CASE WHEN status='error' THEN 'active' ELSE status END,
 error_message=CASE WHEN status='error' THEN '' ELSE error_message END,
 rate_limited_at=NULL, rate_limit_reset_at=NULL, overload_until=NULL,
 temp_unschedulable_until=NULL, temp_unschedulable_reason=NULL,
 extra=COALESCE(extra, '{}'::jsonb)-'model_rate_limits'-'antigravity_quota_scopes',
 updated_at=NOW() WHERE id=$1`, source.Selected.ID)
		if err != nil {
			return result, err
		}
	}
	result.OpenAIResultWrite, err = r.commitOpenAIResultWrite(ctx, tx, source.Selected.ID, changed)
	return result, err
}
