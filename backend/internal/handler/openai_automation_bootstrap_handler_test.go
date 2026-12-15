//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestDedicatedResponsesAutomationContextFollowsSelectedAccount(t *testing.T) {
	const accountID = int64(44111)
	automationOutput := codexAutomationBootstrap("wiki", "never", automationBootstrapPrompt)
	historicalCall := map[string]any{
		"type":      "function_call",
		"call_id":   "fc_history",
		"name":      "lookup",
		"arguments": "{}",
	}
	historicalOutput := map[string]any{
		"type":    "function_call_output",
		"call_id": "fc_history",
		"output":  "historical result",
	}
	automationItem := map[string]any{
		"type":      "function_call_output",
		"namespace": "codex_app",
		"name":      "automation_update",
		"output":    automationOutput,
	}
	request := map[string]any{
		"model":  "gpt-5.4",
		"stream": false,
		"input": []any{
			historicalCall,
			historicalOutput,
			automationItem,
		},
	}
	body, err := json.Marshal(request)
	require.NoError(t, err)
	for _, scenario := range []struct {
		name               string
		fingerprintMode    string
		wantAutomationItem map[string]any
	}{
		{
			name:            "ordinary OAuth converts automation alongside history",
			fingerprintMode: "off",
			wantAutomationItem: map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "input_text",
						"text": automationOutput,
					},
				},
			},
		},
		{
			name:               "native device keeps automation alongside history",
			fingerprintMode:    "device",
			wantAutomationItem: automationItem,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := service.Account{
				ID:          accountID,
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Concurrency: 1,
				Credentials: map[string]any{
					"access_token":       "automation-context-access",
					"refresh_token":      "automation-context-refresh",
					"chatgpt_account_id": "workspace",
					"chatgpt_user_id":    "owner",
				},
				Extra: map[string]any{
					"codex_fingerprint_mode": scenario.fingerprintMode,
				},
			}
			upstream := &compositePoolFakeUpstream{
				respond: func(compositePoolUpstreamCall, int) *http.Response {
					return openAIResponsesSSEOKResponse("gpt-5.4")
				},
			}
			handler, _ := newSolToolsFailoverHandler(t, []service.Account{account}, upstream)
			requestContext, recorder := newAstraProFailoverContext(t, string(body))
			requestContext.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.4")
			requestContext.Request.Header.Set("originator", "codex_cli_rs")

			handler.Responses(requestContext)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			calls := upstream.snapshot()
			require.Len(t, calls, 1)
			require.Equal(t, accountID, calls[0].AccountID)
			require.Contains(t, calls[0].Path, "/responses")
			var forwarded struct {
				Input []map[string]any `json:"input"`
			}
			require.NoError(t, json.Unmarshal(calls[0].Body, &forwarded))
			require.Equal(t, []map[string]any{
				historicalCall,
				historicalOutput,
				scenario.wantAutomationItem,
			}, forwarded.Input)
		})
	}
}
