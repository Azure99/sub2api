//go:build unit

package handler

import (
	"net/http"
	"testing"

	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRequestedEffortUsageFollowsTheAcceptedProtocol(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, scenario := range []struct {
		name       string
		path       string
		body       string
		wantEffort string
	}{
		{
			name: "Chat ignores disabled in extra input",
			path: "/v1/chat/completions",
			body: `{
			  "model": "my-model",
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "reasoning_effort": "low",
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "disabled"
			      }
			    }
			  ]
			}`,
			wantEffort: "low",
		},
		{
			name: "Chat ignores recognized update followed by unknown",
			path: "/v1/chat/completions",
			body: `{
			  "model": "my-model",
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "reasoning_effort": "low",
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "max"
			      }
			    },
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "unknown"
			      }
			    }
			  ]
			}`,
			wantEffort: "low",
		},
		{
			name: "Messages ignores disabled in extra input",
			path: "/v1/messages",
			body: `{
			  "model": "my-model",
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ],
			  "max_tokens": 64,
			  "output_config": {
			    "effort": "low"
			  },
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "disabled"
			      }
			    }
			  ]
			}`,
			wantEffort: "low",
		},
		{
			name: "Cursor keeps the current Responses update",
			path: "/v1/chat/completions",
			body: `{
			  "model": "my-model",
			  "reasoning": {
			    "effort": "low"
			  },
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "high"
			      }
			    },
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "unknown"
			      }
			    },
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ]
			}`,
			wantEffort: "high",
		},
		{
			name: "Responses keeps the current update with extra messages",
			path: "/v1/responses",
			body: `{
			  "model": "my-model",
			  "messages": [],
			  "reasoning": {
			    "effort": "low"
			  },
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "disabled"
			      }
			    },
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "unknown"
			      }
			    },
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ]
			}`,
			wantEffort: "disabled",
		},
	} {
		for _, handlerMode := range []string{"dedicated", "generic"} {
			t.Run(handlerMode+"/"+scenario.name, func(t *testing.T) {
				account := poolOpenAIAccount(44101, 41011, 0)
				delete(account.Credentials, "base_url")
				account.Credentials["model_mapping"] = map[string]any{"my-model": model}
				harness := newCompositePoolMessagesHarness(t, []*service.Account{account})
				harness.group.AllowMessagesDispatch = true
				harness.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
					if scenario.path == "/v1/responses" {
						return openAIResponsesOKResponse(model, 5, 3)
					}
					return openAIResponsesSSEOKResponse(model)
				}
				request, recorder := harness.newRequest(t, scenario.path, scenario.body,
					service.PlatformAnthropic, service.PlatformOpenAI)
				var serve func(*gin.Context)
				if handlerMode == "dedicated" {
					request, recorder = newAstraProFailoverContext(t, scenario.body)
					request.Request.URL.Path = scenario.path
					apiKey, ok := middleware.GetAPIKeyFromContext(request)
					require.True(t, ok)
					apiKey.Group.AllowMessagesDispatch = true
					cfg := harness.handler.cfg
					gateway := service.NewOpenAIGatewayService(
						&grokCredentialHandlerRepo{accounts: []service.Account{*account}}, harness.usageRepo,
						nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil),
						nil, nil, harness.openAIUpstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
					)
					handler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil),
						harness.handler.billingCacheService, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
						nil, nil, nil, nil, cfg)
					switch scenario.path {
					case "/v1/chat/completions":
						serve = handler.ChatCompletions
					case "/v1/messages":
						serve = handler.Messages
					case "/v1/responses":
						serve = handler.Responses
					}
				} else {
					switch scenario.path {
					case "/v1/chat/completions":
						serve = harness.handler.ChatCompletions
					case "/v1/messages":
						serve = harness.handler.Messages
					case "/v1/responses":
						serve = harness.handler.Responses
					}
				}
				serve(request)

				require.Equal(t, http.StatusOK, recorder.Code, "response=%s calls=%+v", recorder.Body.String(), harness.openAIUpstream.snapshot())
				calls := harness.openAIUpstream.snapshot()
				require.Len(t, calls, 1)
				require.Contains(t, calls[0].Path, "/responses")
				if scenario.wantEffort == "low" {
					require.Equal(t, "low", gjson.GetBytes(calls[0].Body, "reasoning.effort").String())
					require.NotContains(t, string(calls[0].Body), "configuration_update")
				} else {
					require.JSONEq(t, gjson.Get(scenario.body, "input").Raw, gjson.GetBytes(calls[0].Body, "input").Raw)
				}
				logs := harness.usageRepo.snapshot()
				require.Len(t, logs, 1)
				require.Equal(t, 5, logs[0].InputTokens)
				require.Equal(t, 3, logs[0].OutputTokens)
				require.NotNil(t, logs[0].ReasoningEffort)
				require.NotNil(t, logs[0].RequestedReasoningEffort)
				t.Logf("usage requested=%s forwarded=%s", *logs[0].RequestedReasoningEffort, *logs[0].ReasoningEffort)
				require.Equal(t, scenario.wantEffort, *logs[0].ReasoningEffort)
				require.Equal(t, scenario.wantEffort, *logs[0].RequestedReasoningEffort)
			})
		}
	}
}
