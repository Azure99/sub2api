package repository

import (
	"context"
	"errors"

	dbent "github.com/Wei-Shaw/sub2api/ent"
)

// beginReadCommittedAccountTransaction retains Ent's ErrTxStarted identity for
// a borrowed transactional client and sets isolation only on a new transaction.
func beginReadCommittedAccountTransaction(ctx context.Context, client *dbent.Client) (*dbent.Tx, error) {
	tx, err := client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Client().ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return nil, errors.Join(err, tx.Rollback())
	}
	return tx, nil
}
