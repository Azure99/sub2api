//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSourceBound429WriteDoesNotFallbackWithoutRepositorySupport(t *testing.T) {
	repository := &openAIAccountTestRepo{}
	_, supportsSourceWrites := any(repository).(openAIResult429Repository)
	require.False(t, supportsSourceWrites)
	account := openAITokenSourceAccount()
	account.Status = StatusError
	gateway := &OpenAIGatewayService{accountRepo: repository}
	_, source, err := gateway.getOpenAIResultToken(context.Background(), account)
	require.NoError(t, err)
	require.NotNil(t, source)
	service := &AccountTestService{accountRepo: repository}
	headers := http.Header{}
	headers.Set("Retry-After", "60")
	require.Panics(t, func() {
		service.reconcileOpenAI429StateForSource(context.Background(), source, account, headers, nil)
	})

	require.Zero(t, repository.rateLimitedID)
	require.Zero(t, repository.clearedErrorID)
	require.Equal(t, StatusError, account.Status)
	require.Nil(t, account.RateLimitResetAt)
}

func TestSourceBoundAccessStateDoesNotFallbackWithoutRepositorySupport(t *testing.T) {
	repository := &openAIAccountTestRepo{}
	_, supportsSourceWrites := any(repository).(OpenAIResultRepository)
	require.False(t, supportsSourceWrites)
	account := openAITokenSourceAccount()
	gateway := &OpenAIGatewayService{accountRepo: repository}
	_, source, err := gateway.getOpenAIResultToken(context.Background(), account)
	require.NoError(t, err)
	require.NotNil(t, source)
	body := []byte(`{
	  "error": {
	    "code": "account_deactivated",
	    "message": "account is unavailable"
	  }
	}`)
	require.Panics(t, func() {
		gateway.handleOpenAIAccountUpstreamErrorForSource(
			context.Background(),
			source,
			account,
			http.StatusForbidden,
			nil,
			body,
		)
	})

	require.Zero(t, repository.setErrorID)
	require.Equal(t, StatusActive, account.Status)
	require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
}
