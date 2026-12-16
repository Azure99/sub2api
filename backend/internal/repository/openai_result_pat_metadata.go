package repository

import (
	"context"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *accountRepository) MergeOpenAIResultPATMetadata(ctx context.Context, source *service.OpenAIResultSource, updates map[string]any) (result service.OpenAIResultWrite, err error) {
	tx, locked, matched, err := r.beginOpenAIResultWrite(ctx, source, service.OpenAIResultCredentialTarget, service.OpenAIResultMatchAccessToken)
	if err != nil {
		return result, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	if !matched {
		return result, nil
	}
	current := locked.Credential
	credentials := make(map[string]any, len(current.Credentials)+len(updates))
	for key, value := range current.Credentials {
		credentials[key] = value
	}
	for key, value := range updates {
		credentials[key] = value
	}
	credentials = service.NormalizeOpenAIPersonalAccessTokenCredentials(current, nil, credentials)
	raw, err := json.Marshal(normalizeJSONMap(credentials))
	if err != nil {
		return result, err
	}
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET credentials=$2::jsonb, updated_at=NOW() WHERE id=$1`, current.ID, string(raw))
	if err != nil {
		return result, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return result, err
	}
	if count > 0 {
		if err := enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &current.ID, nil, nil); err != nil {
			return result, err
		}
	}
	return r.commitOpenAIResultMetadataWrite(ctx, tx, current.ID, count > 0)
}
