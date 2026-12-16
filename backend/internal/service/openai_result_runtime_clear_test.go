//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIResultSchedulingClearWithoutStateDoesNotCreateEntries(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	account := &Account{
		ID:       1,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
	}
	source := &OpenAIResultSource{
		Selected:   account,
		Credential: account,
		Protection: OpenAIResultProtectDeviceTarget,
	}
	require.Nil(t, gateway.PrepareOpenAIResultSchedulingClear(source))
	_, exists := gateway.openaiResultRuntime.Load(account.ID)
	require.False(t, exists)
	_, hasLock := gateway.openaiAccountRuntimeBlockLocks.Load(account.ID)
	require.False(t, hasLock)
}

func TestOpenAIResultSchedulingClearObservesLegacyRetryWithoutBlock(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	account := &Account{
		ID:       1,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
	}
	source := openAIResultSourceForAttempt(account, account)
	require.True(t, gateway.openAIOAuth429RetryWindowActiveForSource(nil, account))
	_, hasBlock := gateway.openaiAccountRuntimeBlockUntil.Load(account.ID)
	require.False(t, hasBlock)
	_, hasLock := gateway.openaiAccountRuntimeBlockLocks.Load(account.ID)
	require.False(t, hasLock)
	require.False(t, gateway.openAIOAuth429RetryDeadlineForSource(nil, account).IsZero())

	clearObserved := gateway.PrepareOpenAIResultSchedulingClear(source)
	require.NotNil(t, clearObserved)
	clearObserved()

	require.True(t, gateway.openAIOAuth429RetryDeadlineForSource(nil, account).IsZero())
	_, hasEntries := gateway.openaiResultRuntime.Load(account.ID)
	require.False(t, hasEntries)
}

func TestOpenAILegacySchedulingClearRequiresActualBearerForParentAuthScope(t *testing.T) {
	for _, sentBearer := range []string{"", "different-cache-bearer", "parent-access"} {
		t.Run(sentBearer, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			parent := openAITokenSourceAccount()
			parent.Extra[codexFingerprintModeExtraKey] = "off"
			parent.Credentials["access_token"] = "parent-access"
			strictCredentialSource := &OpenAIResultSource{Selected: parent, Credential: parent}
			gateway.BlockOpenAIResultScheduling(strictCredentialSource, parent, time.Now().Add(time.Hour), "oauth_401", OpenAIResultMatchAccessToken)
			require.False(t, gateway.ShouldRetryOpenAIOAuth429(parent, nil, nil))
			successSource := openAIResultSourceForAttempt(parent, parent)
			successSource.SentBearer = sentBearer
			clearObserved := gateway.PrepareOpenAIResultSchedulingClear(successSource)
			if sentBearer != "parent-access" {
				require.Nil(t, clearObserved)
				require.False(t, gateway.ShouldRetryOpenAIOAuth429(parent, nil, nil))
				return
			}
			require.NotNil(t, clearObserved)
			clearObserved()
			require.True(t, gateway.ShouldRetryOpenAIOAuth429(parent, nil, nil))
		})
	}
}

func TestOpenAILegacySchedulingClearPreservesLaterParentAuthBlock(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	parent := openAITokenSourceAccount()
	parent.Extra[codexFingerprintModeExtraKey] = "off"
	strictCredentialSource := &OpenAIResultSource{Selected: parent, Credential: parent}
	until := time.Now().Add(time.Hour)
	gateway.BlockOpenAIResultScheduling(strictCredentialSource, parent, until, "oauth_401", OpenAIResultMatchAccessToken)
	successSource := openAIResultSourceForAttempt(parent, parent)
	successSource.SentBearer = parent.GetOpenAIAccessToken()
	clearObserved := gateway.PrepareOpenAIResultSchedulingClear(successSource)
	require.NotNil(t, clearObserved)
	gateway.BlockOpenAIResultScheduling(strictCredentialSource, parent, until, "oauth_401", OpenAIResultMatchAccessToken)
	clearObserved()
	require.False(t, gateway.ShouldRetryOpenAIOAuth429(parent, nil, nil))
}

func TestOpenAIObservedRuntimeClearPreservesIndependentUpdates(t *testing.T) {
	clearers := []struct {
		name    string
		prepare func(*OpenAIGatewayService, *OpenAIResultSource, *Account) func()
	}{
		{
			name: "successful result",
			prepare: func(gateway *OpenAIGatewayService, source *OpenAIResultSource, _ *Account) func() {
				return gateway.PrepareOpenAIResultSchedulingClear(source)
			},
		},
		{
			name: "refresh",
			prepare: func(gateway *OpenAIGatewayService, _ *OpenAIResultSource, account *Account) func() {
				return gateway.PrepareOpenAIRefreshSchedulingClear(account)
			},
		},
		{
			name: "scheduler",
			prepare: func(gateway *OpenAIGatewayService, _ *OpenAIResultSource, account *Account) func() {
				observed := gateway.peekOpenAIResultSchedulingBlocks(account)
				return func() {
					gateway.clearOpenAIResultSchedulingBlocksIfUnchanged(account.ID, observed)
				}
			},
		},
		{
			name: "reauthorization",
			prepare: func(gateway *OpenAIGatewayService, _ *OpenAIResultSource, account *Account) func() {
				return gateway.PrepareAccountReauthorizationSchedulingClear(account)
			},
		},
	}
	for _, clearer := range clearers {
		t.Run(clearer.name+"/new retry survives old block clear", func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			account := openAITokenSourceAccount()
			source := &OpenAIResultSource{Selected: account, Credential: account}
			until := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
			account.TempUnschedulableUntil = &until
			gateway.BlockOpenAIResultScheduling(source, account, until, "old block", OpenAIResultMatchOwnerFact)
			clearObserved := clearer.prepare(gateway, source, account)
			deadline := gateway.readOrStartOpenAIResultRetryWindow(source, account, openAIStartRetryWindowIfAbsent)

			clearObserved()

			require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
			require.Equal(t, deadline, gateway.openAIOAuth429RetryDeadlineForSource(source, account))
		})
		t.Run(clearer.name+"/old retry clears independently of new block", func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			account := openAITokenSourceAccount()
			source := &OpenAIResultSource{Selected: account, Credential: account}
			until := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
			account.TempUnschedulableUntil = &until
			gateway.BlockOpenAIResultScheduling(source, account, until, "old block", OpenAIResultMatchOwnerFact)
			gateway.readOrStartOpenAIResultRetryWindow(source, account, openAIStartRetryWindowIfAbsent)
			clearObserved := clearer.prepare(gateway, source, account)
			gateway.BlockOpenAIResultScheduling(source, account, until, "new block", OpenAIResultMatchOwnerFact)

			clearObserved()

			require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, account))
			require.True(t, gateway.openAIOAuth429RetryDeadlineForSource(source, account).IsZero())
		})
	}
}

type interleavedOpenAIRecoveryRepository struct {
	AccountRepository
	afterObservation func()
}

func (repository *interleavedOpenAIRecoveryRepository) RecoverOpenAIResultState(context.Context, *OpenAIResultSource) (OpenAIResultRecovery, error) {
	repository.afterObservation()
	return OpenAIResultRecovery{
		OpenAIResultWrite: OpenAIResultWrite{Matched: true},
		SuccessfulTestRecoveryResult: SuccessfulTestRecoveryResult{
			ClearedRateLimit: true,
		},
	}, nil
}

func TestOpenAIRecoveryConsumersPreserveRestartedRetryWindow(t *testing.T) {
	consumers := []struct {
		name    string
		recover func(*testing.T, *RateLimitService, *Account, *OpenAIResultSource)
	}{
		{
			name: "successful account test recovery",
			recover: func(t *testing.T, rateLimits *RateLimitService, account *Account, source *OpenAIResultSource) {
				result, err := rateLimits.RecoverAccountAfterSuccessfulTestForSource(context.Background(), account.ID, source, AccountRecoveryOptions{})
				require.NoError(t, err)
				require.True(t, result.Matched)
				require.True(t, result.ClearedRateLimit)
			},
		},
		{
			name: "scheduled test recovery",
			recover: func(_ *testing.T, rateLimits *RateLimitService, account *Account, source *OpenAIResultSource) {
				runner := &ScheduledTestRunnerService{rateLimitSvc: rateLimits}
				runner.tryRecoverAccount(context.Background(), account.ID, 1, source)
			},
		},
		{
			name: "quota reset post process",
			recover: func(t *testing.T, rateLimits *RateLimitService, account *Account, source *OpenAIResultSource) {
				result := RunOpenAIQuotaResetPostProcess(context.Background(), account.ID, nil, rateLimits, nil, &OpenAIQuotaResetResult{resultSource: source})
				require.True(t, result.AccountStateRecovered)
				require.Empty(t, result.WarningCode)
			},
		},
	}
	for _, consumer := range consumers {
		t.Run(consumer.name, func(t *testing.T) {
			gateway := &OpenAIGatewayService{}
			account := openAITokenSourceAccount()
			source := &OpenAIResultSource{Selected: account, Credential: account}
			oldStart := time.Now().Add(-time.Minute)
			gateway.openaiResultRuntime.Store(account.ID, openAIResultRuntimeEntries{
				"fact:" + OpenAIResultScope(source): {retryStartedAt: oldStart},
			})
			var restartedDeadline time.Time
			recoveryCalls := 0
			repository := &interleavedOpenAIRecoveryRepository{
				afterObservation: func() {
					recoveryCalls++
					gateway.ReportOpenAIAccountScheduleResultForSource(source, account, "gpt-5.1", OpenAIAccountScheduleSucceeded, nil)
					require.True(t, gateway.ShouldRetryOpenAIOAuth429ForSource(source, account, nil, nil))
					restartedDeadline = gateway.openAIOAuth429RetryDeadlineForSource(source, account)
				},
			}
			rateLimits := NewRateLimitService(repository, nil, nil, nil, nil)
			rateLimits.SetAccountRuntimeBlocker(gateway)

			consumer.recover(t, rateLimits, account, source)

			require.Equal(t, 1, recoveryCalls)
			require.NotEqual(t, oldStart.Add(openAIOAuth429RetryWindow), restartedDeadline)
			require.Equal(t, restartedDeadline, gateway.openAIOAuth429RetryDeadlineForSource(source, account))
		})
	}
}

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
