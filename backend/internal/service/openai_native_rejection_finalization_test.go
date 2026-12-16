//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestRejectedUsagePreservesExistingQuotaPublicationBoundary(t *testing.T) {
	const failedResponse = `{
		"id": "resp_rejected_quota",
		"status": "failed",
		"error": {
			"code": "invalid_prompt",
			"message": "Request rejected"
		},
		"usage": {}
	}`
	failedEvent, err := json.Marshal(struct {
		Type     string          `json:"type"`
		Response json.RawMessage `json:"response"`
	}{
		Type:     "response.failed",
		Response: json.RawMessage(failedResponse),
	})
	require.NoError(t, err)
	failedSSE := "data: " + string(failedEvent) + "\n\n"
	completedEvent, err := json.Marshal(map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     "resp_completed_quota",
			"model":  "gpt-5.4",
			"status": "completed",
			"output": []any{map[string]any{
				"id":   "msg_completed_quota",
				"type": "message",
				"role": "assistant",
				"content": []any{map[string]string{
					"type": "output_text",
					"text": "completed",
				}},
			}},
			"usage": map[string]int{},
		},
	})
	require.NoError(t, err)
	for _, test := range []struct {
		name           string
		stream         bool
		upstreamBody   string
		contentType    string
		expectedError  bool
		expectedWrites int
	}{
		{
			name:           "existing JSON rejection still publishes its quota headers",
			upstreamBody:   failedResponse,
			contentType:    "application/json",
			expectedError:  true,
			expectedWrites: 1,
		},
		{
			name:          "live rejection does not newly publish quota headers",
			stream:        true,
			upstreamBody:  failedSSE,
			contentType:   "text/event-stream",
			expectedError: true,
		},
		{
			name:          "SSE buffered rejection does not newly publish quota headers",
			upstreamBody:  failedSSE,
			contentType:   "text/event-stream",
			expectedError: true,
		},
		{
			name:           "successful stream still publishes its quota headers",
			stream:         true,
			upstreamBody:   "data: " + string(completedEvent) + "\n\n",
			contentType:    "text/event-stream",
			expectedWrites: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := openAITokenSourceAccount()
				account.Extra[codexFingerprintModeExtraKey] = "off"
				repository := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
				notifier := NewOpenAIQuotaAutoResetService(nil, nil, nil, nil, nil, nil, nil)
				openAIAutoResetNotifierRegistry.Lock()
				previous := openAIAutoResetNotifierRegistry.service
				openAIAutoResetNotifierRegistry.service = notifier
				openAIAutoResetNotifierRegistry.Unlock()
				defer func() {
					openAIAutoResetNotifierRegistry.Lock()
					openAIAutoResetNotifierRegistry.service = previous
					openAIAutoResetNotifierRegistry.Unlock()
					notifier.cancel()
				}()
				upstream := &nativeHTTPRecordingUpstream{
					t: t,
					reply: func(int) *http.Response {
						response := nativeHTTPJSONResponse(http.StatusOK, test.upstreamBody)
						response.Header.Set("Content-Type", test.contentType)
						response.Header.Set("X-Codex-Primary-Used-Percent", "12")
						response.Header.Set("X-Codex-Primary-Window-Minutes", "300")
						return response
					},
				}
				gateway := &OpenAIGatewayService{
					cfg:                   &config.Config{},
					accountRepo:           repository,
					httpUpstream:          upstream,
					codexSnapshotThrottle: newAccountWriteThrottle(openAICodexSnapshotPersistMinInterval),
				}
				body, err := json.Marshal(map[string]any{
					"model":  "gpt-5.4",
					"input":  "hello",
					"stream": test.stream,
				})
				require.NoError(t, err)
				c, _ := nativeHTTPContext(body)
				result, forwardErr := gateway.Forward(context.Background(), c, account, body)
				require.Equal(t, test.expectedError, forwardErr != nil)
				require.NotNil(t, result)
				require.Len(t, upstream.requests, 1)
				synctest.Wait()
				require.Equal(t, test.expectedWrites, repository.extraUpdateCalls)
				require.Len(t, notifier.queue, test.expectedWrites)
			})
		})
	}
}

func TestNativeBareCyberWaitsForAuthoritativeTerminal(t *testing.T) {
	const barePayload = `{"type":"error","error":{"code":"cyber_policy","type":"invalid_request_error","message":"Bare cyber candidate"},"usage":{"input_tokens":5,"output_tokens":1}}`
	const completedPayload = `{"type":"response.completed","response":{"id":"resp_native_completed","object":"response","model":"gpt-5.4","status":"completed","output":[{"id":"msg_native_completed","type":"message","role":"assistant","content":[{"type":"output_text","text":"Final completion"}]}],"usage":{"input_tokens":23,"output_tokens":7,"total_tokens":30}}}`
	const cyberFailedPayload = `{"type":"response.failed","response":{"id":"resp_native_cyber","status":"failed","error":{"code":"cyber_policy","type":"invalid_request_error","message":"Authoritative cyber rejection"},"output":[],"usage":{"input_tokens":19,"output_tokens":31,"total_tokens":50}}}`
	const promptFailedPayload = `{"type":"response.failed","response":{"id":"resp_native_prompt","status":"failed","error":{"code":"invalid_prompt","type":"invalid_request_error","message":"Authoritative prompt rejection"},"output":[],"usage":{"input_tokens":13,"output_tokens":2,"total_tokens":15}}}`
	tests := []struct {
		name                      string
		authoritativePayload      string
		expectedDispatchName      string
		expectedJSONType          string
		expectedCode              string
		expectedMessage           string
		expectedFailure           bool
		expectedCyberMark         bool
		expectedInputTokens       int
		expectedOutputTokens      int
		expectedDiagnosticPayload string
	}{
		{
			name:                 "completed supersedes the bare candidate",
			authoritativePayload: completedPayload,
			// The pending bare error suppresses the event line before completed data clears it.
			expectedDispatchName: "message",
			expectedJSONType:     "response.completed",
			expectedInputTokens:  23,
			expectedOutputTokens: 7,
		},
		{
			name:                      "authoritative cyber failure owns usage and diagnostic",
			authoritativePayload:      cyberFailedPayload,
			expectedDispatchName:      "response.failed",
			expectedJSONType:          "response.failed",
			expectedCode:              "cyber_policy",
			expectedMessage:           "Authoritative cyber rejection",
			expectedFailure:           true,
			expectedCyberMark:         true,
			expectedInputTokens:       19,
			expectedOutputTokens:      31,
			expectedDiagnosticPayload: cyberFailedPayload,
		},
		{
			name:                      "authoritative noncyber failure removes the bare candidate",
			authoritativePayload:      promptFailedPayload,
			expectedDispatchName:      "response.failed",
			expectedJSONType:          "response.failed",
			expectedCode:              "invalid_prompt",
			expectedMessage:           "Authoritative prompt rejection",
			expectedFailure:           true,
			expectedInputTokens:       13,
			expectedOutputTokens:      2,
			expectedDiagnosticPayload: promptFailedPayload,
		},
		{
			name:                      "EOF finalizes the bare candidate once",
			expectedDispatchName:      "response.failed",
			expectedJSONType:          "response.failed",
			expectedCode:              "cyber_policy",
			expectedMessage:           "Bare cyber candidate",
			expectedFailure:           true,
			expectedCyberMark:         true,
			expectedInputTokens:       5,
			expectedOutputTokens:      1,
			expectedDiagnosticPayload: barePayload,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wire := "event: error\ndata: " + barePayload + "\n\n"
			if test.authoritativePayload != "" {
				wire += "event: " + test.expectedJSONType + "\ndata: " + test.authoritativePayload + "\n\n"
			}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					response := nativeHTTPSSEReply(wire)
					response.Header.Set("X-Request-ID", "req-native-finalization")
					return response
				},
			}
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{Gateway: config.GatewayConfig{
					LogUpstreamErrorBody:         true,
					LogUpstreamErrorBodyMaxBytes: 4096,
				}},
				httpUpstream: upstream,
			}
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			ginContext, recorder := nativeHTTPContext(body)
			result, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)
			var requestRejectionErr *OpenAIRequestRejectionError
			require.Equal(t, test.expectedFailure, errors.As(err, &requestRejectionErr))

			if test.expectedFailure {
				require.Error(t, err)
				require.NotNil(t, result, "the adopted rejection retains the actually reported usage")
				require.Equal(t, test.expectedInputTokens, result.Usage.InputTokens)
				require.Equal(t, test.expectedOutputTokens, result.Usage.OutputTokens)
				var failover *UpstreamFailoverError
				require.False(t, errors.As(err, &failover), "%v", err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, 23, result.Usage.InputTokens)
				require.Equal(t, 7, result.Usage.OutputTokens)
			}
			require.Len(t, upstream.requests, 1, "a deferred rejection must not replay the request")
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1, "the bare candidate and authoritative terminal must not both be published")
			require.Equal(t, test.expectedDispatchName, dispatches[0].eventName)
			terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
			require.Equal(t, test.expectedJSONType, terminal.Get("type").String())
			if test.expectedFailure {
				require.Equal(t, "failed", terminal.Get("response.status").String())
				require.Equal(t, test.expectedCode, terminal.Get("response.error.code").String())
				require.Equal(t, "invalid_request_error", terminal.Get("response.error.type").String())
				require.Equal(t, test.expectedMessage, terminal.Get("response.error.message").String())
			} else {
				require.Equal(t, "completed", terminal.Get("response.status").String())
				require.Equal(t, "Final completion", terminal.Get("response.output.0.content.0.text").String())
				require.False(t, terminal.Get("response.error").Exists())
			}
			if !test.expectedFailure {
				require.EqualValues(t, test.expectedInputTokens, terminal.Get("response.usage.input_tokens").Int())
				require.EqualValues(t, test.expectedOutputTokens, terminal.Get("response.usage.output_tokens").Int())
			} else {
				require.False(t, terminal.Get("response.usage").Exists())
			}
			if test.authoritativePayload != "" {
				require.NotContains(t, recorder.Body.String(), "Bare cyber candidate")
			}

			mark := GetOpsCyberPolicy(ginContext)
			if test.expectedCyberMark {
				require.NotNil(t, mark)
				require.Equal(t, "cyber_policy", mark.Code)
				require.Equal(t, test.expectedMessage, mark.Message)
				require.JSONEq(t, test.expectedDiagnosticPayload, mark.Body)
				require.Equal(t, http.StatusOK, mark.UpstreamStatus)
				require.Equal(t, test.expectedInputTokens, mark.UpstreamInTok)
				require.Equal(t, test.expectedOutputTokens, mark.UpstreamOutTok)
			} else {
				require.Nil(t, mark)
			}
			opsValue, opsExist := ginContext.Get(OpsUpstreamErrorsKey)
			if test.expectedFailure {
				require.True(t, opsExist)
				events, ok := opsValue.([]*OpsUpstreamErrorEvent)
				require.True(t, ok)
				require.Len(t, events, 1)
				require.Equal(t, http.StatusOK, events[0].UpstreamStatusCode)
				require.Equal(t, "req-native-finalization", events[0].UpstreamRequestID)
				require.Equal(t, test.expectedMessage, events[0].Message)
				require.JSONEq(t, test.expectedDiagnosticPayload, events[0].Detail)
				diagnostic := decodeImagesRejectionJSON(t, events[0].Detail)
				if test.authoritativePayload == "" {
					require.EqualValues(t, 5, diagnostic.Get("usage.input_tokens").Int())
					require.EqualValues(t, 1, diagnostic.Get("usage.output_tokens").Int())
				} else {
					require.EqualValues(t, test.expectedInputTokens, diagnostic.Get("response.usage.input_tokens").Int())
					require.EqualValues(t, test.expectedOutputTokens, diagnostic.Get("response.usage.output_tokens").Int())
				}
				require.Equal(t, http.StatusOK, ginContext.GetInt(OpsUpstreamStatusCodeKey))
				require.Equal(t, test.expectedMessage, ginContext.GetString(OpsUpstreamErrorMessageKey))
				require.JSONEq(t, test.expectedDiagnosticPayload, ginContext.GetString(OpsUpstreamErrorDetailKey))
			} else {
				require.False(t, opsExist, "a successful terminal must not leave the deferred candidate in Ops")
				require.Zero(t, ginContext.GetInt(OpsUpstreamStatusCodeKey))
				require.Empty(t, ginContext.GetString(OpsUpstreamErrorMessageKey))
				require.Empty(t, ginContext.GetString(OpsUpstreamErrorDetailKey))
			}
		})
	}
}

func TestNativeBareRejectionPreservesExplicitStatus(t *testing.T) {
	tests := []struct {
		name          string
		payload       string
		expectedError string
	}{
		{
			name:          "root status code survives synthesis",
			payload:       `{"type":"error","status_code":422,"error":{"code":"invalid_prompt","type":"policy_error","message":"Explicit root status"}}`,
			expectedError: `{"code":"invalid_prompt","type":"policy_error","message":"Explicit root status","status_code":422}`,
		},
		{
			name:          "nested status wins over root status code",
			payload:       `{"type":"error","status_code":503,"error":{"code":"invalid_prompt","type":"policy_error","message":"Explicit nested status","status":403}}`,
			expectedError: `{"code":"invalid_prompt","type":"policy_error","message":"Explicit nested status","status":403}`,
		},
		{
			name:          "no numeric status is invented",
			payload:       `{"type":"error","error":{"code":"invalid_prompt","type":"policy_error","message":"No explicit status"}}`,
			expectedError: `{"code":"invalid_prompt","type":"policy_error","message":"No explicit status"}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply("event: error\ndata: " + test.payload + "\n\n")
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			ginContext, recorder := nativeHTTPContext(body)
			_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover), "%v", err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1)
			require.Equal(t, "response.failed", dispatches[0].eventName)
			terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
			require.Equal(t, "response.failed", terminal.Get("type").String())
			require.Equal(t, "failed", terminal.Get("response.status").String())
			require.JSONEq(t, test.expectedError, terminal.Get("response.error").Raw)
			require.Nil(t, GetOpsCyberPolicy(ginContext))
		})
	}
}

func TestNativeAgentRequestRejectionCleansWholeDiagnostic(t *testing.T) {
	tests := []struct {
		code              string
		expectedCyberMark bool
	}{
		{code: "invalid_prompt"},
		{code: "cyber_policy", expectedCyberMark: true},
	}
	for _, test := range tests {
		t.Run(test.code, func(t *testing.T) {
			identity, privateKey := newTestAgentIdentityKey(t)
			account := &Account{
				ID:          975,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 1,
				Credentials: map[string]any{
					"auth_mode":          OpenAIAuthModeAgentIdentity,
					"agent_runtime_id":   identity.runtimeID,
					"agent_private_key":  privateKey,
					"task_id":            identity.taskID,
					"chatgpt_account_id": "native-agent-fixture",
				},
			}
			message := fmt.Sprintf("Request rejected for %s %s %s AgentAssertion native-fixture-assertion", identity.taskID, identity.runtimeID, privateKey)
			payload, err := json.Marshal(map[string]any{
				"error": map[string]string{"code": test.code, "type": "policy_error", "message": message},
				"diagnostic": map[string]string{
					"task":        identity.taskID,
					"runtime":     identity.runtimeID,
					"private_key": privateKey,
					"assertion":   "AgentAssertion native-fixture-assertion",
					"note":        "Native diagnostic retained",
				},
			})
			require.NoError(t, err)
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					response := nativeHTTPJSONResponse(http.StatusForbidden, string(payload))
					response.Header.Set("X-Request-ID", "native-agent-rejection")
					return response
				},
			}
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{Gateway: config.GatewayConfig{
					LogUpstreamErrorBody:         true,
					LogUpstreamErrorBodyMaxBytes: 4096,
				}},
				accountRepo:  &agentIdentityForwardRepo{account: account},
				httpUpstream: upstream,
			}
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
			ginContext, recorder := nativeHTTPContext(body)
			_, err = gateway.Forward(context.Background(), ginContext, account, body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover), "%v", err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusForbidden, recorder.Code)
			const expectedMessage = "Request rejected for [redacted] [redacted] [redacted] AgentAssertion [redacted]"
			client := decodeImagesRejectionJSON(t, recorder.Body.String())
			require.Equal(t, test.code, client.Get("error.code").String())
			require.Equal(t, "policy_error", client.Get("error.type").String())
			require.Equal(t, expectedMessage, client.Get("error.message").String())
			require.Equal(t, expectedMessage, ginContext.GetString(OpsUpstreamErrorMessageKey))
			require.Equal(t, http.StatusForbidden, ginContext.GetInt(OpsUpstreamStatusCodeKey))
			opsValue, exists := ginContext.Get(OpsUpstreamErrorsKey)
			require.True(t, exists)
			events, ok := opsValue.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.Len(t, events, 1)
			require.Equal(t, "native-agent-rejection", events[0].UpstreamRequestID)
			require.Equal(t, http.StatusForbidden, events[0].UpstreamStatusCode)
			require.Equal(t, expectedMessage, events[0].Message)
			expectedDiagnostic := fmt.Sprintf(`{"error":{"code":%q,"type":"policy_error","message":"Request rejected for [redacted] [redacted] [redacted] AgentAssertion [redacted]"},"diagnostic":{"task":"[redacted]","runtime":"[redacted]","private_key":"[redacted]","assertion":"AgentAssertion [redacted]","note":"Native diagnostic retained"}}`, test.code)
			require.JSONEq(t, expectedDiagnostic, events[0].Detail)
			require.JSONEq(t, expectedDiagnostic, ginContext.GetString(OpsUpstreamErrorDetailKey))
			serializedEvents, marshalErr := json.Marshal(events)
			require.NoError(t, marshalErr)
			for _, secret := range []string{identity.taskID, identity.runtimeID, privateKey, "native-fixture-assertion"} {
				require.NotContains(t, err.Error(), secret)
				require.NotContains(t, recorder.Body.String(), secret)
				require.NotContains(t, string(serializedEvents), secret)
				require.NotContains(t, ginContext.GetString(OpsUpstreamErrorDetailKey), secret)
			}
			mark := GetOpsCyberPolicy(ginContext)
			if test.expectedCyberMark {
				require.NotNil(t, mark)
				require.Equal(t, expectedMessage, mark.Message)
				require.JSONEq(t, expectedDiagnostic, mark.Body)
				require.Equal(t, http.StatusForbidden, mark.UpstreamStatus)
				require.Zero(t, mark.UpstreamInTok)
				require.Zero(t, mark.UpstreamOutTok)
			} else {
				require.Nil(t, mark)
			}
		})
	}
}

func TestNativeAgentFailedSSECleansPublicExtensionsAndDiagnostic(t *testing.T) {
	identity, privateKey := newTestAgentIdentityKey(t)
	account := &Account{
		ID:          976,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"auth_mode":          OpenAIAuthModeAgentIdentity,
			"agent_runtime_id":   identity.runtimeID,
			"agent_private_key":  privateKey,
			"task_id":            identity.taskID,
			"chatgpt_account_id": "native-agent-fixture",
		},
	}
	diagnosticFields := map[string]string{
		"task":        identity.taskID,
		"runtime":     identity.runtimeID,
		"private_key": privateKey,
		"assertion":   "AgentAssertion native-sse-fixture-assertion",
		"note":        "Public extension retained",
	}
	message := fmt.Sprintf("Request rejected for %s %s %s AgentAssertion native-sse-fixture-assertion", identity.taskID, identity.runtimeID, privateKey)
	payload, err := json.Marshal(map[string]any{
		"type":       "response.failed",
		"diagnostic": diagnosticFields,
		"response": map[string]any{
			"id":        "resp_native_agent_failed",
			"status":    "failed",
			"extension": diagnosticFields,
			"error": map[string]any{
				"code":    "cyber_policy",
				"type":    "policy_error",
				"message": message,
				"detail":  diagnosticFields,
			},
			"usage": map[string]int{"input_tokens": 19, "output_tokens": 31, "total_tokens": 50},
		},
	})
	require.NoError(t, err)
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			response := nativeHTTPSSEReply("event: response.failed\ndata: " + string(payload) + "\n\n")
			response.Header.Set("X-Request-ID", "native-agent-sse-rejection")
			return response
		},
	}
	gateway := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{
			LogUpstreamErrorBody:         true,
			LogUpstreamErrorBodyMaxBytes: 4096,
		}},
		accountRepo:  &agentIdentityForwardRepo{account: account},
		httpUpstream: upstream,
	}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
	ginContext, recorder := nativeHTTPContext(body)
	_, err = gateway.Forward(context.Background(), ginContext, account, body)

	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "%v", err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "response.failed", dispatches[0].eventName)
	client := decodeImagesRejectionJSON(t, dispatches[0].data)
	const expectedMessage = "Request rejected for [redacted] [redacted] [redacted] AgentAssertion [redacted]"
	require.Equal(t, "response.failed", client.Get("type").String())
	require.Equal(t, "failed", client.Get("response.status").String())
	require.Equal(t, "cyber_policy", client.Get("response.error.code").String())
	require.Equal(t, expectedMessage, client.Get("response.error.message").String())
	for _, path := range []string{"diagnostic", "response.extension", "response.error.detail"} {
		fields := client.Get(path)
		require.True(t, fields.IsObject())
		require.Equal(t, "Public extension retained", fields.Get("note").String())
		require.Equal(t, "[redacted]", fields.Get("task").String())
		require.Equal(t, "[redacted]", fields.Get("runtime").String())
		require.Equal(t, "[redacted]", fields.Get("private_key").String())
		require.Equal(t, "AgentAssertion [redacted]", fields.Get("assertion").String())
	}
	const expectedDiagnostic = `{
	  "type": "response.failed",
	  "diagnostic": {
	    "task": "[redacted]",
	    "runtime": "[redacted]",
	    "private_key": "[redacted]",
	    "assertion": "AgentAssertion [redacted]",
	    "note": "Public extension retained"
	  },
	  "response": {
	    "id": "resp_native_agent_failed",
	    "status": "failed",
	    "extension": {
	      "task": "[redacted]",
	      "runtime": "[redacted]",
	      "private_key": "[redacted]",
	      "assertion": "AgentAssertion [redacted]",
	      "note": "Public extension retained"
	    },
	    "error": {
	      "code": "cyber_policy",
	      "type": "policy_error",
	      "message": "Request rejected for [redacted] [redacted] [redacted] AgentAssertion [redacted]",
	      "detail": {
	        "task": "[redacted]",
	        "runtime": "[redacted]",
	        "private_key": "[redacted]",
	        "assertion": "AgentAssertion [redacted]",
	        "note": "Public extension retained"
	      }
	    },
	    "usage": {
	      "input_tokens": 19,
	      "output_tokens": 31,
	      "total_tokens": 50
	    }
	  }
	}`
	mark := GetOpsCyberPolicy(ginContext)
	require.NotNil(t, mark)
	require.Equal(t, expectedMessage, mark.Message)
	require.JSONEq(t, expectedDiagnostic, mark.Body)
	require.Equal(t, http.StatusOK, mark.UpstreamStatus)
	require.Equal(t, 19, mark.UpstreamInTok)
	require.Equal(t, 31, mark.UpstreamOutTok)
	opsValue, exists := ginContext.Get(OpsUpstreamErrorsKey)
	require.True(t, exists)
	events, ok := opsValue.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.Equal(t, http.StatusOK, events[0].UpstreamStatusCode)
	require.Equal(t, "native-agent-sse-rejection", events[0].UpstreamRequestID)
	require.Equal(t, expectedMessage, events[0].Message)
	require.JSONEq(t, expectedDiagnostic, events[0].Detail)
	require.Equal(t, expectedMessage, ginContext.GetString(OpsUpstreamErrorMessageKey))
	require.JSONEq(t, expectedDiagnostic, ginContext.GetString(OpsUpstreamErrorDetailKey))
	serializedEvents, marshalErr := json.Marshal(events)
	require.NoError(t, marshalErr)
	for _, secret := range []string{identity.taskID, identity.runtimeID, privateKey, "native-sse-fixture-assertion"} {
		require.NotContains(t, err.Error(), secret)
		require.NotContains(t, recorder.Body.String(), secret)
		require.NotContains(t, mark.Message, secret)
		require.NotContains(t, mark.Body, secret)
		require.NotContains(t, string(serializedEvents), secret)
		require.NotContains(t, ginContext.GetString(OpsUpstreamErrorDetailKey), secret)
	}
}

func TestNativeMixedBareFramePreservesNormalDispatch(t *testing.T) {
	const visiblePayload = `{"type":"response.output_text.delta","item_id":"msg_visible_bare","output_index":0,"content_index":0,"delta":"visible-before-bare","metadata":{"code":"invalid_prompt","misalignment":{"keep":"ordinary visible metadata"}}}`
	const visibleFrame = ": visible native output\nid: native-before-bare\nevent: response.output_text.delta\ndata: " + visiblePayload + "\n\n"
	const sameFrameNormalPayload = `{"type":"response.output_text.delta","item_id":"msg_sameframe_bare","output_index":0,"content_index":0,"delta":"same-frame-before-bare","code":"invalid_prompt","metadata":{"misalignment":{"keep":"ordinary normal metadata"}}}`
	const barePayload = `{"code":"invalid_prompt","message":"Flat request rejected","param":"input","\u006disalignment":{"private":"private native mixed-frame detail"}}`
	tests := []struct {
		name  string
		frame string
	}{
		{
			name: "error event before the normal value",
			frame: ": mixed bare review\nevent: error\ndata: " + sameFrameNormalPayload +
				"\ndata: " + barePayload + "\nid:\n\n",
		},
		{
			name: "error event after the normal and bare values",
			frame: ": mixed bare review\ndata: " + sameFrameNormalPayload +
				"\ndata: " + barePayload + "\nevent: error\nid:\n\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(visibleFrame + test.frame)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			ginContext, recorder := nativeHTTPContext(body)
			_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover), "%v", err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
			require.True(t, strings.HasPrefix(recorder.Body.String(), visibleFrame), "the normal comment, ID, metadata and data bytes must survive unchanged")
			require.NotContains(t, recorder.Body.String(), "private native mixed-frame detail")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 3, "publish both normal values and one final failure, without publishing the bare candidate")
			require.Equal(t, "response.output_text.delta", dispatches[0].eventName)
			require.Equal(t, "native-before-bare", dispatches[0].eventID)
			visible := decodeImagesRejectionJSON(t, dispatches[0].data)
			require.JSONEq(t, visiblePayload, visible.Raw)
			require.Equal(t, "error", dispatches[1].eventName)
			require.Empty(t, dispatches[1].eventID, "the physical frame's explicit empty ID clears the previous ID")
			normal := decodeImagesRejectionJSON(t, dispatches[1].data)
			require.JSONEq(t, sameFrameNormalPayload, normal.Raw)
			require.Equal(t, "response.failed", dispatches[2].eventName)
			require.Empty(t, dispatches[2].eventID)
			terminal := decodeImagesRejectionJSON(t, dispatches[2].data)
			require.Equal(t, "response.failed", terminal.Get("type").String())
			require.Equal(t, "failed", terminal.Get("response.status").String())
			require.JSONEq(t, `{"code":"invalid_prompt","type":"invalid_request_error","message":"Flat request rejected","param":"input"}`, terminal.Get("response.error").Raw)
			require.Nil(t, GetOpsCyberPolicy(ginContext))
		})
	}
}

func TestNativeLaterBareRejectionSupersedesCipherRecovery(t *testing.T) {
	var bareCipherJSON bytes.Buffer
	require.NoError(t, json.Compact(&bareCipherJSON, []byte(nativeBareCipherRejectionPayload)))
	nativeBareCipherRejectionSSE := "event: error\ndata: " + bareCipherJSON.String() + "\n\n"
	const finalBareFrame = "event: error\n" +
		`data: {"type":"error","error":{"code":"invalid_prompt","type":"invalid_request_error","message":"Final prompt rejection","param":"input"}}` + "\n\n"
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(attempt int) *http.Response {
			if attempt > 1 {
				return nativeHTTPSSEReply(alphaSearchResponsesSSE("unexpected cipher replay"))
			}
			return nativeHTTPSSEReply(nativeBareCipherRejectionSSE + finalBareFrame)
		},
	}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{
	  "model": "gpt-6.2-sol",
	  "stream": true,
	  "instructions": "Controlled later bare rejection boundary",
	  "input": [
	    {"type":"message","role":"user","content":"continue"},
	    {
	      "type":"reasoning",
	      "id":"rs_bare_cipher",
	      "summary":[{"type":"summary_text","text":"Retained summary"}],
	      "encrypted_content":"synthetic-bare-cipher",
	      "content":null
	    }
	  ]
	}`)
	ginContext, recorder := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "%v", err)
	require.Len(t, upstream.requests, 1, "the later explicit rejection must cancel the earlier ciphertext recovery")
	sentRequest := decodeImagesRejectionJSON(t, string(upstream.requests[0].body))
	require.Equal(t, "synthetic-bare-cipher", sentRequest.Get("input.1.encrypted_content").String(), "the actual request must contain a recoverable reasoning ciphertext")
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "response.failed", dispatches[0].eventName)
	terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
	require.Equal(t, "response.failed", terminal.Get("type").String())
	require.Equal(t, "failed", terminal.Get("response.status").String())
	require.JSONEq(t, `{"code":"invalid_prompt","type":"invalid_request_error","message":"Final prompt rejection","param":"input"}`, terminal.Get("response.error").Raw)
	require.NotContains(t, recorder.Body.String(), "invalid_encrypted_content")
	require.NotContains(t, recorder.Body.String(), "unexpected cipher replay")
	require.Nil(t, GetOpsCyberPolicy(ginContext))
}

func TestNativeSameFrameAuthoritativeFailureSupersedesBareCandidate(t *testing.T) {
	const visiblePayload = `{"type":"response.output_text.delta","item_id":"msg_consumer","output_index":0,"content_index":0,"delta":"hello"}`
	const visibleFrame = "id: native-before-refusal\nevent: response.output_text.delta\ndata: " + visiblePayload + "\n\n"
	const barePayload = `{"code":"invalid_prompt","message":"Pending authority rejection","param":"input","\u006disalignment":{"private":"private native authority detail"}}`
	const authoritativePayload = `{"type":"response.failed","response":{"id":"resp_native_bio_authority","status":"failed","error":{"type":"invalid_request_error","code":"bio_policy","message":"Authoritative bio rejection","param":"input","\u006disalignment":{"private":"private native authority detail"}},"output":[],"usage":{"input_tokens":19,"output_tokens":31,"total_tokens":50}}}`
	const authorityFrame = ": authority review\nevent: error\ndata: " + barePayload + "\ndata: " + authoritativePayload + "\nid:\n\n"
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			response := nativeHTTPSSEReply(visibleFrame + authorityFrame)
			response.Header.Set("X-Request-ID", "req-native-same-frame-authority")
			return response
		},
	}
	gateway := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{
			LogUpstreamErrorBody:         true,
			LogUpstreamErrorBodyMaxBytes: 4096,
		}},
		httpUpstream: upstream,
	}
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
	ginContext, recorder := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "%v", err)
	require.Contains(t, err.Error(), "Authoritative bio rejection")
	require.NotContains(t, err.Error(), "Pending authority rejection")
	require.Len(t, upstream.requests, 1)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
	require.True(t, strings.HasPrefix(recorder.Body.String(), visibleFrame))
	require.NotContains(t, recorder.Body.String(), "Pending authority rejection")
	require.NotContains(t, recorder.Body.String(), "private native authority detail")
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 2, "publish the earlier visible value and only the authoritative failure")
	require.Equal(t, "response.output_text.delta", dispatches[0].eventName)
	require.Equal(t, "native-before-refusal", dispatches[0].eventID)
	visible := decodeImagesRejectionJSON(t, dispatches[0].data)
	require.JSONEq(t, visiblePayload, visible.Raw)
	require.Equal(t, "error", dispatches[1].eventName, "the final JSON keeps the physical frame's event name")
	require.Empty(t, dispatches[1].eventID)
	terminal := decodeImagesRejectionJSON(t, dispatches[1].data)
	require.Equal(t, "response.failed", terminal.Get("type").String())
	require.Equal(t, "resp_native_bio_authority", terminal.Get("response.id").String())
	require.Equal(t, "failed", terminal.Get("response.status").String())
	require.JSONEq(t, `{"type":"invalid_request_error","code":"bio_policy","message":"Authoritative bio rejection","param":"input"}`, terminal.Get("response.error").Raw)
	require.Nil(t, GetOpsCyberPolicy(ginContext))
	opsValue, exists := ginContext.Get(OpsUpstreamErrorsKey)
	require.True(t, exists)
	events, ok := opsValue.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.Equal(t, http.StatusOK, events[0].UpstreamStatusCode)
	require.Equal(t, "req-native-same-frame-authority", events[0].UpstreamRequestID)
	require.Equal(t, "Authoritative bio rejection", events[0].Message)
	require.JSONEq(t, authoritativePayload, events[0].Detail)
	diagnostic := decodeImagesRejectionJSON(t, events[0].Detail)
	require.EqualValues(t, 19, diagnostic.Get("response.usage.input_tokens").Int())
	require.EqualValues(t, 31, diagnostic.Get("response.usage.output_tokens").Int())
}
