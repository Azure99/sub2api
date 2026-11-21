//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type deviceThresholdRepository struct {
	AccountRepository
	source *OpenAIResultSource
	err    error
}

func (r *deviceThresholdRepository) ApplyOpenAIDeviceSchedulingThreshold(context.Context, int64, *int64, map[string]int) (*OpenAIResultSource, bool, error) {
	return r.source, true, r.err
}

func deviceThresholdSource() *OpenAIResultSource {
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"access_token": "access-A", "refresh_token": "refresh-A", "chatgpt_user_id": "owner-A", "chatgpt_account_id": "workspace"},
		Extra:       map[string]any{"codex_fingerprint_mode": "device", "codex_5h_used_percent": 95.0, "codex_5h_reset_at": time.Now().Add(time.Hour).Format(time.RFC3339)}}
	return &OpenAIResultSource{Selected: account, Credential: account}
}

func TestDeviceThresholdLateRuntimeDoesNotBlockReplacementOwner(t *testing.T) {
	source := deviceThresholdSource()
	until := time.Now().Add(time.Hour)
	source.Selected.TempUnschedulableUntil = &until
	source.Selected.TempUnschedulableReason = "persisted-threshold"
	candidate := snapshotOAuthRefreshAccount(source.Selected)
	candidate.TempUnschedulableUntil = nil
	candidate.TempUnschedulableReason = ""
	candidate.Credentials[accountSchedulingThresholdCredentialKey] = 80
	repo := &deviceThresholdRepository{source: source}
	limiter := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	limiter.SetSettingService(NewSettingService(nil, &config.Config{}))
	gateway := &OpenAIGatewayService{}
	limiter.SetAccountRuntimeBlocker(gateway)
	require.True(t, limiter.ApplyAccountSchedulingThreshold(context.Background(), candidate))
	require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, source.Selected))
	replacement := snapshotOAuthRefreshAccount(source.Selected)
	replacement.Credentials["chatgpt_user_id"] = "owner-B"
	replacement.Credentials["access_token"] = "access-B"
	replacement.TempUnschedulableUntil = nil
	require.False(t, gateway.isOpenAIResultRuntimeBlocked(&OpenAIResultSource{Selected: replacement, Credential: replacement}, replacement))
	require.False(t, gateway.isOpenAIAccountRuntimeBlocked(replacement), "a source-scoped pause must not create a row-wide runtime block")
}

func TestDeviceThresholdWriteFailureDoesNotPublishPause(t *testing.T) {
	candidate := deviceThresholdSource().Selected
	candidate.Credentials[accountSchedulingThresholdCredentialKey] = 80
	limiter := NewRateLimitService(&deviceThresholdRepository{err: errors.New("threshold transaction failed")}, nil, &config.Config{}, nil, nil)
	limiter.SetSettingService(NewSettingService(nil, &config.Config{}))
	gateway := &OpenAIGatewayService{}
	limiter.SetAccountRuntimeBlocker(gateway)
	require.True(t, limiter.ApplyAccountSchedulingThreshold(context.Background(), candidate), "a failed write retains only this candidate's high-quota filter")
	require.Nil(t, candidate.TempUnschedulableUntil)
	require.Empty(t, candidate.TempUnschedulableReason)
	require.False(t, gateway.isOpenAIResultRuntimeBlocked(&OpenAIResultSource{Selected: candidate, Credential: candidate}, candidate))
	require.False(t, gateway.isOpenAIAccountRuntimeBlocked(candidate))
}

type deviceThresholdRuntimeBlocker struct {
	*OpenAIGatewayService
	entered chan struct{}
}

func (b *deviceThresholdRuntimeBlocker) BlockOpenAIResultScheduling(source *OpenAIResultSource, account *Account, until time.Time, reason string, authentication bool) {
	close(b.entered)
	b.OpenAIGatewayService.BlockOpenAIResultScheduling(source, account, until, reason, authentication)
}

func TestDeviceThresholdExpiryWhileWaitingForRuntimeMutexDoesNotBlock(t *testing.T) {
	candidate := deviceThresholdSource().Selected
	candidate.Credentials[accountSchedulingThresholdCredentialKey] = 80
	until := time.Now().Add(1500 * time.Millisecond)
	committed := snapshotOAuthRefreshAccount(candidate)
	committed.TempUnschedulableUntil = &until
	source := &OpenAIResultSource{Selected: committed, Credential: committed}
	limiter := NewRateLimitService(&deviceThresholdRepository{source: source}, nil, &config.Config{}, nil, nil)
	limiter.SetSettingService(NewSettingService(nil, &config.Config{}))
	gateway := &OpenAIGatewayService{}
	blocker := &deviceThresholdRuntimeBlocker{OpenAIGatewayService: gateway, entered: make(chan struct{})}
	limiter.SetAccountRuntimeBlocker(blocker)
	mu := gateway.openAIAccountRuntimeBlockLock(candidate.ID)
	mu.Lock()
	locked := true
	defer func() {
		if locked {
			mu.Unlock()
		}
	}()
	completed := make(chan bool, 1)
	go func() { completed <- limiter.ApplyAccountSchedulingThreshold(context.Background(), candidate) }()
	select {
	case <-blocker.entered:
	case <-time.After(time.Second):
		t.Fatal("threshold did not reach the runtime blocker")
	}
	require.True(t, until.After(time.Now()), "the runtime call must arrive before the threshold expires")
	timer := time.NewTimer(time.Until(until))
	<-timer.C
	mu.Unlock()
	locked = false
	select {
	case filtered := <-completed:
		require.True(t, filtered)
	case <-time.After(time.Second):
		t.Fatal("threshold did not finish after releasing the runtime mutex")
	}
	require.False(t, gateway.isOpenAIResultRuntimeBlocked(source, committed), "an expired threshold must not become a runtime error bridge cooldown")
	require.False(t, gateway.isOpenAIAccountRuntimeBlocked(committed))
}

func TestOpenAIOrdinaryErrorRuntimeKeepsTwoMinuteBridge(t *testing.T) {
	for _, category := range []string{"result", "refresh", "workspace"} {
		t.Run(category, func(t *testing.T) {
			source := deviceThresholdSource()
			gateway := &OpenAIGatewayService{}
			switch category {
			case "result":
				gateway.BlockOpenAIResultScheduling(source, source.Selected, time.Time{}, "auth_error", false)
			case "refresh":
				gateway.BlockOpenAIRefreshScheduling(source.Credential, time.Time{}, "missing_refresh_token")
			case "workspace":
				gateway.BlockOpenAITeamTargetScheduling(source.Selected, time.Time{}, openAITeamLinkedErrorBlockReason)
			}
			require.True(t, gateway.isOpenAIResultRuntimeBlocked(source, source.Selected))
			observed := gateway.peekOpenAIResultSchedulingBlocks(source.Selected)
			require.Len(t, observed, 1)
			for _, entry := range observed {
				require.WithinDuration(t, time.Now().Add(2*time.Minute), entry.until, time.Second, "ordinary errors retain the existing two-minute bridge")
			}
		})
	}
}
