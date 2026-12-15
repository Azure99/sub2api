//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type failedOpenAI401Repository struct {
	AccountRepository
	OpenAIResultRepository
}

func (*failedOpenAI401Repository) SetOpenAIResult401(_ context.Context, source *OpenAIResultSource, diagnosis OpenAI401Diagnosis) (OpenAI401Effect, error) {
	effect := diagnosis.Resolve(source.Credential)
	// The consumer must honor the error even if a repository returns a matched
	// snapshot alongside it, as the old implementation did on write failures.
	effect.Matched = true
	return effect, errors.New("401 state commit failed")
}

func TestOpenAIResult401WriteFailureSkipsRuntimeBlockAndTokenInvalidation(t *testing.T) {
	for _, refreshToken := range []string{"current-refresh-token", ""} {
		t.Run("refresh="+refreshToken, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Credentials["refresh_token"] = refreshToken
			source := &OpenAIResultSource{Selected: account, Credential: account}
			cache := newOpenAITokenCacheStub()
			cacheKey := OpenAITokenCacheKey(account)
			cache.tokens[cacheKey] = account.GetOpenAIAccessToken()
			blocker := &openAIAPIKeyHealthRuntimeBlocker{}
			rateLimits := NewRateLimitService(&failedOpenAI401Repository{}, nil, &config.Config{}, nil, nil)
			rateLimits.SetAccountRuntimeBlocker(blocker)
			rateLimits.tokenCacheInvalidator = NewCompositeTokenCacheInvalidator(cache)

			applied := rateLimits.handleOpenAIOAuth401(context.Background(), source, account, []byte(`{"error":{"code":"invalid_api_key"}}`), "expired")

			require.False(t, applied)
			require.Zero(t, blocker.calls)
			cachedToken, err := cache.GetAccessToken(context.Background(), cacheKey)
			require.NoError(t, err)
			require.Equal(t, account.GetOpenAIAccessToken(), cachedToken)
		})
	}
}
