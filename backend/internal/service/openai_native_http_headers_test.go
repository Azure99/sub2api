//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeHTTPFinalHeadersPreserveSubagentRelationships(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		path           string
		model          string
		subagent       string
		guardianValues []string
		wantGuardian   string
		parentThread   string
		parentResponse string
		routingHint    string
	}{
		{
			name:        "main thread",
			path:        "/v1/responses",
			model:       "gpt-6.3-astra",
			routingHint: "model=gpt-6.3-astra",
		},
		{
			name:         "collaboration child",
			path:         "/openai/v1/responses",
			model:        "gpt-6.3-astra",
			subagent:     "collab_spawn",
			parentThread: "parent-thread",
			routingHint:  "model=gpt-6.3-astra",
		},
		{
			name:           "explicit guardian reviewer",
			path:           "/responses",
			model:          "codex-auto-review",
			subagent:       "guardian",
			guardianValues: []string{"reviewer"},
			wantGuardian:   "reviewer",
			parentThread:   "parent-thread",
			parentResponse: "resp_parent",
		},
		{
			name:         "guardian without backend reviewer attribution",
			path:         "/backend-api/codex/responses",
			model:        "gpt-6.3-astra",
			subagent:     "guardian",
			parentThread: "parent-thread",
			routingHint:  "model=gpt-6.3-astra",
		},
		{
			name:           "another guardian role",
			path:           "/v1/responses",
			model:          "gpt-6.3-astra",
			subagent:       "guardian",
			guardianValues: []string{"classifier"},
			parentThread:   "parent-thread",
			routingHint:    "model=gpt-6.3-astra",
		},
		{
			name:           "multiple guardian role values",
			path:           "/v1/responses",
			model:          "codex-auto-review",
			subagent:       "guardian",
			guardianValues: []string{"reviewer", "classifier"},
			parentThread:   "parent-thread",
			routingHint:    "model=codex-auto-review",
		},
		{
			name:        "review model without reviewer attribution",
			path:        "/v1/responses",
			model:       "codex-auto-review",
			routingHint: "model=codex-auto-review",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintSeedExtraKey] = "11111111-1111-4111-8111-111111111111"
			turnMetadataFields := map[string]any{
				"installation_id":  "native-installation",
				"session_id":       "native-session",
				"thread_id":        "native-thread",
				"turn_id":          "native-turn",
				"parent_thread_id": scenario.parentThread,
				"subagent_kind":    scenario.subagent,
				"request_kind":     "turn",
				"model":            scenario.model,
				"sandbox":          map[string]any{"mode": "workspace-write"},
			}
			if scenario.wantGuardian == "reviewer" {
				turnMetadataFields["window_id"] = "native-window"
				turnMetadataFields["thread_source"] = "guardian_review"
				turnMetadataFields["turn_trigger"] = "guardian_review"
			}
			turnMetadata, err := json.Marshal(turnMetadataFields)
			require.NoError(t, err)
			metadata := map[string]any{
				"session_id":            "native-session",
				"thread_id":             "native-thread",
				"x-openai-subagent":     scenario.subagent,
				"x-codex-turn-metadata": string(turnMetadata),
			}
			if scenario.wantGuardian == "reviewer" {
				metadata["x-codex-window-id"] = "native-window"
				metadata["turn_id"] = "native-turn"
				metadata["x-codex-installation-id"] = "native-installation"
				metadata["x-codex-parent-thread-id"] = scenario.parentThread
			}
			if scenario.parentResponse != "" {
				metadata["parent_response_id"] = scenario.parentResponse
			}
			requestBody := map[string]any{
				"model":           scenario.model,
				"stream":          false,
				"instructions":    "Preserve the supplied thread references.",
				"input":           "Continue the current thread.",
				"client_metadata": metadata,
			}
			if scenario.wantGuardian == "reviewer" {
				requestBody["stream"] = true
				requestBody["store"] = false
				requestBody["tool_choice"] = "auto"
				requestBody["input"] = []any{
					map[string]any{
						"role":    "user",
						"content": "Continue the current thread.",
					},
				}
			}
			body, err := json.Marshal(requestBody)
			require.NoError(t, err)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.URL.Path = scenario.path
			clientRequestID := "native-request"
			if scenario.wantGuardian == "reviewer" {
				requestContext.Request.Header.Set("x-codex-window-id", "native-window")
				clientRequestID = "native-thread"
			}
			for name, value := range map[string]string{
				"thread-id":                "native-thread",
				"x-client-request-id":      clientRequestID,
				"x-codex-parent-thread-id": scenario.parentThread,
				"x-openai-subagent":        scenario.subagent,
				"x-codex-turn-metadata":    string(turnMetadata),
				"Version":                  "9.9.9",
				"x-codex-routing-hint":     "model=caller-supplied",
			} {
				if value != "" {
					requestContext.Request.Header.Set(name, value)
				}
			}
			for _, value := range scenario.guardianValues {
				requestContext.Request.Header.Add("x-codex-guardian", value)
			}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if scenario.wantGuardian == "reviewer" {
						completedEvent := map[string]any{
							"type": "response.completed",
							"response": map[string]any{
								"id":     "resp_headers",
								"model":  scenario.model,
								"output": []any{},
								"usage": map[string]int{
									"input_tokens":  1,
									"output_tokens": 1,
								},
							},
						}
						completedJSON, marshalErr := json.Marshal(completedEvent)
						require.NoError(t, marshalErr)
						return nativeHTTPSSEReply(fmt.Sprintf("data: %s\n\n", completedJSON))
					}
					return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_headers","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
			_, err = gateway.Forward(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			sent := upstream.requests[0]
			require.Equal(t, []string{codexCLIVersion}, sent.headers.Values("Version"))
			require.Equal(t, codexCLIUserAgent, sent.headers.Get("User-Agent"))
			require.Equal(t, "text/event-stream", sent.headers.Get("Accept"))
			require.Equal(t, "native-session", sent.headers.Get("session-id"))
			require.Equal(t, "native-thread", sent.headers.Get("thread-id"))
			require.Equal(t, clientRequestID, sent.headers.Get("x-client-request-id"))
			require.Equal(t, scenario.parentThread, sent.headers.Get("x-codex-parent-thread-id"))
			require.Equal(t, scenario.subagent, sent.headers.Get("x-openai-subagent"))
			require.Equal(t, scenario.wantGuardian, sent.headers.Get("x-codex-guardian"))
			if scenario.wantGuardian == "" {
				require.Empty(t, sent.headers.Values("x-codex-guardian"))
			}
			require.Equal(t, scenario.routingHint, sent.headers.Get(openAICodexRoutingHintHeader))
			if scenario.routingHint == "" {
				require.Empty(t, sent.headers.Values(openAICodexRoutingHintHeader))
			}
			require.Empty(t, sent.headers.Get("session_id"))
			require.Empty(t, sent.headers.Get("conversation_id"))
			installation := sent.headers.Get("x-codex-installation-id")
			require.NotEmpty(t, installation)
			headerMetadata := gjson.Parse(sent.headers.Get("x-codex-turn-metadata"))
			require.Equal(t, installation, headerMetadata.Get("installation_id").String())
			require.Equal(t, scenario.parentThread, headerMetadata.Get("parent_thread_id").String())
			require.Equal(t, "workspace-write", headerMetadata.Get("sandbox.mode").String())
			require.Equal(t, scenario.parentResponse, gjson.GetBytes(sent.body, "client_metadata.parent_response_id").String())
			require.False(t, gjson.GetBytes(sent.body, "client_metadata.guardian_credits_requested").Exists())
			require.Equal(t, scenario.subagent, gjson.GetBytes(sent.body, "client_metadata.x-openai-subagent").String())
			require.Equal(t, "native-session", gjson.GetBytes(sent.body, "client_metadata.session_id").String())
			require.Equal(t, "native-thread", gjson.GetBytes(sent.body, "client_metadata.thread_id").String())
		})
	}
}

func TestNativeHTTPAlphaSearchFinalHeadersUseStandaloneEndpoint(t *testing.T) {
	account := openAITokenSourceAccount()
	body := []byte(`{"model":"gpt-6.3-astra","id":"native-search","commands":{"search_query":[{"q":"OpenAI"}]}}`)
	requestContext, _ := nativeHTTPContext(body)
	requestContext.Request.URL.Path = "/v1/alpha/search"
	requestContext.Request.Header.Set("Version", "9.9.9")
	requestContext.Request.Header.Set("OpenAI-Beta", "responses=experimental")
	requestContext.Request.Header.Set("x-codex-turn-state", "responses-state")
	requestContext.Request.Header.Set("x-openai-subagent", "collab_spawn")
	requestContext.Request.Header.Set("x-codex-turn-metadata", `{"thread_id":"search-child","parent_thread_id":"search-parent"}`)
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusOK, `{"output":"search result"}`)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

	result, _, err := gateway.ForwardAlphaSearch(context.Background(), requestContext, account, body)

	require.NoError(t, err)
	require.Equal(t, 1, result.WebSearchCalls)
	require.Len(t, upstream.requests, 1)
	sent := upstream.requests[0]
	require.Equal(t, "*/*", sent.headers.Get("Accept"))
	require.Equal(t, []string{codexCLIVersion}, sent.headers.Values("Version"))
	require.Equal(t, codexCLIUserAgent, sent.headers.Get("User-Agent"))
	require.Empty(t, sent.headers.Get("OpenAI-Beta"))
	require.Empty(t, sent.headers.Get("x-codex-turn-state"))
	require.Empty(t, sent.headers.Get("session-id"))
	require.Empty(t, sent.headers.Get("x-openai-subagent"))
	require.JSONEq(t, `{"thread_id":"search-child","parent_thread_id":"search-parent"}`, sent.headers.Get("x-codex-turn-metadata"))
	require.JSONEq(t, string(body), string(sent.body))
}

func TestNativeHTTPHeaderChangesLeaveOtherResponsesBuildersUnchanged(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		path      string
		mode      codexFingerprintMode
		userAgent string
	}{
		{
			name:      "legacy compact endpoint",
			path:      "/v1/responses/compact",
			mode:      codexFingerprintDevice,
			userAgent: "codex_vscode/0.177.4",
		},
		{
			name:      "device mode disabled",
			path:      "/v1/responses",
			mode:      codexFingerprintOff,
			userAgent: "codex_vscode/0.177.4",
		},
		{
			name:      "non-native client",
			path:      "/v1/responses",
			mode:      codexFingerprintDevice,
			userAgent: "application/1.0",
		},
		{
			name:      "chat completions bridge",
			path:      "/v1/chat/completions",
			mode:      codexFingerprintDevice,
			userAgent: "codex_vscode/0.177.4",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = string(scenario.mode)
			body, headers := nativeGuardianReviewerRequest(t)
			requestContext, _ := nativeHTTPContext(body)
			for name, values := range headers {
				requestContext.Request.Header[name] = values
			}
			requestContext.Request.URL.Path = scenario.path
			requestContext.Request.Header.Set("User-Agent", scenario.userAgent)
			requestContext.Request.Header.Set("x-codex-guardian", "reviewer")
			gateway := &OpenAIGatewayService{}

			request, err := gateway.buildUpstreamRequest(context.Background(), requestContext, account, body, "test-token", false, "", true)

			require.NoError(t, err)
			require.Equal(t, codexCLIVersion, request.Header.Get("Version"))
			require.Empty(t, request.Header.Values("x-codex-guardian"))
			require.Equal(t, "model=codex-auto-review", request.Header.Get(openAICodexRoutingHintHeader))
		})
	}
}

func TestNativeHTTPVersionUsesCanonicalIdentityWhenEnforcementIsDisabled(t *testing.T) {
	SetCodexIdentityEnforcementEnabled(false)
	t.Cleanup(func() { SetCodexIdentityEnforcementEnabled(true) })
	for _, scenario := range []struct {
		name     string
		path     string
		body     string
		response string
	}{
		{
			name:     "responses",
			path:     "/v1/responses",
			body:     `{"model":"gpt-6.3-astra","stream":false,"input":"Continue."}`,
			response: `{"id":"resp_version","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`,
		},
		{
			name:     "standalone search",
			path:     "/v1/alpha/search",
			body:     `{"model":"gpt-6.3-astra","id":"native-search","commands":{"search_query":[{"q":"OpenAI"}]}}`,
			response: `{"output":"search result"}`,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body := []byte(scenario.body)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.URL.Path = scenario.path
			requestContext.Request.Header.Set("Version", "9.9.9")
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPJSONResponse(http.StatusOK, scenario.response)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := openAITokenSourceAccount()

			var err error
			if scenario.path == "/v1/alpha/search" {
				_, _, err = gateway.ForwardAlphaSearch(context.Background(), requestContext, account, body)
			} else {
				_, err = gateway.Forward(context.Background(), requestContext, account, body)
			}

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, []string{codexCLIVersion}, upstream.requests[0].headers.Values("Version"))
		})
	}
}
