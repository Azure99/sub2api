//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type recoveryHTTPFailure struct {
	status  int
	message string
}

type recoveryCredentialUpdate struct {
	accessToken       string
	refreshToken      string
	userID            string
	enablePassthrough bool
	fingerprintMode   string
}

type recoveryUpstreamRequest struct {
	AccountID     int64
	Authorization string
}

type recoveryHandlerUpstream struct {
	t              *testing.T
	repository     *grokCredentialHandlerRepo
	failures       []recoveryHTTPFailure
	afterResponses map[int]recoveryCredentialUpdate
	requests       []recoveryUpstreamRequest
}

func (upstream *recoveryHandlerUpstream) Do(request *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	upstream.requests = append(upstream.requests, recoveryUpstreamRequest{
		AccountID:     accountID,
		Authorization: request.Header.Get("Authorization"),
	})
	responseNumber := len(upstream.requests)
	require.LessOrEqual(upstream.t, responseNumber, len(upstream.failures), "unexpected extra business request")
	if update, present := upstream.afterResponses[responseNumber]; present {
		upstream.repository.mu.Lock()
		for index := range upstream.repository.accounts {
			account := &upstream.repository.accounts[index]
			if account.ID != accountID {
				continue
			}
			if update.accessToken != "" {
				account.Credentials["access_token"] = update.accessToken
				account.Credentials["refresh_token"] = update.refreshToken
			}
			if update.userID != "" {
				account.Credentials["chatgpt_user_id"] = update.userID
			}
			if update.enablePassthrough {
				account.Extra = maps.Clone(account.Extra)
				account.Extra["openai_passthrough"] = true
			}
			if update.fingerprintMode != "" {
				account.Extra = maps.Clone(account.Extra)
				account.Extra["codex_fingerprint_mode"] = update.fingerprintMode
			}
		}
		upstream.repository.mu.Unlock()
	}
	failure := upstream.failures[responseNumber-1]
	if failure.status == http.StatusOK {
		terminal := map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id":     "resp_recovered",
				"status": "completed",
				"output": []any{},
				"usage": map[string]any{
					"input_tokens":  1,
					"output_tokens": 1,
				},
			},
		}
		frame, err := json.Marshal(terminal)
		require.NoError(upstream.t, err)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			Body: io.NopCloser(strings.NewReader("data: " + string(frame) + "\n\n")),
		}, nil
	}
	payload := map[string]any{
		"error": map[string]any{
			"type":    "server_error",
			"message": failure.message,
		},
	}
	body, err := json.Marshal(payload)
	require.NoError(upstream.t, err)
	return &http.Response{
		StatusCode: failure.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(body))),
	}, nil
}

func (upstream *recoveryHandlerUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxyURL, accountID, concurrency)
}

func TestDeviceHTTPRecoveryHandlerKeepsTimeoutBudgetAcrossCapacityAndRotation(t *testing.T) {
	const firstRowID = int64(1)
	const secondRowID = int64(2)
	const firstResponse = 1
	const secondResponse = 2
	firstTimeout := recoveryHTTPFailure{
		status:  http.StatusRequestTimeout,
		message: "initial request timeout",
	}
	for _, scenario := range []struct {
		name           string
		failures       []recoveryHTTPFailure
		afterResponses map[int]recoveryCredentialUpdate
		requests       []recoveryUpstreamRequest
	}{
		{
			name: "timeout capacity timeout survives two confirmed-owner rotations",
			failures: []recoveryHTTPFailure{
				firstTimeout,
				{
					status:  http.StatusServiceUnavailable,
					message: "Model is overloaded",
				},
				{
					status:  http.StatusRequestTimeout,
					message: "request timeout after capacity",
				},
			},
			afterResponses: map[int]recoveryCredentialUpdate{
				firstResponse: {
					accessToken:  "owner-A-access-2",
					refreshToken: "owner-A-refresh-2",
				},
				secondResponse: {
					accessToken:  "owner-A-access-3",
					refreshToken: "owner-A-refresh-3",
				},
			},
			requests: []recoveryUpstreamRequest{
				{
					AccountID:     firstRowID,
					Authorization: "Bearer owner-A-access-1",
				},
				{
					AccountID:     firstRowID,
					Authorization: "Bearer owner-A-access-2",
				},
				{
					AccountID:     firstRowID,
					Authorization: "Bearer owner-A-access-3",
				},
			},
		},
		{
			name:     "observed owner replacement ends timeout target before sending",
			failures: []recoveryHTTPFailure{firstTimeout},
			afterResponses: map[int]recoveryCredentialUpdate{
				firstResponse: {userID: "replacement-owner"},
			},
			requests: []recoveryUpstreamRequest{{
				AccountID:     firstRowID,
				Authorization: "Bearer owner-A-access-1",
			}},
		},
		{
			name:     "target entering passthrough ends before the early sender",
			failures: []recoveryHTTPFailure{firstTimeout},
			afterResponses: map[int]recoveryCredentialUpdate{
				firstResponse: {enablePassthrough: true},
			},
			requests: []recoveryUpstreamRequest{{
				AccountID:     firstRowID,
				Authorization: "Bearer owner-A-access-1",
			}},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			first := service.Account{
				ID:          firstRowID,
				Name:        "first device row",
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Priority:    0,
				Credentials: map[string]any{
					"access_token":       "owner-A-access-1",
					"refresh_token":      "owner-A-refresh-1",
					"chatgpt_account_id": "workspace-A",
					"chatgpt_user_id":    "owner-A",
				},
				Extra: map[string]any{"codex_fingerprint_mode": "device"},
			}
			second := first
			second.ID = secondRowID
			second.Name = "healthy alternative device row"
			second.Priority = 1
			second.Credentials = map[string]any{
				"access_token":       "owner-B-access",
				"refresh_token":      "owner-B-refresh",
				"chatgpt_account_id": "workspace-B",
				"chatgpt_user_id":    "owner-B",
			}
			upstream := &recoveryHandlerUpstream{
				t:              t,
				failures:       scenario.failures,
				afterResponses: scenario.afterResponses,
			}
			handler, repository := newSolToolsFailoverHandler(t, []service.Account{first, second}, upstream)
			upstream.repository = repository
			body := `{
        "model": "gpt-5.4",
        "stream": false,
        "input": "hello"
      }`
			requestContext, recorder := newAstraProFailoverContext(t, body)
			handler.Responses(requestContext)
			require.Equal(t, scenario.requests, upstream.requests)
			require.Equal(t, http.StatusBadGateway, recorder.Code)
			status, present := requestContext.Get(service.OpsUpstreamStatusCodeKey)
			require.True(t, present)
			require.Equal(t, http.StatusRequestTimeout, status)
			require.Zero(t, handler.gatewayService.SnapshotOpenAIAccountSchedulerMetrics().AccountSwitchTotal)
			require.Empty(t, repository.errorIDs())
			require.Empty(t, repository.rateLimitedAccountIDs())
		})
	}
}

func TestDeviceHTTPRecoveryAlternatingErrorsKeepIndependentBudgets(t *testing.T) {
	const accountID = int64(177)
	account := &service.Account{
		ID:       accountID,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Extra:    map[string]any{"codex_fingerprint_mode": "device"},
	}
	var recovery openAIHTTPRecovery
	recovery.Attempt.FirstAccountID = accountID
	capacity := &service.UpstreamFailoverError{
		StatusCode:             http.StatusServiceUnavailable,
		DeviceHTTPCapacity:     true,
		RetryableOnSameAccount: true,
	}
	timeout := &service.UpstreamFailoverError{
		StatusCode:               http.StatusRequestTimeout,
		DeviceHTTPRequestTimeout: true,
		RetryableOnSameAccount:   true,
	}
	for _, expected := range []struct {
		failure *service.UpstreamFailoverError
		delay   time.Duration
	}{
		{
			failure: capacity,
			delay:   2 * time.Second,
		},
		{
			failure: capacity,
			delay:   4 * time.Second,
		},
		{
			failure: timeout,
			delay:   500 * time.Millisecond,
		},
		{
			failure: capacity,
			delay:   8 * time.Second,
		},
		{
			failure: capacity,
			delay:   16 * time.Second,
		},
	} {
		action, delay := recovery.planAndConsumeRetry(account, expected.failure)
		require.Equal(t, openAIHTTPRecoveryRetry, action)
		require.Equal(t, expected.delay, delay)
	}
	action, _ := recovery.planAndConsumeRetry(account, capacity)
	require.Equal(t, openAIHTTPRecoveryFailover, action)
	action, _ = recovery.planAndConsumeRetry(account, timeout)
	require.Equal(t, openAIHTTPRecoveryStop, action)
}

func TestDeviceHTTPRecoveryChatUnavailableTargetCountsOneAccountSwitch(t *testing.T) {
	service.EnableOpenAIAdvancedSchedulerStickyWeightedForTest(t)
	const firstRowID = int64(1)
	const secondRowID = int64(2)
	const firstResponse = 1
	first := service.Account{
		ID:          firstRowID,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "owner-A-access",
			"refresh_token":      "owner-A-refresh",
			"chatgpt_account_id": "workspace-A",
			"chatgpt_user_id":    "owner-A",
		},
		Extra: map[string]any{"codex_fingerprint_mode": "device"},
	}
	second := first
	second.ID = secondRowID
	second.Priority = 1
	second.Credentials = map[string]any{
		"access_token":       "owner-B-access",
		"refresh_token":      "owner-B-refresh",
		"chatgpt_account_id": "workspace-B",
		"chatgpt_user_id":    "owner-B",
	}
	upstream := &recoveryHandlerUpstream{
		t: t,
		failures: []recoveryHTTPFailure{
			{
				status:  http.StatusServiceUnavailable,
				message: "Model is overloaded",
			},
			{status: http.StatusOK},
		},
		afterResponses: map[int]recoveryCredentialUpdate{
			firstResponse: {fingerprintMode: "off"},
		},
	}
	handler, repository := newSolToolsFailoverHandler(t, []service.Account{first, second}, upstream)
	upstream.repository = repository
	const bestCandidateOnly = 1
	handler.cfg.Gateway.OpenAIWS.LBTopK = bestCandidateOnly
	handler.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 1
	body := `{
    "model": "gpt-5.4",
    "stream": false,
    "messages": [
      {
        "role": "user",
        "content": "hello"
      }
    ]
  }`
	requestContext, recorder := newAstraProFailoverContext(t, body)
	requestContext.Request.URL.Path = "/v1/chat/completions"
	handler.ChatCompletions(requestContext)
	require.Equal(t, http.StatusOK, recorder.Code)
	expectedAccountIDs := []int64{firstRowID, secondRowID}
	require.Len(t, upstream.requests, len(expectedAccountIDs))
	for index, expectedAccountID := range expectedAccountIDs {
		require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
	}
	require.Equal(t, int64(1), handler.gatewayService.SnapshotOpenAIAccountSchedulerMetrics().AccountSwitchTotal)
}

type recoveryWaitCounterFailureCache struct {
	fakeConcurrencyCache
	waitingCount int
	decrements   int
}

func (cache *recoveryWaitCounterFailureCache) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	return false, nil
}

func (cache *recoveryWaitCounterFailureCache) IncrementAccountWaitCount(context.Context, int64, int) (bool, error) {
	return false, errors.New("controlled Redis wait-counter script failure")
}

func (cache *recoveryWaitCounterFailureCache) DecrementAccountWaitCount(context.Context, int64) error {
	cache.decrements++
	cache.waitingCount--
	return nil
}

func TestDeviceHTTPRecoveryQueueCounterFailureStopsWithoutDecrementingOtherWaiters(t *testing.T) {
	const existingWaiters = 3
	const clientStream = false
	const accountID = int64(177)
	cache := &recoveryWaitCounterFailureCache{waitingCount: existingWaiters}
	concurrency := service.NewConcurrencyService(cache)
	handler := &OpenAIGatewayHandler{
		concurrencyHelper: NewConcurrencyHelper(concurrency, SSEPingFormatNone, 0),
	}
	requestContext, recorder := newAstraProFailoverContext(t, `{}`)
	streamStarted := false
	selection := &service.AccountSelectionResult{
		Account: &service.Account{ID: accountID},
		WaitPlan: &service.AccountWaitPlan{
			MaxConcurrency: 1,
			MaxWaiting:     existingWaiters + 1,
			Timeout:        time.Second,
		},
	}
	release, result := handler.acquireOpenAIAccountSlot(
		requestContext,
		nil,
		"",
		selection,
		clientStream,
		&streamStarted,
		zap.NewNop(),
		nil,
		openAISlotAdmissionHTTPRecovery,
	)
	require.Nil(t, release)
	require.Equal(t, openAISlotAcquireFailed, result)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Equal(t, existingWaiters, cache.waitingCount)
	require.Zero(t, cache.decrements)

	// The established ordinary admission contract still permits waiting when
	// Redis cannot maintain the advisory counter.
	canWait, err := concurrency.IncrementAccountWaitCount(context.Background(), accountID, existingWaiters+1)
	require.NoError(t, err)
	require.True(t, canWait)
	require.Equal(t, existingWaiters, cache.waitingCount)
}

func TestDeviceHTTPRecoveryGenericEndpointsKeepTimeoutOnItsActualAccount(t *testing.T) {
	const firstRowID = int64(1)
	const secondRowID = int64(2)
	for _, endpoint := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "responses",
			path: "/v1/responses",
			body: `{
        "model": "gpt-5.4",
        "stream": false,
        "input": "hello"
      }`,
		},
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: `{
        "model": "gpt-5.4",
        "stream": false,
        "messages": [
          {
            "role": "user",
            "content": "hello"
          }
        ]
      }`,
		},
		{
			name: "messages",
			path: "/v1/messages",
			body: `{
        "model": "gpt-5.4",
        "stream": false,
        "max_tokens": 64,
        "messages": [
          {
            "role": "user",
            "content": "hello"
          }
        ]
      }`,
		},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			first := &service.Account{
				ID:          firstRowID,
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Credentials: map[string]any{
					"access_token":       "owner-A-access",
					"refresh_token":      "owner-A-refresh",
					"chatgpt_account_id": "workspace-A",
					"chatgpt_user_id":    "owner-A",
				},
				Extra: map[string]any{"codex_fingerprint_mode": "device"},
			}
			second := *first
			second.ID = secondRowID
			second.Priority = 1
			second.Credentials = map[string]any{
				"access_token":       "owner-B-access",
				"refresh_token":      "owner-B-refresh",
				"chatgpt_account_id": "workspace-B",
				"chatgpt_user_id":    "owner-B",
			}
			harness := newCompositePoolMessagesHarness(t, []*service.Account{first, &second})
			harness.group.AllowMessagesDispatch = true
			upstream := &recoveryHandlerUpstream{
				t: t,
				failures: []recoveryHTTPFailure{
					{
						status:  http.StatusRequestTimeout,
						message: "initial timeout",
					},
					{
						status:  http.StatusRequestTimeout,
						message: "second timeout",
					},
				},
			}
			openAIHandler, repository := newSolToolsFailoverHandler(t, []service.Account{*first, second}, upstream)
			upstream.repository = repository
			harness.handler.openAIHandler = openAIHandler
			harness.handler.openAIGatewayService = openAIHandler.gatewayService
			requestContext, recorder := harness.newRequest(t, endpoint.path, endpoint.body, service.PlatformAnthropic, service.PlatformOpenAI)
			switch endpoint.path {
			case "/v1/responses":
				harness.handler.Responses(requestContext)
			case "/v1/chat/completions":
				harness.handler.ChatCompletions(requestContext)
			case "/v1/messages":
				harness.handler.Messages(requestContext)
			}
			expectedAccountIDs := []int64{firstRowID, firstRowID}
			require.Len(t, upstream.requests, len(expectedAccountIDs))
			for index, expectedAccountID := range expectedAccountIDs {
				require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
			}
			expectedStatus := http.StatusRequestTimeout
			if endpoint.path == "/v1/messages" {
				expectedStatus = http.StatusBadGateway
			}
			require.Equal(t, expectedStatus, recorder.Code)
			if endpoint.path == "/v1/messages" {
				upstreamStatus, present := requestContext.Get(service.OpsUpstreamStatusCodeKey)
				require.True(t, present)
				require.Equal(t, http.StatusRequestTimeout, upstreamStatus)
			}
			require.Empty(t, harness.gwUpstream.snapshot())
			require.Empty(t, repository.errorIDs())
			require.Zero(t, openAIHandler.gatewayService.SnapshotOpenAIAccountSchedulerMetrics().AccountSwitchTotal)
		})
	}
}

func TestDeviceHTTPRecoveryGrokFollowupCannotReachThirdAccount(t *testing.T) {
	service.EnableOpenAIAdvancedSchedulerStickyWeightedForTest(t)
	const grokID = int64(1)
	const deviceID = int64(2)
	const thirdID = int64(3)
	const firstDeviceResponse = 2
	for _, scenario := range []struct {
		name              string
		targetUnavailable bool
		expectedIDs       []int64
	}{
		{
			name:        "capacity budget exhausted",
			expectedIDs: []int64{grokID, deviceID, deviceID, deviceID, deviceID},
		},
		{
			name:              "capacity target becomes unavailable",
			targetUnavailable: true,
			expectedIDs:       []int64{grokID, deviceID},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			grok := service.Account{
				ID:          grokID,
				Platform:    service.PlatformGrok,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Credentials: map[string]any{
					"access_token":  "grok-access-token",
					"refresh_token": "grok-refresh-token",
					"expires_at":    time.Now().Add(2 * time.Hour).Format(time.RFC3339),
					"model_mapping": map[string]any{
						"gpt-5.4": "grok-4.5",
					},
				},
			}
			device := service.Account{
				ID:          deviceID,
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Priority:    1,
				Credentials: map[string]any{
					"access_token":       "owner-B-access",
					"refresh_token":      "owner-B-refresh",
					"chatgpt_account_id": "workspace-B",
					"chatgpt_user_id":    "owner-B",
				},
				Extra: map[string]any{"codex_fingerprint_mode": "device"},
			}
			third := device
			third.ID = thirdID
			third.Priority = 2
			third.Credentials = maps.Clone(device.Credentials)
			third.Credentials["chatgpt_user_id"] = "owner-C"
			upstream := &recoveryHandlerUpstream{
				t: t,
				failures: []recoveryHTTPFailure{
					{
						status:  http.StatusTooManyRequests,
						message: "rate limited",
					},
					{
						status:  http.StatusServiceUnavailable,
						message: "Model is overloaded",
					},
				},
			}
			if scenario.targetUnavailable {
				upstream.afterResponses = map[int]recoveryCredentialUpdate{
					firstDeviceResponse: {fingerprintMode: "off"},
				}
			} else {
				for extraAttempt := 0; extraAttempt < 3; extraAttempt++ {
					upstream.failures = append(upstream.failures, recoveryHTTPFailure{
						status:  http.StatusServiceUnavailable,
						message: "Model is overloaded",
					})
				}
			}
			repository := &grokCredentialHandlerRepo{
				accounts: []service.Account{grok, device, third},
			}
			upstream.repository = repository
			cfg := &config.Config{RunMode: config.RunModeSimple}
			const bestCandidateOnly = 1
			cfg.Gateway.OpenAIWS.LBTopK = bestCandidateOnly
			cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 1
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			grokProvider := service.NewGrokTokenProvider(repository, nil)
			gateway := service.NewOpenAIGatewayService(
				repository, nil, nil, nil, nil, nil, nil, cfg,
				nil, nil, service.NewBillingService(cfg, nil), nil, billing,
				upstream, nil, nil, grokProvider, nil, nil, nil, nil, nil,
			)
			handler := NewOpenAIGatewayHandler(
				gateway, service.NewConcurrencyService(&fakeConcurrencyCache{}), billing,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
				nil, nil, nil, nil, cfg,
			)
			harness := newCompositePoolMessagesHarness(t, []*service.Account{&grok, &device, &third})
			body := `{
			  "model": "gpt-5.4",
			  "stream": false,
			  "input": "hello"
			}`
			requestContext, recorder := harness.newRequest(t, "/v1/responses", body, service.PlatformGrok, service.PlatformOpenAI)
			handler.Responses(requestContext)
			require.NotEmpty(t, upstream.requests, recorder.Body.String())
			expectedAccountIDs := scenario.expectedIDs
			require.Len(t, upstream.requests, len(expectedAccountIDs))
			for index, expectedAccountID := range expectedAccountIDs {
				require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
			}
			require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		})
	}
}

func TestDeviceHTTPRecoveryGenericFirstBusinessSendDeterminesCapacityBudget(t *testing.T) {
	const anthropicID = int64(1)
	const deviceID = int64(2)
	const groupID = int64(41011)
	anthropic := poolAnthropicAccount(anthropicID, groupID, 0)
	device := &service.Account{
		ID:          deviceID,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Priority:    1,
		Credentials: map[string]any{
			"access_token":       "owner-B-access",
			"refresh_token":      "owner-B-refresh",
			"chatgpt_account_id": "workspace-B",
			"chatgpt_user_id":    "owner-B",
			"model_mapping": map[string]any{
				"my-model": "gpt-5.4",
			},
		},
		Extra: map[string]any{"codex_fingerprint_mode": "device"},
	}
	harness := newCompositePoolMessagesHarness(t, []*service.Account{anthropic, device})
	harness.handler.maxAccountSwitches = 1
	harness.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header: http.Header{
				"Content-Type": []string{"application/json"},
			},
			Body: io.NopCloser(strings.NewReader(`{"error":{"message":"credentials rejected"}}`)),
		}
	}
	upstream := &recoveryHandlerUpstream{t: t}
	const laterRowAttempts = 4
	for attempt := 0; attempt < laterRowAttempts; attempt++ {
		upstream.failures = append(upstream.failures, recoveryHTTPFailure{
			status:  http.StatusServiceUnavailable,
			message: "Model is overloaded",
		})
	}
	openAIHandler, repository := newSolToolsFailoverHandler(t, []service.Account{*anthropic, *device}, upstream)
	upstream.repository = repository
	harness.handler.openAIHandler = openAIHandler
	harness.handler.openAIGatewayService = openAIHandler.gatewayService
	requestContext, recorder := harness.newRequest(t, "/v1/responses", poolResponsesBody(), service.PlatformAnthropic, service.PlatformOpenAI)
	harness.handler.Responses(requestContext)
	require.Len(t, harness.gwUpstream.snapshot(), 1)
	expectedAccountIDs := []int64{deviceID, deviceID, deviceID, deviceID}
	require.Len(t, upstream.requests, len(expectedAccountIDs))
	for index, expectedAccountID := range expectedAccountIDs {
		require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
	}
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
}

func TestDeviceHTTPRecoveryGenericCompatibleFamilyKeepsItsAutomationOutput(t *testing.T) {
	const accountID = int64(42151)
	const groupID = int64(41011)
	const highestPriority = 0
	account := poolKimiResponsesAccount(accountID, groupID, highestPriority)
	harness := newCompositePoolMessagesHarness(t, []*service.Account{account})
	harness.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return openAIResponsesOKResponse("my-model", 13, 8)
	}
	automationOutput := codexAutomationBootstrap("wiki", "never", automationBootstrapPrompt)
	item := map[string]any{
		"type":      "function_call_output",
		"namespace": "codex_app",
		"name":      "automation_update",
		"output":    automationOutput,
	}
	requestBody := map[string]any{
		"model":  "my-model",
		"stream": false,
		"input":  []any{item},
	}
	body, err := json.Marshal(requestBody)
	require.NoError(t, err)
	requestContext, recorder := harness.newRequest(t, "/v1/responses", string(body), service.PlatformAnthropic, service.PlatformKimi)
	harness.handler.Responses(requestContext)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	calls := harness.openAIUpstream.snapshot()
	require.Len(t, calls, 1)
	var forwarded struct {
		Input []map[string]any `json:"input"`
	}
	require.NoError(t, json.Unmarshal(calls[0].Body, &forwarded))
	require.Equal(t, []map[string]any{item}, forwarded.Input)
	require.Empty(t, harness.gwUpstream.snapshot())
}

func TestDeviceHTTPRecoveryGenericEmptyPoolCannotRestartEndedCapacity(t *testing.T) {
	const accountID = int64(177)
	device := &service.Account{
		ID:          accountID,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "owner-access",
			"refresh_token":      "owner-refresh",
			"chatgpt_account_id": "workspace",
			"chatgpt_user_id":    "owner",
		},
		Extra: map[string]any{"codex_fingerprint_mode": "device"},
	}
	harness := newCompositePoolMessagesHarness(t, []*service.Account{device})
	const onePermittedSwitch = 1
	harness.handler.maxAccountSwitches = onePermittedSwitch
	upstream := &recoveryHandlerUpstream{t: t}
	const firstRowTotalAttempts = 5
	for attempt := 0; attempt < firstRowTotalAttempts; attempt++ {
		upstream.failures = append(upstream.failures, recoveryHTTPFailure{
			status:  http.StatusServiceUnavailable,
			message: "Model is overloaded",
		})
	}
	openAIHandler, repository := newSolToolsFailoverHandler(t, []service.Account{*device}, upstream)
	upstream.repository = repository
	harness.handler.openAIHandler = openAIHandler
	harness.handler.openAIGatewayService = openAIHandler.gatewayService
	body := `{
	  "model": "gpt-5.4",
	  "stream": false,
	  "input": "hello"
	}`
	requestContext, recorder := harness.newRequest(t, "/v1/responses", body, service.PlatformAnthropic, service.PlatformOpenAI)
	harness.handler.Responses(requestContext)
	expectedAccountIDs := []int64{accountID, accountID, accountID, accountID, accountID}
	require.Len(t, upstream.requests, len(expectedAccountIDs))
	for index, expectedAccountID := range expectedAccountIDs {
		require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
	}
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Empty(t, harness.gwUpstream.snapshot())
}

func TestDeviceHTTPRecoveryGenericBackoffPreservesOrdinaryPlatformRetries(t *testing.T) {
	const endedDeviceID = int64(177)
	const ordinaryAccountID = int64(178)
	const permittedSwitches = 3
	for _, scenario := range []struct {
		name          string
		capacityEnded bool
		failedIDs     []int64
		wantExcluded  []int64
	}{
		{
			name:          "another platform backoff cannot restore a completed capacity phase",
			capacityEnded: true,
			failedIDs:     []int64{endedDeviceID, ordinaryAccountID},
			wantExcluded:  []int64{endedDeviceID},
		},
		{
			name:      "a prior capacity retry followed by an ordinary error keeps ordinary backoff",
			failedIDs: []int64{endedDeviceID},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			recovery := openAIHTTPRecovery{
				Counts: map[int64]openAIHTTPRecoveryCounts{
					endedDeviceID: {
						Capacity:           1,
						CapacityPhaseEnded: scenario.capacityEnded,
					},
				},
			}
			const hasBoundSession = false
			state := NewFailoverState(permittedSwitches, hasBoundSession)
			for _, accountID := range scenario.failedIDs {
				state.FailedAccountIDs[accountID] = struct{}{}
			}
			state.LastFailoverErr = &service.UpstreamFailoverError{StatusCode: http.StatusServiceUnavailable}
			action := recovery.handleGenericSelectionExhausted(context.Background(), state)
			require.Equal(t, FailoverContinue, action)
			require.Len(t, state.FailedAccountIDs, len(scenario.wantExcluded))
			for _, accountID := range scenario.wantExcluded {
				require.Contains(t, state.FailedAccountIDs, accountID)
			}
		})
	}
}

func TestDeviceHTTPRecoveryGenericMessagesKeepsStatusAndUsesActualWaitHintPolicy(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		device        bool
		capacity      bool
		wantRetryHint string
	}{
		{
			name:          "ordinary device quota rounds body milliseconds up",
			device:        true,
			wantRetryHint: "2",
		},
		{
			name:     "ordinary device capacity clears wait headers without changing generic status",
			device:   true,
			capacity: true,
		},
		{
			name:          "nondevice result retains its previous generic header behavior",
			wantRetryHint: "301",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := &service.Account{
				ID:       177,
				Platform: service.PlatformOpenAI,
				Type:     service.AccountTypeOAuth,
				Extra:    map[string]any{"codex_fingerprint_mode": "off"},
			}
			if scenario.device {
				account.Extra["codex_fingerprint_mode"] = "device"
			}
			failure := &service.UpstreamFailoverError{
				StatusCode: http.StatusTooManyRequests,
				ResponseBody: []byte(`{
				  "error": {
				    "code": "rate_limit_exceeded",
				    "headers": {
				      "retry-after-ms": "1500"
				    }
				  }
				}`),
				ResultSource: &service.OpenAIResultSource{
					Selected:   account,
					Credential: account,
				},
				DeviceHTTPCapacity: scenario.capacity,
			}
			requestContext, recorder := newAstraProFailoverContext(t, `{}`)
			requestContext.Request.URL.Path = "/v1/messages"
			requestContext.Header("Retry-After", "301")
			handler := &GatewayHandler{}
			const streamStarted = false
			handler.handleFailoverExhausted(requestContext, failure, account.Platform, streamStarted)
			require.Equal(t, http.StatusTooManyRequests, recorder.Code)
			require.Equal(t, scenario.wantRetryHint, recorder.Header().Get("Retry-After"))
			require.NotContains(t, recorder.Body.String(), "retry-after-ms")
			require.Contains(t, recorder.Body.String(), "rate_limit_error")
		})
	}
}

func TestDeviceHTTPRecoveryGenericAutomationUsesOnlyTheExistingStrictNativePredicate(t *testing.T) {
	const accountID = int64(177)
	for _, scenario := range []struct {
		name            string
		accountType     string
		fingerprintMode string
		userAgent       string
		originator      string
		wantNormalized  bool
	}{
		{
			name:            "strict native device Responses converts its bootstrap",
			accountType:     service.AccountTypeOAuth,
			fingerprintMode: "device",
			userAgent:       "codex_cli_rs/0.177.4",
			originator:      "codex_cli_rs",
			wantNormalized:  true,
		},
		{
			name:            "API key preserves generic automation output",
			accountType:     service.AccountTypeAPIKey,
			fingerprintMode: "device",
			userAgent:       "codex_cli_rs/0.177.4",
			originator:      "codex_cli_rs",
		},
		{
			name:            "off mode preserves generic automation output",
			accountType:     service.AccountTypeOAuth,
			fingerprintMode: "off",
			userAgent:       "codex_cli_rs/0.177.4",
			originator:      "codex_cli_rs",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := &service.Account{
				ID:          accountID,
				Platform:    service.PlatformOpenAI,
				Type:        scenario.accountType,
				Status:      service.StatusActive,
				Schedulable: true,
				Credentials: map[string]any{
					"access_token":       "owner-access",
					"refresh_token":      "owner-refresh",
					"chatgpt_account_id": "workspace",
					"chatgpt_user_id":    "owner",
					"api_key":            "api-key-test",
					"base_url":           "https://openai.example/v1",
					"api_protocol":       service.APIProtocolResponses,
				},
				Extra: map[string]any{"codex_fingerprint_mode": scenario.fingerprintMode},
			}
			harness := newCompositePoolMessagesHarness(t, []*service.Account{account})
			harness.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
				return openAIResponsesOKResponse("gpt-5.4", 1, 1)
			}
			automationOutput := codexAutomationBootstrap("wiki", "never", automationBootstrapPrompt)
			request := map[string]any{
				"model":  "gpt-5.4",
				"stream": false,
				"input": []any{
					map[string]any{
						"type":      "function_call_output",
						"namespace": "codex_app",
						"name":      "automation_update",
						"output":    automationOutput,
					},
				},
			}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			requestContext, recorder := harness.newRequest(t, "/v1/responses", string(body), service.PlatformAnthropic, service.PlatformOpenAI)
			requestContext.Request.Header.Set("User-Agent", scenario.userAgent)
			requestContext.Request.Header.Set("originator", scenario.originator)
			harness.handler.Responses(requestContext)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			calls := harness.openAIUpstream.snapshot()
			require.Len(t, calls, 1)
			var forwarded struct {
				Input []map[string]any `json:"input"`
			}
			require.NoError(t, json.Unmarshal(calls[0].Body, &forwarded))
			require.Len(t, forwarded.Input, 1)
			if scenario.wantNormalized {
				require.Equal(t, "message", forwarded.Input[0]["type"])
				require.Equal(t, "user", forwarded.Input[0]["role"])
				require.NotContains(t, string(calls[0].Body), "automation_update")
			} else {
				require.Equal(t, "function_call_output", forwarded.Input[0]["type"])
				require.Equal(t, automationOutput, forwarded.Input[0]["output"])
			}
		})
	}
}
