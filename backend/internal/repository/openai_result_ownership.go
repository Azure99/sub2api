package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *accountRepository) beginOpenAIResultWrite(ctx context.Context, source *service.OpenAIResultSource, ownerFact bool) (*dbent.Tx, *service.OpenAIResultSource, bool, error) {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	rows, err := tx.Client().Account.Query().
		Where(dbaccount.IDIn(source.Credential.ID, source.Selected.ID)).
		Order(dbaccount.ByID()).ForUpdate().All(ctx)
	if err != nil {
		rollbackOpenAIResultWrite(tx, &err)
		return nil, nil, false, err
	}
	var selected, credential *service.Account
	for _, row := range rows {
		snapshot := accountEntityToService(row)
		if row.ID == source.Selected.ID {
			selected = snapshot
		}
		if row.ID == source.Credential.ID {
			credential = snapshot
		}
	}
	if selected == nil || credential == nil {
		return tx, nil, false, nil
	}

	return tx, &service.OpenAIResultSource{Selected: selected, Credential: credential}, service.MatchOpenAIResultSource(source, selected, credential, ownerFact), nil
}

func (r *accountRepository) commitOpenAIResultWrite(ctx context.Context, tx *dbent.Tx, id int64, changed bool) (service.OpenAIResultWrite, error) {
	if err := tx.Commit(); err != nil {
		return service.OpenAIResultWrite{}, err
	}
	if changed {
		if err := enqueueSchedulerOutbox(ctx, r.sql, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
			logger.LegacyPrintf("repository.account", "[SchedulerOutbox] enqueue result state failed: account=%d err=%v", id, err)
		}
		r.syncSchedulerAccountSnapshot(ctx, id)
	}
	return service.OpenAIResultWrite{Matched: true}, nil
}

func (r *accountRepository) commitOpenAIResultMetadataWrite(ctx context.Context, tx *dbent.Tx, id int64, changed, durable bool) (service.OpenAIResultWrite, error) {
	if changed && durable {
		if err := enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
			return service.OpenAIResultWrite{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return service.OpenAIResultWrite{}, err
	}
	if changed {
		r.syncSchedulerAccountSnapshot(ctx, id)
	}
	return service.OpenAIResultWrite{Matched: true}, nil
}

func rollbackOpenAIResultWrite(tx *dbent.Tx, resultErr *error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		*resultErr = errors.Join(*resultErr, err)
	}
}

func (r *accountRepository) SetOpenAIResultError(ctx context.Context, source *service.OpenAIResultSource, reason string, ownerFact bool) (result service.OpenAIResultWrite, err error) {
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, ownerFact)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET status='error', error_message=$2, schedulable=false, updated_at=NOW() WHERE id=$1`, source.Selected.ID, reason)
	if err != nil {
		return result, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return result, err
	}
	return r.commitOpenAIResultWrite(ctx, tx, source.Selected.ID, count > 0)
}

func (r *accountRepository) SetOpenAIResultPenaltyCooldown(ctx context.Context, source *service.OpenAIResultSource, until time.Time, reason string) (result service.OpenAIResultWrite, err error) {
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, true)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	changed, err := setOpenAIResultPenaltyCooldown(ctx, tx, source.Selected.ID, until, reason)
	if err != nil {
		return result, err
	}
	return r.commitOpenAIResultWrite(ctx, tx, source.Selected.ID, changed)
}

func setOpenAIResultPenaltyCooldown(ctx context.Context, tx *dbent.Tx, accountID int64, until time.Time, reason string) (bool, error) {
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET temp_unschedulable_until=$2, temp_unschedulable_reason=$3, updated_at=NOW() WHERE id=$1 AND (temp_unschedulable_until IS NULL OR temp_unschedulable_until<$2)`, accountID, until, reason)
	if err != nil {
		return false, err
	}
	count, err := update.RowsAffected()
	return count > 0, err
}

func (r *accountRepository) UpdateOpenAIResultUsage(ctx context.Context, source *service.OpenAIResultSource, updates map[string]any) (result service.OpenAIResultWrite, err error) {
	updates = stripCodexFingerprintSeedFromExtraUpdate(updates)
	if len(updates) == 0 {
		return result, nil
	}
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, true)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	encoded, err := json.Marshal(normalizeJSONMap(updates))
	if err != nil {
		return result, err
	}
	clearProbeSnapshot := upstreamBillingProbeExplicitlyDisabled(updates) || upstreamBillingProbeSnapshotClearRequested(updates)
	extraExpression := "COALESCE(extra, '{}'::jsonb) || $2::jsonb"
	if clearProbeSnapshot {
		extraExpression = "(" + extraExpression + ") - 'upstream_billing_probe'"
	}
	if service.ShouldEnsureCodexFingerprintSeedForExtraUpdates(updates) {
		extraExpression = ensureCodexFingerprintSeedSQL(extraExpression)
	}
	update, err := tx.ExecContext(ctx, "UPDATE accounts SET extra="+extraExpression+", updated_at=NOW() WHERE id=$1", source.Selected.ID, string(encoded))
	if err != nil {
		return result, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return result, err
	}
	return r.commitOpenAIResultMetadataWrite(ctx, tx, source.Selected.ID, count > 0, shouldEnqueueSchedulerOutboxForExtraUpdates(updates) || clearProbeSnapshot)
}

func (r *accountRepository) SetOpenAIResult401(ctx context.Context, source *service.OpenAIResultSource, diagnosis service.OpenAI401Diagnosis) (effect service.OpenAI401Effect, err error) {
	tx, current, matched, err := r.beginOpenAIResultWrite(ctx, source, false)
	if err != nil {
		return effect, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return effect, nil
	}
	credential := current.Credential
	effect = diagnosis.Resolve(strings.TrimSpace(credential.GetOpenAIRefreshToken()) != "")
	effect.Matched = true
	var update sql.Result
	if effect.Permanent {
		update, err = tx.ExecContext(ctx, `UPDATE accounts SET status='error', error_message=$2, schedulable=false, updated_at=NOW() WHERE id=$1`, credential.ID, effect.Reason)
	} else {
		update, err = tx.ExecContext(ctx, `UPDATE accounts SET temp_unschedulable_until=$2, temp_unschedulable_reason=$3, updated_at=NOW() WHERE id=$1 AND (temp_unschedulable_until IS NULL OR temp_unschedulable_until<$2)`, credential.ID, effect.Until, effect.Reason)
	}
	if err != nil {
		return effect, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return effect, err
	}
	write, err := r.commitOpenAIResultWrite(ctx, tx, credential.ID, count > 0)
	if err != nil {
		return effect, err
	}
	effect.OpenAIResultWrite = write
	return effect, nil
}

func (r *accountRepository) SetOpenAIResultOverloaded(ctx context.Context, source *service.OpenAIResultSource, until time.Time) (result service.OpenAIResultWrite, err error) {
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, true)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET overload_until=$2, updated_at=NOW() WHERE id=$1`, source.Selected.ID, until)
	if err != nil {
		return result, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return result, err
	}
	return r.commitOpenAIResultWrite(ctx, tx, source.Selected.ID, count > 0)
}

func (r *accountRepository) SetOpenAIResultModelRateLimit(ctx context.Context, source *service.OpenAIResultSource, scope string, resetAt time.Time, reason string) (result service.OpenAIResultWrite, err error) {
	if scope == "" {
		return result, nil
	}
	tx, _, matched, err := r.beginOpenAIResultWrite(ctx, source, true)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	payload := map[string]string{
		"rate_limited_at":     time.Now().UTC().Format(time.RFC3339),
		"rate_limit_reset_at": resetAt.UTC().Format(time.RFC3339),
	}
	if value := strings.TrimSpace(reason); value != "" {
		payload["reason"] = value
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return result, err
	}
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET
		extra=jsonb_set(
			jsonb_set(COALESCE(extra, '{}'::jsonb), '{model_rate_limits}'::text[], COALESCE(extra->'model_rate_limits', '{}'::jsonb), true),
			ARRAY['model_rate_limits', $1]::text[], $2::jsonb, true
		), updated_at=NOW() WHERE id=$3`, scope, raw, source.Selected.ID)
	if err != nil {
		return result, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return result, err
	}
	return r.commitOpenAIResultWrite(ctx, tx, source.Selected.ID, count > 0)
}
