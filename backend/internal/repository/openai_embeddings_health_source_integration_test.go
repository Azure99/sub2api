//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAIEmbeddingsHandlerHealthBreakerPreservesNewDeviceAccount(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	settingsRepository := NewSettingRepository(client)
	settingsKey := service.SettingKeyOpenAIAPIKeyHealthBreakerSettings
	previousSettings, err := settingsRepository.GetValue(ctx, settingsKey)
	if err == nil {
		t.Cleanup(func() {
			require.NoError(t, settingsRepository.Set(ctx, settingsKey, previousSettings))
		})
	} else {
		require.ErrorIs(t, err, service.ErrSettingNotFound)
		t.Cleanup(func() {
			require.NoError(t, settingsRepository.Delete(ctx, settingsKey))
		})
	}
	breakerSettings := service.OpenAIAPIKeyHealthBreakerSettings{
		Enabled:          true,
		WindowMinutes:    1,
		FailureThreshold: 1,
		CooldownMinutes:  5,
	}
	encodedSettings, err := json.Marshal(breakerSettings)
	require.NoError(t, err)
	require.NoError(t, settingsRepository.Set(ctx, settingsKey, string(encodedSettings)))

	for _, scenario := range []struct {
		name              string
		replaceWithDevice bool
	}{
		{name: "late pool failure preserves the new device row", replaceWithDevice: true},
		{name: "stable legacy pool failure trips the health breaker"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			repository := newAccountRepositoryWithSQL(client, integrationDB, nil)
			user := mustCreateUser(t, client, &service.User{Balance: 100})
			t.Cleanup(func() {
				require.NoError(t, client.User.DeleteOneID(user.ID).Exec(ctx))
			})
			group := mustCreateGroup(t, client, &service.Group{
				Name:           "embeddings-health-" + uuid.NewString(),
				Platform:       service.PlatformOpenAI,
				RateMultiplier: 1,
			})
			t.Cleanup(func() {
				require.NoError(t, client.Group.DeleteOneID(group.ID).Exec(ctx))
			})
			apiKey := mustCreateApiKey(t, client, &service.APIKey{
				UserID:  user.ID,
				GroupID: &group.ID,
				Key:     "sk-embeddings-health-" + uuid.NewString(),
				User:    user,
				Group:   group,
			})
			t.Cleanup(func() {
				require.NoError(t, client.APIKey.DeleteOneID(apiKey.ID).Exec(ctx))
			})
			account := mustCreateAccount(t, client, &service.Account{
				Name:        "embeddings-pool-health-" + uuid.NewString(),
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeAPIKey,
				Concurrency: 1,
				Credentials: map[string]any{"api_key": "prior-pool-api-key", "pool_mode": true},
				Extra:       map[string]any{"codex_fingerprint_mode": "off"},
			})
			t.Cleanup(func() {
				require.NoError(t, client.Account.DeleteOneID(account.ID).Exec(ctx))
			})
			require.NoError(t, repository.BindGroups(ctx, account.ID, []int64{group.ID}))
			require.False(t, account.IsPoolModeRetryableStatus(http.StatusServiceUnavailable))

			redisServer := miniredis.RunT(t)
			redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
			t.Cleanup(func() {
				require.NoError(t, redisClient.Close())
			})
			concurrency := service.NewConcurrencyService(NewConcurrencyCache(redisClient, 15, 900))
			configuration := &config.Config{}
			userRepository := NewUserRepository(client, integrationDB)
			keyRepository := NewAPIKeyRepository(client, integrationDB)
			billing := service.NewBillingCacheService(
				NewBillingCache(redisClient), userRepository, nil, keyRepository, nil, nil, configuration, nil,
			)
			t.Cleanup(billing.Stop)
			tempUnschedCache := NewTempUnschedCache(redisClient)
			healthCache, ok := tempUnschedCache.(service.OpenAIAPIKeyHealthCache)
			require.True(t, ok)
			settings := service.NewSettingService(settingsRepository, configuration)
			rateLimits := service.NewRateLimitService(repository, nil, configuration, nil, tempUnschedCache)
			rateLimits.SetSettingService(settings)
			rateLimits.SetOpenAIAPIKeyHealthCache(healthCache)

			admin := adminhandler.NewAccountHandler(
				newAdminAccountWriteTestService(repository, client),
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)
			adminRouter := gin.New()
			adminRouter.PUT("/accounts/:id", admin.Update)
			const newError = "new device authorization has its own authentication error"
			const newCooldownReason = "new device authorization has its own cooldown"
			// Keep the device's own recovery shorter than the pool breaker's
			// five minutes: the old extend-only writer must not mask a stale write.
			const deviceRecoveryCooldown = time.Minute
			newCooldownUntil := time.Now().UTC().Truncate(time.Second).Add(deviceRecoveryCooldown)
			var persistedDeviceCredentials map[string]any
			var persistedDeviceExtra map[string]any
			var responseReturnedAt time.Time
			sendCount := 0
			upstream := &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
				sendCount++
				require.Equal(t, http.MethodPost, request.Method)
				require.Equal(t, "https://api.openai.com/v1/embeddings", request.URL.String())
				require.Equal(t, "Bearer prior-pool-api-key", request.Header.Get("Authorization"))
				requestBody, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				require.JSONEq(t, `{"model":"text-embedding-3-small","input":"local health breaker probe"}`, string(requestBody))
				if scenario.replaceWithDevice {
					payload := adminhandler.UpdateAccountRequest{
						Type: service.AccountTypeOAuth,
						Credentials: map[string]any{
							"access_token":       "new-device-access",
							"refresh_token":      "new-device-refresh",
							"chatgpt_account_id": "new-device-workspace",
							"chatgpt_user_id":    "new-device-owner",
						},
						Extra: map[string]any{"codex_fingerprint_mode": "device"},
					}
					var updateBody bytes.Buffer
					require.NoError(t, json.NewEncoder(&updateBody).Encode(payload))
					update := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/accounts/%d", account.ID), &updateBody)
					update.Header.Set("Content-Type", "application/json")
					updateResponse := httptest.NewRecorder()
					adminRouter.ServeHTTP(updateResponse, update)
					require.Equal(t, http.StatusOK, updateResponse.Code, updateResponse.Body.String())
					require.NoError(t, repository.SetError(ctx, account.ID, newError))
					require.NoError(t, repository.SetTempUnschedulable(ctx, account.ID, newCooldownUntil, newCooldownReason))
					current, err := repository.GetByID(ctx, account.ID)
					require.NoError(t, err)
					require.Equal(t, service.AccountTypeOAuth, current.Type)
					require.EqualValues(t, "device", current.GetCodexFingerprintMode())
					require.Equal(t, "new-device-access", current.GetOpenAIAccessToken())
					require.Equal(t, newError, current.ErrorMessage)
					require.NotNil(t, current.TempUnschedulableUntil)
					require.Equal(t, newCooldownUntil, *current.TempUnschedulableUntil)
					persistedDeviceCredentials = current.Credentials
					persistedDeviceExtra = current.Extra
				}
				responseReturnedAt = time.Now()
				// A generic 503 is eligible for the pool health breaker. It is
				// neither an access-state error nor a same-account retry status.
				return &http.Response{
					Request:    request,
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"upstream service failed","type":"server_error"}}`)),
				}, nil
			}}
			gateway := service.NewOpenAIGatewayService(
				repository,
				nil, // usage logs: the failed request must not enter usage submission
				nil, // usage billing
				userRepository,
				nil, // subscriptions
				nil, // user group rates
				nil, // gateway cache
				configuration,
				nil, // scheduler snapshots: read committed account rows
				concurrency,
				nil, // billing pricing
				rateLimits,
				billing,
				upstream,
				nil, // deferred work
				nil, // OAuth token provider: the actual request uses the pool API key
				nil, // Grok token provider
				nil, // pricing resolver
				nil, // channels
				nil, // balance notifications
				settings,
				nil, // platform quota
			)
			rateLimits.SetAccountRuntimeBlocker(gateway)
			keyService := service.NewAPIKeyService(keyRepository, userRepository, nil, nil, nil, nil, configuration)
			gatewayHandler := handler.NewOpenAIGatewayHandler(
				gateway, concurrency, billing, keyService, nil, nil, nil, nil, configuration,
			)
			router := gin.New()
			router.POST("/v1/embeddings", func(requestContext *gin.Context) {
				requestContext.Set(string(middleware.ContextKeyAPIKey), apiKey)
				requestContext.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{
					UserID:      user.ID,
					Concurrency: user.Concurrency,
				})
				gatewayHandler.Embeddings(requestContext)
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"local health breaker probe"}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			handlerFinishedAt := time.Now()
			require.Equal(t, 1, sendCount, "the handler must consume the real upstream failure without sending again")
			require.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), `"type":"upstream_error"`)
			require.Contains(t, response.Body.String(), "Upstream service temporarily unavailable")

			current, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.NotNil(t, current.TempUnschedulableUntil)
			if scenario.replaceWithDevice {
				require.Equal(t, service.AccountTypeOAuth, current.Type)
				require.EqualValues(t, "device", current.GetCodexFingerprintMode())
				require.Equal(t, persistedDeviceCredentials, current.Credentials)
				require.Equal(t, persistedDeviceExtra, current.Extra)
				require.Equal(t, service.StatusError, current.Status)
				require.Equal(t, newError, current.ErrorMessage)
				assert.Equal(t, newCooldownUntil, *current.TempUnschedulableUntil)
				assert.Equal(t, newCooldownReason, current.TempUnschedulableReason)
				cachedState, err := tempUnschedCache.GetTempUnsched(ctx, account.ID)
				require.NoError(t, err)
				assert.Nil(t, cachedState, "the superseded pool failure must not publish a device scheduling block")
			} else {
				require.Equal(t, service.AccountTypeAPIKey, current.Type)
				require.Equal(t, "prior-pool-api-key", current.GetOpenAIProtocolAPIKey())
				var breakerState service.TempUnschedState
				require.NoError(t, json.Unmarshal([]byte(current.TempUnschedulableReason), &breakerState))
				require.Equal(t, "openai_apikey_health_breaker", breakerState.MatchedKeyword)
				require.Equal(t, http.StatusServiceUnavailable, breakerState.StatusCode)
				require.EqualValues(t, 1, breakerState.TriggerCount)
				require.Equal(t, breakerSettings.FailureThreshold, breakerState.TriggerThreshold)
				require.Equal(t, breakerSettings.WindowMinutes, breakerState.TriggerWindowMinutes)
				cooldown := time.Duration(breakerSettings.CooldownMinutes) * time.Minute
				const postgresTimestampTolerance = time.Microsecond
				require.WithinRange(t, *current.TempUnschedulableUntil,
					responseReturnedAt.Add(cooldown-postgresTimestampTolerance),
					handlerFinishedAt.Add(cooldown+postgresTimestampTolerance))
				cachedState, err := tempUnschedCache.GetTempUnsched(ctx, account.ID)
				require.NoError(t, err)
				require.NotNil(t, cachedState)
				require.Equal(t, breakerState, *cachedState)
			}
			storedUser, err := userRepository.GetByID(ctx, user.ID)
			require.NoError(t, err)
			require.Equal(t, user.Balance, storedUser.Balance)
			storedKey, err := keyRepository.GetByID(ctx, apiKey.ID)
			require.NoError(t, err)
			require.Equal(t, apiKey.QuotaUsed, storedKey.QuotaUsed)
		})
	}
}
