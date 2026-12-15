package service

import (
	"context"
	"database/sql"
	"fmt"

	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
)

// RequireReadCommittedAccountTransaction verifies that relationship reads can
// observe accounts committed while a parent row lock was being acquired.
func RequireReadCommittedAccountTransaction(ctx context.Context, transaction interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) error {
	rows, err := transaction.QueryContext(ctx, "SHOW transaction_isolation")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return fmt.Errorf("cannot read account transaction isolation")
	}
	var isolation string
	if err := rows.Scan(&isolation); err != nil {
		return err
	}
	if isolation != "read committed" {
		return fmt.Errorf("account relationship writes require READ COMMITTED; current isolation is %s", isolation)
	}
	return rows.Err()
}

func (s *adminServiceImpl) withReadCommittedAccountTransaction(ctx context.Context, run func(context.Context, *dbent.Tx) (*Account, error)) (*Account, error) {
	tx := dbent.TxFromContext(ctx)
	ownsTransaction := tx == nil
	if ownsTransaction {
		if s.entClient == nil {
			return nil, fmt.Errorf("account write requires a database transaction")
		}
		var err error
		tx, err = s.entClient.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		ctx = dbent.NewTxContext(ctx, tx)
	} else if err := RequireReadCommittedAccountTransaction(ctx, tx.Client()); err != nil {
		return nil, err
	}
	result, err := run(ctx, tx)
	if err != nil {
		return nil, err
	}
	if ownsTransaction {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// withLockedAccountTransaction keeps the account and its dependent writes in
// one transaction. Existing scoped administrator transactions retain ownership.
func (s *adminServiceImpl) withLockedAccountTransaction(ctx context.Context, id int64, run func(context.Context, *Account) (*Account, error)) (*Account, error) {
	return s.withReadCommittedAccountTransaction(ctx, func(txctx context.Context, tx *dbent.Tx) (*Account, error) {
		_, err := tx.Client().Account.Query().Where(dbaccount.IDEQ(id)).
			ForUpdate(entsql.WithLockClause("FOR NO KEY UPDATE")).Only(txctx)
		if err != nil {
			if dbent.IsNotFound(err) {
				return nil, ErrAccountNotFound
			}
			return nil, err
		}
		current, err := s.accountRepo.GetByID(txctx, id)
		if err != nil {
			return nil, err
		}
		return run(txctx, current)
	})
}

func (s *adminServiceImpl) UpdateCodexAccount(ctx context.Context, id int64, input *UpdateAccountInput, prepare func(*Account, *UpdateAccountInput) error) (*Account, error) {
	return s.withLockedAccountTransaction(ctx, id, func(txctx context.Context, current *Account) (*Account, error) {
		safe := *input
		if err := prepare(current, &safe); err != nil {
			return nil, err
		}
		safe.codexImport = true
		return s.UpdateAccount(txctx, id, &safe)
	})
}
