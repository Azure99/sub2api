//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const rejectedUsageRequestPrice = 0.125

const rejectedUsageResponsesTokens = `{
	"input_tokens": 100,
	"output_tokens": 40
}`

const rejectedUsageChatTokens = `{
	"prompt_tokens": 100,
	"completion_tokens": 40
}`

const rejectedUsageResponsesRequest = `{
	"model": "my-model",
	"input": "hello",
	"stream": false
}`

const rejectedUsageChatRequest = `{
	"model": "my-model",
	"messages": [
		{
			"role": "user",
			"content": "hello"
		}
	],
	"stream": false
}`

const rejectedUsageMessagesRequest = `{
	"model": "my-model",
	"messages": [
		{
			"role": "user",
			"content": "hello"
		}
	],
	"max_tokens": 128,
	"stream": false
}`

type rejectedUsage403Counter struct {
	resets atomic.Int64
}

func (*rejectedUsage403Counter) IncrementOpenAI403Count(context.Context, int64, int) (int64, error) {
	return 0, nil
}

func (counter *rejectedUsage403Counter) ResetOpenAI403Count(context.Context, int64) error {
	counter.resets.Add(1)
	return nil
}

func TestOpenAIHTTPRejectionUsageObjectControlsBilling(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	type usageShape struct {
		name          string
		field         json.RawMessage
		expectedBills int
	}
	fullUsage := json.RawMessage(rejectedUsageResponsesTokens)
	ordinaryShapes := []usageShape{
		{
			name: "missing usage",
		},
		{
			name:          "reported usage",
			field:         fullUsage,
			expectedBills: 1,
		},
	}
	for _, route := range []struct {
		name                 string
		path                 string
		expectedUpstreamPath string
		body                 string
		responsesSupported   bool
		delegated            bool
		forward              func(*OpenAIGatewayHandler, *gin.Context)
		usageShapes          []usageShape
	}{
		{
			name:                 "native Responses",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageResponsesRequest,
			responsesSupported:   true,
			forward:              (*OpenAIGatewayHandler).Responses,
			usageShapes: []usageShape{
				{
					name: "missing usage",
				},
				{
					name:  "null usage",
					field: json.RawMessage(`null`),
				},
				{
					name:  "array usage",
					field: json.RawMessage(`[]`),
				},
				{
					name:  "scalar usage",
					field: json.RawMessage(`42`),
				},
				{
					name:          "empty object",
					field:         json.RawMessage(`{}`),
					expectedBills: 1,
				},
				{
					name:          "unknown fields object",
					field:         json.RawMessage(`{"upstream_extension":17}`),
					expectedBills: 1,
				},
				{
					name: "explicit zero object",
					field: json.RawMessage(`{
						"input_tokens": 0,
						"output_tokens": 0
					}`),
					expectedBills: 1,
				},
				{
					name:          "reported usage",
					field:         fullUsage,
					expectedBills: 1,
				},
			},
		},
		{
			name:                 "Responses upstream to Chat",
			path:                 "/v1/chat/completions",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageChatRequest,
			responsesSupported:   true,
			forward:              (*OpenAIGatewayHandler).ChatCompletions,
			usageShapes:          ordinaryShapes,
		},
		{
			name:                 "Responses upstream to Messages",
			path:                 "/v1/messages",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageMessagesRequest,
			responsesSupported:   true,
			forward:              (*OpenAIGatewayHandler).Messages,
			usageShapes:          ordinaryShapes,
		},
		{
			name:                 "raw Chat",
			path:                 "/v1/chat/completions",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageChatRequest,
			forward:              (*OpenAIGatewayHandler).ChatCompletions,
			usageShapes:          ordinaryShapes,
		},
		{
			name:                 "Chat upstream to Responses",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageResponsesRequest,
			forward:              (*OpenAIGatewayHandler).Responses,
			usageShapes:          ordinaryShapes,
		},
		{
			name:                 "Chat upstream to Messages",
			path:                 "/v1/messages",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageMessagesRequest,
			forward:              (*OpenAIGatewayHandler).Messages,
			usageShapes:          ordinaryShapes,
		},
		{
			name:                 "delegated Responses",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageResponsesRequest,
			responsesSupported:   true,
			delegated:            true,
			forward:              (*OpenAIGatewayHandler).Responses,
			usageShapes:          ordinaryShapes,
		},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, shape := range route.usageShapes {
				t.Run(shape.name, func(t *testing.T) {
					account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
					account.Extra = map[string]any{
						openai_compat.ExtraKeyResponsesSupported: route.responsesSupported,
					}
					harness := newCyberUsageHandlerHarness(t, account)
					harness.pool.group.Platform = service.PlatformOpenAI
					harness.pool.group.AllowMessagesDispatch = true
					price := rejectedUsageRequestPrice
					harness.pool.group.ModelPricing = []service.ChannelModelPricing{{
						Models:          []string{"my-model", "gpt-5.4"},
						BillingMode:     service.BillingModePerRequest,
						PerRequestPrice: &price,
					}}
					payload := map[string]any{
						"model": "gpt-5.4",
						"error": map[string]string{
							"code":    "cyber_policy",
							"type":    "invalid_request_error",
							"message": "Request rejected",
						},
					}
					if shape.field != nil {
						payload["usage"] = shape.field
					}
					body, err := json.Marshal(payload)
					require.NoError(t, err)
					harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Header: http.Header{
								"Content-Type": {"application/json"},
								"X-Request-Id": {"req-rejected-usage"},
							},
							Body: io.NopCloser(strings.NewReader(string(body))),
						}
					}
					var platforms []string
					if route.delegated {
						harness.pool.group.Platform = service.PlatformComposite
						platforms = []string{service.PlatformAnthropic, service.PlatformOpenAI}
					}
					c, recorder := harness.pool.newRequest(t, route.path, route.body, platforms...)
					ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, "rejected-usage")
					c.Request = c.Request.WithContext(ctx)
					if route.delegated {
						harness.pool.handler.Responses(c)
					} else {
						route.forward(harness.direct, c)
					}
					require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
					require.Contains(t, recorder.Body.String(), "Request rejected")
					calls := harness.pool.openAIUpstream.snapshot()
					require.Len(t, calls, 1)
					require.Equal(t, route.expectedUpstreamPath, calls[0].Path)
					require.Empty(t, harness.pool.gwUpstream.snapshot())
					select {
					case <-harness.opsRepo.recorded:
					case <-time.After(5 * time.Second):
						t.Fatal("cyber post-processing did not finish")
					}
					logs := harness.pool.usageRepo.snapshot()
					harness.billingRepo.mu.Lock()
					commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
					harness.billingRepo.mu.Unlock()
					require.Len(t, logs, shape.expectedBills)
					require.Len(t, commands, shape.expectedBills)
					if shape.expectedBills == 1 {
						require.InDelta(t, rejectedUsageRequestPrice, logs[0].ActualCost, 1e-12)
						require.InDelta(t, rejectedUsageRequestPrice, commands[0].BalanceCost, 1e-12)
						require.Equal(t, "client:rejected-usage", logs[0].RequestID)
						require.Equal(t, logs[0].RequestID, commands[0].RequestID)
					}
				})
			}
		})
	}
}

func TestOpenAIBufferedRejectionUsageObjectControlsBilling(t *testing.T) {
	type usageObservation struct {
		name               string
		usageReported      bool
		earlyUsageReported bool
		expectedBills      int
		expectedUsage      service.UsageLog
	}
	expectedFullUsage := service.UsageLog{
		InputTokens:            50,
		OutputTokens:           40,
		CacheReadTokens:        30,
		CacheCreationTokens:    20,
		CacheCreation30mTokens: 8,
		CacheCreation12hTokens: 12,
		ImageInputTokens:       10,
		ImageOutputTokens:      15,
	}
	var fullFailure map[string]any
	require.NoError(t, json.Unmarshal([]byte(cyberUsageFullFailureResponse), &fullFailure))
	fullUsagePayload, err := json.Marshal(fullFailure["usage"])
	require.NoError(t, err)
	for _, route := range []struct {
		name                 string
		path                 string
		expectedUpstreamPath string
		body                 string
		responsesSupported   bool
		responseSSE          bool
		earlyUsage           json.RawMessage
		expectedEarlyUsage   service.UsageLog
		forward              func(*OpenAIGatewayHandler, *gin.Context)
	}{
		{
			name:                 "native JSON",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageResponsesRequest,
			responsesSupported:   true,
			forward:              (*OpenAIGatewayHandler).Responses,
		},
		{
			name:                 "native SSE to JSON",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageResponsesRequest,
			responsesSupported:   true,
			responseSSE:          true,
			earlyUsage:           fullUsagePayload,
			expectedEarlyUsage:   expectedFullUsage,
			forward:              (*OpenAIGatewayHandler).Responses,
		},
		{
			name:                 "Responses upstream to Chat",
			path:                 "/v1/chat/completions",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageChatRequest,
			responsesSupported:   true,
			responseSSE:          true,
			earlyUsage:           json.RawMessage(`{"input_tokens":"not a token count"}`),
			forward:              (*OpenAIGatewayHandler).ChatCompletions,
		},
		{
			name:                 "Responses upstream to Messages",
			path:                 "/v1/messages",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageMessagesRequest,
			responsesSupported:   true,
			responseSSE:          true,
			earlyUsage:           json.RawMessage(`{"input_tokens":"not a token count"}`),
			forward:              (*OpenAIGatewayHandler).Messages,
		},
		{
			name:                 "raw Chat",
			path:                 "/v1/chat/completions",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageChatRequest,
			forward:              (*OpenAIGatewayHandler).ChatCompletions,
		},
		{
			name:                 "Chat upstream to Responses",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageResponsesRequest,
			forward:              (*OpenAIGatewayHandler).Responses,
		},
		{
			name:                 "Chat upstream to Messages",
			path:                 "/v1/messages",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageMessagesRequest,
			forward:              (*OpenAIGatewayHandler).Messages,
		},
	} {
		t.Run(route.name, func(t *testing.T) {
			observations := []usageObservation{
				{
					name: "missing usage",
				},
				{
					name:          "complete usage",
					usageReported: true,
					expectedBills: 1,
					expectedUsage: expectedFullUsage,
				},
			}
			if route.earlyUsage != nil {
				observations = append(observations, usageObservation{
					name:               "usage object before the rejected terminal",
					earlyUsageReported: true,
					expectedBills:      1,
					expectedUsage:      route.expectedEarlyUsage,
				})
			}
			for _, observation := range observations {
				t.Run(observation.name, func(t *testing.T) {
					account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
					account.Extra = map[string]any{
						openai_compat.ExtraKeyResponsesSupported: route.responsesSupported,
					}
					harness := newCyberUsageHandlerHarness(t, account)
					harness.pool.group.Platform = service.PlatformOpenAI
					harness.pool.group.AllowMessagesDispatch = true
					price := rejectedUsageRequestPrice
					harness.pool.group.ModelPricing = []service.ChannelModelPricing{{
						Models:          []string{"my-model", "gpt-5.4"},
						BillingMode:     service.BillingModePerRequest,
						PerRequestPrice: &price,
					}}
					var terminal map[string]any
					require.NoError(t, json.Unmarshal([]byte(cyberUsageFullFailureResponse), &terminal))
					terminal["model"] = "gpt-5.4"
					terminal["service_tier"] = "default"
					terminal["error"] = map[string]string{
						"code":    "invalid_prompt",
						"type":    "invalid_request_error",
						"message": "Request rejected",
					}
					if !observation.usageReported {
						delete(terminal, "usage")
					}
					payload, err := json.Marshal(terminal)
					require.NoError(t, err)
					contentType := "application/json"
					wire := string(payload)
					if route.responseSSE {
						event, err := json.Marshal(struct {
							Type     string          `json:"type"`
							Response json.RawMessage `json:"response"`
						}{
							Type:     "response.failed",
							Response: payload,
						})
						require.NoError(t, err)
						wire = "event: response.failed\ndata: " + string(event) + "\n\n"
						contentType = "text/event-stream"
					}
					if observation.earlyUsageReported {
						earlierFrame, err := json.Marshal(map[string]any{
							"type":  "response.in_progress",
							"usage": route.earlyUsage,
						})
						require.NoError(t, err)
						wire = "data: " + string(earlierFrame) + "\n\n" + wire
					}
					harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header: http.Header{
								"Content-Type": {contentType},
								"X-Request-Id": {"req-buffered-rejected-usage"},
							},
							Body: io.NopCloser(strings.NewReader(wire)),
						}
					}
					c, recorder := harness.pool.newRequest(t, route.path, route.body)
					ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, "buffered-rejected-usage")
					c.Request = c.Request.WithContext(ctx)
					route.forward(harness.direct, c)
					require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
					require.Contains(t, recorder.Body.String(), "Request rejected")
					require.Nil(t, service.GetOpsCyberPolicy(c))
					calls := harness.pool.openAIUpstream.snapshot()
					require.Len(t, calls, 1)
					require.Equal(t, route.expectedUpstreamPath, calls[0].Path)
					require.Empty(t, harness.pool.gwUpstream.snapshot())
					logs := harness.pool.usageRepo.snapshot()
					harness.billingRepo.mu.Lock()
					commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
					harness.billingRepo.mu.Unlock()
					require.Len(t, logs, observation.expectedBills)
					require.Len(t, commands, observation.expectedBills)
					if observation.expectedBills == 1 {
						require.InDelta(t, rejectedUsageRequestPrice, logs[0].ActualCost, 1e-12)
						require.InDelta(t, rejectedUsageRequestPrice, commands[0].BalanceCost, 1e-12)
						require.Equal(t, observation.expectedUsage.InputTokens, logs[0].InputTokens)
						require.Equal(t, observation.expectedUsage.OutputTokens, logs[0].OutputTokens)
						require.Equal(t, observation.expectedUsage.CacheReadTokens, logs[0].CacheReadTokens)
						require.Equal(t, observation.expectedUsage.CacheCreationTokens, logs[0].CacheCreationTokens)
						require.Equal(t, observation.expectedUsage.CacheCreation30mTokens, logs[0].CacheCreation30mTokens)
						require.Equal(t, observation.expectedUsage.CacheCreation12hTokens, logs[0].CacheCreation12hTokens)
						require.Equal(t, observation.expectedUsage.ImageInputTokens, logs[0].ImageInputTokens)
						require.Equal(t, observation.expectedUsage.ImageOutputTokens, logs[0].ImageOutputTokens)
						require.Equal(t, "client:buffered-rejected-usage", logs[0].RequestID)
						require.Equal(t, logs[0].RequestID, commands[0].RequestID)
					}
				})
			}
		})
	}
}

func TestOpenAIStreamRejectionUsageObjectControlsBilling(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	for _, route := range []struct {
		name                 string
		path                 string
		expectedUpstreamPath string
		body                 string
		responsesSupported   bool
		responsesEvents      bool
		earlyEventType       string
		earlyUsage           json.RawMessage
		expectedInputTokens  int
		expectedOutputTokens int
		forward              func(*OpenAIGatewayHandler, *gin.Context)
	}{
		{
			name:                 "native Responses",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageResponsesRequest,
			responsesSupported:   true,
			responsesEvents:      true,
			earlyEventType:       "response.in_progress",
			earlyUsage:           json.RawMessage(rejectedUsageResponsesTokens),
			expectedInputTokens:  100,
			expectedOutputTokens: 40,
			forward:              (*OpenAIGatewayHandler).Responses,
		},
		{
			name:                 "Responses upstream to Chat",
			path:                 "/v1/chat/completions",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageChatRequest,
			responsesSupported:   true,
			responsesEvents:      true,
			earlyEventType:       "response.in_progress",
			earlyUsage:           json.RawMessage(rejectedUsageResponsesTokens),
			expectedInputTokens:  100,
			expectedOutputTokens: 40,
			forward:              (*OpenAIGatewayHandler).ChatCompletions,
		},
		{
			name:                 "Responses upstream to Messages",
			path:                 "/v1/messages",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageMessagesRequest,
			responsesSupported:   true,
			responsesEvents:      true,
			earlyEventType:       "response.in_progress",
			earlyUsage:           json.RawMessage(rejectedUsageResponsesTokens),
			expectedInputTokens:  100,
			expectedOutputTokens: 40,
			forward:              (*OpenAIGatewayHandler).Messages,
		},
		{
			name:                 "raw Chat",
			path:                 "/v1/chat/completions",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageChatRequest,
			earlyUsage:           json.RawMessage(rejectedUsageChatTokens),
			expectedInputTokens:  100,
			expectedOutputTokens: 40,
			forward:              (*OpenAIGatewayHandler).ChatCompletions,
		},
		{
			name:                 "Chat upstream to Responses",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageResponsesRequest,
			earlyUsage:           json.RawMessage(rejectedUsageChatTokens),
			expectedInputTokens:  100,
			expectedOutputTokens: 40,
			forward:              (*OpenAIGatewayHandler).Responses,
		},
		{
			name:                 "Chat upstream to Messages",
			path:                 "/v1/messages",
			expectedUpstreamPath: "/v1/chat/completions",
			body:                 rejectedUsageMessagesRequest,
			earlyUsage:           json.RawMessage(rejectedUsageChatTokens),
			expectedInputTokens:  100,
			expectedOutputTokens: 40,
			forward:              (*OpenAIGatewayHandler).Messages,
		},
		{
			name:                 "native keepalive observation",
			path:                 "/v1/responses",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageResponsesRequest,
			responsesSupported:   true,
			responsesEvents:      true,
			earlyEventType:       "keepalive",
			earlyUsage:           json.RawMessage(rejectedUsageResponsesTokens),
			forward:              (*OpenAIGatewayHandler).Responses,
		},
		{
			name:                 "Chat observes object before typed decode failure",
			path:                 "/v1/chat/completions",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageChatRequest,
			responsesSupported:   true,
			responsesEvents:      true,
			earlyEventType:       "response.in_progress",
			earlyUsage:           json.RawMessage(`{"input_tokens":"not a token count"}`),
			forward:              (*OpenAIGatewayHandler).ChatCompletions,
		},
		{
			name:                 "Messages observes object before typed decode failure",
			path:                 "/v1/messages",
			expectedUpstreamPath: "/v1/responses",
			body:                 rejectedUsageMessagesRequest,
			responsesSupported:   true,
			responsesEvents:      true,
			earlyEventType:       "response.in_progress",
			earlyUsage:           json.RawMessage(`{"input_tokens":"not a token count"}`),
			forward:              (*OpenAIGatewayHandler).Messages,
		},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, observation := range []struct {
				name          string
				usageReported bool
				expectedBills int
			}{
				{
					name: "missing usage throughout",
				},
				{
					name:          "usage object in an earlier frame",
					usageReported: true,
					expectedBills: 1,
				},
			} {
				t.Run(observation.name, func(t *testing.T) {
					account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
					account.Extra = map[string]any{
						openai_compat.ExtraKeyResponsesSupported: route.responsesSupported,
					}
					harness := newCyberUsageHandlerHarness(t, account)
					harness.pool.group.Platform = service.PlatformOpenAI
					harness.pool.group.AllowMessagesDispatch = true
					price := rejectedUsageRequestPrice
					harness.pool.group.ModelPricing = []service.ChannelModelPricing{{
						Models:          []string{"my-model", "gpt-5.4"},
						BillingMode:     service.BillingModePerRequest,
						PerRequestPrice: &price,
					}}
					earlyFrame := map[string]any{
						"model":   "gpt-5.4",
						"choices": []any{},
					}
					if route.responsesEvents {
						earlyFrame["type"] = route.earlyEventType
						earlyFrame["response"] = map[string]any{
							"id":     "resp_earlier_usage",
							"model":  "gpt-5.4",
							"status": "in_progress",
							"output": []any{},
						}
					}
					if observation.usageReported {
						earlyFrame["usage"] = route.earlyUsage
					}
					earlyPayload, err := json.Marshal(earlyFrame)
					require.NoError(t, err)
					terminal := map[string]any{
						"error": map[string]string{
							"code":    "cyber_policy",
							"type":    "invalid_request_error",
							"message": "Request rejected",
						},
					}
					if route.responsesEvents {
						terminal = map[string]any{
							"type":     "response.failed",
							"response": terminal,
						}
					}
					terminalPayload, err := json.Marshal(terminal)
					require.NoError(t, err)
					wire := "data: " + string(earlyPayload) + "\n\nevent: error\ndata: " + string(terminalPayload) + "\n\n"
					harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header: http.Header{
								"Content-Type": {"text/event-stream"},
								"X-Request-Id": {"req-stream-rejected-usage"},
							},
							Body: io.NopCloser(strings.NewReader(wire)),
						}
					}
					var request map[string]any
					require.NoError(t, json.Unmarshal([]byte(route.body), &request))
					request["stream"] = true
					body, err := json.Marshal(request)
					require.NoError(t, err)
					c, recorder := harness.pool.newRequest(t, route.path, string(body))
					ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, "stream-rejected-usage")
					c.Request = c.Request.WithContext(ctx)
					route.forward(harness.direct, c)
					require.Contains(t, recorder.Body.String(), "Request rejected")
					calls := harness.pool.openAIUpstream.snapshot()
					require.Len(t, calls, 1)
					require.Equal(t, route.expectedUpstreamPath, calls[0].Path)
					require.Empty(t, harness.pool.gwUpstream.snapshot())
					select {
					case <-harness.opsRepo.recorded:
					case <-time.After(5 * time.Second):
						t.Fatal("cyber post-processing did not finish")
					}
					logs := harness.pool.usageRepo.snapshot()
					harness.billingRepo.mu.Lock()
					commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
					harness.billingRepo.mu.Unlock()
					require.Len(t, logs, observation.expectedBills)
					require.Len(t, commands, observation.expectedBills)
					if observation.expectedBills == 1 {
						require.InDelta(t, rejectedUsageRequestPrice, logs[0].ActualCost, 1e-12)
						require.InDelta(t, rejectedUsageRequestPrice, commands[0].BalanceCost, 1e-12)
						require.Equal(t, route.expectedInputTokens, logs[0].InputTokens)
						require.Equal(t, route.expectedOutputTokens, logs[0].OutputTokens)
						require.Equal(t, "client:stream-rejected-usage", logs[0].RequestID)
						require.Equal(t, logs[0].RequestID, commands[0].RequestID)
					}
				})
			}
		})
	}
}

func TestRawChatRejectionBillingReadsCompleteSSEUsageValues(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	sameFramePrefix, err := json.Marshal(map[string]any{
		"choices": []any{},
		"usage": map[string]int{
			"prompt_tokens": 7,
		},
	})
	require.NoError(t, err)
	for _, test := range []struct {
		name                string
		earlierFrame        string
		terminalEventLine   string
		terminalUsage       json.RawMessage
		expectedBills       int
		expectedInputTokens int
	}{
		{
			name: "root usage spans physical data lines",
			earlierFrame: "data: {\"choices\":[],\"usage\":\n" +
				"data: {\"prompt_tokens\":7}}\n\n",
			terminalEventLine:   "event: error\n",
			expectedBills:       1,
			expectedInputTokens: 7,
		},
		{
			name: "nested usage fragment is not root usage",
			earlierFrame: "data: {\"choices\":[],\"extra\":\n" +
				"data: {\"usage\":{\"prompt_tokens\":7}}\n" +
				"data: }\n\n",
			terminalEventLine: "event: error\n",
		},
		{
			name:                "rejection usage supersedes its same-frame ordinary prefix",
			earlierFrame:        "event: error\ndata: " + string(sameFramePrefix) + "\n",
			terminalEventLine:   "",
			terminalUsage:       json.RawMessage(`{"prompt_tokens":13}`),
			expectedBills:       1,
			expectedInputTokens: 13,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
			account.Extra = map[string]any{
				openai_compat.ExtraKeyResponsesSupported: false,
			}
			harness := newCyberUsageHandlerHarness(t, account)
			harness.pool.group.Platform = service.PlatformOpenAI
			price := rejectedUsageRequestPrice
			harness.pool.group.ModelPricing = []service.ChannelModelPricing{{
				Models:          []string{"my-model", "gpt-5.4"},
				BillingMode:     service.BillingModePerRequest,
				PerRequestPrice: &price,
			}}
			terminalFields := map[string]any{
				"error": map[string]string{
					"code":    "cyber_policy",
					"message": "Request rejected",
				},
			}
			if test.terminalUsage != nil {
				terminalFields["usage"] = test.terminalUsage
			}
			terminal, err := json.Marshal(terminalFields)
			require.NoError(t, err)
			wire := test.earlierFrame + test.terminalEventLine + "data: " + string(terminal) + "\n\n"
			harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"X-Request-Id": {"req-multiline-rejected-usage"},
					},
					Body: io.NopCloser(strings.NewReader(wire)),
				}
			}
			var request map[string]any
			require.NoError(t, json.Unmarshal([]byte(rejectedUsageChatRequest), &request))
			request["stream"] = true
			body, err := json.Marshal(request)
			require.NoError(t, err)
			c, recorder := harness.pool.newRequest(t, "/v1/chat/completions", string(body))
			harness.direct.ChatCompletions(c)
			require.Contains(t, recorder.Body.String(), test.earlierFrame)
			require.Contains(t, recorder.Body.String(), "Request rejected")
			calls := harness.pool.openAIUpstream.snapshot()
			require.Len(t, calls, 1)
			require.Equal(t, "/v1/chat/completions", calls[0].Path)
			select {
			case <-harness.opsRepo.recorded:
			case <-time.After(5 * time.Second):
				t.Fatal("cyber post-processing did not finish")
			}
			logs := harness.pool.usageRepo.snapshot()
			harness.billingRepo.mu.Lock()
			commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
			harness.billingRepo.mu.Unlock()
			require.Len(t, logs, test.expectedBills)
			require.Len(t, commands, test.expectedBills)
			if test.expectedBills == 1 {
				require.Equal(t, test.expectedInputTokens, logs[0].InputTokens)
				require.InDelta(t, rejectedUsageRequestPrice, commands[0].BalanceCost, 1e-12)
			}
		})
	}
}

func TestOpenAIRejectedUsageKeepsAuthenticationFailureCounters(t *testing.T) {
	for _, route := range []struct {
		name      string
		path      string
		body      string
		direct    func(*OpenAIGatewayHandler, *gin.Context)
		delegated func(*GatewayHandler, *gin.Context)
	}{
		{
			name:      "Responses",
			path:      "/v1/responses",
			body:      rejectedUsageResponsesRequest,
			direct:    (*OpenAIGatewayHandler).Responses,
			delegated: (*GatewayHandler).Responses,
		},
		{
			name:      "Chat",
			path:      "/v1/chat/completions",
			body:      rejectedUsageChatRequest,
			direct:    (*OpenAIGatewayHandler).ChatCompletions,
			delegated: (*GatewayHandler).ChatCompletions,
		},
		{
			name:      "Messages",
			path:      "/v1/messages",
			body:      rejectedUsageMessagesRequest,
			direct:    (*OpenAIGatewayHandler).Messages,
			delegated: (*GatewayHandler).Messages,
		},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, owner := range []struct {
				name         string
				useDelegated bool
			}{
				{name: "dedicated handler"},
				{
					name:         "generic delegated handler",
					useDelegated: true,
				},
			} {
				t.Run(owner.name, func(t *testing.T) {
					account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
					account.Extra = map[string]any{
						openai_compat.ExtraKeyResponsesSupported: true,
					}
					harness := newCyberUsageHandlerHarness(t, account)
					harness.pool.group.Platform = service.PlatformOpenAI
					harness.pool.group.AllowMessagesDispatch = true
					price := rejectedUsageRequestPrice
					harness.pool.group.ModelPricing = []service.ChannelModelPricing{{
						Models:          []string{"my-model", "gpt-5.4"},
						BillingMode:     service.BillingModePerRequest,
						PerRequestPrice: &price,
					}}
					counter := &rejectedUsage403Counter{}
					harness.rateLimits.SetOpenAI403CounterCache(counter)
					const upstreamBody = `{
						"error": {
							"code": "invalid_prompt",
							"message": "Request rejected"
						},
						"usage": {}
					}`
					harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Header: http.Header{
								"Content-Type": {"application/json"},
								"X-Request-Id": {"req-rejected-counter"},
							},
							Body: io.NopCloser(strings.NewReader(upstreamBody)),
						}
					}
					var platforms []string
					if owner.useDelegated {
						harness.pool.group.Platform = service.PlatformComposite
						platforms = []string{service.PlatformAnthropic, service.PlatformOpenAI}
					}
					c, recorder := harness.pool.newRequest(t, route.path, route.body, platforms...)
					if owner.useDelegated {
						route.delegated(harness.pool.handler, c)
					} else {
						route.direct(harness.direct, c)
					}
					require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
					require.Contains(t, recorder.Body.String(), "Request rejected")
					calls := harness.pool.openAIUpstream.snapshot()
					require.Len(t, calls, 1)
					require.Equal(t, "/v1/responses", calls[0].Path)
					require.Len(t, harness.pool.usageRepo.snapshot(), 1)
					harness.billingRepo.mu.Lock()
					commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
					harness.billingRepo.mu.Unlock()
					require.Len(t, commands, 1)
					require.InDelta(t, rejectedUsageRequestPrice, commands[0].BalanceCost, 1e-12)
					require.Zero(t, counter.resets.Load())
				})
			}
		})
	}
}

func TestOpenAIRejectionWithImageKeepsFailureAndReportedUsage(t *testing.T) {
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	for _, test := range []struct {
		name   string
		stream bool
	}{
		{
			name:   "live Responses",
			stream: true,
		},
		{
			name: "Responses SSE buffered to JSON",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := poolOpenAIAccount(cyberUsageFixtureAccountID, cyberUsageFixtureGroupID, 0)
			harness := newCyberUsageHandlerHarness(t, account)
			harness.pool.group.Platform = service.PlatformOpenAI
			price := rejectedUsageRequestPrice
			harness.pool.group.ModelPricing = []service.ChannelModelPricing{{
				Models:          []string{"my-model", "gpt-5.4"},
				BillingMode:     service.BillingModePerRequest,
				PerRequestPrice: &price,
			}}
			counter := &rejectedUsage403Counter{}
			harness.rateLimits.SetOpenAI403CounterCache(counter)
			imageEvent, err := json.Marshal(map[string]any{
				"type": "response.output_item.done",
				"item": map[string]any{
					"id":     "ig_rejected_response",
					"type":   "image_generation_call",
					"status": "completed",
					"result": "ZmluYWw=",
				},
			})
			require.NoError(t, err)
			terminal, err := json.Marshal(struct {
				Type     string          `json:"type"`
				Response json.RawMessage `json:"response"`
			}{
				Type:     "response.failed",
				Response: json.RawMessage(cyberUsageFullFailureResponse),
			})
			require.NoError(t, err)
			wire := "data: " + string(imageEvent) + "\n\ndata: " + string(terminal) + "\n\n"
			harness.pool.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"text/event-stream"},
						"X-Request-Id": {"req-rejected-image"},
					},
					Body: io.NopCloser(strings.NewReader(wire)),
				}
			}
			body, err := json.Marshal(map[string]any{
				"model":  "my-model",
				"input":  "hello",
				"stream": test.stream,
			})
			require.NoError(t, err)
			c, recorder := harness.pool.newRequest(t, "/v1/responses", string(body))
			harness.direct.Responses(c)
			require.Contains(t, recorder.Body.String(), "Request rejected")
			require.NotNil(t, service.GetOpsCyberPolicy(c))
			require.Len(t, harness.pool.openAIUpstream.snapshot(), 1)
			select {
			case <-harness.opsRepo.recorded:
			case <-time.After(5 * time.Second):
				t.Fatal("cyber post-processing did not finish")
			}
			logs := harness.pool.usageRepo.snapshot()
			require.Len(t, logs, 1)
			require.Equal(t, 1, logs[0].ImageCount)
			require.Equal(t, 50, logs[0].InputTokens)
			require.Equal(t, 40, logs[0].OutputTokens)
			harness.billingRepo.mu.Lock()
			commands := append([]*service.UsageBillingCommand(nil), harness.billingRepo.commands...)
			harness.billingRepo.mu.Unlock()
			require.Len(t, commands, 1)
			require.InDelta(t, rejectedUsageRequestPrice, commands[0].BalanceCost, 1e-12)
			require.Zero(t, counter.resets.Load())
		})
	}
}
