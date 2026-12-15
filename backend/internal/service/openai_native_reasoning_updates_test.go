//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorResponsesValidationUsesTheCurrentEffort(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		pinnedEffort  string
		currentEffort string
		rejected      bool
	}{
		{
			name:          "old minimal does not reject an active low",
			pinnedEffort:  "minimal",
			currentEffort: "low",
		},
		{
			name:          "old low does not hide an unsupported active minimal",
			pinnedEffort:  "low",
			currentEffort: "minimal",
			rejected:      true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"model":        "gpt-6.3-astra",
				"stream":       false,
				"instructions": "current effort validation probe",
				"reasoning":    map[string]any{"effort": scenario.pinnedEffort},
				"input": []any{
					map[string]any{
						"type":      "configuration_update",
						"reasoning": map[string]any{"effort": scenario.currentEffort},
					},
					map[string]any{
						"role":    "user",
						"content": "continue",
					},
				},
			})
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(alphaSearchResponsesSSE("current effort reply"))
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			request, response := nativeHTTPContext(body)
			request.Request.URL.Path = "/v1/chat/completions"
			result, err := gateway.ForwardAsChatCompletions(context.Background(), request, openAITokenSourceAccount(), body, "", "")
			if scenario.rejected {
				require.Error(t, err)
				require.Equal(t, http.StatusBadRequest, response.Code)
				require.Empty(t, upstream.requests)
				return
			}
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, scenario.currentEffort, *result.ReasoningEffort)
		})
	}
}

func TestReasoningEffortPolicyUsesCurrentNativeUpdate(t *testing.T) {
	compliantBodies := []struct {
		name string
		body string
	}{
		{
			name: "pinned max",
			body: `{
			  "model": "gpt-6.3-astra",
			  "reasoning": {
			    "effort": "max"
			  },
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "low"
			      }
			    }
			  ]
			}`,
		},
		{
			name: "pinned persistent",
			body: `{
			  "model": "gpt-6.3-astra",
			  "reasoning": {
			    "effort": "disabled"
			  },
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "low"
			      }
			    }
			  ]
			}`,
		},
		{
			name: "historical update and escaped current update",
			body: `{
			  "model": "gpt-6.3-astra",
			  "reasoning": {
			    "effort": "max"
			  },
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "max"
			      }
			    },
			    {
			      "type": "configuration\u005fupdate",
			      "reasoning": {
			        "effort": "low"
			      }
			    }
			  ]
			}`,
		},
	}
	for _, scenario := range compliantBodies {
		t.Run(scenario.name, func(t *testing.T) {
			for _, overLimit := range []string{ReasoningEffortOverLimitDeny, ReasoningEffortOverLimitDowngrade} {
				body := []byte(scenario.body)
				result, changed, err := ApplyReasoningEffortPolicyForProtocol(body, ReasoningEffortInputResponses, "high", nil, overLimit)
				require.NoError(t, err)
				require.False(t, changed)
				require.Equal(t, body, result)
			}
			mappings := []ReasoningEffortMapping{{From: "max", To: ReasoningEffortMappingDeny}}
			result, changed, err := ApplyReasoningEffortPolicyForProtocol([]byte(scenario.body), ReasoningEffortInputResponses, "", mappings, "")
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, scenario.body, string(result))
		})
	}

	t.Run("trailing empty and unknown updates do not hide an active max", func(t *testing.T) {
		body := []byte(`{
		  "model": "gpt-6.3-astra",
		  "reasoning": {
		    "effort": "low"
		  },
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
		        "effort": ""
		      }
		    },
		    {
		      "type": "configuration_update",
		      "reasoning": {
		        "effort": "dis-abled"
		      }
		    },
		    {
		      "type": "configuration_update",
		      "reasoning": {
		        "effort": "n_o_n_e"
		      }
		    },
		    {
		      "type": "configuration_update",
		      "reasoning": {
		        "effort": "unknown"
		      }
		    }
		  ]
		}`)
		_, _, err := ApplyReasoningEffortPolicyForProtocol(body, ReasoningEffortInputResponses, "high", nil, ReasoningEffortOverLimitDeny)
		require.True(t, IsReasoningEffortPolicyDenied(err))
	})

	t.Run("mapping changes only the current effort", func(t *testing.T) {
		body := []byte(`{
		  "model": "gpt-6.3-astra",
		  "reasoning": {
		    "effort": "max"
		  },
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
		        "effort": "low"
		      }
		    }
		  ]
		}`)
		mappings := []ReasoningEffortMapping{{From: "max", To: ReasoningEffortMappingDeny}, {From: "low", To: "medium"}}
		result, changed, err := ApplyReasoningEffortPolicyForProtocol(body, ReasoningEffortInputResponses, "high", mappings, ReasoningEffortOverLimitDeny)
		require.NoError(t, err)
		require.True(t, changed)
		require.JSONEq(t, `{
		  "model": "gpt-6.3-astra",
		  "reasoning": {
		    "effort": "max"
		  },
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
		        "effort": "medium"
		      }
		    }
		  ]
		}`, string(result))
	})

	t.Run("requests without an update still enforce their top level effort", func(t *testing.T) {
		body := []byte(`{
		  "model": "gpt-6.3-astra",
		  "reasoning": {
		    "effort": "max"
		  },
		  "input": "continue"
		}`)
		_, _, err := ApplyReasoningEffortPolicyForProtocol(body, ReasoningEffortInputResponses, "high", nil, ReasoningEffortOverLimitDeny)
		require.True(t, IsReasoningEffortPolicyDenied(err))
	})
}

func TestMappedAstraPersistentUpdateOverridesHistoryBeforeAndAfterSelection(t *testing.T) {
	body := []byte(`{
	  "model": "public",
	  "reasoning": {
	    "effort": "max"
	  },
	  "input": [
	    {
	      "type": "configuration_update",
	      "reasoning": {
	        "effort": "low"
	      }
	    },
	    {
	      "type": "configuration_update",
	      "reasoning": {
	        "effort": "disabled"
	      }
	    }
	  ]
	}`)
	prepared, changed, err := ApplyReasoningEffortPolicyForProtocol(body, ReasoningEffortInputResponses, "high", nil, ReasoningEffortOverLimitDeny)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, body, prepared)
	ctx := WithOpenAIReasoningEffortPolicy(context.Background(), "high", nil, ReasoningEffortOverLimitDeny)
	_, _, err = enforceOpenAIGPT63PersistentCeilingFromContext(ctx, openAITokenSourceAccount(), "gpt-6.3-astra", prepared, ReasoningEffortInputResponses)
	require.True(t, IsReasoningEffortPolicyDenied(err))
}

func TestNativeAstraMinimalPreservesEffortAndExistingSamplingCleanup(t *testing.T) {
	body := []byte(`{
	  "model": "gpt-6.3-astra",
	  "stream": false,
	  "instructions": "native reasoning probe",
	  "reasoning": {
	    "effort": "minimal"
	  },
	  "temperature": 0.7,
	  "top_p": 0.9,
	  "input": [
	    {
	      "role": "user",
	      "content": "continue"
	    }
	  ]
	}`)
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_native_reasoning","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	request, _ := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), request, openAITokenSourceAccount(), body)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	observed := gjson.ParseBytes(upstream.requests[0].body)
	require.Equal(t, "minimal", observed.Get("reasoning.effort").String())
	require.False(t, observed.Get("temperature").Exists())
	require.False(t, observed.Get("top_p").Exists())
}

func TestAstraAPIKeyResponsesSamplingUsesTheCurrentEffort(t *testing.T) {
	body := []byte(`{
	  "model": "gpt-6.3-astra",
	  "stream": false,
	  "reasoning": {
	    "effort": "none"
	  },
	  "temperature": 0.7,
	  "top_p": 0.9,
	  "logprobs": true,
	  "top_logprobs": 2,
	  "include": [
	    "message.output_text.logprobs",
	    "reasoning.encrypted_content"
	  ],
	  "input": [
	    {
	      "type": "configuration_update",
	      "reasoning": {
	        "effort": "low"
	      }
	    },
	    {
	      "role": "user",
	      "content": "continue"
	    }
	  ]
	}`)
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_current_sampling","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
		},
	}
	account := &Account{
		ID:       1,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "test-api-key",
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	request, _ := nativeHTTPContext(body)
	result, err := gateway.Forward(context.Background(), request, account, body)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	observed := gjson.ParseBytes(upstream.requests[0].body)
	require.Equal(t, "none", observed.Get("reasoning.effort").String())
	require.Equal(t, "low", observed.Get("input.0.reasoning.effort").String())
	for _, parameter := range []string{"temperature", "top_p", "logprobs", "top_logprobs"} {
		require.False(t, observed.Get(parameter).Exists(), "unsupported sampling parameter %s", parameter)
	}
	require.JSONEq(t, `["reasoning.encrypted_content"]`, observed.Get("include").Raw)
	require.NotNil(t, result.ReasoningEffort)
	require.Equal(t, "low", *result.ReasoningEffort)
}

func TestAstraRawChatSamplingIgnoresResponsesUpdates(t *testing.T) {
	body := []byte(`{
	  "model": "gpt-6.3-astra",
	  "stream": false,
	  "reasoning_effort": "low",
	  "temperature": 0.7,
	  "top_p": 0.9,
	  "messages": [
	    {
	      "role": "user",
	      "content": "continue"
	    }
	  ],
	  "input": [
	    {
	      "type": "configuration_update",
	      "reasoning": {
	        "effort": "none"
	      }
	    }
	  ]
	}`)
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusOK, `{"id":"chatcmpl_current_sampling","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		},
	}
	gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	request, _ := nativeHTTPContext(body)
	request.Request.URL.Path = "/v1/chat/completions"
	_, err := gateway.forwardAsRawChatCompletions(context.Background(), request, rawChatCompletionsTestAccount(), body, "")
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	observed := gjson.ParseBytes(upstream.requests[0].body)
	require.Equal(t, "low", observed.Get("reasoning_effort").String())
	require.Equal(t, "none", observed.Get("input.0.reasoning.effort").String())
	require.False(t, observed.Get("temperature").Exists())
	require.False(t, observed.Get("top_p").Exists())
}

func TestNativeResponsesResultUsesTheCurrentSentEffort(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		path        string
		passthrough bool
	}{
		{
			name: "device HTTP",
			path: "/v1/responses",
		},
		{
			name:        "passthrough",
			path:        "/v1/responses",
			passthrough: true,
		},
		{
			name: "Cursor Responses shape",
			path: "/v1/chat/completions",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body := []byte(`{
			  "model": "gpt-6.3-astra",
			  "stream": false,
			  "instructions": "current effort probe",
			  "reasoning": {
			    "effort": "max"
			  },
			  "input": [
			    {
			      "type": "configuration_update",
			      "reasoning": {
			        "effort": "low"
			      }
			    },
			    {
			      "role": "user",
			      "content": "continue"
			    }
			  ]
			}`)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if scenario.path == "/v1/chat/completions" {
						return nativeHTTPSSEReply(alphaSearchResponsesSSE("current effort reply"))
					}
					return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_current_effort","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := openAITokenSourceAccount()
			if scenario.passthrough {
				account.Extra["openai_passthrough"] = true
			}
			request, _ := nativeHTTPContext(body)
			var result *OpenAIForwardResult
			var err error
			request.Request.URL.Path = scenario.path
			if scenario.path == "/v1/chat/completions" {
				result, err = gateway.ForwardAsChatCompletions(context.Background(), request, account, body, "", "")
			} else {
				result, err = gateway.Forward(context.Background(), request, account, body)
			}
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "max", gjson.GetBytes(upstream.requests[0].body, "reasoning.effort").String())
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, "low", *result.ReasoningEffort)
		})
	}
}

func TestNativePersistentEffortSurvivesUsageRecording(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		requestedModel string
		initialEffort  string
		updateEffort   string
	}{
		{
			name:           "initial Persistent",
			requestedModel: "gpt-6.3-astra",
			initialEffort:  "disabled",
		},
		{
			name:           "current Persistent update",
			requestedModel: "gpt-6.3-astra",
			initialEffort:  "low",
			updateEffort:   "disabled",
		},
		{
			name:           "initial Persistent through a model alias",
			requestedModel: "public",
			initialEffort:  "disabled",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			input := []any{}
			if scenario.updateEffort != "" {
				input = append(input, map[string]any{
					"type":      "configuration_update",
					"reasoning": map[string]any{"effort": scenario.updateEffort},
				})
			}
			input = append(input, map[string]any{
				"role":    "user",
				"content": "continue",
			})
			requestBody := map[string]any{
				"model":        scenario.requestedModel,
				"stream":       false,
				"instructions": "persistent recording probe",
				"reasoning":    map[string]any{"effort": scenario.initialEffort},
				"input":        input,
			}
			body, err := json.Marshal(requestBody)
			require.NoError(t, err)
			disabled := "disabled"
			requested := CanonicalRequestedReasoningEffort(body, ReasoningEffortInputResponses, scenario.requestedModel)
			require.Equal(t, &disabled, requested)
			require.Equal(t, &disabled, CanonicalRequestedReasoningEffortWithFields(body, scenario.initialEffort, "", "", scenario.requestedModel))
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_persistent_recording","output":[],"usage":{"input_tokens":20,"output_tokens":10}}`)
				},
			}
			account := openAITokenSourceAccount()
			account.Credentials["model_mapping"] = map[string]any{scenario.requestedModel: "gpt-6.3-astra"}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			request, _ := nativeHTTPContext(body)
			result, err := gateway.Forward(context.Background(), request, account, body)
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			observed := newOpenAIRequestView(upstream.requests[0].body)
			require.Equal(t, "gpt-6.3-astra", observed.Model)
			require.Equal(t, &disabled, extractOpenAIReasoningEffortFromView(observed, observed.Model))
			require.Equal(t, &disabled, result.ReasoningEffort)
			result.RequestedReasoningEffort = requested
			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			recorder := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			err = recorder.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result:  result,
				APIKey:  &APIKey{ID: 10},
				User:    &User{ID: 20},
				Account: account,
			})
			require.NoError(t, err)
			require.NotNil(t, usageRepo.lastLog)
			require.Equal(t, &disabled, usageRepo.lastLog.ReasoningEffort)
			require.Equal(t, &disabled, usageRepo.lastLog.RequestedReasoningEffort)
			require.Positive(t, usageRepo.lastLog.TotalCost)
		})
	}
}

func TestCompactFallbackToAstraEnforcesPersistentCeiling(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		overLimit   string
		passthrough bool
	}{
		{
			name:      "native deny",
			overLimit: ReasoningEffortOverLimitDeny,
		},
		{
			name:      "native downgrade",
			overLimit: ReasoningEffortOverLimitDowngrade,
		},
		{
			name:        "passthrough deny",
			overLimit:   ReasoningEffortOverLimitDeny,
			passthrough: true,
		},
		{
			name:        "passthrough downgrade",
			overLimit:   ReasoningEffortOverLimitDowngrade,
			passthrough: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body := []byte(`{
			  "model": "gpt-6.2-astra",
			  "stream": false,
			  "instructions": "compact reasoning probe",
			  "reasoning": {
			    "effort": "disabled"
			  },
			  "input": [
			    {
			      "role": "user",
			      "content": "continue"
			    },
			    {
			      "type": "compaction_trigger"
			    }
			  ]
			}`)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(attempt int) *http.Response {
					if attempt == 1 {
						return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)
					}
					return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_compact_reasoning","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra"}},
				httpUpstream: upstream,
			}
			request, response := nativeHTTPContext(body)
			MarkOpenAINativeCompactionV2(request)
			ctx := WithOpenAIReasoningEffortPolicy(context.Background(), "high", nil, scenario.overLimit)
			account := openAITokenSourceAccount()
			if scenario.passthrough {
				account.Extra["openai_passthrough"] = true
			}
			result, err := gateway.Forward(ctx, request, account, body)
			if scenario.overLimit == ReasoningEffortOverLimitDeny {
				require.True(t, IsReasoningEffortPolicyDenied(err))
				require.Equal(t, http.StatusForbidden, response.Code)
				require.Len(t, upstream.requests, 1)
				return
			}
			require.NoError(t, err)
			require.Len(t, upstream.requests, 2)
			observed := gjson.ParseBytes(upstream.requests[1].body)
			require.Equal(t, "gpt-6.3-astra", observed.Get("model").String())
			require.Equal(t, "high", observed.Get("reasoning.effort").String())
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, "high", *result.ReasoningEffort)
			require.Equal(t, "compaction_trigger", observed.Get("input.1.type").String())
		})
	}
}
