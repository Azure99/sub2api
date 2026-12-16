//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Record publication requests without implementing result matching or replacing
// the repository. Both methods are existing production runtime interfaces.
type thresholdRuntimePublications struct {
	accountIDs []int64
}

func (observations *thresholdRuntimePublications) BlockAccountScheduling(account *service.Account, _ time.Time, _ string) {
	observations.accountIDs = append(observations.accountIDs, account.ID)
}

func (observations *thresholdRuntimePublications) BlockOpenAIResultScheduling(_ *service.OpenAIResultSource, account *service.Account, _ time.Time, _ string, _ service.OpenAIResultMatchPolicy) {
	observations.accountIDs = append(observations.accountIDs, account.ID)
}

func (*thresholdRuntimePublications) ClearAccountSchedulingBlock(int64) {}

func TestOpenAILegacySchedulingThresholdPreservesNewDeviceObservation(t *testing.T) {
	ctx := context.Background()
	const thresholdPercent = 90
	const exhaustedPercent = 100.0
	const newDeviceUsedPercent = 10.0
	usageObservation := func(observedAt time.Time, usedPercent float64) map[string]any {
		updates := quotaObservationWindow(observedAt.Format(time.RFC3339Nano), usedPercent)
		updates["codex_5h_reset_at"] = observedAt.Add(30 * time.Minute).Format(time.RFC3339Nano)
		updates["codex_7d_reset_at"] = observedAt.Add(24 * time.Hour).Format(time.RFC3339Nano)
		return updates
	}

	for _, scenario := range []struct {
		name              string
		replaceWithDevice bool
	}{
		{name: "old off observation preserves the current device observation", replaceWithDevice: true},
		{name: "stable off exhausted observation still pauses"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			oldObservationTime := time.Now().UTC().Add(-time.Second)
			initialExtra := usageObservation(oldObservationTime, exhaustedPercent)
			initialExtra["codex_fingerprint_mode"] = "off"
			fixture := createQuotaObservationFixture(t, initialExtra)
			credentials := make(map[string]any, len(fixture.account.Credentials)+1)
			for key, value := range fixture.account.Credentials {
				credentials[key] = value
			}
			credentials["account_scheduling_threshold"] = thresholdPercent
			require.NoError(t, fixture.repository.UpdateCredentials(ctx, fixture.account.ID, credentials))
			oldSnapshot, err := fixture.repository.GetByID(ctx, fixture.account.ID)
			require.NoError(t, err)
			require.EqualValues(t, "off", oldSnapshot.GetCodexFingerprintMode())
			decision := service.EvaluateAccountSchedulingThreshold(oldSnapshot, nil, time.Now())
			require.True(t, decision.ShouldPause, "the retained snapshot must actually exceed the enabled threshold")
			require.Equal(t, thresholdPercent, decision.ThresholdPercent)
			require.Equal(t, exhaustedPercent, decision.UsedPercent)
			require.NotNil(t, decision.Until)
			require.Nil(t, oldSnapshot.TempUnschedulableUntil)

			if scenario.replaceWithDevice {
				response := putPartialCredentialAccount(t, fixture.repository, fixture.account.ID, map[string]any{
					"credentials_update_mode": service.AccountCredentialsConfiguration,
					"extra":                   map[string]any{"codex_fingerprint_mode": "device"},
				})
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				current, err := fixture.repository.GetByID(ctx, fixture.account.ID)
				require.NoError(t, err)
				require.EqualValues(t, "device", current.GetCodexFingerprintMode())
				newSource := &service.OpenAIResultSource{Selected: current, Credential: current}
				newObservationTime := time.Now().UTC()
				write, err := fixture.repository.UpdateOpenAIResultUsage(ctx, newSource, usageObservation(newObservationTime, newDeviceUsedPercent))
				require.NoError(t, err)
				require.True(t, write.Matched, "the current device's real result writer must accept its new observation")
				current, err = fixture.repository.GetByID(ctx, fixture.account.ID)
				require.NoError(t, err)
				require.EqualValues(t, newDeviceUsedPercent, current.Extra["codex_5h_used_percent"])
				require.EqualValues(t, newDeviceUsedPercent, current.Extra["codex_7d_used_percent"])
				require.Equal(t, newObservationTime.Format(time.RFC3339Nano), current.Extra["codex_usage_updated_at"])
				require.False(t, service.EvaluateAccountSchedulingThreshold(current, nil, time.Now()).ShouldPause)
				require.Nil(t, current.TempUnschedulableUntil)
			}
			require.EqualValues(t, "off", oldSnapshot.GetCodexFingerprintMode())
			require.EqualValues(t, exhaustedPercent, oldSnapshot.Extra["codex_7d_used_percent"])

			redisServer := miniredis.RunT(t)
			redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
			t.Cleanup(func() {
				require.NoError(t, redisClient.Close())
			})
			tempUnschedCache := NewTempUnschedCache(redisClient)
			configuration := &config.Config{}
			runtimePublications := &thresholdRuntimePublications{}
			rateLimits := service.NewRateLimitService(fixture.repository, nil, configuration, nil, tempUnschedCache)
			rateLimits.SetSettingService(service.NewSettingService(nil, configuration))
			rateLimits.SetAccountRuntimeBlocker(runtimePublications)

			// This is the service called by the scheduler's threshold filter;
			// no gateway handler or HTTP upstream is exercised in this test.
			blocked := rateLimits.ApplyAccountSchedulingThreshold(ctx, oldSnapshot)
			stored, err := fixture.repository.GetByID(ctx, fixture.account.ID)
			require.NoError(t, err)
			cachedState, err := tempUnschedCache.GetTempUnsched(ctx, fixture.account.ID)
			require.NoError(t, err)
			if scenario.replaceWithDevice {
				require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
				require.EqualValues(t, newDeviceUsedPercent, stored.Extra["codex_5h_used_percent"])
				require.EqualValues(t, newDeviceUsedPercent, stored.Extra["codex_7d_used_percent"])
				assert.Nil(t, stored.TempUnschedulableUntil, "the old off snapshot cannot pause the current low-usage device")
				assert.Empty(t, stored.TempUnschedulableReason)
				assert.Empty(t, runtimePublications.accountIDs, "the old observation cannot publish a runtime block")
				assert.Nil(t, cachedState, "the old observation cannot publish a row-only cache block")
				t.Logf("old snapshot threshold filtering returned blocked=%v; durable and published state must remain current", blocked)
			} else {
				require.True(t, blocked)
				require.EqualValues(t, "off", stored.GetCodexFingerprintMode())
				require.NotNil(t, stored.TempUnschedulableUntil)
				require.WithinDuration(t, *decision.Until, *stored.TempUnschedulableUntil, time.Microsecond)
				require.True(t, service.IsAccountSchedulingThresholdReason(stored.TempUnschedulableReason))
				var reason struct {
					ThresholdPercent int     `json:"threshold_percent"`
					UsedPercent      float64 `json:"used_percent"`
				}
				require.NoError(t, json.Unmarshal([]byte(stored.TempUnschedulableReason), &reason))
				require.Equal(t, thresholdPercent, reason.ThresholdPercent)
				require.Equal(t, exhaustedPercent, reason.UsedPercent)
				require.Equal(t, []int64{stored.ID}, runtimePublications.accountIDs)
				require.NotNil(t, cachedState)
				require.Equal(t, decision.Until.Unix(), cachedState.UntilUnix)
			}
		})
	}
}
