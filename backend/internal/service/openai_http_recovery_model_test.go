//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDeviceHTTPRecoveryChannelAdmissionMatchesActualForwardModel(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		endpoint         OpenAIHTTPRecoveryEndpoint
		bodyModel        string
		schedulingModel  string
		messagesDefault  string
		accountMapping   map[string]any
		compactModel     string
		legacyCompact    bool
		personalToken    bool
		upstreamModel    string
		forbiddenPricing string
	}{
		{
			name:            "Messages normalizes its input even without a group default",
			endpoint:        OpenAIHTTPRecoveryMessages,
			bodyModel:       "gpt-5.4-high",
			schedulingModel: "gpt-5.4",
			accountMapping: map[string]any{
				"gpt-5.4-high": "gpt-5.4",
				"gpt-5.4":      "gpt-5.4-mini",
			},
			upstreamModel:    "gpt-5.4-mini",
			forbiddenPricing: "gpt-5.4",
		},
		{
			name:            "Messages preserves the mapping input used by its actual normalizer",
			endpoint:        OpenAIHTTPRecoveryMessages,
			bodyModel:       "openai/GPT-6.2-SOL",
			schedulingModel: "gpt-6.2-sol",
			messagesDefault: "gpt-5.3",
			accountMapping: map[string]any{
				"openai/GPT-6.2-SOL": "gpt-5.4-mini",
				"gpt-6.2-sol":        "gpt-5.4",
			},
			upstreamModel:    "gpt-5.4-mini",
			forbiddenPricing: "gpt-5.4",
		},
		{
			name:             "Messages default is normalized to the final wire model",
			endpoint:         OpenAIHTTPRecoveryMessages,
			bodyModel:        "claude-sonnet-4-5",
			schedulingModel:  "gpt-5.3",
			messagesDefault:  "gpt-5.3",
			upstreamModel:    "gpt-5.3-codex",
			forbiddenPricing: "gpt-5.3",
		},
		{
			name:            "Chat retains its own account mapping input",
			endpoint:        OpenAIHTTPRecoveryChatCompletions,
			bodyModel:       "gpt-5.4-high",
			schedulingModel: "gpt-5.4",
			accountMapping: map[string]any{
				"gpt-5.4-high": "gpt-5.4-mini",
				"gpt-5.4":      "gpt-5.4",
			},
			upstreamModel:    "gpt-5.4-mini",
			forbiddenPricing: "gpt-5.4",
		},
		{
			name:            "Chat preserves whitespace in the actual channel body",
			endpoint:        OpenAIHTTPRecoveryChatCompletions,
			bodyModel:       " route ",
			schedulingModel: "route",
			accountMapping: map[string]any{
				"route": "gpt-5.4-mini",
				"*":     "gpt-5.4",
			},
			upstreamModel:    "gpt-5.4",
			forbiddenPricing: "gpt-5.4-mini",
		},
		{
			name:            "Messages preserves non-GPT channel model whitespace",
			endpoint:        OpenAIHTTPRecoveryMessages,
			bodyModel:       " route ",
			schedulingModel: "route",
			accountMapping: map[string]any{
				"route": "gpt-5.4-mini",
				"*":     "gpt-5.4",
			},
			upstreamModel:    "gpt-5.4",
			forbiddenPricing: "gpt-5.4-mini",
		},
		{
			name:            "generic Messages reparses the channel body before forwarding",
			endpoint:        OpenAIHTTPRecoveryGenericMessages,
			bodyModel:       "route[1m]",
			schedulingModel: "route",
			accountMapping: map[string]any{
				"route[1m]": "gpt-5.4",
				"route":     "gpt-5.4-mini",
			},
			upstreamModel:    "gpt-5.4-mini",
			forbiddenPricing: "gpt-5.4",
		},
		{
			name:            "dedicated Messages does not reparse the channel body",
			endpoint:        OpenAIHTTPRecoveryMessages,
			bodyModel:       "route[1m]",
			schedulingModel: "route",
			accountMapping: map[string]any{
				"route[1m]": "gpt-5.4",
				"route":     "gpt-5.4-mini",
			},
			upstreamModel:    "gpt-5.4",
			forbiddenPricing: "gpt-5.4-mini",
		},
		{
			name:            "PAT alpha hosted search uses the search model pipeline",
			endpoint:        OpenAIHTTPRecoveryAlphaSearch,
			bodyModel:       "gpt-5.4-high",
			schedulingModel: "gpt-5.4",
			personalToken:   true,
			accountMapping: map[string]any{
				"gpt-5.4-high": "gpt-5.4-mini",
				"gpt-5.4":      "gpt-5.4",
			},
			upstreamModel:    "gpt-5.4-mini",
			forbiddenPricing: "gpt-5.4",
		},
		{
			name:            "alpha trims its original mapping input",
			endpoint:        OpenAIHTTPRecoveryAlphaSearch,
			bodyModel:       " route ",
			schedulingModel: "route",
			personalToken:   true,
			accountMapping: map[string]any{
				"route": "gpt-5.4-mini",
				"*":     "gpt-5.4",
			},
			upstreamModel:    "gpt-5.4-mini",
			forbiddenPricing: "gpt-5.4",
		},
		{
			name:             "legacy compact admits its configured first model",
			endpoint:         OpenAIHTTPRecoveryResponses,
			bodyModel:        "gpt-5.4",
			schedulingModel:  "gpt-5.4",
			compactModel:     "gpt-5.4-mini",
			legacyCompact:    true,
			upstreamModel:    "gpt-5.4-mini",
			forbiddenPricing: "gpt-5.4",
		},
		{
			name:             "Responses image-only model uses the text driver on the wire",
			endpoint:         OpenAIHTTPRecoveryResponses,
			bodyModel:        "gpt-image-1",
			schedulingModel:  "gpt-image-1",
			upstreamModel:    openAIImagesResponsesMainModelValue(),
			forbiddenPricing: "gpt-image-1",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Schedulable = true
			account.Extra["openai_compact_supported"] = true
			if scenario.accountMapping != nil {
				account.Credentials["model_mapping"] = scenario.accountMapping
			}
			if scenario.personalToken {
				account.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
				account.Credentials["access_token"] = "at-model-admission-test"
			}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if scenario.endpoint == OpenAIHTTPRecoveryAlphaSearch {
						return nativeHTTPSSEReply(alphaSearchResponsesSSE("search result"))
					}
					if scenario.legacyCompact {
						return nativeHTTPJSONResponse(http.StatusOK, `{
						  "id": "resp_model",
						  "status": "completed",
						  "model": "gpt-5.4-mini",
						  "output": [],
						  "usage": {
						    "input_tokens": 1,
						    "output_tokens": 1
						  }
						}`)
					}
					return nativeHTTPSSEReply(bufferedItemsSSE(bufferedHostedItemsCompleted))
				},
			}
			channel := Channel{
				ID:                 1,
				Status:             StatusActive,
				GroupIDs:           []int64{poolAttemptGroupID},
				RestrictModels:     true,
				BillingModelSource: BillingModelSourceUpstream,
				ModelMapping: map[string]map[string]string{
					PlatformOpenAI: {scenario.schedulingModel: scenario.bodyModel},
				},
				ModelPricing: []ChannelModelPricing{
					{
						Platform: PlatformOpenAI,
						Models:   []string{scenario.upstreamModel},
					},
				},
			}
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{
					RunMode: config.RunModeSimple,
					Gateway: config.GatewayConfig{OpenAICompactModel: scenario.compactModel},
				},
				accountRepo: &httpRecoveryReadRepository{
					accounts: map[int64]*Account{account.ID: account},
				},
				channelService: newPoolAttemptChannelService(t, channel),
				httpUpstream:   upstream,
			}
			groupID := poolAttemptGroupID
			request := OpenAIAccountScheduleRequest{
				GroupID:         &groupID,
				StickyAccountID: account.ID,
				RequestedModel:  scenario.schedulingModel,
				RequireCompact:  scenario.legacyCompact,
				HTTPRecoveryModel: OpenAIHTTPRecoveryModel{
					ClientRequestedModel: scenario.schedulingModel,
					ChannelInputModel:    scenario.schedulingModel,
					Endpoint:             scenario.endpoint,
					MessagesDefaultModel: scenario.messagesDefault,
				},
			}
			selection, _, err := gateway.SelectOpenAIHTTPRecoveryAccount(context.Background(), request)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.Equal(t, account.ID, selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}

			bodyFields := map[string]any{
				"model":  scenario.bodyModel,
				"stream": false,
			}
			switch scenario.endpoint {
			case OpenAIHTTPRecoveryMessages, OpenAIHTTPRecoveryGenericMessages, OpenAIHTTPRecoveryChatCompletions:
				bodyFields["messages"] = []any{
					map[string]any{
						"role":    "user",
						"content": "hello",
					},
				}
				bodyFields["max_tokens"] = 64
			case OpenAIHTTPRecoveryAlphaSearch:
				bodyFields["commands"] = map[string]any{
					"search_query": []any{
						map[string]any{"q": "OpenAI models"},
					},
				}
			default:
				bodyFields["input"] = "hello"
			}
			body, err := json.Marshal(bodyFields)
			require.NoError(t, err)
			if scenario.endpoint == OpenAIHTTPRecoveryGenericMessages {
				// Use the same parse/ReplaceBody path as the generic handler rather
				// than applying its model normalization directly in this test.
				parsed, parseErr := ParseGatewayRequest(NewRequestBodyRef(body), domain.PlatformAnthropic)
				require.NoError(t, parseErr)
				require.NoError(t, parsed.ReplaceBody(body))
				body = parsed.Body.Bytes()
			}
			requestContext, _ := nativeHTTPContext(body)
			if scenario.legacyCompact {
				requestContext.Request.URL.Path = "/v1/responses/compact"
			}
			switch scenario.endpoint {
			case OpenAIHTTPRecoveryMessages, OpenAIHTTPRecoveryGenericMessages:
				_, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, selection.Account, body, "", scenario.messagesDefault)
			case OpenAIHTTPRecoveryChatCompletions:
				_, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, selection.Account, body, "", "")
			case OpenAIHTTPRecoveryAlphaSearch:
				_, _, err = gateway.ForwardAlphaSearch(context.Background(), requestContext, selection.Account, body)
			default:
				_, err = gateway.Forward(context.Background(), requestContext, selection.Account, body)
			}
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, scenario.upstreamModel, gjson.GetBytes(upstream.requests[0].body, "model").String())

			channel.ModelPricing[0].Models = []string{scenario.forbiddenPricing}
			gateway.channelService = newPoolAttemptChannelService(t, channel)
			latest, err := gateway.RecheckOpenAIHTTPRecoveryAccountFromDB(context.Background(), account, request)
			require.NoError(t, err)
			require.Nil(t, latest, "a price for the other model must not admit this wire model")
			require.Len(t, upstream.requests, 1)
		})
	}
}
