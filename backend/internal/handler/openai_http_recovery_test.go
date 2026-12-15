//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestDeviceHTTPRecoveryGenericCompatibleFamilyKeepsItsAutomationOutput(t *testing.T) {
	const accountID = int64(42151)
	const groupID = int64(41011)
	const highestPriority = 0
	account := poolKimiResponsesAccount(accountID, groupID, highestPriority)
	harness := newCompositePoolMessagesHarness(t, []*service.Account{account})
	harness.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return openAIResponsesOKResponse("my-model", 13, 8)
	}
	automationOutput := codexAutomationBootstrap("wiki", "never", automationBootstrapPrompt)
	item := map[string]any{
		"type":      "function_call_output",
		"namespace": "codex_app",
		"name":      "automation_update",
		"output":    automationOutput,
	}
	requestBody := map[string]any{
		"model":  "my-model",
		"stream": false,
		"input":  []any{item},
	}
	body, err := json.Marshal(requestBody)
	require.NoError(t, err)
	requestContext, recorder := harness.newRequest(t, "/v1/responses", string(body), service.PlatformAnthropic, service.PlatformKimi)
	harness.handler.Responses(requestContext)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	calls := harness.openAIUpstream.snapshot()
	require.Len(t, calls, 1)
	var forwarded struct {
		Input []map[string]any `json:"input"`
	}
	require.NoError(t, json.Unmarshal(calls[0].Body, &forwarded))
	require.Equal(t, []map[string]any{item}, forwarded.Input)
	require.Empty(t, harness.gwUpstream.snapshot())
}

func TestDeviceHTTPRecoveryGenericAutomationUsesOnlyTheExistingStrictNativePredicate(t *testing.T) {
	const accountID = int64(177)
	for _, scenario := range []struct {
		name            string
		accountType     string
		fingerprintMode string
		userAgent       string
		originator      string
		wantNormalized  bool
	}{
		{
			name:            "strict native device Responses converts its bootstrap",
			accountType:     service.AccountTypeOAuth,
			fingerprintMode: "device",
			userAgent:       "codex_cli_rs/0.177.4",
			originator:      "codex_cli_rs",
			wantNormalized:  true,
		},
		{
			name:            "API key preserves generic automation output",
			accountType:     service.AccountTypeAPIKey,
			fingerprintMode: "device",
			userAgent:       "codex_cli_rs/0.177.4",
			originator:      "codex_cli_rs",
		},
		{
			name:            "off mode preserves generic automation output",
			accountType:     service.AccountTypeOAuth,
			fingerprintMode: "off",
			userAgent:       "codex_cli_rs/0.177.4",
			originator:      "codex_cli_rs",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := &service.Account{
				ID:          accountID,
				Platform:    service.PlatformOpenAI,
				Type:        scenario.accountType,
				Status:      service.StatusActive,
				Schedulable: true,
				Credentials: map[string]any{
					"access_token":       "owner-access",
					"refresh_token":      "owner-refresh",
					"chatgpt_account_id": "workspace",
					"chatgpt_user_id":    "owner",
					"api_key":            "api-key-test",
					"base_url":           "https://openai.example/v1",
					"api_protocol":       service.APIProtocolResponses,
				},
				Extra: map[string]any{"codex_fingerprint_mode": scenario.fingerprintMode},
			}
			harness := newCompositePoolMessagesHarness(t, []*service.Account{account})
			harness.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
				return openAIResponsesOKResponse("gpt-5.4", 1, 1)
			}
			automationOutput := codexAutomationBootstrap("wiki", "never", automationBootstrapPrompt)
			request := map[string]any{
				"model":  "gpt-5.4",
				"stream": false,
				"input": []any{
					map[string]any{
						"type":      "function_call_output",
						"namespace": "codex_app",
						"name":      "automation_update",
						"output":    automationOutput,
					},
				},
			}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			requestContext, recorder := harness.newRequest(t, "/v1/responses", string(body), service.PlatformAnthropic, service.PlatformOpenAI)
			requestContext.Request.Header.Set("User-Agent", scenario.userAgent)
			requestContext.Request.Header.Set("originator", scenario.originator)
			harness.handler.Responses(requestContext)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			calls := harness.openAIUpstream.snapshot()
			require.Len(t, calls, 1)
			var forwarded struct {
				Input []map[string]any `json:"input"`
			}
			require.NoError(t, json.Unmarshal(calls[0].Body, &forwarded))
			require.Len(t, forwarded.Input, 1)
			if scenario.wantNormalized {
				require.Equal(t, "message", forwarded.Input[0]["type"])
				require.Equal(t, "user", forwarded.Input[0]["role"])
				require.NotContains(t, string(calls[0].Body), "automation_update")
			} else {
				require.Equal(t, "function_call_output", forwarded.Input[0]["type"])
				require.Equal(t, automationOutput, forwarded.Input[0]["output"])
			}
		})
	}
}
