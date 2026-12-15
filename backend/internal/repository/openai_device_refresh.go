package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UpdateOpenAIDeviceRefreshIfUnchanged follows the existing Grok atomic
// credentials/outbox pattern, but only replaces values changed by refresh.
// Scheduler visibility follows the atomic outbox; do not publish a snapshot
// read after CAS, which could arrive after a newer authorization.
// Independent account configuration stays current. The auth tuple and proxy
// must still match the actual request; a late rotation cannot undo reauth.
func (r *accountRepository) UpdateOpenAIDeviceRefreshIfUnchanged(ctx context.Context, id int64, expected map[string]any, proxyID *int64, credentials map[string]any, extra map[string]any) (bool, error) {
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		return scoped.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, id, expected, proxyID, credentials, extra)
	}
	expectedJSON, err := json.Marshal(normalizeJSONMap(expected))
	if err != nil {
		return false, err
	}
	credentialsJSON, err := json.Marshal(normalizeJSONMap(credentials))
	if err != nil {
		return false, err
	}
	extraJSON, err := json.Marshal(normalizeJSONMap(extra))
	if err != nil {
		return false, err
	}
	result, err := r.sql.ExecContext(ctx, `
 WITH updated AS (
  UPDATE accounts AS a SET credentials = a.credentials || (
   SELECT COALESCE(jsonb_object_agg(key, value), '{}'::jsonb)
   FROM jsonb_each($1::jsonb) WHERE value IS DISTINCT FROM $3::jsonb -> key
  ), extra = a.extra || $6::jsonb, updated_at = NOW()
  WHERE `+openAIDeviceRefreshMatchSQL+`
  RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
 `,
		string(credentialsJSON),
		id,
		string(expectedJSON),
		proxyID,
		service.SchedulerOutboxEventAccountChanged,
		string(extraJSON),
		openai.ClientID,
		service.OpenAIRefreshClientID(&service.Account{Credentials: expected}),
	)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	return true, nil
}

// This is the strings.TrimSpace whitespace set used for authentication mode, fingerprint mode and workspace comparisons.
const openAIDeviceRefreshWhitespaceSQL = `U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000'`

const openAIRefreshFingerprintModeSQL = `CASE
 WHEN JSONB_TYPEOF(a.extra->'codex_fingerprint_mode') = 'string'
  AND BTRIM(a.extra->>'codex_fingerprint_mode', ` + openAIDeviceRefreshWhitespaceSQL + `) IN ('off', 'session', 'full', 'device')
 THEN BTRIM(a.extra->>'codex_fingerprint_mode', ` + openAIDeviceRefreshWhitespaceSQL + `)
 ELSE 'off' END`

// Refresh queries reserve $7 and $8 for the default and effective source client.
// Keep numeric conversion consistent with Account.GetCredential's float64 input.
const openAIRefreshClientMatchSQL = `CASE JSONB_TYPEOF(a.credentials->'client_id')
  WHEN 'number' THEN CASE
   WHEN ABS((a.credentials->>'client_id')::numeric) <= 0.5 THEN '0'
   WHEN ABS((a.credentials->>'client_id')::numeric) <= 9007199254740991
   THEN TRUNC((a.credentials->>'client_id')::double precision)::bigint::text END
  WHEN 'string' THEN COALESCE(NULLIF(BTRIM(a.credentials->>'client_id', ` + openAIDeviceRefreshWhitespaceSQL + `), ''), $7)
  ELSE $7 END = $8`

// Ordinary refresh state and metadata belong to the actual saved authorization,
// including its client and token version. Unrelated credentials remain editable.
// JSON numbers are decoded as float64 by Account.GetCredential. Compare numeric
// clients through that same rounding, within float64's exact integer range;
// larger historical numbers conservatively miss instead of matching another client.
const openAIOAuthRefreshSourceMatchSQL = `
 a.id = $2 AND a.deleted_at IS NULL AND a.platform = 'openai' AND a.type = 'oauth'
 AND a.parent_account_id IS NULL
 AND ` + openAIRefreshFingerprintModeSQL + ` = $9
 AND a.proxy_id IS NOT DISTINCT FROM $4
 AND a.credentials->'access_token' IS NOT DISTINCT FROM $3::jsonb->'access_token'
 AND a.credentials->'refresh_token' IS NOT DISTINCT FROM $3::jsonb->'refresh_token'
 AND a.credentials->'id_token' IS NOT DISTINCT FROM $3::jsonb->'id_token'
 AND a.credentials->'chatgpt_account_id' IS NOT DISTINCT FROM $3::jsonb->'chatgpt_account_id'
 AND a.credentials->'chatgpt_user_id' IS NOT DISTINCT FROM $3::jsonb->'chatgpt_user_id'
 AND a.credentials->'_token_version' IS NOT DISTINCT FROM $3::jsonb->'_token_version'
 AND a.credentials->'auth_mode' IS NOT DISTINCT FROM $3::jsonb->'auth_mode'
 AND a.credentials->'openai_auth_mode' IS NOT DISTINCT FROM $3::jsonb->'openai_auth_mode'
 AND ` + openAIRefreshClientMatchSQL + `
 AND COALESCE(
  NULLIF(BTRIM(a.credentials->>'chatgpt_account_id', ` + openAIDeviceRefreshWhitespaceSQL + `), ''),
  BTRIM(COALESCE(a.credentials->>'organization_id', ''), ` + openAIDeviceRefreshWhitespaceSQL + `)
 ) = COALESCE(
  NULLIF(BTRIM($3::jsonb->>'chatgpt_account_id', ` + openAIDeviceRefreshWhitespaceSQL + `), ''),
  BTRIM(COALESCE($3::jsonb->>'organization_id', ''), ` + openAIDeviceRefreshWhitespaceSQL + `)
 )
`

func (r *accountRepository) UpdateOpenAIRefreshMetadataIfUnchanged(ctx context.Context, source *service.Account, credentials, extra map[string]any) (bool, error) {
	credentialsJSON, err := json.Marshal(normalizeJSONMap(credentials))
	if err != nil {
		return false, err
	}
	extraJSON, err := json.Marshal(normalizeJSONMap(extra))
	if err != nil {
		return false, err
	}
	return r.updateOpenAIRefreshStateAndOutbox(ctx, source, `
 WITH updated AS (
  UPDATE accounts AS a SET credentials = a.credentials || $1::jsonb,
   extra = a.extra || $6::jsonb, updated_at = NOW()
  WHERE `+openAIOAuthRefreshSourceMatchSQL+` RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`,
		string(credentialsJSON),
		string(extraJSON),
		openai.ClientID,
		service.OpenAIRefreshClientID(source),
		string(source.GetCodexFingerprintMode()),
	)
}

func (r *accountRepository) SetOpenAIOAuthRefreshErrorIfUnchanged(ctx context.Context, source *service.Account, reason string) (bool, error) {
	return r.updateOpenAIRefreshStateAndOutbox(ctx, source, `
 WITH updated AS (
  UPDATE accounts AS a SET status = $1, error_message = $6, schedulable = false, updated_at = NOW()
  WHERE `+openAIOAuthRefreshSourceMatchSQL+` AND a.status = 'active' RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`,
		service.StatusError,
		reason,
		openai.ClientID,
		service.OpenAIRefreshClientID(source),
		string(source.GetCodexFingerprintMode()),
	)
}

func (r *accountRepository) SetOpenAIMissingRefreshTokenErrorIfUnchanged(ctx context.Context, source *service.Account, reason string) (bool, error) {
	matchSQL := openAIOAuthRefreshSourceMatchSQL
	arguments := []any{
		reason,
		openai.ClientID,
		service.OpenAIRefreshClientID(source),
		string(source.GetCodexFingerprintMode()),
	}
	if source.IsOpenAIDeviceRefresh() {
		matchSQL = openAIDeviceRefreshMatchSQL
		arguments = []any{
			reason,
			openai.ClientID,
			service.OpenAIRefreshClientID(source),
		}
	}
	return r.updateOpenAIRefreshStateAndOutbox(ctx, source, `
 WITH updated AS (
  UPDATE accounts AS a SET status = $1, error_message = $6, schedulable = false, updated_at = NOW()
  WHERE `+matchSQL+` AND a.status = 'active'
   AND a.credentials->'expires_at' IS NOT DISTINCT FROM $3::jsonb->'expires_at'
  RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`, service.StatusError, arguments...)
}

func (r *accountRepository) SetOpenAIOAuthRefreshCooldownIfUnchanged(ctx context.Context, source *service.Account, until time.Time, reason string) (bool, error) {
	return r.updateOpenAIRefreshStateAndOutbox(ctx, source, `
 WITH updated AS (
  UPDATE accounts AS a SET temp_unschedulable_until = $1, temp_unschedulable_reason = $6, updated_at = NOW()
  WHERE `+openAIOAuthRefreshSourceMatchSQL+` AND a.status = 'active'
   AND (a.temp_unschedulable_until IS NULL OR a.temp_unschedulable_until < $1)
  RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`,
		until,
		reason,
		openai.ClientID,
		service.OpenAIRefreshClientID(source),
		string(source.GetCodexFingerprintMode()),
	)
}

func (r *accountRepository) ClearOpenAIOAuthRefreshCooldownIfUnchanged(ctx context.Context, source *service.Account) (bool, error) {
	return r.updateOpenAIRefreshStateAndOutbox(ctx, source, `
 WITH updated AS (
  UPDATE accounts AS a SET temp_unschedulable_until = NULL, temp_unschedulable_reason = NULL, updated_at = NOW()
  WHERE `+openAIOAuthRefreshSourceMatchSQL+`
   AND a.temp_unschedulable_until IS NOT DISTINCT FROM $1
   AND COALESCE(a.temp_unschedulable_reason, '') = $6
  RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`,
		source.TempUnschedulableUntil,
		source.TempUnschedulableReason,
		openai.ClientID,
		service.OpenAIRefreshClientID(source),
		string(source.GetCodexFingerprintMode()),
	)
}

// All refresh state writes compare the authentication tuple actually used by
// the attempt. Reauthorization and proxy changes win over late provider results.
// Agent Identity uses ASCII folding to match EqualFold for its ASCII mode name;
// database LOWER can also fold a non-equivalent dotted I into that name.
const openAIDeviceRefreshMatchSQL = `
 a.id = $2 AND a.deleted_at IS NULL AND a.platform = 'openai' AND a.type = 'oauth'
 AND a.parent_account_id IS NULL
 AND BTRIM(a.extra->>'codex_fingerprint_mode', ` + openAIDeviceRefreshWhitespaceSQL + `) = 'device'
 AND LOWER(BTRIM(COALESCE(a.credentials->>'auth_mode', ''), ` + openAIDeviceRefreshWhitespaceSQL + `)) NOT IN ('personalaccesstoken', 'personal_access_token')
 AND LOWER(BTRIM(COALESCE(a.credentials->>'openai_auth_mode', ''), ` + openAIDeviceRefreshWhitespaceSQL + `)) NOT IN ('personalaccesstoken', 'personal_access_token')
 AND (TRANSLATE(BTRIM(COALESCE(a.credentials->>'auth_mode', ''), ` + openAIDeviceRefreshWhitespaceSQL + `), 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz') = 'agentidentity')
   = (TRANSLATE(BTRIM(COALESCE($3::jsonb->>'auth_mode', ''), ` + openAIDeviceRefreshWhitespaceSQL + `), 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz') = 'agentidentity')
 AND a.proxy_id IS NOT DISTINCT FROM $4
 AND a.credentials->'access_token' IS NOT DISTINCT FROM $3::jsonb->'access_token'
 AND a.credentials->'refresh_token' IS NOT DISTINCT FROM $3::jsonb->'refresh_token'
 AND a.credentials->'id_token' IS NOT DISTINCT FROM $3::jsonb->'id_token'
 AND a.credentials->'chatgpt_account_id' IS NOT DISTINCT FROM $3::jsonb->'chatgpt_account_id'
 AND a.credentials->'chatgpt_user_id' IS NOT DISTINCT FROM $3::jsonb->'chatgpt_user_id'
 AND ` + openAIRefreshClientMatchSQL + `
 AND COALESCE(
  NULLIF(BTRIM(a.credentials->>'chatgpt_account_id', ` + openAIDeviceRefreshWhitespaceSQL + `), ''),
  BTRIM(COALESCE(a.credentials->>'organization_id', ''), ` + openAIDeviceRefreshWhitespaceSQL + `)
 ) = COALESCE(
  NULLIF(BTRIM($3::jsonb->>'chatgpt_account_id', ` + openAIDeviceRefreshWhitespaceSQL + `), ''),
  BTRIM(COALESCE($3::jsonb->>'organization_id', ''), ` + openAIDeviceRefreshWhitespaceSQL + `)
 )
`

func (r *accountRepository) SetOpenAIDeviceRefreshErrorIfUnchanged(ctx context.Context, snapshot *service.Account, reason string) (bool, error) {
	return r.updateOpenAIRefreshStateAndOutbox(ctx, snapshot, `
 WITH updated AS (
  UPDATE accounts AS a SET status = $1, error_message = $6, schedulable = false, updated_at = NOW()
  WHERE `+openAIDeviceRefreshMatchSQL+` AND a.status = 'active' RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`,
		service.StatusError,
		reason,
		openai.ClientID,
		service.OpenAIRefreshClientID(snapshot),
	)
}

func (r *accountRepository) SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx context.Context, snapshot *service.Account, until time.Time, reason string) (bool, error) {
	return r.updateOpenAIRefreshStateAndOutbox(ctx, snapshot, `
 WITH updated AS (
  UPDATE accounts AS a SET temp_unschedulable_until = $1, temp_unschedulable_reason = $6, updated_at = NOW()
  WHERE `+openAIDeviceRefreshMatchSQL+` AND a.status = 'active'
   AND (a.temp_unschedulable_until IS NULL OR a.temp_unschedulable_until < $1)
  RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`,
		until,
		reason,
		openai.ClientID,
		service.OpenAIRefreshClientID(snapshot),
	)
}

func (r *accountRepository) ClearOpenAIDeviceRefreshCooldownIfUnchanged(ctx context.Context, snapshot *service.Account) (bool, error) {
	return r.updateOpenAIRefreshStateAndOutbox(ctx, snapshot, `
 WITH updated AS (
  UPDATE accounts AS a SET temp_unschedulable_until = NULL, temp_unschedulable_reason = NULL, updated_at = NOW()
  WHERE `+openAIDeviceRefreshMatchSQL+`
   AND a.temp_unschedulable_until IS NOT DISTINCT FROM $1
   AND COALESCE(a.temp_unschedulable_reason, '') = $6
  RETURNING a.id
 )
 INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
 SELECT $5, updated.id, NULL, NULL FROM updated
`,
		snapshot.TempUnschedulableUntil,
		snapshot.TempUnschedulableReason,
		openai.ClientID,
		service.OpenAIRefreshClientID(snapshot),
	)
}

func (r *accountRepository) updateOpenAIRefreshStateAndOutbox(ctx context.Context, snapshot *service.Account, query string, value any, extra ...any) (bool, error) {
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		return scoped.updateOpenAIRefreshStateAndOutbox(ctx, snapshot, query, value, extra...)
	}
	expectedJSON, err := json.Marshal(normalizeJSONMap(snapshot.Credentials))
	if err != nil {
		return false, err
	}
	args := []any{value, snapshot.ID, string(expectedJSON), snapshot.ProxyID, service.SchedulerOutboxEventAccountChanged}
	result, err := r.sql.ExecContext(ctx, query, append(args, extra...)...)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	return true, nil
}
