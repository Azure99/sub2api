//go:build unit

package service

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAI429QuotaDeadlineUsesHeadersObservedAt(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		windowMinutes string
		resetAfter    time.Duration
	}{
		{"five hour window", "300", 15 * time.Minute},
		{"seven day window", "10080", 15 * time.Minute},
		{"window expired during body read", "300", time.Second},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := openAITokenSourceAccount()
				source := &OpenAIResultSource{Selected: account, Credential: account}
				repository := &quotaErrorObservationRepository{
					quotaObservationRepository: &quotaObservationRepository{
						openAITokenSourceReadRepository: &openAITokenSourceReadRepository{account: account},
						updates:                         make(chan map[string]any, 1),
					},
				}
				rateLimits := NewRateLimitService(repository, nil, &config.Config{}, nil, nil)
				gateway := &OpenAIGatewayService{accountRepo: repository, rateLimitService: rateLimits}
				rateLimits.SetAccountRuntimeBlocker(gateway)
				headers := http.Header{
					"X-Codex-Primary-Used-Percent":        {"100"},
					"X-Codex-Primary-Window-Minutes":      {scenario.windowMinutes},
					"X-Codex-Primary-Reset-After-Seconds": {strconv.Itoa(int(scenario.resetAfter.Seconds()))},
				}
				observedAt := time.Now()
				responseContext := withOpenAIResponseHeadersObservedAt(context.Background(), observedAt)
				time.Sleep(2 * time.Minute)

				disabled := gateway.handleOpenAIAccountUpstreamErrorForSource(
					responseContext, source, account, http.StatusTooManyRequests, headers,
					[]byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`),
				)

				require.False(t, disabled)
				require.Len(t, repository.rateLimitStates, 1)
				resetAt := repository.rateLimitStates[0].ResetAt
				require.NotNil(t, resetAt)
				require.Equal(t, observedAt.Add(scenario.resetAfter), *resetAt)
				if resetAt.After(time.Now()) {
					require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
					time.Sleep(time.Until(*resetAt) + time.Second)
				}
				require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
			})
		})
	}
}

func TestOpenAI429QuotaDeadlineExpiringDuringRuntimeLockWait(t *testing.T) {
	for _, scope := range []string{"source-scoped", "legacy"} {
		t.Run(scope, func(t *testing.T) {
			account := openAITokenSourceAccount()
			var source *OpenAIResultSource
			if scope == "source-scoped" {
				source = &OpenAIResultSource{Selected: account, Credential: account}
			}
			gateway := &OpenAIGatewayService{}
			deadline := time.Now().Add(100 * time.Millisecond)
			lock := gateway.openAIAccountRuntimeBlockLock(account.ID)
			lock.Lock()
			started := make(chan struct{})
			finished := make(chan struct{})
			go func() {
				close(started)
				gateway.BlockOpenAIResultScheduling(source, account, deadline, "429", OpenAIResultMatchOwnerFact)
				close(finished)
			}()
			<-started
			// Mutex waits do not advance synctest's virtual clock.
			time.Sleep(time.Until(deadline) + time.Millisecond)
			lock.Unlock()
			<-finished

			require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
		})
	}
}
