//go:build unit

package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func nativeGuardianHandlerRequest(t *testing.T) ([]byte, http.Header) {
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
		"tool_choice":  "auto",
		"store":        false,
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
	headers.Set("User-Agent", "codex_vscode/0.177.4")
	headers.Set("session-id", "native-session")
	headers.Set("thread-id", "native-thread")
	headers.Set("x-client-request-id", "native-thread")
	headers.Set("x-codex-window-id", "native-window")
	headers.Set("x-openai-subagent", "guardian")
	headers.Set("x-codex-turn-metadata", string(turnMetadata))
	return body, headers
}

func TestOpenAIResponsesGuardianEvidencePrecedesHandlerBodyRewrites(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		requestModel      string
		duplicateMetadata string
		passthroughFirst  bool
		wantReviewer      bool
	}{
		{
			name:         "complete original reviewer reaches native device Forward",
			wantReviewer: true,
		},
		{
			name:         "channel mapping cannot repair an original model conflict",
			requestModel: "gpt-5.4",
		},
		{
			name:              "flat duplicate metadata remains ambiguous after cross mode sanitize",
			duplicateMetadata: "flat",
			passthroughFirst:  true,
		},
		{
			name:              "top level duplicate metadata remains ambiguous after cross mode sanitize",
			duplicateMetadata: "top-level",
			passthroughFirst:  true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body, headers := nativeGuardianHandlerRequest(t)
			var err error
			if scenario.requestModel != "" {
				body, err = sjson.SetBytes(body, "model", scenario.requestModel)
				require.NoError(t, err)
			}
			if scenario.passthroughFirst {
				body, err = sjson.SetBytes(body, "input.-1", map[string]any{
					"type":              "reasoning",
					"id":                "rs_passthrough",
					"encrypted_content": "passthrough-encrypted-reasoning",
					"summary":           []any{},
				})
				require.NoError(t, err)
			}
			switch scenario.duplicateMetadata {
			case "flat":
				encodedTurnMetadata, marshalErr := json.Marshal(gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String())
				require.NoError(t, marshalErr)
				const duplicateFlatMetadata = `{
				  "x-codex-installation-id": "native-installation",
				  "session_id": "native-session",
				  "thread_id": "native-thread",
				  "turn_id": "native-turn",
				  "x-codex-window-id": "native-window",
				  "x-openai-subagent": "collab_spawn",
				  "x-openai-subagent": "guardian",
				  "x-codex-turn-metadata": %s
				}`
				body, err = sjson.SetRawBytes(body, "client_metadata", []byte(fmt.Sprintf(duplicateFlatMetadata, encodedTurnMetadata)))
				require.NoError(t, err)
			case "top-level":
				const duplicateMetadataRequest = `{
				  "model": "codex-auto-review",
				  "stream": true,
				  "store": false,
				  "tool_choice": "auto",
				  "service_tier": "priority",
				  "instructions": "Review the supplied tool request.",
				  "input": %s,
				  "client_metadata": {"x-openai-subagent": "collab_spawn"},
				  "client_metadata": %s
				}`
				body = []byte(fmt.Sprintf(duplicateMetadataRequest,
					gjson.GetBytes(body, "input").Raw,
					gjson.GetBytes(body, "client_metadata").Raw,
				))
			}

			const deviceAccountID = int64(2)
			deviceAccount := service.Account{
				ID:          deviceAccountID,
				Name:        "native-device",
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Priority:    1,
				Credentials: map[string]any{
					"access_token":       "owner-access",
					"refresh_token":      "owner-refresh",
					"chatgpt_account_id": "owner-workspace",
					"chatgpt_user_id":    "owner-user",
				},
				Extra: map[string]any{"codex_fingerprint_mode": "device"},
			}
			accounts := []service.Account{deviceAccount}
			if scenario.passthroughFirst {
				accounts = append([]service.Account{{
					ID:          1,
					Name:        "passthrough-first",
					Platform:    service.PlatformOpenAI,
					Type:        service.AccountTypeAPIKey,
					Status:      service.StatusActive,
					Schedulable: true,
					Priority:    0,
					Credentials: map[string]any{
						"api_key":  "test-passthrough-key",
						"base_url": "https://upstream.example",
					},
					Extra: map[string]any{"openai_passthrough": true},
				}}, accounts...)
			}
			const successResponse = `{
			  "id": "resp_handler_guardian",
			  "model": "codex-auto-review",
			  "status": "completed",
			  "output": [],
			  "usage": {"input_tokens": 1, "output_tokens": 1}
			}`
			completedJSON, err := json.Marshal(map[string]any{
				"type":     "response.completed",
				"response": json.RawMessage(successResponse),
			})
			require.NoError(t, err)
			upstream := &compositePoolFakeUpstream{
				respond: func(call compositePoolUpstreamCall, _ int) *http.Response {
					if call.AccountID != deviceAccountID {
						return &http.Response{
							StatusCode: http.StatusBadGateway,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"server_error","message":"temporary upstream failure"}}`)),
						}
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(fmt.Sprintf("data: %s\n\n", completedJSON))),
					}
				},
			}
			handler, repository := newSolToolsFailoverHandler(t, accounts, upstream)
			const groupID = int64(3132)
			channelService := service.NewChannelService(&poolAttemptFakeChannelRepo{
				channels: []service.Channel{{
					ID:       1,
					Status:   service.StatusActive,
					GroupIDs: []int64{groupID},
					ModelMapping: map[string]map[string]string{
						service.PlatformOpenAI: {"gpt-5.4": "codex-auto-review"},
					},
				}},
				platforms: map[int64]string{groupID: service.PlatformOpenAI},
			}, nil, nil, nil, nil)
			cfg := &config.Config{RunMode: config.RunModeSimple}
			handler.gatewayService = service.NewOpenAIGatewayService(
				repository, nil, nil, nil, nil, nil, nil, cfg,
				nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil,
				channelService, nil, nil, nil,
			)
			requestContext, recorder := newAstraProFailoverContext(t, string(body))
			for name, values := range headers {
				requestContext.Request.Header[name] = values
			}

			service.CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
			handler.Responses(requestContext)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			calls := upstream.snapshot()
			if scenario.passthroughFirst {
				require.Len(t, calls, 2)
				require.Equal(t, int64(1), calls[0].AccountID)
				require.Equal(t, 1, reasoningItemCount(t, calls[0].Body))
				require.Equal(t, 0, reasoningItemCount(t, calls[1].Body))
			} else {
				require.Len(t, calls, 1)
			}
			sent := calls[len(calls)-1]
			require.Equal(t, deviceAccountID, sent.AccountID)
			require.Equal(t, "codex-auto-review", gjson.GetBytes(sent.Body, "model").String())
			if scenario.wantReviewer {
				require.Equal(t, []string{"reviewer"}, sent.Headers.Values("x-codex-guardian"))
				require.Empty(t, sent.Headers.Values("x-codex-routing-hint"))
				require.False(t, gjson.GetBytes(sent.Body, "service_tier").Exists())
			} else {
				require.Empty(t, sent.Headers.Values("x-codex-guardian"))
				require.Equal(t, "model=codex-auto-review;tier=priority", sent.Headers.Get("x-codex-routing-hint"))
				require.Equal(t, "priority", gjson.GetBytes(sent.Body, "service_tier").String())
			}
		})
	}
}
