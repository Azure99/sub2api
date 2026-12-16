//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type nativeHTTPObservedRequest struct {
	body      []byte
	headers   http.Header
	accountID int64
	profile   *tlsfingerprint.Profile
}

type nativeHTTPRecordingUpstream struct {
	t        *testing.T
	requests []nativeHTTPObservedRequest
	reply    func(int) *http.Response
}

func (upstream *nativeHTTPRecordingUpstream) Do(request *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	return upstream.recordAndReply(request, accountID, nil)
}

func (upstream *nativeHTTPRecordingUpstream) DoWithTLS(request *http.Request, _ string, accountID int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.recordAndReply(request, accountID, profile)
}

func (upstream *nativeHTTPRecordingUpstream) recordAndReply(request *http.Request, accountID int64, profile *tlsfingerprint.Profile) (*http.Response, error) {
	body := readRequestBody(upstream.t, request.Body)
	if request.Header.Get("Content-Encoding") == "zstd" {
		body = decodeZstd(upstream.t, body)
	}
	upstream.requests = append(upstream.requests, nativeHTTPObservedRequest{
		body:      body,
		headers:   request.Header.Clone(),
		accountID: accountID,
		profile:   profile,
	})
	return upstream.reply(len(upstream.requests)), nil
}

func nativeHTTPJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func nativeHTTPSSEReply(body string) *http.Response {
	response := nativeHTTPJSONResponse(http.StatusOK, body)
	response.Header.Set("Content-Type", "text/event-stream")
	return response
}

func nativeHTTPContext(body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	requestContext, _ := gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	requestContext.Request.Header.Set("User-Agent", "codex_vscode/0.177.4")
	requestContext.Request.Header.Set("session-id", "native-session")
	SetOpenAIClientTransport(requestContext, OpenAIClientTransportHTTP)
	return requestContext, recorder
}

func TestNativeHTTPPreservesProtocolFieldsForOAuthAndPAT(t *testing.T) {
	for _, authentication := range []struct {
		name string
		mode string
	}{
		{
			name: "OAuth",
		},
		{
			name: "PAT",
			mode: OpenAIAuthModePersonalAccessToken,
		},
	} {
		t.Run(authentication.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			if authentication.mode != "" {
				account.Credentials["auth_mode"] = authentication.mode
				account.Credentials["access_token"] = "at-native-protocol-test"
				delete(account.Credentials, "refresh_token")
			}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_native","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
			  "model": "gpt-5.4",
			  "stream": false,
			  "instructions": "native instructions",
			  "reasoning": {
			    "effort": "minimal"
			  },
			  "text": {
			    "format": {
			      "type": "json_schema",
			      "name": "result",
			      "strict": true,
			      "schema": {
			        "$id": "native-schema",
			        "type": "object",
			        "properties": {
			          "value": {
			            "type": "string",
			            "default": "native"
			          }
			        },
			        "required": [
			          "value"
			        ],
			        "additionalProperties": false
			      }
			    }
			  },
			  "internal_chat_message_metadata_passthrough": {
			    "native": "metadata"
			  },
			  "tools": [
			    {
			      "type": "function",
			      "name": "python",
			      "parameters": {
			        "type": "object",
			        "properties": {
			          "value": {
			            "default": "keep"
			          }
			        }
			      }
			    }
			  ],
			  "input": [
			    {
			      "type": "reasoning",
			      "id": "rs_native",
			      "summary": [],
			      "encrypted_content": "cipher",
			      "content": [
			        {
			          "type": "reasoning_text",
			          "text": "visible reasoning"
			        }
			      ]
			    },
			    {
			      "type": "custom_tool_call",
			      "id": "ctc_native",
			      "call_id": "call_reference",
			      "name": "apply_patch",
			      "input": "patch"
			    },
			    {
			      "type": "custom_tool_call_output",
			      "id": "ctco_native",
			      "call_id": "call_reference",
			      "output": "done"
			    },
			    {
			      "type": "function_call_output",
			      "name": "send_message_to_thread",
			      "namespace": "codex_app",
			      "output": "delegation"
			    },
			    {
			      "type": "message",
			      "role": "user",
			      "content": "continue"
			    }
			  ]
			}`)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.Header.Set("x-codex-exclude", "model_instructions")
			requestContext.Request.Header.Set("x-codex-exclude-stream-fields", "response.usage")

			result, err := gateway.Forward(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			require.NotNil(t, result.ResultSource)
			require.Len(t, upstream.requests, 1)
			sent := upstream.requests[0]
			require.Equal(t, tlsfingerprint.Codex0177, sent.profile)
			require.Equal(t, "zstd,gzip", sent.headers.Get("Accept-Encoding"))
			require.Equal(t, "native-session", sent.headers.Get("session-id"))
			require.Equal(t, "model_instructions", sent.headers.Get("x-codex-exclude"))
			require.Equal(t, "response.usage", sent.headers.Get("x-codex-exclude-stream-fields"))
			require.Equal(t, "python", gjson.GetBytes(sent.body, "tools.0.name").String())
			require.Equal(t, "minimal", gjson.GetBytes(sent.body, "reasoning.effort").String())
			for _, path := range []string{
				"text.format.schema",
				"tools.0.parameters",
				"input.0",
				"input.3",
				"internal_chat_message_metadata_passthrough",
			} {
				require.JSONEq(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(sent.body, path).Raw, path)
			}
			require.Equal(t, "ctco_native", gjson.GetBytes(sent.body, "input.2.id").String())
			require.Equal(t, "done", gjson.GetBytes(sent.body, "input.2.output").String())
			require.Equal(t, "ctc_native", gjson.GetBytes(sent.body, "input.1.id").String())
			require.Equal(t, "call_reference", gjson.GetBytes(sent.body, "input.1.call_id").String())
			require.Equal(t, gjson.GetBytes(sent.body, "input.1.call_id").String(), gjson.GetBytes(sent.body, "input.2.call_id").String())
		})
	}
}

func TestNativeHTTPCipherRecoveryRetriesOnlyBeforeOutputAndRetainsOwnerLineage(t *testing.T) {
	const errorBody = `{
	  "error": {
	    "type": "invalid_request_error",
	    "code": "invalid_encrypted_content",
	    "message": "The encrypted content could not be verified."
	  }
	}`
	const failurePayload = `{
	  "type": "response.failed",
	  "response": {
	    "status": "failed",
	    "error": {
	      "type": "invalid_request_error",
	      "code": "invalid_encrypted_content",
	      "message": "The encrypted content could not be verified."
	    }
	  }
	}`
	var compactFailure bytes.Buffer
	require.NoError(t, json.Compact(&compactFailure, []byte(failurePayload)))
	failureEvent := "event: response.failed\ndata: " + compactFailure.String() + "\n\n"
	for _, scenario := range []struct {
		name               string
		initialStatus      int
		initialContentType string
		initialBody        string
		wantError          bool
		wantAttempts       int
		wantVisibleOutput  bool
		checkOwnerLineage  bool
	}{
		{
			name:               "HTTP ciphertext rejection",
			initialStatus:      http.StatusBadRequest,
			initialContentType: "application/json",
			initialBody:        errorBody,
			wantError:          false,
			wantAttempts:       2,
			wantVisibleOutput:  false,
			checkOwnerLineage:  true,
		},
		{
			name:               "SSE ciphertext rejection",
			initialStatus:      http.StatusOK,
			initialContentType: "text/event-stream",
			initialBody:        failureEvent,
			wantError:          false,
			wantAttempts:       2,
			wantVisibleOutput:  false,
			checkOwnerLineage:  true,
		},
		{
			name:               "SSE rejection after output",
			initialStatus:      http.StatusOK,
			initialContentType: "text/event-stream",
			initialBody:        "data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible output\"}\n\n" + failureEvent,
			wantError:          true,
			wantAttempts:       1,
			wantVisibleOutput:  true,
			checkOwnerLineage:  true,
		},
		{
			name:               "generic bad request",
			initialStatus:      http.StatusBadRequest,
			initialContentType: "application/json",
			initialBody:        `{"detail":"Bad Request"}`,
			wantError:          true,
			wantAttempts:       1,
			wantVisibleOutput:  false,
			checkOwnerLineage:  false,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(attempt int) *http.Response {
					if attempt > 1 {
						return nativeHTTPSSEReply(alphaSearchResponsesSSE("done"))
					}
					response := nativeHTTPJSONResponse(scenario.initialStatus, scenario.initialBody)
					response.Header.Set("Content-Type", scenario.initialContentType)
					return response
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			account := openAITokenSourceAccount()
			body := []byte(`{
			  "model": "gpt-5.4",
			  "stream": true,
			  "input": [
			    {
			      "type": "reasoning",
			      "id": "rs_replay",
			      "summary": [],
			      "encrypted_content": "cipher",
			      "content": [
			        {
			          "type": "reasoning_text",
			          "text": "retained plaintext"
			        }
			      ]
			    },
			    {
			      "type": "message",
			      "role": "user",
			      "content": "continue"
			    }
			  ]
			}`)
			requestContext, recorder := nativeHTTPContext(body)
			requestContext.Request.Header.Set("x-openai-subagent", "collab_spawn")
			requestContext.Request.Header.Set("x-codex-parent-thread-id", "recovery-parent")
			_, err := gateway.Forward(context.Background(), requestContext, account, body)
			if scenario.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, upstream.requests, scenario.wantAttempts)
			for _, sent := range upstream.requests {
				require.Equal(t, "collab_spawn", sent.headers.Get("x-openai-subagent"))
				require.Equal(t, "recovery-parent", sent.headers.Get("x-codex-parent-thread-id"))
			}
			if !scenario.checkOwnerLineage {
				return
			}
			if scenario.wantVisibleOutput {
				require.Contains(t, recorder.Body.String(), "visible output")
				require.Contains(t, recorder.Body.String(), "invalid_encrypted_content")
			} else {
				require.False(t, gjson.GetBytes(upstream.requests[1].body, "input.0.id").Exists())
				require.False(t, gjson.GetBytes(upstream.requests[1].body, "input.0.encrypted_content").Exists())
				require.JSONEq(t, gjson.GetBytes(body, "input.0.content").Raw, gjson.GetBytes(upstream.requests[1].body, "input.0.content").Raw)
			}
			account.Credentials["access_token"] = "rotated-same-owner-token"
			requestContext, _ = nativeHTTPContext(body)
			_, err = gateway.Forward(context.Background(), requestContext, account, body)
			require.NoError(t, err)
			lastRequest := upstream.requests[len(upstream.requests)-1]
			require.Empty(t, lastRequest.headers.Get("x-openai-subagent"))
			require.Empty(t, lastRequest.headers.Get("x-codex-parent-thread-id"))
			require.False(t, gjson.GetBytes(lastRequest.body, "input.0.encrypted_content").Exists())
			account.Credentials["chatgpt_user_id"] = "replacement-owner"
			requestContext, _ = nativeHTTPContext(body)
			_, err = gateway.Forward(context.Background(), requestContext, account, body)
			require.NoError(t, err)
			lastRequest = upstream.requests[len(upstream.requests)-1]
			require.Equal(t, "cipher", gjson.GetBytes(lastRequest.body, "input.0.encrypted_content").String())
		})
	}
}

func TestNativeHTTPFlatCipherRejectionRetainsStructuredError(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		errorPayload  string
		wantErrorType string
	}{
		{
			name: "explicit business error type",
			errorPayload: `{
			  "type": "invalid_type",
			  "code": "invalid_encrypted_content",
			  "param": "input",
			  "message": "The encrypted content could not be verified."
			}`,
			wantErrorType: "invalid_type",
		},
		{
			name: "omitted error type",
			errorPayload: `{
			  "code": "invalid_encrypted_content",
			  "param": "input",
			  "message": "The encrypted content could not be verified."
			}`,
			wantErrorType: "invalid_request_error",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var compactError bytes.Buffer
			require.NoError(t, json.Compact(&compactError, []byte(scenario.errorPayload)))
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply("event: error\ndata: " + compactError.String() + "\n\n")
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
			  "model": "gpt-5.4",
			  "stream": true,
			  "input": [
			    {
			      "role": "user",
			      "content": "continue"
			    }
			  ]
			}`)
			requestContext, recorder := nativeHTTPContext(body)

			result, err := gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)

			require.Error(t, err)
			require.Nil(t, result)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var clientError struct {
				Error map[string]string `json:"error"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &clientError))
			require.Equal(t, map[string]string{
				"type":    scenario.wantErrorType,
				"code":    "invalid_encrypted_content",
				"param":   "input",
				"message": "The encrypted content could not be verified.",
			}, clientError.Error)
		})
	}
}

func TestNativeHTTPCompactFallbackRecalculatesVerbosityAndRetainsSchema(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		initialModel      string
		fallbackModel     string
		initialVerbosity  bool
		fallbackVerbosity bool
	}{
		{
			name:             "fallback stops matching client model",
			initialModel:     "gpt-6-sol",
			fallbackModel:    "gpt-5.2",
			initialVerbosity: true,
		},
		{
			name:              "fallback restores the client model",
			initialModel:      "gpt-5.2",
			fallbackModel:     "gpt-6-sol",
			fallbackVerbosity: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(attempt int) *http.Response {
					if attempt == 1 {
						return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"context_length_exceeded","message":"context window exceeded"}}`)
					}
					return nativeHTTPSSEReply("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_compact\",\"status\":\"completed\",\"output\":[{\"type\":\"compaction\",\"id\":\"cmp_native\",\"encrypted_content\":\"checkpoint\"}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n")
				},
			}
			gateway := &OpenAIGatewayService{
				cfg: &config.Config{
					Gateway: config.GatewayConfig{OpenAICompactModel: scenario.fallbackModel},
				},
				httpUpstream: upstream,
			}
			body, err := json.Marshal(map[string]any{
				"model":        scenario.initialModel,
				"stream":       true,
				"instructions": "compact instructions",
				"text": map[string]any{
					"verbosity": "low",
					"format": map[string]any{
						"type":   "json_schema",
						"name":   "native_compact_schema",
						"schema": map[string]any{"type": "object"},
					},
				},
				"input": []any{
					map[string]any{
						"role":    "user",
						"content": "compact history",
					},
					map[string]any{"type": "compaction_trigger"},
				},
			})
			require.NoError(t, err)
			requestContext, _ := nativeHTTPContext(body)
			ctx := context.WithValue(requestContext.Request.Context(), ctxkey.Model, "gpt-6-sol")
			requestContext.Request = requestContext.Request.WithContext(ctx)
			MarkOpenAINativeCompactionV2(requestContext)

			result, err := gateway.Forward(ctx, requestContext, openAITokenSourceAccount(), body)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requests, 2)
			require.Equal(t, scenario.initialVerbosity, gjson.GetBytes(upstream.requests[0].body, "text.verbosity").Exists())
			require.Equal(t, scenario.fallbackVerbosity, gjson.GetBytes(upstream.requests[1].body, "text.verbosity").Exists())
			for _, sent := range upstream.requests {
				require.True(t, HasCompactionTriggerInInput(sent.body))
				require.Equal(t, []string{codexCLIVersion}, sent.headers.Values("Version"))
				require.JSONEq(t, gjson.GetBytes(body, "text.format").Raw, gjson.GetBytes(sent.body, "text.format").Raw)
			}
		})
	}
}

func TestNativeHTTPAgentIdentityKeepsSignedSourceAndEmptyBearer(t *testing.T) {
	const inferenceCallID = "b00f9d75-08c8-46cb-b557-b15be124585b"
	const responsesBody = `{
	  "model": "gpt-5.4",
	  "stream": false,
	  "reasoning": {
	    "effort": "minimal"
	  },
	  "input": [
	    {
	      "type": "custom_tool_call",
	      "id": "ctc_agent",
	      "call_id": "call_agent",
	      "name": "apply_patch",
	      "input": "patch"
	    },
	    {
	      "type": "custom_tool_call_output",
	      "id": "ctco_agent",
	      "call_id": "call_agent",
	      "output": "done"
	    },
	    {
	      "type": "function_call_output",
	      "name": "send_message_to_thread",
	      "namespace": "codex_app",
	      "output": "delegation"
	    }
	  ]
	}`
	for _, entry := range []struct {
		name             string
		path             string
		body             string
		directCredential bool
	}{
		{
			name: "responses",
			path: "/v1/responses",
			body: responsesBody,
		},
		{
			name:             "direct responses",
			path:             "/v1/responses",
			body:             responsesBody,
			directCredential: true,
		},
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: `{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "messages",
			path: "/v1/messages",
			body: `{
			  "model": "gpt-5.4",
			  "stream": false,
			  "max_tokens": 32,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ]
			}`,
		},
		{
			name: "alpha search",
			path: "/v1/alpha/search",
			body: `{"model":"gpt-5.4","commands":{"search_query":[{"q":"Agent source"}]}}`,
		},
		{
			name:             "direct alpha search",
			path:             "/v1/alpha/search",
			body:             `{"model":"gpt-5.4","commands":{"search_query":[{"q":"Agent source"}]}}`,
			directCredential: true,
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			key, privateKey := newTestAgentIdentityKey(t)
			parent := openAITokenSourceAccount()
			parent.Extra = map[string]any{codexFingerprintModeExtraKey: "off"}
			parent.Credentials = map[string]any{
				"auth_mode":          OpenAIAuthModeAgentIdentity,
				"agent_runtime_id":   key.runtimeID,
				"agent_private_key":  privateKey,
				"task_id":            key.taskID,
				"chatgpt_account_id": "agent-workspace",
			}
			parentID := parent.ID
			selected := snapshotOAuthRefreshAccount(parent)
			selected.ID = 1205
			selected.ParentAccountID = &parentID
			selected.Credentials = map[string]any{}
			selected.Extra = map[string]any{codexFingerprintModeExtraKey: "device"}
			if entry.directCredential {
				selected = snapshotOAuthRefreshAccount(parent)
				selected.Extra = map[string]any{codexFingerprintModeExtraKey: "device"}
			}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					parent.Credentials["task_id"] = "task-after-request-signature"
					selected.Credentials["task_id"] = "task-after-request-signature"
					return nativeHTTPSSEReply(alphaSearchResponsesSSE("Agent reply"))
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				accountRepo:  stubOpenAIAccountRepo{accounts: []Account{*parent}},
				httpUpstream: upstream,
			}
			body := []byte(entry.body)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request = httptest.NewRequest(http.MethodPost, entry.path, bytes.NewReader(body))
			requestContext.Request.Header.Set("User-Agent", "codex_vscode/0.177.4")
			requestContext.Request.Header.Set("x-codex-exclude", "model_instructions")
			requestContext.Request.Header.Set("x-codex-exclude-stream-fields", "response.usage")
			requestContext.Request.Header.Set("x-codex-guardian", "reviewer")
			requestContext.Request.Header.Set("Authorization", "Bearer inbound-must-not-forward")
			if entry.path == "/v1/responses" || entry.path == "/v1/alpha/search" {
				requestContext.Request.Header.Set("x-openai-internal-codex-residency", "us")
				// A search caller's extra trace header must not become a Responses reference.
				requestContext.Request.Header.Set("x-codex-inference-call-id", inferenceCallID)
				requestContext.Request.Header.Set("x-openai-unlisted-debug-id", "unlisted-value")
			}
			var result *OpenAIForwardResult
			var source *OpenAIResultSource
			var err error
			switch entry.path {
			case "/v1/responses":
				result, err = gateway.Forward(context.Background(), requestContext, selected, body)
			case "/v1/chat/completions":
				result, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, selected, body, "", "")
			case "/v1/messages":
				result, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, selected, body, "", "")
			case "/v1/alpha/search":
				result, source, err = gateway.ForwardAlphaSearch(context.Background(), requestContext, selected, body)
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, result.ResultSource)
			require.Equal(t, OpenAIResultProtectDeviceTarget, result.ResultSource.Protection)
			require.Nil(t, OpenAIStrictResultSource(result.ResultSource))
			require.Empty(t, result.ResultSource.SentBearer)
			require.Equal(t, key.taskID, result.ResultSource.Credential.GetCredential("task_id"))
			require.Equal(t, "task-after-request-signature", selected.GetCredential("task_id"))
			if entry.path == "/v1/alpha/search" {
				require.Equal(t, result.ResultSource, source)
			}
			require.Len(t, upstream.requests, 1)
			sent := upstream.requests[0]
			require.Nil(t, sent.profile)
			require.True(t, strings.HasPrefix(sent.headers.Get("Authorization"), "AgentAssertion "))
			require.Equal(t, key.taskID, decodeAgentAssertionTask(t, sent.headers.Get("Authorization")))
			require.Equal(t, "agent-workspace", sent.headers.Get("ChatGPT-Account-ID"))
			require.Empty(t, sent.headers.Get("Content-Encoding"))
			if entry.path == "/v1/responses" || entry.path == "/v1/alpha/search" {
				require.Equal(t, "us", sent.headers.Get("x-openai-internal-codex-residency"))
				require.Empty(t, sent.headers.Values("x-openai-unlisted-debug-id"))
			}
			if entry.path == "/v1/responses" {
				require.Equal(t, inferenceCallID, sent.headers.Get("x-codex-inference-call-id"))
				require.Equal(t, codexCLIVersion, sent.headers.Get("Version"))
				require.Empty(t, sent.headers.Values("x-codex-guardian"))
				require.Equal(t, "model=gpt-5.4", sent.headers.Get(openAICodexRoutingHintHeader))
				require.Equal(t, "model_instructions", sent.headers.Get("x-codex-exclude"))
				require.Equal(t, "response.usage", sent.headers.Get("x-codex-exclude-stream-fields"))
				require.Equal(t, "minimal", gjson.GetBytes(sent.body, "reasoning.effort").String())
				require.Equal(t, "codex_app", gjson.GetBytes(sent.body, `input.#(name=="send_message_to_thread").namespace`).String())
				require.False(t, gjson.GetBytes(sent.body, `input.#(type=="custom_tool_call_output").id`).Exists())
			}
			if entry.path == "/v1/alpha/search" {
				require.Empty(t, sent.headers.Values("x-codex-inference-call-id"))
			}
		})
	}
}

func TestNativeHTTPBridgePreservesSessionsAndUsesTheSelectedRowInstallation(t *testing.T) {
	for _, entry := range []string{"chat completions", "messages"} {
		t.Run(entry, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(alphaSearchResponsesSSE("bridge reply"))
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			firstRow := openAITokenSourceAccount()
			firstRow.Extra[codexFingerprintSeedExtraKey] = "11111111-1111-4111-8111-111111111111"
			secondRow := snapshotOAuthRefreshAccount(firstRow)
			secondRow.ID = firstRow.ID + 1
			secondRow.Extra = map[string]any{
				codexFingerprintModeExtraKey: "device",
				codexFingerprintSeedExtraKey: "22222222-2222-4222-8222-222222222222",
			}
			for _, row := range []*Account{firstRow, firstRow, secondRow} {
				body := []byte(`{
				  "model": "gpt-5.4",
				  "stream": false,
				  "max_tokens": 32,
				  "messages": [
				    {
				      "role": "user",
				      "content": "hello"
				    }
				  ]
				}`)
				requestContext, _ := nativeHTTPContext(body)
				requestContext.Request.URL.Path = "/v1/messages"
				if entry == "chat completions" {
					requestContext.Request.URL.Path = "/v1/chat/completions"
				}
				requestContext.Request.Header.Set("thread-id", "native-thread")
				requestContext.Request.Header.Set("x-codex-window-id", "native-window")
				requestContext.Request.Header.Set("x-codex-parent-thread-id", "native-parent")
				requestContext.Request.Header.Set("x-openai-subagent", "collab_spawn")
				turnMetadata, err := json.Marshal(map[string]any{
					"installation_id": "client-installation",
					"session_id":      "native-session",
					"thread_id":       "native-thread",
					"turn_id":         "native-turn",
					"sandbox": map[string]any{
						"mode": "workspace-write",
					},
				})
				require.NoError(t, err)
				requestContext.Request.Header.Set("x-codex-turn-metadata", string(turnMetadata))
				if entry == "chat completions" {
					_, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, row, body, "client-cache-key", "")
				} else {
					_, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, row, body, "client-cache-key", "")
				}
				require.NoError(t, err)
				sent := upstream.requests[len(upstream.requests)-1]
				require.Equal(t, row.ID, sent.accountID)
				require.Equal(t, tlsfingerprint.Codex0177, sent.profile)
				require.Equal(t, "native-session", sent.headers.Get("session-id"))
				require.Equal(t, "native-thread", sent.headers.Get("thread-id"))
				require.Equal(t, "native-window", sent.headers.Get("x-codex-window-id"))
				require.Equal(t, "native-parent", sent.headers.Get("x-codex-parent-thread-id"))
				require.Equal(t, "collab_spawn", sent.headers.Get("x-openai-subagent"))
				require.Empty(t, sent.headers.Get("session_id"))
				require.Empty(t, sent.headers.Get("conversation_id"))
				installationID := sent.headers.Get("x-codex-installation-id")
				require.NotEmpty(t, installationID)
				metadata := gjson.Parse(sent.headers.Get("x-codex-turn-metadata"))
				require.Equal(t, installationID, metadata.Get("installation_id").String())
				require.Equal(t, "native-turn", metadata.Get("turn_id").String())
				require.Equal(t, "workspace-write", metadata.Get("sandbox.mode").String())
			}
			require.Equal(t, upstream.requests[0].headers.Get("x-codex-installation-id"), upstream.requests[1].headers.Get("x-codex-installation-id"))
			require.NotEqual(t, upstream.requests[0].headers.Get("x-codex-installation-id"), upstream.requests[2].headers.Get("x-codex-installation-id"))
		})
	}
}

func TestNativeHTTPClientFamilyDenialCommitsOnlyOneResponse(t *testing.T) {
	for _, alreadyStreaming := range []bool{false, true} {
		account := openAITokenSourceAccount()
		account.Extra["codex_cli_only"] = true
		requestContext, recorder := nativeHTTPContext(nil)
		requestContext.Request.Header.Set("User-Agent", "unlisted-app-server/0.177.4")
		if alreadyStreaming {
			requestContext.Writer.Header().Set("Content-Type", "text/event-stream")
			_, _ = requestContext.Writer.WriteString(": waiting\n\n")
			requestContext.Writer.Flush()
		}
		_, err := (&OpenAIGatewayService{}).Forward(context.Background(), requestContext, account, []byte(`{"model":"gpt-5.4","input":"hello"}`))
		require.Error(t, err)
		require.True(t, IsResponseCommitted(requestContext))
		if alreadyStreaming {
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, 1, strings.Count(recorder.Body.String(), "event: response.failed"))
		} else {
			require.Equal(t, http.StatusForbidden, recorder.Code)
			require.True(t, json.Valid(recorder.Body.Bytes()))
			require.NotContains(t, recorder.Body.String(), "response.failed")
		}
	}
}

func TestNativeHTTPUnknownOwnerCipherRecoveryDoesNotRememberReplayHistory(t *testing.T) {
	account := openAITokenSourceAccount()
	delete(account.Credentials, "chatgpt_user_id")
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(attempt int) *http.Response {
			if attempt == 1 {
				return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`)
			}
			return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_unknown","usage":{"input_tokens":1,"output_tokens":1}}`)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	body := []byte(`{
	  "model": "gpt-5.4",
	  "stream": false,
	  "input": [
	    {
	      "type": "message",
	      "role": "assistant",
	      "encrypted_content": "unknown-owner-replay",
	      "content": [
	        {
	          "type": "output_text",
	          "text": "preserved plaintext"
	        }
	      ]
	    },
	    {
	      "role": "user",
	      "content": "continue"
	    }
	  ]
	}`)
	requestContext, _ := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 2)
	require.False(t, gjson.GetBytes(upstream.requests[1].body, "input.0.encrypted_content").Exists())
	requestContext, _ = nativeHTTPContext(body)
	_, err = gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Equal(t, "unknown-owner-replay", gjson.GetBytes(upstream.requests[2].body, "input.0.encrypted_content").String())
}

func TestNativeHTTPTurnStateUsesDeliveredBlobAndConfirmedOwner(t *testing.T) {
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			response := nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_state","usage":{"input_tokens":1,"output_tokens":1}}`)
			response.Header.Set("x-codex-turn-state", "delivered-state")
			return response
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	account := openAITokenSourceAccount()
	body := []byte(`{"model":"gpt-5.4","stream":false,"input":"hello"}`)
	requestContext, recorder := nativeHTTPContext(body)
	requestContext.Request.Header.Set("x-codex-turn-state", "unproven-state")
	_, err := gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Empty(t, upstream.requests[0].headers.Get("x-codex-turn-state"))
	require.Equal(t, "delivered-state", recorder.Header().Get("x-codex-turn-state"))

	account.Credentials["access_token"] = "rotated-token"
	requestContext, _ = nativeHTTPContext(body)
	requestContext.Request.Header.Set("session-id", "native-fork-session")
	requestContext.Request.Header.Set("x-codex-turn-state", "delivered-state")
	_, err = gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Equal(t, "delivered-state", upstream.requests[1].headers.Get("x-codex-turn-state"))
	require.Equal(t, "native-fork-session", upstream.requests[1].headers.Get("session-id"))

	account.Credentials["chatgpt_user_id"] = "new-owner"
	requestContext, _ = nativeHTTPContext(body)
	requestContext.Request.Header.Set("x-codex-turn-state", "delivered-state")
	_, err = gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Empty(t, upstream.requests[2].headers.Get("x-codex-turn-state"))
}

func TestNativeHTTPTurnStateIsNotLearnedAfterHeaderCommit(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	account := openAITokenSourceAccount()
	requestContext, recorder := nativeHTTPContext(nil)
	requestContext.Writer.Header().Set("Content-Type", "text/event-stream")
	_, _ = requestContext.Writer.WriteString(": waiting\n\n")
	requestContext.Writer.Flush()
	gateway.relayOpenAICodexTurnState(requestContext, account, http.Header{
		"X-Codex-Turn-State": []string{"undelivered-state"},
	})
	require.Empty(t, recorder.Header().Get("x-codex-turn-state"))
	nextContext, _ := nativeHTTPContext(nil)
	headers := http.Header{"X-Codex-Turn-State": []string{"undelivered-state"}}
	gateway.guardOpenAICodexTurnStateEcho(nextContext, account, headers)
	require.Empty(t, headers.Get("x-codex-turn-state"))
}

func TestNativeHTTPPreservesDeveloperInstructionsAndProvidedEmptyStreamFields(t *testing.T) {
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_developer","usage":{"input_tokens":1,"output_tokens":1}}`)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	body := []byte(`{
	  "model": "gpt-5.4",
	  "stream": false,
	  "input": [
	    {
	      "role": "developer",
	      "content": [
	        {
	          "type": "input_text",
	          "text": "native developer instructions"
	        }
	      ]
	    },
	    {
	      "role": "user",
	      "content": "hello"
	    }
	  ]
	}`)
	requestContext, _ := nativeHTTPContext(body)
	requestContext.Request.Header.Set("x-codex-exclude-stream-fields", "")
	_, err := gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	sent := upstream.requests[0]
	require.False(t, gjson.GetBytes(sent.body, "instructions").Exists())
	require.JSONEq(t, gjson.GetBytes(body, "input.0").Raw, gjson.GetBytes(sent.body, "input.0").Raw)
	require.Equal(t, []string{""}, sent.headers.Values("x-codex-exclude-stream-fields"))
	require.Nil(t, sent.headers.Values("x-codex-exclude"))
}

func TestNativeHTTPStandaloneNamespaceRejectionPreservesTheNativeInput(t *testing.T) {
	for _, mode := range []string{"native", "compatibility"} {
		t.Run(mode, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(attempt int) *http.Response {
					if attempt == 1 {
						return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"unknown_parameter","message":"Unknown parameter: 'input[0].namespace'.","param":"input[0].namespace"}}`)
					}
					return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_namespace","usage":{"input_tokens":1,"output_tokens":1}}`)
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
			  "model": "gpt-5.4",
			  "stream": false,
			  "input": [
			    {
			      "type": "function_call_output",
			      "name": "automation_update",
			      "namespace": "codex_app",
			      "output": "standalone native input"
			    }
			  ]
			}`)
			requestContext, _ := nativeHTTPContext(body)
			if mode == "compatibility" {
				requestContext.Request.Header.Set("User-Agent", "compatibility-client/1.0")
			}
			_, err := gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)
			if mode == "native" {
				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
				require.JSONEq(t, gjson.GetBytes(body, "input.0").Raw, gjson.GetBytes(upstream.requests[0].body, "input.0").Raw)
			} else {
				require.NoError(t, err)
				require.Len(t, upstream.requests, 2)
				require.Equal(t, "codex_app", gjson.GetBytes(upstream.requests[0].body, "input.0.namespace").String())
				require.False(t, gjson.GetBytes(upstream.requests[1].body, "input.0.namespace").Exists())
			}
		})
	}
}
