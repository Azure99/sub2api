//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const compatAccountingDetailedUsage = `{
	"input_tokens":100,
	"output_tokens":20,
	"cache_read_input_tokens":50,
	"input_tokens_details":{
		"image_tokens":8,
		"cache_write_tokens":30,
		"cache_write_tokens_details":{"ttl_30m_tokens":10,"ttl_12h_tokens":20}
	},
	"output_tokens_details":{"image_tokens":3}
}`

type compatAccountingBridgeFixture struct {
	name    string
	path    string
	stream  bool
	forward func(
		gateway *OpenAIGatewayService,
		ctx context.Context,
		requestContext *gin.Context,
		account *Account,
		body []byte,
		promptCacheKey string,
		defaultMappedModel string,
	) (*OpenAIForwardResult, error)
}

func TestCompatBridgesPreserveRawAccountingUsage(t *testing.T) {
	for _, bridge := range []compatAccountingBridgeFixture{
		{
			name:    "chat completions",
			path:    "/v1/chat/completions",
			forward: (*OpenAIGatewayService).ForwardAsChatCompletions,
		},
		{
			name:    "messages",
			path:    "/v1/messages",
			forward: (*OpenAIGatewayService).ForwardAsAnthropic,
		},
	} {
		for _, responseMode := range []struct {
			name          string
			stream        bool
			terminalAtEOF bool
		}{
			{
				name:   "stream",
				stream: true,
			},
			{
				name: "buffered",
			},
			{
				name:          "buffered terminal at EOF",
				terminalAtEOF: true,
			},
		} {
			for _, usageLocation := range []struct {
				name                string
				responseUsage       any
				eventUsage          any
				progressiveUsage    any
				escapeUsageProperty bool
			}{
				{
					name:          "terminal response",
					responseUsage: json.RawMessage(compatAccountingDetailedUsage),
				},
				{
					name:       "terminal event",
					eventUsage: json.RawMessage(compatAccountingDetailedUsage),
				},
				{
					name: "progressive before zero terminal",
					responseUsage: map[string]any{
						"input_tokens":  0,
						"output_tokens": 0,
					},
					progressiveUsage: json.RawMessage(compatAccountingDetailedUsage),
				},
				{
					name:                "escaped terminal usage",
					responseUsage:       json.RawMessage(compatAccountingDetailedUsage),
					escapeUsageProperty: true,
				},
				{
					name:          "root empty before terminal response",
					responseUsage: json.RawMessage(compatAccountingDetailedUsage),
					eventUsage:    map[string]any{},
				},
			} {
				t.Run(bridge.name+"/"+responseMode.name+"/"+usageLocation.name, func(t *testing.T) {
					terminalResponse := map[string]any{
						"id":     "resp_accounting",
						"model":  "gpt-6.3-astra",
						"status": "completed",
						"output": []any{map[string]any{
							"type":   "message",
							"id":     "msg_accounting",
							"role":   "assistant",
							"status": "completed",
							"content": []any{map[string]any{
								"type": "output_text",
								"text": "complete",
							}},
						}},
					}
					terminalEvent := map[string]any{
						"type":     "response.completed",
						"response": terminalResponse,
					}
					events := []string{
						`{"type":"response.created","response":{"id":"resp_accounting","model":"gpt-6.3-astra","status":"in_progress","output":[]}}`,
						`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"complete"}`,
					}
					if usageLocation.responseUsage != nil {
						terminalResponse["usage"] = usageLocation.responseUsage
					}
					if usageLocation.eventUsage != nil {
						terminalEvent["usage"] = usageLocation.eventUsage
					}
					if usageLocation.progressiveUsage != nil {
						progressive, err := json.Marshal(map[string]any{
							"type":  "response.in_progress",
							"usage": usageLocation.progressiveUsage,
						})
						require.NoError(t, err)
						events = append(events, string(progressive))
					}
					terminal, err := json.Marshal(terminalEvent)
					require.NoError(t, err)
					if usageLocation.escapeUsageProperty {
						// Encode the same JSON property using a legal escaped key.
						terminal = bytes.Replace(terminal, []byte(`"usage"`), []byte(`"us\u0061ge"`), 1)
						require.Contains(t, string(terminal), `"us\u0061ge"`)
					}
					events = append(events, string(terminal))
					upstreamWire := bufferedItemsSSE(events...)
					if responseMode.terminalAtEOF {
						upstreamWire = strings.TrimRight(upstreamWire, "\n")
					}
					fixture := bridge
					fixture.stream = responseMode.stream
					result, err, _ := forwardCompatAccountingFixture(t, fixture, upstreamWire)

					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, OpenAIUsage{
						InputTokens:                 100,
						OutputTokens:                20,
						CacheReadInputTokens:        50,
						CacheCreationInputTokens:    30,
						CacheCreation30mInputTokens: 10,
						CacheCreation12hInputTokens: 20,
						ImageInputTokens:            8,
						ImageOutputTokens:           3,
					}, result.Usage)
				})
			}
		}
	}
}

func TestCompatBridgesKeepBillingFieldsOnPartialFailure(t *testing.T) {
	upstreamEvents := []map[string]any{
		{
			"type": "response.created",
			"response": map[string]any{
				"id":           "resp_partial_accounting",
				"model":        "gpt-6.3-astra",
				"service_tier": "priority",
				"status":       "in_progress",
				"output":       []any{},
			},
		},
		{
			"type":          "response.output_text.delta",
			"output_index":  0,
			"content_index": 0,
			"delta":         "partial",
		},
		{
			"type": "response.failed",
			"response": map[string]any{
				"id":           "resp_partial_accounting",
				"model":        "gpt-6.3-astra",
				"service_tier": "priority",
				"status":       "failed",
				"error": map[string]any{
					"type":    "server_error",
					"code":    "server_error",
					"message": "failed after partial output",
				},
				"usage": map[string]any{
					"input_tokens":  100,
					"output_tokens": 20,
				},
			},
		},
	}
	var events []string
	for _, event := range upstreamEvents {
		payload, err := json.Marshal(event)
		require.NoError(t, err)
		events = append(events, string(payload))
	}
	upstreamWire := bufferedItemsSSE(events...)
	for _, fixture := range []compatAccountingBridgeFixture{
		{
			name:    "chat completions",
			path:    "/v1/chat/completions",
			stream:  true,
			forward: (*OpenAIGatewayService).ForwardAsChatCompletions,
		},
		{
			name:    "messages",
			path:    "/v1/messages",
			stream:  true,
			forward: (*OpenAIGatewayService).ForwardAsAnthropic,
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			result, err, upstreamBody := forwardCompatAccountingFixture(t, fixture, upstreamWire)

			require.Error(t, err)
			require.NotNil(t, result)
			require.Equal(t, 100, result.Usage.InputTokens)
			require.Equal(t, 20, result.Usage.OutputTokens)
			require.NotNil(t, result.ServiceTier)
			require.Equal(t, "priority", *result.ServiceTier)
			require.Equal(t, "priority", gjson.GetBytes(upstreamBody, "service_tier").String())
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, "high", gjson.GetBytes(upstreamBody, "reasoning.effort").String())
			require.Equal(t, "high", *result.ReasoningEffort)
		})
	}
}

func TestOpenAISSEUsageReadsEscapedPropertyNames(t *testing.T) {
	payload := []byte(`{"type":"response.in_progress","us\u0061ge":{"input_tokens":100,"output_tokens":20}}`)
	var usage OpenAIUsage
	gateway := &OpenAIGatewayService{}

	gateway.parseSSEUsageBytesWithType(payload, "response.in_progress", &usage)

	require.Equal(t, 100, usage.InputTokens)
	require.Equal(t, 20, usage.OutputTokens)
}

func TestRawUsageReadersKeepRootUsagePriority(t *testing.T) {
	payload := []byte(`{"type":"response.completed","usage":{},"response":{"usage":{"input_tokens":100,"output_tokens":20}}}`)
	usage, present := extractOpenAIUsageFromJSONBytes(payload)
	require.True(t, present)
	require.Zero(t, usage.InputTokens)
	require.Zero(t, usage.OutputTokens)
	var streamUsage OpenAIUsage
	gateway := &OpenAIGatewayService{}
	gateway.parseSSEUsageBytesWithType(payload, "response.completed", &streamUsage)
	require.Zero(t, streamUsage.InputTokens)
	require.Zero(t, streamUsage.OutputTokens)
}

func forwardCompatAccountingFixture(t *testing.T, fixture compatAccountingBridgeFixture, upstreamWire string) (*OpenAIForwardResult, error, []byte) {
	t.Helper()
	requestBody := map[string]any{
		"model":  "gpt-6.3-astra",
		"stream": fixture.stream,
		"messages": []any{map[string]any{
			"role":    "user",
			"content": "hello",
		}},
	}
	requestHeaders := http.Header{}
	switch fixture.path {
	case "/v1/messages":
		requestBody["max_tokens"] = 1024
		requestBody["output_config"] = map[string]any{"effort": "high"}
		requestHeaders.Set("anthropic-beta", claude.BetaFastMode)
	case "/v1/chat/completions":
		requestBody["reasoning_effort"] = "high"
		requestBody["service_tier"] = "priority"
	default:
		t.Fatalf("unsupported accounting fixture path: %s", fixture.path)
	}
	body, err := json.Marshal(requestBody)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	requestContext, _ := gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(http.MethodPost, fixture.path, bytes.NewReader(body))
	requestContext.Request.Header = requestHeaders
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamWire)),
	}}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID:          601,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":      "accounting-fixture",
			"api_protocol": "responses",
		},
	}
	result, err := fixture.forward(gateway, context.Background(), requestContext, account, body, "", "")
	return result, err, upstream.lastBody
}
