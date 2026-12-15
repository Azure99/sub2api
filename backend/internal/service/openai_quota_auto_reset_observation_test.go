package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type autoResetObservationRepository struct {
	*quotaSourceWriteRepository
	afterResetting  func()
	afterUsageWrite func(map[string]any)
}

func (r *autoResetObservationRepository) UpdateOpenAIResultUsage(ctx context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	result, err := r.quotaSourceWriteRepository.UpdateOpenAIResultUsage(ctx, source, updates)
	if err != nil {
		return result, err
	}
	if _, hasObservation := updates["codex_usage_updated_at"]; hasObservation && r.afterUsageWrite != nil {
		r.afterUsageWrite(updates)
	}
	state, hasState := updates[OpenAIAutoResetCreditStateExtraKey].(*OpenAIAutoResetCreditState)
	if err == nil && hasState && state.Status == OpenAIAutoResetStatusResetting && r.afterResetting != nil {
		r.afterResetting()
	}
	return result, err
}

func TestOpenAIAutoResetUsesCurrentObservationBeforeConsuming(t *testing.T) {
	for _, scenario := range []struct {
		name                     string
		replaceWhileReadingCard  bool
		replaceAfterResetting    bool
		onlySevenDayWindow       bool
		noWindows                bool
		waitUntilWindowReset     bool
		expectedConsumeCalls     int32
		retainEqualObservation   bool
		lowerEqualObservation    bool
		lowerEqualAfterResetting bool
	}{
		{
			name:                    "newer window committed during card detail request",
			replaceWhileReadingCard: true,
		},
		{
			name:                  "newer window committed after resetting state",
			replaceAfterResetting: true,
		},
		{
			name:               "missing five hour window cannot use old five hour threshold",
			onlySevenDayWindow: true,
		},
		{
			name:      "missing rate limit cannot use old windows",
			noWindows: true,
		},
		{
			name:                 "window resets while card details are pending",
			waitUntilWindowReset: true,
		},
		{
			name:                   "equal observation retained a different window before first reread",
			retainEqualObservation: true,
			lowerEqualObservation:  true,
		},
		{
			name:                     "equal observation retained a different window before second reread",
			retainEqualObservation:   true,
			lowerEqualAfterResetting: true,
		},
		{
			name:                   "equal observation with the same windows permits one consumption",
			retainEqualObservation: true,
			expectedConsumeCalls:   1,
		},
		{
			name:                 "current complete window permits one consumption",
			expectedConsumeCalls: 1,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			now := time.Now().UTC()
			resetAt := now.Add(time.Hour).Truncate(time.Second)
			resetAfterSeconds := int64(time.Hour / time.Second)
			if scenario.waitUntilWindowReset {
				resetAt = now.Truncate(time.Second).Add(2 * time.Second)
				resetAfterSeconds = 2
			}
			account := quotaSourceTestAccount()
			account.Schedulable = true
			account.Extra[OpenAIAutoResetCreditEnabledExtraKey] = true
			account.Extra[OpenAIAutoResetCredit5hThresholdExtraKey] = 1.0
			account.Extra[OpenAIAutoResetCredit7dThresholdExtraKey] = 1.0
			account.Extra["codex_5h_used_percent"] = 100.0
			account.Extra["codex_7d_used_percent"] = 100.0
			account.Extra["codex_5h_reset_at"] = now.Add(time.Hour).Format(time.RFC3339)
			account.Extra["codex_7d_reset_at"] = now.Add(24 * time.Hour).Format(time.RFC3339)
			account.Extra["codex_usage_updated_at"] = now.Add(-time.Hour).Format(time.RFC3339Nano)
			repo := &autoResetObservationRepository{
				quotaSourceWriteRepository: &quotaSourceWriteRepository{
					stubQuotaAccountRepo: &stubQuotaAccountRepo{
						accounts: map[int64]*Account{account.ID: account},
					},
					writeResult: OpenAIResultWrite{Matched: true},
				},
			}
			commitNewWindow := func() {
				current := *account
				current.Extra = cloneOpenAIAutoResetExtra(account.Extra)
				current.Extra["codex_usage_updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
				current.Extra["codex_5h_used_percent"] = 0.0
				current.Extra["codex_7d_used_percent"] = 0.0
				current.Extra["codex_5h_reset_at"] = now.Add(5 * time.Hour).Format(time.RFC3339)
				repo.accounts[account.ID] = &current
			}
			if scenario.replaceAfterResetting {
				repo.afterResetting = commitNewWindow
			}
			if scenario.retainEqualObservation {
				repo.afterUsageWrite = func(updates map[string]any) {
					current := *repo.accounts[account.ID]
					current.Extra = cloneOpenAIAutoResetExtra(current.Extra)
					for key, value := range updates {
						current.Extra[key] = value
					}
					if scenario.lowerEqualObservation {
						current.Extra["codex_primary_used_percent"] = 0.0
						current.Extra["codex_secondary_used_percent"] = 0.0
						current.Extra["codex_5h_used_percent"] = 0.0
						current.Extra["codex_7d_used_percent"] = 0.0
					}
					repo.accounts[account.ID] = &current
				}
			}
			if scenario.lowerEqualAfterResetting {
				repo.afterResetting = func() {
					current := *repo.accounts[account.ID]
					current.Extra = cloneOpenAIAutoResetExtra(current.Extra)
					current.Extra["codex_primary_used_percent"] = 0.0
					current.Extra["codex_secondary_used_percent"] = 0.0
					current.Extra["codex_5h_used_percent"] = 0.0
					current.Extra["codex_7d_used_percent"] = 0.0
					repo.accounts[account.ID] = &current
				}
			}
			rateLimit := &OpenAIRateLimit{
				PrimaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        100,
					LimitWindowSeconds: 5 * 60 * 60,
					ResetAfterSeconds:  resetAfterSeconds,
					ResetAt:            resetAt.Unix(),
				},
				SecondaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        20,
					LimitWindowSeconds: 7 * 24 * 60 * 60,
					ResetAfterSeconds:  86400,
					ResetAt:            now.Add(24 * time.Hour).Unix(),
				},
			}
			if scenario.onlySevenDayWindow {
				rateLimit.PrimaryWindow = nil
			}
			if scenario.noWindows {
				rateLimit = nil
			}
			cardRequestEntered := make(chan struct{})
			releaseCardRequest := make(chan struct{})
			var releaseOnce sync.Once
			releaseCards := func() { releaseOnce.Do(func() { close(releaseCardRequest) }) }
			var usageCalls, cardCalls, consumeCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				response.Header().Set("Content-Type", "application/json")
				switch request.URL.Path {
				case "/backend-api/wham/usage":
					usageCalls.Add(1)
					_ = json.NewEncoder(response).Encode(OpenAIQuotaUsage{
						RateLimit: rateLimit,
						RateLimitResetCredits: &OpenAIRateLimitResetCredits{
							AvailableCount: 1,
						},
					})
				case manualResetCreditsPath:
					cardCalls.Add(1)
					close(cardRequestEntered)
					select {
					case <-releaseCardRequest:
					case <-request.Context().Done():
						return
					}
					_ = json.NewEncoder(response).Encode(map[string]any{
						"available_count": 1,
						"credits": []map[string]any{
							{
								"id":         "observation-credit",
								"expires_at": now.Add(48 * time.Hour).Format(time.RFC3339),
							},
						},
					})
				case manualResetConsumePath:
					consumeCalls.Add(1)
					_ = json.NewEncoder(response).Encode(OpenAIQuotaResetResult{
						Code:         "no_credit",
						WindowsReset: 0,
					})
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(upstream.Close)
			t.Cleanup(releaseCards)
			tokenCache := &stubQuotaTokenCache{
				tokens: map[string]string{OpenAITokenCacheKey(account): account.GetOpenAIAccessToken()},
			}
			quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokenCache, nil), newQuotaRedirectingFactory(upstream), nil)
			idempotencyConfig := DefaultIdempotencyConfig()
			idempotencyConfig.ObserveOnly = false
			coordinator := NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), idempotencyConfig)
			consumer := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{}, coordinator, nil, nil, nil)
			completed := make(chan error, 1)
			go func() { completed <- consumer.evaluateAccount(ctx, account.ID) }()
			select {
			case <-cardRequestEntered:
			case <-ctx.Done():
				t.Fatal("actual quota consumer did not reach the card detail HTTP request")
			}
			if scenario.replaceWhileReadingCard {
				commitNewWindow()
			}
			if scenario.waitUntilWindowReset {
				time.Sleep(time.Until(resetAt) + 50*time.Millisecond)
			}
			releaseCards()
			select {
			case err := <-completed:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("automatic reset did not finish after releasing card details")
			}
			require.Equal(t, int32(1), usageCalls.Load())
			require.Equal(t, int32(1), cardCalls.Load())
			require.Equal(t, scenario.expectedConsumeCalls, consumeCalls.Load())
		})
	}
}
