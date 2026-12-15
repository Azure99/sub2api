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
}

func newCyberUsageHandlerHarness(t *testing.T) *cyberUsageHandlerHarness {
	t.Helper()
	const groupID = int64(41011) // The existing composite pool harness's group.
	const accountID = int64(41701)
	account := poolOpenAIAccount(accountID, groupID, 0)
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
	gateway := service.NewOpenAIGatewayService(
		accountRepo, pool.usageRepo, billingRepo, nil, nil, nil, nil, cfg,
		scheduler, nil, service.NewBillingService(cfg, nil), nil, nil,
		pool.openAIUpstream, service.NewDeferredService(nil, nil, 0),
		nil, nil, nil, nil, nil, nil, nil,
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

func TestMessagesStreamCyberUsageIsSubmittedOnceByItsHandler(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	const expectedAPIKeyID = int64(41012)
	const clientRequestID = "cyber-messages-stream"
	const expectedLedgerRequestID = "client:" + clientRequestID
	harness := newCyberUsageHandlerHarness(t)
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
