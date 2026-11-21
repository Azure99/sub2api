package repository

import (
	"context"
	"strings"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// SetOpenAITeamLinkedError applies a workspace fact to a listed target that
// still belongs to that workspace. Only the target row is locked; the origin
// request's account may already belong to a different workspace.
func (r *accountRepository) SetOpenAITeamLinkedError(ctx context.Context, targetID int64, actualWorkspace, reason string) (applied bool, err error) {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	row, err := tx.Client().Account.Query().Where(dbaccount.IDEQ(targetID)).ForUpdate().Only(ctx)
	if dbent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	target := accountEntityToService(row)
	if target.Platform != service.PlatformOpenAI || target.IsShadow() || strings.TrimSpace(target.GetChatGPTAccountID()) != actualWorkspace {
		return false, nil
	}
	update, err := tx.ExecContext(ctx, `UPDATE accounts SET status='error', error_message=$2, schedulable=false, updated_at=NOW() WHERE id=$1`, targetID, reason)
	if err != nil {
		return false, err
	}
	count, err := update.RowsAffected()
	if err != nil {
		return false, err
	}
	result, err := r.commitOpenAIResultWrite(ctx, tx, targetID, count > 0)
	return result.Matched, err
}
