//go:build unit

package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func nativeGuardianRouteRequest(t *testing.T) ([]byte, http.Header) {
	t.Helper()
	turnMetadata, err := json.Marshal(map[string]string{
		"installation_id": "native-installation",
		"session_id":      "native-session",
		"thread_id":       "native-thread",
		"window_id":       "native-window",
		"turn_id":         "native-turn",
		"request_kind":    "turn",
		"thread_source":   "guardian_review",
		"turn_trigger":    "guardian_review",
		"subagent_kind":   "guardian",
		"model":           "codex-auto-review",
	})
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"model":        "codex-auto-review",
		"stream":       true,
		"store":        false,
		"tool_choice":  "auto",
		"service_tier": "priority",
		"instructions": "Review the supplied tool request.",
		"input": []any{
			map[string]any{
				"role":    "user",
				"content": "Check this request.",
			},
		},
		"client_metadata": map[string]string{
			"x-codex-installation-id": "native-installation",
			"session_id":              "native-session",
			"thread_id":               "native-thread",
			"turn_id":                 "native-turn",
			"x-codex-window-id":       "native-window",
			"x-openai-subagent":       "guardian",
			"x-codex-turn-metadata":   string(turnMetadata),
		},
	})
	require.NoError(t, err)
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("User-Agent", "codex_vscode/0.177.4")
	headers.Set("session-id", "native-session")
	headers.Set("thread-id", "native-thread")
	headers.Set("x-client-request-id", "native-thread")
	headers.Set("x-codex-window-id", "native-window")
	headers.Set("x-openai-subagent", "guardian")
	headers.Set("x-codex-turn-metadata", string(turnMetadata))
	return body, headers
}

func TestRegisteredGuardianResponsesPreservesEvidenceBeforeCompositeDispatch(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		path         string
		publicAlias  string
		mixedPool    bool
		wantReviewer bool
	}{
		{
			name:        "explicit alias cannot repair the original model conflict",
			path:        "/v1/responses",
			publicAlias: "public-review-alias",
		},
		{
			name:         "mixed family pool delegates a native reviewer to OpenAI device",
			path:         "/backend-api/codex/responses",
			mixedPool:    true,
			wantReviewer: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body, headers := nativeGuardianRouteRequest(t)
			resolver := service.NewCompositeRouteResolver(nil)
			if scenario.publicAlias != "" {
				var err error
				body, err = sjson.SetBytes(body, "model", scenario.publicAlias)
				require.NoError(t, err)
				resolver = service.NewCompositeRouteResolver(compositeRouteRepoStub{
					routes: []service.CompositeModelRoute{{
						GroupID:        attemptPolicyGroupID,
						PublicModel:    scenario.publicAlias,
						MatchType:      service.CompositeRouteMatchExact,
						TargetPlatform: service.PlatformOpenAI,
						Endpoint:       service.CompositeRouteEndpointResponses,
						UpstreamModel:  "codex-auto-review",
						Enabled:        true,
					}},
				})
			}
			const deviceAccountID = int64(4334)
			deviceAccount := newAttemptPolicyAccount(deviceAccountID, service.PlatformOpenAI, 1,
				map[string]any{"codex-auto-review": "codex-auto-review"})
			deviceAccount.Type = service.AccountTypeOAuth
			deviceAccount.Credentials = map[string]any{
				"access_token":       "owner-access",
				"refresh_token":      "owner-refresh",
				"chatgpt_account_id": "owner-workspace",
				"chatgpt_user_id":    "owner-user",
				"model_mapping":      map[string]any{"codex-auto-review": "codex-auto-review"},
			}
			deviceAccount.Extra = map[string]any{"codex_fingerprint_mode": "device"}
			accounts := []service.Account{deviceAccount}
			if scenario.mixedPool {
				anthropicAccount := newAttemptPolicyAccount(4333, service.PlatformAnthropic, 2,
					map[string]any{"codex-auto-review": "claude-sonnet-4-5"})
				anthropicAccount.AccountGroups[0].Priority = 2
				accounts = append(accounts, anthropicAccount)
			}
			completedJSON, err := json.Marshal(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     "resp_registered_guardian",
					"model":  "codex-auto-review",
					"status": "completed",
					"output": []any{},
					"usage": map[string]int{
						"input_tokens":  1,
						"output_tokens": 1,
					},
				},
			})
			require.NoError(t, err)
			upstream := &attemptPolicyUpstream{
				response: compositeDispatchResponse("text/event-stream", fmt.Sprintf("data: %s\n\n", completedJSON)),
			}
			inputPrice := 2.5
			outputPrice := 10.0
			pricedModels := []string{"codex-auto-review"}
			if scenario.publicAlias != "" {
				pricedModels = append(pricedModels, scenario.publicAlias)
			}
			router := newCompositePoolAttemptPolicyRouter(t, attemptPolicyRouterInput{
				accounts:          accounts,
				upstream:          upstream,
				compositeResolver: resolver,
				quotaCache: &attemptPolicyQuotaCache{
					entries: map[string]*service.UserPlatformQuotaCacheEntry{
						service.PlatformOpenAI:    allowedAttemptPolicyEntry(time.Now()),
						service.PlatformAnthropic: allowedAttemptPolicyEntry(time.Now()),
					},
				},
				channel: &service.Channel{
					ID:       1,
					Status:   service.StatusActive,
					GroupIDs: []int64{attemptPolicyGroupID},
					ModelPricing: []service.ChannelModelPricing{{
						Platform:    service.PlatformOpenAI,
						Models:      pricedModels,
						BillingMode: service.BillingModeToken,
						InputPrice:  &inputPrice,
						OutputPrice: &outputPrice,
					}},
				},
				groupMutate: func(group *service.Group) {
					group.Hydrated = true
					group.ForceOpenAIFast = true
				},
			})
			if scenario.mixedPool {
				decision, err := resolver.Resolve(context.Background(), attemptPolicyGroupID, "codex-auto-review", service.CompositeRouteEndpointResponses)
				require.NoError(t, err)
				require.Equal(t, service.CompositeRouteSourceAccountPool, decision.Source)
				require.ElementsMatch(t, []string{service.PlatformOpenAI, service.PlatformAnthropic}, decision.CandidatePlatforms)
			}
			request := httptest.NewRequest(http.MethodPost, scenario.path, strings.NewReader(string(body)))
			request.Header = headers
			recorder := httptest.NewRecorder()

			router.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			captured := upstream.snapshot()
			require.Len(t, captured, 1, recorder.Body.String())
			require.Equal(t, deviceAccountID, captured[0].accountID)
			require.Equal(t, "/backend-api/codex/responses", captured[0].path)
			require.Equal(t, "codex-auto-review", gjson.GetBytes(captured[0].body, "model").String())
			if scenario.wantReviewer {
				require.Equal(t, []string{"reviewer"}, captured[0].headers.Values("x-codex-guardian"))
				require.Empty(t, captured[0].headers.Values("x-codex-routing-hint"))
				require.False(t, gjson.GetBytes(captured[0].body, "service_tier").Exists())
			} else {
				require.Empty(t, captured[0].headers.Values("x-codex-guardian"))
				require.Equal(t, "model=codex-auto-review;tier=priority", captured[0].headers.Get("x-codex-routing-hint"))
				require.Equal(t, "priority", gjson.GetBytes(captured[0].body, "service_tier").String())
			}
		})
	}
}

func TestRegisteredGuardianDuplicateJSONKeepsExistingRejection(t *testing.T) {
	router := newGatewayRoutesTestRouterWithGroup(allowlistGroup(service.PlatformOpenAI, false))
	for _, body := range []string{
		`{"model":"codex-auto-review","client_metadata":{},"client_metadata":{"x-openai-subagent":"guardian"}}`,
		`{"model":"codex-auto-review","client_metadata":{"x-openai-subagent":"collab_spawn","x-openai-subagent":"guardian"}}`,
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Contains(t, recorder.Body.String(), "more than once")
	}
}
