//go:build unit

package service

import (
	"context"
	"reflect"
	"time"
)

func (e *refreshAPIExecutorStub) ExecuteOpenAIAccountTokenRefresh(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	credentials, err := e.Refresh(ctx, account)
	if err != nil {
		return nil, err
	}
	return openAITokenInfoFromTestCredentials(credentials), nil
}

func (e *refreshAPIExecutorStub) EnrichAndPersistOpenAIRefreshMetadata(_ context.Context, _ *Account, tokenInfo *OpenAITokenInfo, latest *Account) OpenAIRefreshMetadata {
	return OpenAIRefreshMetadata{Latest: latest, TokenInfo: tokenInfo}
}

func (e *dynamicRefreshExecutor) ExecuteOpenAIAccountTokenRefresh(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	credentials, err := e.Refresh(ctx, account)
	if err != nil {
		return nil, err
	}
	return openAITokenInfoFromTestCredentials(credentials), nil
}

func (e *dynamicRefreshExecutor) EnrichAndPersistOpenAIRefreshMetadata(_ context.Context, _ *Account, tokenInfo *OpenAITokenInfo, latest *Account) OpenAIRefreshMetadata {
	return OpenAIRefreshMetadata{Latest: latest, TokenInfo: tokenInfo}
}

func (e *tokenRefresherStub) ExecuteOpenAIAccountTokenRefresh(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	credentials, err := e.Refresh(ctx, account)
	if err != nil {
		return nil, err
	}
	return openAITokenInfoFromTestCredentials(credentials), nil
}

func (e *tokenRefresherStub) EnrichAndPersistOpenAIRefreshMetadata(_ context.Context, _ *Account, tokenInfo *OpenAITokenInfo, latest *Account) OpenAIRefreshMetadata {
	return OpenAIRefreshMetadata{Latest: latest, TokenInfo: tokenInfo}
}

func (cache *refreshAPICacheStub) DeleteAccessTokenIfEqual(ctx context.Context, key, _ string) error {
	return cache.DeleteAccessToken(ctx, key)
}

func (invalidator *tokenCacheInvalidatorStub) InvalidateOpenAITokenIfCurrent(ctx context.Context, account *Account) error {
	return invalidator.InvalidateToken(ctx, account)
}

func (cache *openAITokenCacheStub) DeleteAccessTokenIfEqual(ctx context.Context, key, expected string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cache.deleteErr != nil {
		return cache.deleteErr
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.tokens[key] == expected {
		delete(cache.tokens, key)
	}
	return nil
}

func (repo *rateLimitAccountRepoStub) SetOpenAIMissingRefreshTokenErrorIfUnchanged(ctx context.Context, source *Account, reason string) (bool, error) {
	current, err := repo.GetByID(ctx, source.ID)
	if err != nil || !sameOpenAIRefreshAuthentication(source, current) {
		return false, nil
	}
	if !reflect.DeepEqual(source.Credentials["expires_at"], current.Credentials["expires_at"]) {
		return false, nil
	}
	return true, repo.SetError(ctx, source.ID, reason)
}

func (repo *httpRecoveryProviderRepository) SetOpenAIMissingRefreshTokenErrorIfUnchanged(ctx context.Context, source *Account, reason string) (bool, error) {
	if !sameOpenAIRefreshAuthentication(source, repo.current) {
		return false, nil
	}
	if !reflect.DeepEqual(source.Credentials["expires_at"], repo.current.Credentials["expires_at"]) {
		return false, nil
	}
	return repo.SetOpenAIDeviceRefreshErrorIfUnchanged(ctx, source, reason)
}

func (r *tokenRefreshAccountRepo) SetOpenAIOAuthRefreshErrorIfUnchanged(ctx context.Context, source *Account, reason string) (bool, error) {
	current := r.accountsByID[source.ID]
	if current == nil {
		return false, nil
	}
	if !sameOpenAIRefreshAuthentication(source, current) {
		return false, nil
	}
	return true, r.SetError(ctx, source.ID, reason)
}

func (r *tokenRefreshAccountRepo) SetOpenAIOAuthRefreshCooldownIfUnchanged(ctx context.Context, source *Account, until time.Time, reason string) (bool, error) {
	current := r.accountsByID[source.ID]
	if current == nil {
		return false, nil
	}
	if !sameOpenAIRefreshAuthentication(source, current) {
		return false, nil
	}
	return true, r.SetTempUnschedulable(ctx, source.ID, until, reason)
}

func (r *tokenRefreshAccountRepo) ClearOpenAIOAuthRefreshCooldownIfUnchanged(ctx context.Context, source *Account) (bool, error) {
	current := r.accountsByID[source.ID]
	if current == nil {
		return false, nil
	}
	if !sameOpenAIRefreshAuthentication(source, current) {
		return false, nil
	}
	if !reflect.DeepEqual(source.TempUnschedulableUntil, current.TempUnschedulableUntil) || source.TempUnschedulableReason != current.TempUnschedulableReason {
		return false, nil
	}
	return true, r.ClearTempUnschedulable(ctx, source.ID)
}
