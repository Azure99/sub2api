//go:build unit

package service

import "context"

type httpRecoveryReadRepository struct {
	AccountRepository
	accounts map[int64]*Account
	failures map[int64]error
}

func (repository *httpRecoveryReadRepository) GetByID(_ context.Context, id int64) (*Account, error) {
	if err := repository.failures[id]; err != nil {
		return nil, err
	}
	account := repository.accounts[id]
	if account == nil {
		return nil, ErrAccountNotFound
	}
	return snapshotOAuthRefreshAccount(account), nil
}
