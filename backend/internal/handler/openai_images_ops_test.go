//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIGatewayHandlerImages_CyberHTTPErrorKeepsOpsLog(t *testing.T) {
	setupOpsErrorLogTestQueue(t, 2)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
	account.Credentials = map[string]any{"api_key": "fixture-key"}
	harness := newCyberUsageHandlerHarness(t, account)
	harness.pool.group.Platform = service.PlatformOpenAI
	harness.pool.group.AllowImageGeneration = true
	harness.direct.cfg.Gateway.ImageNonstreamKeepaliveInterval = 0
	const upstreamBody = `{"error":{"type":"invalid_request_error","code":"cyber_policy","message":"Request rejected"}}`
	harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"X-Request-Id": {"images-cyber-upstream"},
			},
			Body: io.NopCloser(strings.NewReader(upstreamBody)),
		}
	}
	fixtureContext, recorder := harness.pool.newRequest(t, "/v1/images/generations", `{"model":"gpt-image-1","prompt":"draw a cat","stream":false}`)
	apiKey, ok := middleware.GetAPIKeyFromContext(fixtureContext)
	require.True(t, ok)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(harness.direct.opsService))
	router.Use(func(c *gin.Context) {
		for key, value := range fixtureContext.Keys {
			c.Set(key, value)
		}
	})
	router.POST("/v1/images/generations", func(c *gin.Context) {
		harness.direct.Images(c)
		require.NotNil(t, service.GetOpsCyberPolicy(c), "the real image forwarding path must detect cyber_policy")
		require.False(t, c.GetBool(cyberPolicyRecordedKey), "Images must retain its existing usage and session policy")
	})
	requestContext := context.WithValue(fixtureContext.Request.Context(), ctxkey.RequestID, "images-cyber-request")
	fixtureContext.Request = fixtureContext.Request.WithContext(requestContext)

	router.ServeHTTP(recorder, fixtureContext.Request)

	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	require.JSONEq(t, upstreamBody, recorder.Body.String())
	require.Len(t, harness.pool.openAIUpstream.snapshot(), 1, "a request rejection must not retry")
	require.Empty(t, harness.pool.usageRepo.snapshot(), "an image rejection without an image must not add usage")
	harness.billingRepo.mu.Lock()
	billingCommands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
	harness.billingRepo.mu.Unlock()
	require.Empty(t, billingCommands, "an image rejection without an image must not bill")
	require.Equal(t, int64(1), OpsErrorLogEnqueuedTotal(), "the ordinary Ops recorder must retain the HTTP failure")
	require.Len(t, opsErrorLogQueue, 1)
	job := <-opsErrorLogQueue
	require.Equal(t, http.StatusBadRequest, job.entry.StatusCode)
	require.Equal(t, "images-cyber-request", job.entry.RequestID)
	require.Equal(t, "/v1/images/generations", job.entry.RequestPath)
	require.Equal(t, service.PlatformOpenAI, job.entry.Platform)
	require.Equal(t, "gpt-image-1", job.entry.Model)
	require.Equal(t, "Request rejected", job.entry.ErrorMessage)
	require.Equal(t, &account.ID, job.entry.AccountID)
	require.Equal(t, &apiKey.ID, job.entry.APIKeyID)
}

func TestOpenAIGatewayHandlerResponses_CyberHTTPErrorKeepsDedicatedOpsLog(t *testing.T) {
	setupOpsErrorLogTestQueue(t, 2)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
	harness := newCyberUsageHandlerHarness(t, account)
	harness.pool.group.Platform = service.PlatformOpenAI
	harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"cyber_policy","message":"Request rejected"}}`)),
		}
	}
	fixtureContext, recorder := harness.pool.newRequest(t, "/v1/responses", `{"model":"my-model","stream":false,"input":"hello"}`)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(harness.direct.opsService))
	router.Use(func(c *gin.Context) {
		for key, value := range fixtureContext.Keys {
			c.Set(key, value)
		}
	})
	router.POST("/v1/responses", func(c *gin.Context) {
		harness.direct.Responses(c)
		require.NotNil(t, service.GetOpsCyberPolicy(c))
		require.True(t, c.GetBool(cyberPolicyRecordedKey), "Responses must synchronously claim dedicated recording")
	})

	router.ServeHTTP(recorder, fixtureContext.Request)

	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	require.Eventually(t, func() bool { return OpsErrorLogEnqueuedTotal() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Len(t, opsErrorLogQueue, 1)
	job := <-opsErrorLogQueue
	require.Equal(t, http.StatusBadRequest, job.entry.StatusCode)
	require.Equal(t, "cyber_policy", job.entry.ErrorType)
	require.Equal(t, "cyber_policy: Request rejected", job.entry.ErrorMessage)
	require.EqualValues(t, service.RequestTypeCyberBlocked, *job.entry.RequestType)
	require.Equal(t, "/v1/responses", job.entry.RequestPath)
}
