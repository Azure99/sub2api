//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The fixed Codex 0.177.4 reviewer supplies the same role and thread identities
// in both metadata objects, but omits tool_namespaces_info from the HTTP header.
func nativeGuardianReviewerRequest(t *testing.T) ([]byte, http.Header) {
	t.Helper()
	turnMetadata := map[string]any{
		"installation_id":  "native-installation",
		"session_id":       "native-session",
		"thread_id":        "native-thread",
		"turn_id":          "native-turn",
		"window_id":        "native-window",
		"request_kind":     "turn",
		"thread_source":    "guardian_review",
		"turn_trigger":     "guardian_review",
		"subagent_kind":    "guardian",
		"model":            "codex-auto-review",
		"parent_thread_id": "parent-thread",
		"parent_turn_id":   "parent-turn",
		"root_turn_id":     "root-turn",
	}
	headerMetadata, err := json.Marshal(turnMetadata)
	require.NoError(t, err)
	turnMetadata["tool_namespaces_info"] = map[string]any{
		"functions": map[string]any{
			"name":      "functions",
			"functions": map[string]any{},
		},
	}
	bodyMetadata, err := json.Marshal(turnMetadata)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"model":        "codex-auto-review",
		"stream":       true,
		"store":        false,
		"tool_choice":  "auto",
		"instructions": "Review the supplied tool request.",
		"input": []any{
			map[string]any{
				"role":    "user",
				"content": "Check this request.",
			},
		},
		"prompt_cache_key": "guardian:parent-thread",
		"client_metadata": map[string]any{
			"x-codex-installation-id":  "native-installation",
			"session_id":               "native-session",
			"thread_id":                "native-thread",
			"turn_id":                  "native-turn",
			"x-codex-window-id":        "native-window",
			"x-openai-subagent":        "guardian",
			"x-codex-parent-thread-id": "parent-thread",
			"parent_turn_id":           "parent-turn",
			"root_turn_id":             "root-turn",
			"x-codex-turn-metadata":    string(bodyMetadata),
		},
	})
	require.NoError(t, err)
	headers := make(http.Header)
	headers.Set("session-id", "native-session")
	headers.Set("thread-id", "native-thread")
	headers.Set("x-client-request-id", "native-thread")
	headers.Set("x-codex-window-id", "native-window")
	headers.Set("x-codex-parent-thread-id", "parent-thread")
	headers.Set("x-openai-subagent", "guardian")
	headers.Set("x-codex-turn-metadata", string(headerMetadata))
	return body, headers
}

func TestNativeHTTPGuardianReviewerRequiresConsistentNativeEvidence(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		method            string
		path              string
		bodyChanges       map[string]any
		headerChanges     map[string][]string
		headerTurnChanges map[string]any
		bodyTurnChanges   map[string]any
		mapping           map[string]any
		wantReviewer      bool
		omitCapture       bool
		wantModel         string
	}{
		{
			name:         "custom reviewer without backend marker",
			wantReviewer: true,
		},
		{
			name:        "direct Forward without captured evidence stays ordinary",
			omitCapture: true,
		},
		{
			name:          "OAuth reviewer with explicit marker",
			headerChanges: map[string][]string{"x-codex-guardian": {"reviewer"}},
			wantReviewer:  true,
		},
		{
			name:              "missing session_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.session_id": nil},
			headerTurnChanges: map[string]any{"session_id": nil},
			bodyTurnChanges:   map[string]any{"session_id": nil},
			headerChanges:     map[string][]string{"session-id": nil},
		},
		{
			name:              "empty session_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.session_id": ""},
			headerTurnChanges: map[string]any{"session_id": ""},
			bodyTurnChanges:   map[string]any{"session_id": ""},
			headerChanges:     map[string][]string{"session-id": {""}},
		},
		{
			name:              "missing thread_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.thread_id": nil},
			headerTurnChanges: map[string]any{"thread_id": nil},
			bodyTurnChanges:   map[string]any{"thread_id": nil},
			headerChanges:     map[string][]string{"thread-id": nil, "x-client-request-id": nil},
		},
		{
			name:              "empty thread_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.thread_id": ""},
			headerTurnChanges: map[string]any{"thread_id": ""},
			bodyTurnChanges:   map[string]any{"thread_id": ""},
			headerChanges:     map[string][]string{"thread-id": {""}, "x-client-request-id": {""}},
		},
		{
			name:              "missing window_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.x-codex-window-id": nil},
			headerTurnChanges: map[string]any{"window_id": nil},
			bodyTurnChanges:   map[string]any{"window_id": nil},
			headerChanges:     map[string][]string{"x-codex-window-id": nil},
		},
		{
			name:              "empty window_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.x-codex-window-id": ""},
			headerTurnChanges: map[string]any{"window_id": ""},
			bodyTurnChanges:   map[string]any{"window_id": ""},
			headerChanges:     map[string][]string{"x-codex-window-id": {""}},
		},
		{
			name:              "missing turn_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.turn_id": nil},
			headerTurnChanges: map[string]any{"turn_id": nil},
			bodyTurnChanges:   map[string]any{"turn_id": nil},
		},
		{
			name:              "empty turn_id in every representation",
			bodyChanges:       map[string]any{"client_metadata.turn_id": ""},
			headerTurnChanges: map[string]any{"turn_id": ""},
			bodyTurnChanges:   map[string]any{"turn_id": ""},
		},
		{
			name: "reviewer without optional ancestry",
			bodyChanges: map[string]any{
				"client_metadata.x-codex-parent-thread-id": nil,
				"client_metadata.parent_turn_id":           nil,
				"client_metadata.root_turn_id":             nil,
				"prompt_cache_key":                         nil,
			},
			headerChanges: map[string][]string{"x-codex-parent-thread-id": nil},
			headerTurnChanges: map[string]any{
				"parent_thread_id": nil,
				"parent_turn_id":   nil,
				"root_turn_id":     nil,
			},
			bodyTurnChanges: map[string]any{
				"parent_thread_id": nil,
				"parent_turn_id":   nil,
				"root_turn_id":     nil,
			},
			wantReviewer: true,
		},
		{
			name:              "context window references disagree",
			headerTurnChanges: map[string]any{"context_window_id": "context-window-header"},
			bodyTurnChanges:   map[string]any{"context_window_id": "context-window-body"},
		},
		{
			name:              "window sequence numbers disagree",
			headerTurnChanges: map[string]any{"window_number": 1},
			bodyTurnChanges:   map[string]any{"window_number": 2},
		},
		{
			name: "matching optional fork without parent ancestry is a reviewer",
			bodyChanges: map[string]any{
				"client_metadata.x-codex-parent-thread-id": nil,
				"client_metadata.parent_turn_id":           nil,
				"client_metadata.root_turn_id":             nil,
				"prompt_cache_key":                         nil,
			},
			headerChanges: map[string][]string{"x-codex-parent-thread-id": nil},
			headerTurnChanges: map[string]any{
				"parent_thread_id":              nil,
				"parent_turn_id":                nil,
				"root_turn_id":                  nil,
				"forked_from_thread_id":         "fork-thread",
				"forked_from_ordinal_exclusive": 2,
			},
			bodyTurnChanges: map[string]any{
				"parent_thread_id":              nil,
				"parent_turn_id":                nil,
				"root_turn_id":                  nil,
				"forked_from_thread_id":         "fork-thread",
				"forked_from_ordinal_exclusive": 2,
			},
			wantReviewer: true,
		},
		{
			name: "fork ordinal references disagree",
			bodyChanges: map[string]any{
				"client_metadata.x-codex-parent-thread-id": nil,
				"client_metadata.parent_turn_id":           nil,
				"client_metadata.root_turn_id":             nil,
				"prompt_cache_key":                         nil,
			},
			headerChanges: map[string][]string{"x-codex-parent-thread-id": nil},
			headerTurnChanges: map[string]any{
				"parent_thread_id":              nil,
				"parent_turn_id":                nil,
				"root_turn_id":                  nil,
				"forked_from_thread_id":         "fork-thread",
				"forked_from_ordinal_exclusive": 2,
			},
			bodyTurnChanges: map[string]any{
				"parent_thread_id":              nil,
				"parent_turn_id":                nil,
				"root_turn_id":                  nil,
				"forked_from_thread_id":         "fork-thread",
				"forked_from_ordinal_exclusive": 3,
			},
		},
		{
			name:              "fork and parent thread cannot both be declared",
			headerTurnChanges: map[string]any{"forked_from_thread_id": "fork-thread"},
			bodyTurnChanges:   map[string]any{"forked_from_thread_id": "fork-thread"},
		},
		{
			name:              "fork ordinal without a fork thread is insufficient",
			headerTurnChanges: map[string]any{"forked_from_ordinal_exclusive": 2},
			bodyTurnChanges:   map[string]any{"forked_from_ordinal_exclusive": 2},
		},
		{
			name:            "conflicting optional parent turn identity",
			bodyTurnChanges: map[string]any{"parent_turn_id": "different-parent-turn"},
		},
		{
			name: "compaction input conflicts with reviewer turn metadata",
			bodyChanges: map[string]any{
				"input": []any{
					map[string]any{
						"role":    "user",
						"content": "Compact this conversation.",
					},
					map[string]any{"type": "compaction_trigger"},
				},
			},
		},
		{
			name:        "required flat installation is missing",
			bodyChanges: map[string]any{"client_metadata.x-codex-installation-id": nil},
		},
		{
			name:        "required flat session projection is missing",
			bodyChanges: map[string]any{"client_metadata.session_id": nil},
		},
		{
			name:          "required direct request ID projection is missing",
			headerChanges: map[string][]string{"x-client-request-id": nil},
		},
		{
			name:              "empty optional parent identity is insufficient",
			bodyChanges:       map[string]any{"client_metadata.parent_turn_id": ""},
			headerTurnChanges: map[string]any{"parent_turn_id": ""},
			bodyTurnChanges:   map[string]any{"parent_turn_id": ""},
		},
		{
			name:          "direct request ID conflicts with native thread",
			headerChanges: map[string][]string{"x-client-request-id": {"different-thread"}},
		},
		{
			name:        "flat installation conflicts with embedded identity",
			bodyChanges: map[string]any{"client_metadata.x-codex-installation-id": "different-installation"},
		},
		{
			name:              "header turn installation conflicts with body",
			headerTurnChanges: map[string]any{"installation_id": "different-installation"},
		},
		{
			name:            "body turn installation conflicts with header",
			bodyTurnChanges: map[string]any{"installation_id": "different-installation"},
		},
		{
			name:          "direct installation conflicts with native metadata",
			headerChanges: map[string][]string{"x-codex-installation-id": {"different-installation"}},
		},
		{
			name:          "explicit matching direct installation is allowed",
			headerChanges: map[string][]string{"x-codex-installation-id": {"native-installation"}},
			wantReviewer:  true,
		},
		{
			name:        "non streaming request is not the native reviewer shape",
			bodyChanges: map[string]any{"stream": false},
		},
		{
			name:        "stored request is not the native reviewer shape",
			bodyChanges: map[string]any{"store": true},
		},
		{
			name:        "forced tool choice conflicts with native reviewer shape",
			bodyChanges: map[string]any{"tool_choice": "required"},
		},
		{
			name:        "string input is not the native reviewer shape",
			bodyChanges: map[string]any{"input": "Review this request."},
		},
		{
			name:          "memory consolidation signal conflicts with reviewer role",
			headerChanges: map[string][]string{"x-openai-memgen-request": {"true"}},
		},
		{
			name:        "non reviewer credits metadata conflicts with reviewer role",
			bodyChanges: map[string]any{"client_metadata.guardian_credits_requested": "true"},
		},
		{
			name:        "HTTP continuation conflicts with native reviewer shape",
			bodyChanges: map[string]any{"previous_response_id": "resp_previous"},
		},
		{
			name:   "non POST request does not acquire reviewer adaptation",
			method: http.MethodPut,
		},
		{
			name: "compact endpoint does not acquire reviewer adaptation",
			path: "/v1/responses/compact",
		},
		{
			name: "Responses subpath does not acquire reviewer adaptation",
			path: "/v1/responses/input_tokens",
		},
		{
			name:          "review model alone",
			bodyChanges:   map[string]any{"client_metadata": nil},
			headerChanges: map[string][]string{"x-codex-turn-metadata": nil, "x-openai-subagent": nil},
		},
		{
			name:        "guardian header without body metadata",
			bodyChanges: map[string]any{"client_metadata": nil},
		},
		{
			name:          "only body role metadata",
			headerChanges: map[string][]string{"x-codex-turn-metadata": nil},
		},
		{
			name:        "only header role metadata",
			bodyChanges: map[string]any{"client_metadata.x-codex-turn-metadata": nil},
		},
		{
			name:          "explicit marker without role metadata",
			bodyChanges:   map[string]any{"client_metadata.x-codex-turn-metadata": nil},
			headerChanges: map[string][]string{"x-codex-guardian": {"reviewer"}},
		},
		{
			name:          "conflicting repeated thread identity",
			headerChanges: map[string][]string{"thread-id": {"different-thread"}},
		},
		{
			name:        "conflicting body subagent",
			bodyChanges: map[string]any{"client_metadata.x-openai-subagent": "collab_spawn"},
		},
		{
			name:        "malformed body metadata",
			bodyChanges: map[string]any{"client_metadata.x-codex-turn-metadata": "{"},
		},
		{
			name:        "object instead of encoded body metadata",
			bodyChanges: map[string]any{"client_metadata.x-codex-turn-metadata": map[string]any{"thread_source": "guardian_review"}},
		},
		{
			name:          "multiple marker values",
			headerChanges: map[string][]string{"x-codex-guardian": {"reviewer", "classifier"}},
		},
		{
			name:          "comma joined marker",
			headerChanges: map[string][]string{"x-codex-guardian": {"reviewer,classifier"}},
		},
		{
			name:          "classifier marker conflicts with reviewer metadata",
			headerChanges: map[string][]string{"x-codex-guardian": {"classifier"}},
		},
		{
			name:      "mapping away from reviewer model",
			mapping:   map[string]any{"codex-auto-review": "gpt-5.4"},
			wantModel: "gpt-5.4",
		},
		{
			name:              "mapping into reviewer model conflicts with execution metadata",
			bodyChanges:       map[string]any{"model": "gpt-5.4"},
			headerTurnChanges: map[string]any{"model": "gpt-5.4"},
			bodyTurnChanges:   map[string]any{"model": "gpt-5.4"},
			mapping:           map[string]any{"gpt-5.4": "codex-auto-review"},
		},
		{
			name:              "header and body disagree about role",
			headerTurnChanges: map[string]any{"turn_trigger": "guardian_classifier"},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body, headers := nativeGuardianReviewerRequest(t)
			var err error
			body, err = sjson.SetBytes(body, "service_tier", "priority")
			require.NoError(t, err)
			for path, value := range scenario.bodyChanges {
				if value == nil {
					body, err = sjson.DeleteBytes(body, path)
				} else {
					body, err = sjson.SetBytes(body, path, value)
				}
				require.NoError(t, err)
			}
			for path, value := range scenario.headerTurnChanges {
				metadata := headers.Get("x-codex-turn-metadata")
				if value == nil {
					metadata, err = sjson.Delete(metadata, path)
				} else {
					metadata, err = sjson.Set(metadata, path, value)
				}
				require.NoError(t, err)
				headers.Set("x-codex-turn-metadata", metadata)
			}
			for path, value := range scenario.bodyTurnChanges {
				metadata := gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String()
				if value == nil {
					metadata, err = sjson.Delete(metadata, path)
				} else {
					metadata, err = sjson.Set(metadata, path, value)
				}
				require.NoError(t, err)
				body, err = sjson.SetBytes(body, "client_metadata.x-codex-turn-metadata", metadata)
				require.NoError(t, err)
			}
			for name, values := range scenario.headerChanges {
				headers.Del(name)
				for _, value := range values {
					headers.Add(name, value)
				}
			}
			account := openAITokenSourceAccount()
			if scenario.mapping != nil {
				account.Credentials["model_mapping"] = scenario.mapping
			}
			requestContext, _ := nativeHTTPContext(body)
			if scenario.method != "" {
				requestContext.Request.Method = scenario.method
			}
			if scenario.path != "" {
				requestContext.Request.URL.Path = scenario.path
			}
			requestContext.Request.Header.Del("session-id")
			for name, values := range headers {
				requestContext.Request.Header[name] = values
			}
			completedEvent := map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     "resp_reviewer",
					"output": []any{},
					"usage": map[string]int{
						"input_tokens":  100,
						"output_tokens": 50,
					},
				},
			}
			completedJSON, err := json.Marshal(completedEvent)
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(fmt.Sprintf("data: %s\n\n", completedJSON))
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			if !scenario.omitCapture {
				CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
			}
			result, err := gateway.Forward(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			sent := upstream.requests[0]
			wantModel := scenario.wantModel
			if wantModel == "" {
				wantModel = "codex-auto-review"
			}
			require.Equal(t, wantModel, gjson.GetBytes(sent.body, "model").String())
			if scenario.wantReviewer {
				require.Equal(t, []string{"reviewer"}, sent.headers.Values("x-codex-guardian"))
				require.Empty(t, sent.headers.Values(openAICodexRoutingHintHeader))
				require.False(t, gjson.GetBytes(sent.body, "service_tier").Exists())
				require.Nil(t, result.ServiceTier)
				embeddedMetadata := gjson.Parse(gjson.GetBytes(sent.body, "client_metadata.x-codex-turn-metadata").String())
				require.True(t, embeddedMetadata.Get("tool_namespaces_info").Exists())
				require.False(t, gjson.Parse(sent.headers.Get("x-codex-turn-metadata")).Get("tool_namespaces_info").Exists())
				originalMetadata := gjson.Parse(gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String())
				require.Equal(t, originalMetadata.Get("parent_turn_id").String(), embeddedMetadata.Get("parent_turn_id").String())
				require.Equal(t, originalMetadata.Get("root_turn_id").String(), embeddedMetadata.Get("root_turn_id").String())
				if originalCacheKey := gjson.GetBytes(body, "prompt_cache_key"); originalCacheKey.Exists() {
					require.Equal(t, originalCacheKey.String(), gjson.GetBytes(sent.body, "prompt_cache_key").String())
				}
			} else {
				require.Empty(t, sent.headers.Values("x-codex-guardian"))
				require.Equal(t, "model="+wantModel+";tier=priority", sent.headers.Get(openAICodexRoutingHintHeader))
				require.Equal(t, "priority", gjson.GetBytes(sent.body, "service_tier").String())
				require.NotNil(t, result.ServiceTier)
				require.Equal(t, "priority", *result.ServiceTier)
			}
			for _, field := range []string{"client_metadata.parent_response_id", "client_metadata.guardian_credits_requested"} {
				original := gjson.GetBytes(body, field)
				forwarded := gjson.GetBytes(sent.body, field)
				require.Equal(t, original.Exists(), forwarded.Exists(), field)
				require.Equal(t, original.Type, forwarded.Type, field)
				require.Equal(t, original.Value(), forwarded.Value(), field)
			}
		})
	}
}

func TestNativeHTTPGuardianOtherRolesKeepOrdinaryTier(t *testing.T) {
	for _, role := range []string{"guardian_classifier", "guardian_housekeeper"} {
		t.Run(role, func(t *testing.T) {
			body, headers := nativeGuardianReviewerRequest(t)
			var bodyMetadata map[string]any
			require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String()), &bodyMetadata))
			bodyMetadata["turn_trigger"] = role
			if role == "guardian_classifier" {
				bodyMetadata["thread_source"] = role
				bodyMetadata["guardian_classifier_source_thread_id"] = "parent-thread"
			} else {
				delete(bodyMetadata, "thread_source")
			}
			delete(bodyMetadata, "subagent_kind")
			metadataJSON, err := json.Marshal(bodyMetadata)
			require.NoError(t, err)
			body, err = sjson.SetBytes(body, "client_metadata.x-codex-turn-metadata", string(metadataJSON))
			require.NoError(t, err)
			delete(bodyMetadata, "tool_namespaces_info")
			headerMetadataJSON, err := json.Marshal(bodyMetadata)
			require.NoError(t, err)
			headers.Set("x-codex-turn-metadata", string(headerMetadataJSON))
			body, err = sjson.SetBytes(body, "service_tier", "priority")
			require.NoError(t, err)
			requestContext, _ := nativeHTTPContext(body)
			for name, values := range headers {
				requestContext.Request.Header[name] = values
			}
			completedEvent := map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     "resp_other_guardian",
					"output": []any{},
					"usage": map[string]int{
						"input_tokens":  1,
						"output_tokens": 1,
					},
				},
			}
			completedJSON, err := json.Marshal(completedEvent)
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(fmt.Sprintf("data: %s\n\n", completedJSON))
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
			result, err := gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Empty(t, upstream.requests[0].headers.Values("x-codex-guardian"))
			require.Equal(t, "priority", gjson.GetBytes(upstream.requests[0].body, "service_tier").String())
			require.Equal(t, "model=codex-auto-review;tier=priority", upstream.requests[0].headers.Get(openAICodexRoutingHintHeader))
			require.NotNil(t, result.ServiceTier)
		})
	}
}

func TestNativeHTTPGuardianTierPoliciesAndRecordedPrice(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		ordinary      bool
		requestedTier string
		groupForced   bool
		rule          *OpenAIFastPolicyRule
		wantTier      string
		wantBlocked   bool
	}{
		{
			name:          "reviewer bypasses block on removed priority",
			requestedTier: "priority",
			rule: &OpenAIFastPolicyRule{
				ServiceTier: OpenAIFastTierPriority,
				Action:      BetaPolicyActionBlock,
				Scope:       BetaPolicyScopeAll,
			},
		},
		{
			name:          "ordinary still blocked",
			ordinary:      true,
			requestedTier: "priority",
			rule: &OpenAIFastPolicyRule{
				ServiceTier: OpenAIFastTierPriority,
				Action:      BetaPolicyActionBlock,
				Scope:       BetaPolicyScopeAll,
			},
			wantBlocked: true,
		},
		{
			name:        "reviewer clears group forced tier",
			groupForced: true,
		},
		{
			name:        "ordinary receives group forced tier",
			ordinary:    true,
			groupForced: true,
			wantTier:    "priority",
		},
		{
			name:        "reviewer bypasses block on group forced tier",
			groupForced: true,
			rule: &OpenAIFastPolicyRule{
				ServiceTier: OpenAIFastTierPriority,
				Action:      BetaPolicyActionBlock,
				Scope:       BetaPolicyScopeAll,
			},
		},
		{
			name:        "ordinary group forced tier remains blocked",
			ordinary:    true,
			groupForced: true,
			rule: &OpenAIFastPolicyRule{
				ServiceTier: OpenAIFastTierPriority,
				Action:      BetaPolicyActionBlock,
				Scope:       BetaPolicyScopeAll,
			},
			wantBlocked: true,
		},
		{
			name: "reviewer skips global missing tier force",
			rule: &OpenAIFastPolicyRule{
				ServiceTier: OpenAIFastTierMissing,
				Action:      OpenAIFastPolicyActionForcePriority,
				Scope:       BetaPolicyScopeAll,
			},
		},
		{
			name:     "ordinary receives global missing tier force",
			ordinary: true,
			rule: &OpenAIFastPolicyRule{
				ServiceTier: OpenAIFastTierMissing,
				Action:      OpenAIFastPolicyActionForcePriority,
				Scope:       BetaPolicyScopeAll,
			},
			wantTier: "priority",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body, headers := nativeGuardianReviewerRequest(t)
			var err error
			if scenario.ordinary {
				body, err = sjson.DeleteBytes(body, "client_metadata")
				require.NoError(t, err)
				headers = make(http.Header)
			}
			if scenario.requestedTier != "" {
				body, err = sjson.SetBytes(body, "service_tier", scenario.requestedTier)
				require.NoError(t, err)
			}
			requestContext, _ := nativeHTTPContext(body)
			for name, values := range headers {
				requestContext.Request.Header[name] = values
			}
			settings := DefaultOpenAIFastPolicySettings()
			if scenario.rule != nil {
				settings.Rules = []OpenAIFastPolicyRule{*scenario.rule}
			}
			gateway := newOpenAIGatewayServiceWithSettings(t, settings)
			gateway.cfg = &config.Config{}
			completedEvent := map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":           "resp_guardian_price",
					"model":        "codex-auto-review",
					"service_tier": "priority",
					"output":       []any{},
					"usage": map[string]int{
						"input_tokens":  100,
						"output_tokens": 50,
					},
				},
			}
			completedJSON, err := json.Marshal(completedEvent)
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(fmt.Sprintf("data: %s\n\n", completedJSON))
				},
			}
			gateway.httpUpstream = upstream
			ctx := context.Background()
			if scenario.groupForced {
				ctx = context.WithValue(ctx, ctxkey.Group, &Group{
					ID:              7,
					Platform:        PlatformOpenAI,
					Status:          StatusActive,
					Hydrated:        true,
					ForceOpenAIFast: true,
				})
			}
			account := openAITokenSourceAccount()

			CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
			result, err := gateway.Forward(ctx, requestContext, account, body)

			if scenario.wantBlocked {
				var blocked *OpenAIFastBlockedError
				require.ErrorAs(t, err, &blocked)
				require.Nil(t, result)
				require.Empty(t, upstream.requests)
				return
			}
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, scenario.wantTier, gjson.GetBytes(upstream.requests[0].body, "service_tier").String())
			require.Equal(t, "priority", result.UpstreamResponseServiceTier)
			if scenario.wantTier == "" {
				require.False(t, gjson.GetBytes(upstream.requests[0].body, "service_tier").Exists())
				require.Nil(t, result.ServiceTier)
			} else {
				require.NotNil(t, result.ServiceTier)
				require.Equal(t, scenario.wantTier, *result.ServiceTier)
			}
			assertNativeGuardianRecordedPrice(t, account, result, scenario.wantTier)
		})
	}
}

func assertNativeGuardianRecordedPrice(t *testing.T, account *Account, result *OpenAIForwardResult, wantTier string) {
	t.Helper()
	usageRepository := &openAIRecordUsageLogRepoStub{inserted: true}
	recording := newOpenAIRecordUsageServiceForTest(usageRepository, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	// Use an explicit configured price for the hidden review model. Different
	// standard and priority prices make accidental promotion observable.
	recording.billingService = NewBillingService(recording.cfg, &PricingService{
		pricingData: map[string]*LiteLLMModelPricing{
			"codex-auto-review": {
				InputCostPerToken:          2.5e-6,
				OutputCostPerToken:         10e-6,
				InputCostPerTokenPriority:  5e-6,
				OutputCostPerTokenPriority: 20e-6,
				SupportsServiceTier:        true,
			},
		},
	})
	err := recording.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result:  result,
		APIKey:  &APIKey{ID: 1015},
		User:    &User{ID: 2015},
		Account: account,
	})
	require.NoError(t, err)
	require.NotNil(t, usageRepository.lastLog)
	if wantTier == "" {
		require.Nil(t, usageRepository.lastLog.ServiceTier)
	} else {
		require.NotNil(t, usageRepository.lastLog.ServiceTier)
		require.Equal(t, wantTier, *usageRepository.lastLog.ServiceTier)
	}
	const standardCost = 100*2.5e-6 + 50*10e-6
	wantCost := standardCost
	if wantTier == "priority" {
		wantCost = standardCost * 2
	}
	require.InDelta(t, wantCost, usageRepository.lastLog.TotalCost, 1e-10)
	require.InDelta(t, wantCost*recording.cfg.Default.RateMultiplier, usageRepository.lastLog.ActualCost, 1e-10)
}

func TestNativeHTTPGuardianRefusalUsageKeepsFinalTier(t *testing.T) {
	body, headers := nativeGuardianReviewerRequest(t)
	body, err := sjson.SetBytes(body, "service_tier", "priority")
	require.NoError(t, err)
	requestContext, recorder := nativeHTTPContext(body)
	for name, values := range headers {
		requestContext.Request.Header[name] = values
	}
	const refusalResponse = `{
	  "id": "resp_guardian_refused",
	  "model": "codex-auto-review",
	  "service_tier": "priority",
	  "error": {
	    "code": "inference_hook_denied",
	    "type": "invalid_request_error",
	    "message": "Request refused"
	  },
	  "usage": {
	    "input_tokens": 100,
	    "output_tokens": 50
	  }
	}`
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusForbidden, refusalResponse)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := openAITokenSourceAccount()

	CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
	result, err := gateway.Forward(context.Background(), requestContext, account, body)

	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.NotNil(t, result)
	require.Equal(t, 100, result.Usage.InputTokens)
	require.Equal(t, 50, result.Usage.OutputTokens)
	require.False(t, gjson.GetBytes(upstream.requests[0].body, "service_tier").Exists())
	require.Equal(t, []string{"reviewer"}, upstream.requests[0].headers.Values("x-codex-guardian"))
	require.Empty(t, upstream.requests[0].headers.Values(openAICodexRoutingHintHeader))
	require.Nil(t, result.ServiceTier)
	require.Equal(t, "priority", result.UpstreamResponseServiceTier)
	assertNativeGuardianRecordedPrice(t, account, result, "")
}

func TestNativeHTTPMemgenHeaderPreservesOnlyExplicitInput(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		memgenValues []string
	}{
		{
			name:         "memory consolidation producer",
			memgenValues: []string{"true"},
		},
		{
			name: "ordinary request omits memgen",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.4","input":"Consolidate existing memories.","stream":false}`)
			requestContext, _ := nativeHTTPContext(body)
			for _, value := range scenario.memgenValues {
				requestContext.Request.Header.Add("x-openai-memgen-request", value)
			}
			requestContext.Request.Header.Set("x-unknown-native-field", "do-not-forward")
			const memoryResponse = `{
			  "id": "resp_memgen",
			  "output": [],
			  "usage": {
			    "input_tokens": 1,
			    "output_tokens": 1
			  }
			}`
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPJSONResponse(http.StatusOK, memoryResponse)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			_, err := gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, scenario.memgenValues, upstream.requests[0].headers.Values("x-openai-memgen-request"))
			require.Empty(t, upstream.requests[0].headers.Values("x-unknown-native-field"))
			require.False(t, gjson.GetBytes(upstream.requests[0].body, "memories").Exists())
			require.Empty(t, upstream.requests[0].headers.Values("x-codex-guardian"))
		})
	}
}

func TestNativeGuardianWSRequestKeepsTierBlockPolicy(t *testing.T) {
	body, headers := nativeGuardianReviewerRequest(t)
	body, err := sjson.SetBytes(body, "service_tier", "priority")
	require.NoError(t, err)
	requestContext, _ := nativeHTTPContext(body)
	for name, values := range headers {
		requestContext.Request.Header[name] = values
	}
	SetOpenAIClientTransport(requestContext, OpenAIClientTransportWS)
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	gateway := newOpenAIGatewayServiceWithSettings(t, &OpenAIFastPolicySettings{
		Rules: []OpenAIFastPolicyRule{{
			ServiceTier: OpenAIFastTierPriority,
			Action:      BetaPolicyActionBlock,
			Scope:       BetaPolicyScopeAll,
		}},
	})
	gateway.cfg = cfg
	gateway.openaiWSResolver = NewOpenAIWSProtocolResolver(cfg)
	upstream := &nativeHTTPRecordingUpstream{t: t}
	gateway.httpUpstream = upstream
	account := openAITokenSourceAccount()
	account.Extra["openai_oauth_responses_websockets_v2_enabled"] = true
	captureDialer := &openAIWSCaptureDialer{conn: &openAIWSCaptureConn{}}
	pool := newOpenAIWSConnPool(cfg)
	defer pool.Close()
	pool.setClientDialerForTest(captureDialer)
	gateway.openaiWSPool = pool

	CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
	result, err := gateway.Forward(context.Background(), requestContext, account, body)

	var blocked *OpenAIFastBlockedError
	require.ErrorAs(t, err, &blocked)
	require.Nil(t, result)
	require.Equal(t, string(OpenAIUpstreamTransportResponsesWebsocketV2), requestContext.GetString("openai_ws_transport_decision"))
	require.Empty(t, upstream.requests)
	require.Zero(t, captureDialer.DialCount())
}

func TestNativeGuardianAgentIdentityKeepsOrdinaryTierPolicy(t *testing.T) {
	for _, action := range []string{BetaPolicyActionPass, BetaPolicyActionBlock} {
		t.Run(action, func(t *testing.T) {
			body, headers := nativeGuardianReviewerRequest(t)
			body, err := sjson.SetBytes(body, "service_tier", "priority")
			require.NoError(t, err)
			requestContext, _ := nativeHTTPContext(body)
			for name, values := range headers {
				requestContext.Request.Header[name] = values
			}
			requestContext.Request.Header.Set("x-codex-guardian", "reviewer")
			key, privateKey := newTestAgentIdentityKey(t)
			account := openAITokenSourceAccount()
			account.Credentials = map[string]any{
				"auth_mode":          OpenAIAuthModeAgentIdentity,
				"agent_runtime_id":   key.runtimeID,
				"agent_private_key":  privateKey,
				"task_id":            key.taskID,
				"chatgpt_account_id": "workspace",
			}
			gateway := newOpenAIGatewayServiceWithSettings(t, &OpenAIFastPolicySettings{
				Rules: []OpenAIFastPolicyRule{{
					ServiceTier: OpenAIFastTierPriority,
					Action:      action,
					Scope:       BetaPolicyScopeAll,
				}},
			})
			gateway.cfg = &config.Config{}
			completedEvent := map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     "resp_agent_guardian_shape",
					"model":  "codex-auto-review",
					"output": []any{},
					"usage": map[string]int{
						"input_tokens":  1,
						"output_tokens": 1,
					},
				},
			}
			completedJSON, err := json.Marshal(completedEvent)
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(fmt.Sprintf("data: %s\n\n", completedJSON))
				},
			}
			gateway.httpUpstream = upstream

			CaptureOpenAICodexGuardianReviewerEvidence(requestContext, body)
			result, err := gateway.Forward(context.Background(), requestContext, account, body)

			if action == BetaPolicyActionBlock {
				var blocked *OpenAIFastBlockedError
				require.ErrorAs(t, err, &blocked)
				require.Nil(t, result)
				require.Empty(t, upstream.requests)
				return
			}
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Empty(t, upstream.requests[0].headers.Values("x-codex-guardian"))
			require.Equal(t, "model=codex-auto-review;tier=priority", upstream.requests[0].headers.Get(openAICodexRoutingHintHeader))
			require.Equal(t, "priority", gjson.GetBytes(upstream.requests[0].body, "service_tier").String())
			require.NotNil(t, result.ServiceTier)
			require.Equal(t, "priority", *result.ServiceTier)
		})
	}
}

func TestNativeHTTPGuardianDuplicateEvidenceRemainsOrdinaryAfterNormalization(t *testing.T) {
	body, headers := nativeGuardianReviewerRequest(t)
	body, err := sjson.SetBytes(body, "service_tier", "priority")
	require.NoError(t, err)
	encodedTurnMetadata, err := json.Marshal(gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String())
	require.NoError(t, err)

	// Raw JSON retains the conflicting keys that a map cannot represent.
	const duplicateSubagentMetadata = `{
	  "x-codex-installation-id": "native-installation",
	  "session_id": "native-session",
	  "thread_id": "native-thread",
	  "turn_id": "native-turn",
	  "x-codex-window-id": "native-window",
	  "x-openai-subagent": "collab_spawn",
	  "x-openai-subagent": "guardian",
	  "x-codex-parent-thread-id": "parent-thread",
	  "parent_turn_id": "parent-turn",
	  "root_turn_id": "root-turn",
	  "x-codex-turn-metadata": %s
	}`
	bodyWithDuplicateSubagent, err := sjson.SetRawBytes(body, "client_metadata", []byte(fmt.Sprintf(duplicateSubagentMetadata, encodedTurnMetadata)))
	require.NoError(t, err)

	const duplicateRoleMetadata = `{
	  "installation_id": "native-installation",
	  "session_id": "native-session",
	  "thread_id": "native-thread",
	  "turn_id": "native-turn",
	  "window_id": "native-window",
	  "request_kind": "turn",
	  "thread_source": "guardian_classifier",
	  "thread_source": "guardian_review",
	  "turn_trigger": "guardian_review",
	  "subagent_kind": "guardian",
	  "model": "codex-auto-review",
	  "parent_thread_id": "parent-thread",
	  "parent_turn_id": "parent-turn",
	  "root_turn_id": "root-turn"
	}`
	bodyWithDuplicateRole, err := sjson.SetBytes(body, "client_metadata.x-codex-turn-metadata", duplicateRoleMetadata)
	require.NoError(t, err)

	const duplicateClientMetadataRequest = `{
	  "model": "codex-auto-review",
	  "stream": true,
	  "store": false,
	  "tool_choice": "auto",
	  "service_tier": "priority",
	  "instructions": "Review the supplied tool request.",
	  "input": [
	    {"role": "user", "content": "Check this request."}
	  ],
	  "client_metadata": {"x-openai-subagent": "collab_spawn"},
	  "client_metadata": %s
	}`
	bodyWithDuplicateClientMetadata := []byte(fmt.Sprintf(duplicateClientMetadataRequest, gjson.GetBytes(body, "client_metadata").Raw))

	for _, scenario := range []struct {
		name string
		body []byte
	}{
		{
			name: "duplicate subagent key inside client metadata",
			body: bodyWithDuplicateSubagent,
		},
		{
			name: "duplicate role key inside turn metadata",
			body: bodyWithDuplicateRole,
		},
		{
			name: "duplicate client metadata at the top level",
			body: bodyWithDuplicateClientMetadata,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			requestContext, _ := nativeHTTPContext(scenario.body)
			for name, values := range headers {
				requestContext.Request.Header[name] = append([]string(nil), values...)
			}
			completedEvent := map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     "resp_duplicate_evidence",
					"model":  "codex-auto-review",
					"output": []any{},
					"usage": map[string]int{
						"input_tokens":  1,
						"output_tokens": 1,
					},
				},
			}
			completedJSON, err := json.Marshal(completedEvent)
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(fmt.Sprintf("data: %s\n\n", completedJSON))
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}

			CaptureOpenAICodexGuardianReviewerEvidence(requestContext, scenario.body)
			result, err := gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), scenario.body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Empty(t, upstream.requests[0].headers.Values("x-codex-guardian"))
			require.Equal(t, "model=codex-auto-review;tier=priority", upstream.requests[0].headers.Get(openAICodexRoutingHintHeader))
			require.Equal(t, "priority", gjson.GetBytes(upstream.requests[0].body, "service_tier").String())
			require.NotNil(t, result)
			require.NotNil(t, result.ServiceTier)
			require.Equal(t, "priority", *result.ServiceTier)
		})
	}
}
