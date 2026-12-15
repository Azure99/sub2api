//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// A later authoritative terminal can replace this provisional ciphertext rejection.
const nativeBareCipherRejectionPayload = `{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "code": "invalid_encrypted_content",
    "param": "input",
    "message": "The encrypted content could not be verified."
  }
}`

func nativeCipherRecoveryAuthoritativeSuccessSSE(t *testing.T, terminalEvent string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type": terminalEvent,
		"response": map[string]any{
			"id":     "resp_authoritative",
			"status": "completed",
			"output": []any{},
			"usage": map[string]int{
				"input_tokens":  7,
				"output_tokens": 3,
			},
		},
	})
	require.NoError(t, err)
	return "event: " + terminalEvent + "\ndata: " + string(payload) + "\n\n"
}

func TestNativeHTTPBareCipherErrorWaitsForTheStreamVerdict(t *testing.T) {
	var bareCipherJSON bytes.Buffer
	require.NoError(t, json.Compact(&bareCipherJSON, []byte(nativeBareCipherRejectionPayload)))
	nativeBareCipherRejectionSSE := "event: error\ndata: " + bareCipherJSON.String() + "\n\n"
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
	var failureJSON bytes.Buffer
	require.NoError(t, json.Compact(&failureJSON, []byte(failurePayload)))
	failureEvent := "event: response.failed\ndata: " + failureJSON.String() + "\n\n"
	for _, scenario := range []struct {
		name            string
		followingEvent  string
		precedingOutput string
		messageSuffix   string
		wantAttempts    int
	}{
		{
			name:         "bare error then EOF",
			wantAttempts: 2,
		},
		{
			name:           "bare error then authoritative cipher failure",
			followingEvent: "response.failed",
			wantAttempts:   2,
		},
		{
			name:           "authoritative completed",
			followingEvent: "response.completed",
			wantAttempts:   1,
		},
		{
			name:           "authoritative done",
			followingEvent: "response.done",
			wantAttempts:   1,
		},
		{
			name:           "completed overrides a bare error with a retry hint",
			followingEvent: "response.completed",
			messageSuffix:  " Please try again.",
			wantAttempts:   1,
		},
		{
			name:           "done overrides a bare error with a retry hint",
			followingEvent: "response.done",
			messageSuffix:  " Please try again.",
			wantAttempts:   1,
		},
		{
			name:            "bare error after partial output",
			precedingOutput: "partial output",
			wantAttempts:    1,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(attempt int) *http.Response {
					if attempt > 1 {
						return nativeHTTPSSEReply(alphaSearchResponsesSSE("recovered output"))
					}
					stream := nativeBareCipherRejectionSSE
					if scenario.messageSuffix != "" {
						stream = strings.Replace(stream, "could not be verified.", "could not be verified."+scenario.messageSuffix, 1)
					}
					if scenario.precedingOutput != "" {
						outputPayload, err := json.Marshal(map[string]string{
							"type":  "response.output_text.delta",
							"delta": scenario.precedingOutput,
						})
						require.NoError(t, err)
						stream = "event: response.output_text.delta\ndata: " + string(outputPayload) + "\n\n" + stream
					}
					if scenario.followingEvent == "response.failed" {
						stream += failureEvent
					} else if scenario.followingEvent != "" {
						stream += nativeCipherRecoveryAuthoritativeSuccessSSE(t, scenario.followingEvent)
					}
					return nativeHTTPSSEReply(stream)
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
			  "model": "gpt-6.2-sol",
			  "stream": true,
			  "instructions": "Controlled bare-error cipher recovery boundary",
			  "input": [
			    {
			      "type": "message",
			      "role": "user",
			      "content": "continue"
			    },
			    {
			      "type": "reasoning",
			      "id": "rs_bare_cipher",
			      "summary": [
			        {
			          "type": "summary_text",
			          "text": "Retained summary"
			        }
			      ],
			      "encrypted_content": "synthetic-bare-cipher",
			      "content": null
			    }
			  ]
			}`)
			requestContext, recorder := nativeHTTPContext(body)

			result, err := gateway.Forward(context.Background(), requestContext, account, body)

			require.Len(t, upstream.requests, scenario.wantAttempts)
			require.Equal(t, "synthetic-bare-cipher", gjson.GetBytes(upstream.requests[0].body, "input.1.encrypted_content").String())
			if scenario.precedingOutput != "" {
				require.Error(t, err)
				require.Contains(t, recorder.Body.String(), scenario.precedingOutput)
				require.Contains(t, recorder.Body.String(), "invalid_encrypted_content")
				require.Contains(t, recorder.Body.String(), `"type":"response.failed"`)
				requestContext, _ = nativeHTTPContext(body)
				_, nextErr := gateway.Forward(context.Background(), requestContext, account, body)
				require.NoError(t, nextErr)
				require.False(t, gjson.GetBytes(upstream.requests[1].body, "input.1.encrypted_content").Exists(), "the rejected ciphertext was recorded without replaying committed output")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotContains(t, recorder.Body.String(), "invalid_encrypted_content")
			require.NotContains(t, recorder.Body.String(), `"type":"response.failed"`)
			if scenario.followingEvent == "response.completed" || scenario.followingEvent == "response.done" {
				require.Equal(t, 7, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
				require.Contains(t, recorder.Body.String(), scenario.followingEvent)
				return
			}
			require.Contains(t, recorder.Body.String(), "recovered output")
			replayed := upstream.requests[1]
			require.Equal(t, upstream.requests[0].accountID, replayed.accountID)
			require.Equal(t, upstream.requests[0].headers.Get("Authorization"), replayed.headers.Get("Authorization"))
			require.False(t, gjson.GetBytes(replayed.body, "input.1.encrypted_content").Exists())
			require.False(t, gjson.GetBytes(replayed.body, "input.1.id").Exists())
			require.JSONEq(t, gjson.GetBytes(body, "input.1.summary").Raw, gjson.GetBytes(replayed.body, "input.1.summary").Raw)
			require.JSONEq(t, gjson.GetBytes(body, "input.0").Raw, gjson.GetBytes(replayed.body, "input.0").Raw)
		})
	}
}

func TestNativeHTTPQuotaTerminalOverridesPendingBareCipherError(t *testing.T) {
	var bareCipherJSON bytes.Buffer
	require.NoError(t, json.Compact(&bareCipherJSON, []byte(nativeBareCipherRejectionPayload)))
	nativeBareCipherRejectionSSE := "event: error\ndata: " + bareCipherJSON.String() + "\n\n"
	const quotaPayload = `{
	  "type": "response.failed",
	  "response": {
	    "id": "resp_final_quota",
	    "status": "failed",
	    "error": {
	      "type": "rate_limit_error",
	      "code": "usage_limit_reached",
	      "status_code": 429,
	      "message": "You have hit your usage limit"
	    },
	    "usage": {
	      "input_tokens": 7,
	      "output_tokens": 0
	    }
	  }
	}`
	var quotaJSON bytes.Buffer
	require.NoError(t, json.Compact(&quotaJSON, []byte(quotaPayload)))
	quotaFailure := "event: response.failed\ndata: " + quotaJSON.String() + "\n\n"
	for _, scenario := range []struct {
		name   string
		prefix string
	}{
		{name: "quota terminal alone"},
		{name: "same quota terminal after pending bare cipher", prefix: nativeBareCipherRejectionSSE},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(scenario.prefix + quotaFailure)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{
			  "model": "gpt-6.3-astra",
			  "stream": true,
			  "instructions": "Controlled terminal classification probe",
			  "input": [
			    {
			      "type": "message",
			      "role": "user",
			      "content": "continue"
			    },
			    {
			      "type": "reasoning",
			      "id": "rs_probe",
			      "summary": [],
			      "encrypted_content": "synthetic-terminal-authority-cipher",
			      "content": null
			    }
			  ]
			}`)
			requestContext, recorder := nativeHTTPContext(body)

			_, err := gateway.Forward(context.Background(), requestContext, account, body)

			require.Len(t, upstream.requests, 1)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
			require.Empty(t, recorder.Body.String())
		})
	}
}

func TestNativeHTTPAuthoritativeSuccessClearsTheBareCipherSignal(t *testing.T) {
	var bareCipherJSON bytes.Buffer
	require.NoError(t, json.Compact(&bareCipherJSON, []byte(nativeBareCipherRejectionPayload)))
	nativeBareCipherRejectionSSE := "event: error\ndata: " + bareCipherJSON.String() + "\n\n"
	for _, terminalEvent := range []string{"response.completed", "response.done"} {
		t.Run(terminalEvent, func(t *testing.T) {
			account := openAITokenSourceAccount()
			source := &OpenAIResultSource{
				Selected:   snapshotOAuthRefreshAccount(account),
				Credential: snapshotOAuthRefreshAccount(account),
			}
			stream := nativeBareCipherRejectionSSE + nativeCipherRecoveryAuthoritativeSuccessSSE(t, terminalEvent)
			requestContext, recorder := nativeHTTPContext(nil)
			gateway := &OpenAIGatewayService{
				cfg:           &config.Config{},
				toolCorrector: NewCodexToolCorrector(),
			}

			result, err := gateway.handleStreamingResponseWithReasoningForSource(
				context.Background(),
				source,
				nativeHTTPSSEReply(stream),
				requestContext,
				account,
				time.Now(),
				"gpt-6.2-sol",
				"gpt-6.2-sol",
				"",
			)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Nil(t, result.invalidEncryptedContent, "the stream result returned to Forward cannot retain a rejection superseded by authoritative success")
			require.Equal(t, 7, result.usage.InputTokens)
			require.Equal(t, 3, result.usage.OutputTokens)
			require.Contains(t, recorder.Body.String(), terminalEvent)
			require.NotContains(t, recorder.Body.String(), "invalid_encrypted_content")
		})
	}
}
