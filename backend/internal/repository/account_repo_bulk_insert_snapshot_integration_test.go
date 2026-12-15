//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestPartialCredentialBulkDoesNotWriteAnUnvalidatedInsertedTarget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	existing := createPartialCredentialAccount(t, repo, "device")
	rowLock, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = rowLock.Rollback() }()
	_, err = rowLock.Client().Account.Query().Where(dbaccount.IDEQ(existing.ID)).ForUpdate().Only(ctx)
	require.NoError(t, err)
	var blockerPID int
	rows, err := rowLock.QueryContext(ctx, "SELECT pg_backend_pid()")
	require.NoError(t, err)
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&blockerPID))
	require.NoError(t, rows.Close())

	insertion, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = insertion.Rollback() }()
	insertRepo := newAccountRepositoryWithSQL(insertion.Client(), insertion, nil)
	newTarget := &service.Account{
		Name: "bulk-uncommitted-target", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"access_token": "unrelated-access", "refresh_token": "unrelated-refresh",
			"chatgpt_account_id": "unrelated-workspace", "chatgpt_user_id": "unrelated-user",
		},
	}
	require.NoError(t, insertRepo.Create(ctx, newTarget))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(newTarget.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	result := make(chan error, 1)
	go func() {
		_, err := repo.BulkUpdate(ctx, []int64{existing.ID, newTarget.ID}, service.AccountBulkUpdate{
			Credentials: map[string]any{"access_token": "bulk-access", "chatgpt_account_id": "owner-workspace", "chatgpt_user_id": "owner-user"},
		})
		result <- err
	}()
	require.Eventually(t, func() bool {
		var preflightBlocked bool
		err := integrationDB.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE $1 = ANY(pg_blocking_pids(pid))
				AND left(ltrim(query), 6) = 'SELECT'
			)
		`, blockerPID).Scan(&preflightBlocked)
		return err == nil && preflightBlocked
	}, 5*time.Second, 10*time.Millisecond, "bulk's locking SELECT must start before the new row commits")
	require.NoError(t, insertion.Commit())
	require.NoError(t, rowLock.Commit())
	require.NoError(t, <-result)
	stored, err := repo.GetByID(ctx, newTarget.ID)
	require.NoError(t, err)
	t.Logf("new target bearer after preflight-invisible insert commits: %s", stored.GetCredential("access_token"))
	require.Equal(t, newTarget.Credentials, stored.Credentials, "a row absent from the preflight snapshot must not receive the later UPDATE")
}
