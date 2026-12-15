//go:build unit

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIRuntimeSchedulerPeekRetainsPureExpiredRetryCloseSignal(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	account := openAITokenSourceAccount()
	source := &OpenAIResultSource{Selected: account, Credential: account}
	scope := "fact:" + OpenAIResultScope(source)
	startedAt := time.Now().Add(-openAIOAuth429RetryWindow - time.Minute)
	gateway.openaiResultRuntime.Store(account.ID, openAIResultRuntimeEntries{
		scope: {retryStartedAt: startedAt},
	})

	require.Empty(t, gateway.peekOpenAIResultSchedulingBlocks(account))
	require.Equal(t, startedAt.Add(openAIOAuth429RetryWindow), gateway.openAIOAuth429RetryDeadlineForSource(source, account))

	gateway.openaiResultRuntime.Store(account.ID, openAIResultRuntimeEntries{
		scope: {
			until:          time.Now().Add(-time.Minute),
			retryStartedAt: startedAt,
		},
	})

	require.Empty(t, gateway.peekOpenAIResultSchedulingBlocks(account))
	require.True(t, gateway.openAIOAuth429RetryDeadlineForSource(source, account).IsZero(), "expired scheduling blocks retire their retry start together")
}

func TestOpenAIRefreshRuntimeClearMatchesPersistedDeadlineAndPreservesWorkspace(t *testing.T) {
	for _, scenario := range []struct {
		name                string
		runtimeFraction     time.Duration
		persistedFraction   time.Duration
		expectedFactBlocked bool
	}{
		{
			name:              "text fractional seconds fall below half a microsecond",
			runtimeFraction:   125*time.Microsecond + 500*time.Nanosecond,
			persistedFraction: 125 * time.Microsecond,
		},
		{
			name:              "text fractional seconds rise above half a microsecond",
			runtimeFraction:   126*time.Microsecond + 500*time.Nanosecond,
			persistedFraction: 127 * time.Microsecond,
		},
		{
			name:              "half microsecond rounds down to even",
			runtimeFraction:   123456*time.Microsecond + 500*time.Nanosecond,
			persistedFraction: 123456 * time.Microsecond,
		},
		{
			name:              "half microsecond rounds up to even",
			runtimeFraction:   123457*time.Microsecond + 500*time.Nanosecond,
			persistedFraction: 123458 * time.Microsecond,
		},
		{
			name:                "different persisted deadline",
			runtimeFraction:     123456 * time.Microsecond,
			persistedFraction:   123457 * time.Microsecond,
			expectedFactBlocked: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			account := openAITokenSourceAccount()
			source := &OpenAIResultSource{Selected: account, Credential: account}
			deadlineSecond := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
			runtimeUntil := deadlineSecond.Add(scenario.runtimeFraction)
			persistedUntil := deadlineSecond.Add(scenario.persistedFraction)
			account.TempUnschedulableUntil = &persistedUntil
			gateway.BlockOpenAIResultScheduling(source, account, runtimeUntil, "old fact", OpenAIResultMatchOwnerFact)
			gateway.BlockOpenAITeamTargetScheduling(account, runtimeUntil)

			clearObserved := gateway.PrepareOpenAIRefreshSchedulingClear(account)
			clearObserved()

			targetWithoutWorkspace := snapshotOAuthRefreshAccount(account)
			delete(targetWithoutWorkspace.Credentials, "chatgpt_account_id")
			require.Equal(t, scenario.expectedFactBlocked, gateway.isOpenAIResultRuntimeBlocked(source, targetWithoutWorkspace))
			require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, account), "refresh leaves workspace notifications for their own recovery")
		})
	}
}
