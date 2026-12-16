//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type cyberUsageOpsRepo struct {
	service.OpsRepository
	recorded chan *service.OpsInsertErrorLogInput
}

func (repository *cyberUsageOpsRepo) InsertErrorLog(_ context.Context, entry *service.OpsInsertErrorLogInput) (int64, error) {
	repository.recorded <- entry
	return 1, nil
}

func (repository *cyberUsageOpsRepo) BatchInsertErrorLogs(_ context.Context, entries []*service.OpsInsertErrorLogInput) (int64, error) {
	for _, entry := range entries {
		repository.recorded <- entry
	}
	return int64(len(entries)), nil
}

type cyberUsageHandlerHarness struct {
	pool        *compositePoolMessagesHarness
	direct      *OpenAIGatewayHandler
	billingRepo *compatStreamUsageBillingRepo
	opsRepo     *cyberUsageOpsRepo
	rateLimits  *service.RateLimitService
}

const (
	cyberUsageFixtureGroupID   = int64(41011) // The existing composite pool harness's group.
	cyberUsageFixtureAccountID = int64(41701)
)

func newCyberUsageHandlerHarness(t *testing.T, account *service.Account) *cyberUsageHandlerHarness {
	t.Helper()
	pool := newCompositePoolMessagesHarness(t, []*service.Account{account})
	cfg := pool.handler.cfg
	cfg.RunMode = config.RunModeStandard
	cfg.Default.RateMultiplier = 1
	cfg.Ops.Enabled = true
	pool.group.RateMultiplier = 1

	billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	billingRepo := &compatStreamUsageBillingRepo{}
	opsRepo := &cyberUsageOpsRepo{recorded: make(chan *service.OpsInsertErrorLogInput, 1)}
	opsService := service.NewOpsService(opsRepo, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	schedulerCache := &platformScopedSchedulerCache{fakeSchedulerCache{accounts: []*service.Account{account}}}
	scheduler := service.NewSchedulerSnapshotService(schedulerCache, nil, nil, nil, nil)
	concurrency := service.NewConcurrencyService(&fakeConcurrencyCache{})
	accountRepo := &openAIWSUsageHandlerAccountRepoStub{account: *account}
	rateLimits := service.NewRateLimitService(accountRepo, nil, cfg, nil, nil)
	billingService := service.NewBillingService(cfg, nil)
	pricingResolver := service.NewModelPricingResolver(nil, billingService)
	gateway := service.NewOpenAIGatewayService(
		accountRepo, pool.usageRepo, billingRepo, nil, nil, nil, nil, cfg,
		scheduler, nil, billingService, rateLimits, nil,
		pool.openAIUpstream, service.NewDeferredService(nil, nil, 0),
		nil, nil, pricingResolver, nil, nil, nil, nil,
	)
	direct := NewOpenAIGatewayHandler(
		gateway, concurrency, billingCache,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, opsService, cfg,
	)
	pool.handler.openAIGatewayService = gateway
	pool.handler.openAIHandler = direct
	pool.handler.billingCacheService = billingCache
	return &cyberUsageHandlerHarness{
		pool:        pool,
		direct:      direct,
		billingRepo: billingRepo,
		opsRepo:     opsRepo,
		rateLimits:  rateLimits,
	}
}

const cyberUsageFullFailureResponse = `{
		"id":"resp_cyber_partial",
		"status":"failed",
		"error":{"code":"cyber_policy","type":"invalid_request_error","message":"Request rejected"},
		"output":[],
		"usage":{
			"input_tokens":100,
			"output_tokens":40,
			"input_tokens_details":{
				"cached_tokens":30,
				"cache_write_tokens":20,
				"cache_write_tokens_details":{"ttl_30m_tokens":8,"ttl_12h_tokens":12},
				"image_tokens":10
			},
			"output_tokens_details":{"image_tokens":15}
		}
	}`

func TestResponsesCyberUsageIsSubmittedOnceByItsHandler(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	const expectedAPIKeyID = int64(41012) // The existing composite pool request fixture.

	fullUsage := service.UsageLog{
		InputTokens:            50,
		OutputTokens:           40,
		CacheReadTokens:        30,
		CacheCreationTokens:    20,
		CacheCreation30mTokens: 8,
		CacheCreation12hTokens: 12,
		ImageInputTokens:       10,
		ImageOutputTokens:      15,
	}
	tests := []struct {
		name                    string
		delegated               bool
		upstreamStatus          int
		upstreamBody            string
		clientRequestID         string
		expectedLedgerRequestID string
		expectedUsage           service.UsageLog
		expectedBills           int
	}{
		{
			name:                    "direct unary failure retains its complete partial usage",
			upstreamStatus:          http.StatusOK,
			upstreamBody:            cyberUsageFullFailureResponse,
			clientRequestID:         "cyber-partial-direct",
			expectedLedgerRequestID: "client:cyber-partial-direct",
			expectedUsage:           fullUsage,
			expectedBills:           1,
		},
		{
			name:                    "delegated unary failure retains its complete partial usage",
			delegated:               true,
			upstreamStatus:          http.StatusOK,
			upstreamBody:            cyberUsageFullFailureResponse,
			clientRequestID:         "cyber-partial-delegated",
			expectedLedgerRequestID: "client:cyber-partial-delegated",
			expectedUsage:           fullUsage,
			expectedBills:           1,
		},
		{
			name:                    "HTTP rejection without usage has no billing entry",
			upstreamStatus:          http.StatusBadRequest,
			upstreamBody:            `{"error":{"code":"cyber_policy","type":"invalid_request_error","message":"Request rejected"}}`,
			clientRequestID:         "cyber-zero-direct",
			expectedLedgerRequestID: "req-cyber-usage",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
			harness := newCyberUsageHandlerHarness(t, account)
			harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
				return &http.Response{
					StatusCode: test.upstreamStatus,
					Header: http.Header{
						"Content-Type": {"application/json"},
						"X-Request-Id": {"req-cyber-usage"},
					},
					Body: io.NopCloser(strings.NewReader(test.upstreamBody)),
				}
			}
			var platforms []string
			if test.delegated {
				platforms = []string{service.PlatformAnthropic, service.PlatformOpenAI}
			} else {
				harness.pool.group.Platform = service.PlatformOpenAI
			}
			const requestBody = `{"model":"my-model","stream":false,"input":"hello"}`
			ginContext, recorder := harness.pool.newRequest(t, "/v1/responses", requestBody, platforms...)
			ctx := context.WithValue(ginContext.Request.Context(), ctxkey.ClientRequestID, test.clientRequestID)
			ginContext.Request = ginContext.Request.WithContext(ctx)
			if test.delegated {
				harness.pool.handler.Responses(ginContext)
			} else {
				harness.direct.Responses(ginContext)
			}

			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.NotNil(t, service.GetOpsCyberPolicy(ginContext))
			require.True(t, ginContext.GetBool(cyberPolicyRecordedKey))
			require.Len(t, harness.pool.openAIUpstream.snapshot(), 1)
			require.Empty(t, harness.pool.gwUpstream.snapshot())
			// This entry is queued after any fallback RecordUsage has completed.
			// Normal usage is synchronous because no usage worker pool is injected.
			select {
			case <-harness.opsRepo.recorded:
			case <-time.After(5 * time.Second):
				t.Fatal("the cyber post-processing did not reach its final Ops write")
			}
			logs := harness.pool.usageRepo.snapshot()
			harness.billingRepo.mu.Lock()
			commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
			harness.billingRepo.mu.Unlock()
			require.Len(t, logs, test.expectedBills, "both RecordUsage paths must not submit the same failed request")
			require.Len(t, commands, test.expectedBills)
			if test.expectedBills == 0 {
				return
			}
			usageLog := logs[0]
			require.Equal(t, test.expectedLedgerRequestID, usageLog.RequestID)
			require.Equal(t, expectedAPIKeyID, usageLog.APIKeyID)
			require.Equal(t, service.RequestTypeCyberBlocked, usageLog.RequestType)
			require.False(t, usageLog.Stream)
			require.Equal(t, test.expectedUsage.InputTokens, usageLog.InputTokens)
			require.Equal(t, test.expectedUsage.OutputTokens, usageLog.OutputTokens)
			require.Equal(t, test.expectedUsage.CacheReadTokens, usageLog.CacheReadTokens)
			require.Equal(t, test.expectedUsage.CacheCreationTokens, usageLog.CacheCreationTokens)
			require.Equal(t, test.expectedUsage.CacheCreation30mTokens, usageLog.CacheCreation30mTokens)
			require.Equal(t, test.expectedUsage.CacheCreation12hTokens, usageLog.CacheCreation12hTokens)
			require.Equal(t, test.expectedUsage.ImageInputTokens, usageLog.ImageInputTokens)
			require.Equal(t, test.expectedUsage.ImageOutputTokens, usageLog.ImageOutputTokens)
			require.Zero(t, usageLog.CacheCreation5mTokens)
			require.Zero(t, usageLog.CacheCreation1hTokens)
			require.Zero(t, usageLog.ImageCount)

			command := commands[0]
			require.Equal(t, test.expectedLedgerRequestID, command.RequestID)
			require.Equal(t, expectedAPIKeyID, command.APIKeyID)
			require.NotEmpty(t, command.RequestFingerprint)
			require.Equal(t, test.expectedUsage.InputTokens, command.InputTokens)
			require.Equal(t, test.expectedUsage.OutputTokens, command.OutputTokens)
			require.Equal(t, test.expectedUsage.CacheReadTokens, command.CacheReadTokens)
			require.Equal(t, test.expectedUsage.CacheCreationTokens, command.CacheCreationTokens)
			if test.expectedUsage.InputTokens > 0 {
				require.Greater(t, usageLog.ActualCost, 0.0)
				require.Greater(t, command.BalanceCost, 0.0)
			} else {
				require.Zero(t, usageLog.TotalCost)
				require.Zero(t, usageLog.ActualCost)
				require.Zero(t, command.BalanceCost)
				require.Zero(t, command.SubscriptionCost)
				require.Zero(t, command.APIKeyQuotaCost)
				require.Zero(t, command.APIKeyRateLimitCost)
				require.Zero(t, command.AccountQuotaCost)
			}
		})
	}
}

func TestCCBufferedRejectionUsageIsSubmittedOnceByItsHandler(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	for _, testCase := range []struct {
		name            string
		requestPath     string
		requestBody     string
		errorCode       string
		clientRequestID string
	}{
		{
			name:        "Responses request rejection",
			requestPath: "/v1/responses",
			requestBody: `{
			  "model": "my-model",
			  "input": "hello",
			  "stream": false
			}`,
			errorCode:       "invalid_prompt",
			clientRequestID: "cc-rejected-responses",
		},
		{
			name:        "Messages cyber rejection",
			requestPath: "/v1/messages",
			requestBody: `{
			  "model": "my-model",
			  "max_tokens": 128,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "stream": false
			}`,
			errorCode:       "cyber_policy",
			clientRequestID: "cc-rejected-messages",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
			account.Extra = map[string]any{
				openai_compat.ExtraKeyResponsesSupported: false,
			}
			harness := newCyberUsageHandlerHarness(t, account)
			harness.pool.group.Platform = service.PlatformOpenAI
			harness.pool.group.AllowMessagesDispatch = true
			payload, err := json.Marshal(map[string]any{
				"id":           "chat_rejected",
				"model":        "gpt-5.4",
				"service_tier": "default",
				"error": map[string]string{
					"code":    testCase.errorCode,
					"type":    "invalid_request_error",
					"message": "Request rejected",
				},
				"usage": map[string]any{
					"prompt_tokens":     100,
					"completion_tokens": 40,
					"prompt_tokens_details": map[string]any{
						"cached_tokens":      30,
						"cache_write_tokens": 20,
						"cache_write_tokens_details": map[string]int{
							"ttl_30m_tokens": 8,
							"ttl_12h_tokens": 12,
						},
						"image_tokens": 10,
					},
					"completion_tokens_details": map[string]int{
						"image_tokens": 15,
					},
				},
			})
			require.NoError(t, err)
			harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"application/json"},
						"X-Request-ID": {"cc-handler-rejection"},
					},
					Body: io.NopCloser(strings.NewReader(string(payload))),
				}
			}
			c, recorder := harness.pool.newRequest(t, testCase.requestPath, testCase.requestBody)
			ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, testCase.clientRequestID)
			c.Request = c.Request.WithContext(ctx)
			switch testCase.requestPath {
			case "/v1/responses":
				harness.direct.Responses(c)
			case "/v1/messages":
				harness.direct.Messages(c)
			default:
				t.Fatalf("unexpected request path %q", testCase.requestPath)
			}

			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Contains(t, recorder.Body.String(), "Request rejected")
			require.Len(t, harness.pool.openAIUpstream.snapshot(), 1)
			require.Empty(t, harness.pool.gwUpstream.snapshot())
			if testCase.errorCode == "cyber_policy" {
				select {
				case <-harness.opsRepo.recorded:
				case <-time.After(5 * time.Second):
					t.Fatal("the cyber post-processing did not reach its final Ops write")
				}
			}
			logs := harness.pool.usageRepo.snapshot()
			require.Len(t, logs, 1)
			usageLog := logs[0]
			require.Equal(t, "client:"+testCase.clientRequestID, usageLog.RequestID)
			require.Equal(t, 50, usageLog.InputTokens)
			require.Equal(t, 40, usageLog.OutputTokens)
			require.Equal(t, 30, usageLog.CacheReadTokens)
			require.Equal(t, 20, usageLog.CacheCreationTokens)
			require.Equal(t, 8, usageLog.CacheCreation30mTokens)
			require.Equal(t, 12, usageLog.CacheCreation12hTokens)
			require.Equal(t, 10, usageLog.ImageInputTokens)
			require.Equal(t, 15, usageLog.ImageOutputTokens)
			if testCase.errorCode == "cyber_policy" {
				require.Equal(t, service.RequestTypeCyberBlocked, usageLog.RequestType)
			} else {
				require.NotEqual(t, service.RequestTypeCyberBlocked, usageLog.RequestType)
			}
			harness.billingRepo.mu.Lock()
			commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
			harness.billingRepo.mu.Unlock()
			require.Len(t, commands, 1)
			require.Equal(t, usageLog.RequestID, commands[0].RequestID)
			require.Equal(t, 50, commands[0].InputTokens)
			require.Equal(t, 40, commands[0].OutputTokens)
			require.Equal(t, 30, commands[0].CacheReadTokens)
			require.Equal(t, 20, commands[0].CacheCreationTokens)
			require.Greater(t, commands[0].BalanceCost, 0.0)
		})
	}
}

func TestMessagesStreamCyberUsageIsSubmittedOnceByItsHandler(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	const expectedAPIKeyID = int64(41012)
	const clientRequestID = "cyber-messages-stream"
	const expectedLedgerRequestID = "client:" + clientRequestID
	account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
	harness := newCyberUsageHandlerHarness(t, account)
	harness.pool.group.Platform = service.PlatformOpenAI
	harness.pool.group.AllowMessagesDispatch = true
	terminal, err := json.Marshal(struct {
		Type     string          `json:"type"`
		Response json.RawMessage `json:"response"`
	}{
		Type:     "response.failed",
		Response: json.RawMessage(cyberUsageFullFailureResponse),
	})
	require.NoError(t, err)
	upstreamWire := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_cyber_partial","model":"gpt-5.4","status":"in_progress","output":[]}}`,
		"",
		`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"partial"}`,
		"",
		"data: " + string(terminal),
		"",
		"",
	}, "\n")
	harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"text/event-stream"},
				"X-Request-Id": {"req-cyber-messages-usage"},
			},
			Body: io.NopCloser(strings.NewReader(upstreamWire)),
		}
	}
	const requestBody = `{
	  "model": "my-model",
	  "stream": true,
	  "max_tokens": 1024,
	  "messages": [
	    {
	      "role": "user",
	      "content": "hello"
	    }
	  ]
	}`
	requestContext, recorder := harness.pool.newRequest(t, "/v1/messages", requestBody)
	ctx := context.WithValue(requestContext.Request.Context(), ctxkey.ClientRequestID, clientRequestID)
	requestContext.Request = requestContext.Request.WithContext(ctx)

	harness.direct.Messages(requestContext)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), `"text":"partial"`)
	require.Equal(t, 1, strings.Count(recorder.Body.String(), "event: error"))
	require.NotContains(t, recorder.Body.String(), "event: message_stop")
	require.NotNil(t, service.GetOpsCyberPolicy(requestContext))
	require.True(t, requestContext.GetBool(cyberPolicyRecordedKey))
	require.Len(t, harness.pool.openAIUpstream.snapshot(), 1)
	require.Empty(t, harness.pool.gwUpstream.snapshot())
	select {
	case <-harness.opsRepo.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("the cyber post-processing did not reach its final Ops write")
	}
	logs := harness.pool.usageRepo.snapshot()
	require.Len(t, logs, 1, "the stream result owns usage; the cyber mark must not submit it again")
	usageLog := logs[0]
	require.Equal(t, expectedLedgerRequestID, usageLog.RequestID)
	require.Equal(t, expectedAPIKeyID, usageLog.APIKeyID)
	require.True(t, usageLog.Stream)
	require.Equal(t, 50, usageLog.InputTokens)
	require.Equal(t, 40, usageLog.OutputTokens)
	require.Equal(t, 30, usageLog.CacheReadTokens)
	require.Equal(t, 20, usageLog.CacheCreationTokens)
	require.Equal(t, 8, usageLog.CacheCreation30mTokens)
	require.Equal(t, 12, usageLog.CacheCreation12hTokens)
	require.Equal(t, 10, usageLog.ImageInputTokens)
	require.Equal(t, 15, usageLog.ImageOutputTokens)
	require.Greater(t, usageLog.ActualCost, 0.0)
	harness.billingRepo.mu.Lock()
	commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
	harness.billingRepo.mu.Unlock()
	require.Len(t, commands, 1)
	command := commands[0]
	require.Equal(t, expectedLedgerRequestID, command.RequestID)
	require.Equal(t, expectedAPIKeyID, command.APIKeyID)
	require.NotEmpty(t, command.RequestFingerprint)
	require.Equal(t, usageLog.InputTokens, command.InputTokens)
	require.Equal(t, usageLog.OutputTokens, command.OutputTokens)
	require.Equal(t, usageLog.CacheReadTokens, command.CacheReadTokens)
	require.Equal(t, usageLog.CacheCreationTokens, command.CacheCreationTokens)
	require.Greater(t, command.BalanceCost, 0.0)
}
