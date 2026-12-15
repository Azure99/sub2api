//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const cancelGuardFixtureTimeout = 5 * time.Second

const cancelGuardCompletedJSON = `{
  "id": "resp_cancel_guard",
  "object": "response",
  "status": "completed",
  "output": [
    {
      "type": "message",
      "role": "assistant",
      "content": [
        {
          "type": "output_text",
          "text": "cancel guard output"
        }
      ]
    }
  ],
  "usage": {
    "input_tokens": 7,
    "output_tokens": 3
  }
}`

const cancelGuardCompactJSON = `{
  "id": "cmp_cancel_guard",
  "object": "response.compaction",
  "output": [
    {
      "type": "compaction",
      "encrypted_content": "cancel-guard-compacted-history"
    }
  ],
  "usage": {
    "input_tokens": 7,
    "output_tokens": 3
  }
}`

func cancelGuardCompletedSSE(t *testing.T) string {
	t.Helper()
	var response map[string]any
	require.NoError(t, json.Unmarshal([]byte(cancelGuardCompletedJSON), &response))
	payload, err := json.Marshal(map[string]any{
		"type":     "response.completed",
		"response": response,
	})
	require.NoError(t, err)
	return "event: response.completed\ndata: " + string(payload) + "\n\n"
}

// Observe the next real Forward request rather than inspecting the origin map.
func forwardCancelGuardEcho(t *testing.T, gateway *OpenAIGatewayService, account *Account, state string) string {
	t.Helper()
	body := []byte(`{
	  "model": "gpt-5.4",
	  "stream": false,
	  "input": "observe retained turn state"
	}`)
	requestContext, _ := nativeHTTPContext(body)
	requestContext.Request.Header.Set(openAICodexTurnStateHeader, state)
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			return nativeHTTPJSONResponse(http.StatusOK, cancelGuardCompletedJSON)
		},
	}
	gateway.httpUpstream = upstream
	result, err := gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.requests, 1)
	return upstream.requests[0].headers.Get(openAICodexTurnStateHeader)
}

func TestTurnStateCancelGuardForwardPaths(t *testing.T) {
	protocols := []struct {
		name         string
		route        string
		clientStream bool
		upstreamBody string
		contentType  string
	}{
		{
			name:         "streaming Responses",
			route:        "/v1/responses",
			clientStream: true,
			upstreamBody: cancelGuardCompletedSSE(t),
			contentType:  "text/event-stream",
		},
		{
			name:         "legacy compact JSON",
			route:        "/v1/responses/compact",
			clientStream: false,
			upstreamBody: cancelGuardCompactJSON,
			contentType:  "application/json",
		},
		{
			name:         "upstream SSE aggregated to JSON",
			route:        "/v1/responses/compact",
			clientStream: false,
			upstreamBody: cancelGuardCompletedSSE(t),
			contentType:  "text/event-stream",
		},
	}
	deliveries := []struct {
		name                  string
		cancelBeforeBody      bool
		expectTurnStateOnEcho bool
	}{
		{
			name:                  "cancel before upstream body",
			cancelBeforeBody:      true,
			expectTurnStateOnEcho: false,
		},
		{
			name:                  "normal completion",
			cancelBeforeBody:      false,
			expectTurnStateOnEcho: true,
		},
	}
	for _, protocol := range protocols {
		t.Run(protocol.name, func(t *testing.T) {
			for _, delivery := range deliveries {
				t.Run(delivery.name, func(t *testing.T) {
					const turnState = "cancel-guard-new-state"
					body, err := json.Marshal(map[string]any{
						"model":  "gpt-5.4",
						"stream": protocol.clientStream,
						"input":  "controlled cancel guard delivery",
					})
					require.NoError(t, err)
					requestContext, recorder := nativeHTTPContext(body)
					requestContext.Request.URL.Path = protocol.route
					downstreamContext, cancelDownstream := context.WithCancel(requestContext.Request.Context())
					defer cancelDownstream()
					requestContext.Request = requestContext.Request.WithContext(downstreamContext)
					reader, releaseBody := io.Pipe()
					defer reader.Close()
					defer releaseBody.Close()
					upstreamReady := make(chan struct{})
					upstream := &nativeHTTPRecordingUpstream{
						t: t,
						reply: func(int) *http.Response {
							response := nativeHTTPJSONResponse(http.StatusOK, "")
							response.Header.Set("Content-Type", protocol.contentType)
							response.Header.Set(openAICodexTurnStateHeader, turnState)
							response.Body = reader
							close(upstreamReady)
							return response
						},
					}
					gateway := &OpenAIGatewayService{
						cfg:          &config.Config{},
						httpUpstream: upstream,
					}
					account := openAITokenSourceAccount()
					type forwardOutcome struct {
						result *OpenAIForwardResult
						err    error
					}
					outcomes := make(chan forwardOutcome, 1)
					go func() {
						result, err := gateway.Forward(downstreamContext, requestContext, account, body)
						outcomes <- forwardOutcome{result: result, err: err}
					}()
					select {
					case <-upstreamReady:
					case <-time.After(cancelGuardFixtureTimeout):
						t.Fatal("Forward did not reach the controlled upstream")
					}
					if delivery.cancelBeforeBody {
						cancelDownstream()
						require.ErrorIs(t, downstreamContext.Err(), context.Canceled)
					}
					bodyWrites := make(chan error, 1)
					go func() {
						_, writeErr := io.Copy(releaseBody, strings.NewReader(protocol.upstreamBody))
						closeErr := releaseBody.Close()
						bodyWrites <- errors.Join(writeErr, closeErr)
					}()
					var outcome forwardOutcome
					select {
					case outcome = <-outcomes:
					case <-time.After(cancelGuardFixtureTimeout):
						t.Fatal("Forward did not complete after the controlled body was released")
					}
					select {
					case writeErr := <-bodyWrites:
						require.NoError(t, writeErr)
					case <-time.After(cancelGuardFixtureTimeout):
						t.Fatal("controlled upstream body writer did not finish")
					}
					require.NoError(t, outcome.err)
					require.NotNil(t, outcome.result)
					require.Equal(t, 7, outcome.result.Usage.InputTokens)
					require.Equal(t, 3, outcome.result.Usage.OutputTokens)
					require.Len(t, upstream.requests, 1)
					echoed := forwardCancelGuardEcho(t, gateway, account, turnState)
					if delivery.expectTurnStateOnEcho {
						require.Equal(t, turnState, recorder.Result().Header.Get(openAICodexTurnStateHeader))
						require.Equal(t, turnState, echoed)
					} else {
						require.Empty(t, echoed)
					}
				})
			}
		})
	}
}

func TestTurnStateCancelGuardPreservesEarlierRecords(t *testing.T) {
	const oldState = "cancel-guard-established-state"
	const newState = "cancel-guard-canceled-new-state"
	gateway := &OpenAIGatewayService{cfg: &config.Config{}}
	oldAccount := openAITokenSourceAccount()
	newAccount := snapshotOAuthRefreshAccount(oldAccount)
	newAccount.ID++
	oldContext, _ := nativeHTTPContext(nil)
	oldResponse := nativeHTTPJSONResponse(http.StatusOK, cancelGuardCompactJSON)
	oldResponse.Header.Set(openAICodexTurnStateHeader, oldState)
	oldResult, err := gateway.handleNonStreamingResponse(
		context.Background(),
		oldResponse,
		oldContext,
		oldAccount,
		"gpt-5.4",
		"gpt-5.4",
	)
	require.NoError(t, err)
	require.Equal(t, 7, oldResult.usage.InputTokens)
	for _, attemptedState := range []string{oldState, newState} {
		canceledContext, _ := nativeHTTPContext(nil)
		downstreamContext, cancelDownstream := context.WithCancel(canceledContext.Request.Context())
		canceledContext.Request = canceledContext.Request.WithContext(downstreamContext)
		cancelDownstream()
		canceledResponse := nativeHTTPJSONResponse(http.StatusOK, cancelGuardCompactJSON)
		canceledResponse.Header.Set(openAICodexTurnStateHeader, attemptedState)
		result, responseErr := gateway.handleNonStreamingResponse(
			downstreamContext,
			canceledResponse,
			canceledContext,
			newAccount,
			"gpt-5.4",
			"gpt-5.4",
		)
		require.NoError(t, responseErr)
		require.Equal(t, 7, result.usage.InputTokens)
		require.Equal(t, oldState, forwardCancelGuardEcho(t, gateway, oldAccount, oldState))
		sessionContext, _ := nativeHTTPContext(nil)
		sessionHeaders := http.Header{}
		sessionHeaders.Set(openAICodexTurnStateHeader, oldState)
		gateway.guardOpenAICodexTurnStateSessionEcho(sessionContext, oldAccount, sessionHeaders)
		require.Equal(t, oldState, sessionHeaders.Get(openAICodexTurnStateHeader))
		gateway.guardOpenAICodexTurnStateSessionEcho(sessionContext, newAccount, sessionHeaders)
		require.Empty(t, sessionHeaders.Get(openAICodexTurnStateHeader))
	}
	require.Empty(t, forwardCancelGuardEcho(t, gateway, newAccount, newState))
}

type cancelGuardWriteFailure struct {
	*httptest.ResponseRecorder
	failed bool
}

func (writer *cancelGuardWriteFailure) Write([]byte) (int, error) {
	writer.failed = true
	return 0, errors.New("synthetic first downstream write failure")
}

func TestTurnStateCancelGuardRetainsWriteFailureResidual(t *testing.T) {
	const turnState = "cancel-guard-write-failure-state"
	body := []byte(`{
	  "model": "gpt-5.4",
	  "stream": true,
	  "input": "write failure without cancellation"
	}`)
	originalContext, recorder := nativeHTTPContext(body)
	writer := &cancelGuardWriteFailure{ResponseRecorder: recorder}
	requestContext, _ := gin.CreateTestContext(writer)
	requestContext.Request = originalContext.Request
	SetOpenAIClientTransport(requestContext, OpenAIClientTransportHTTP)
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(int) *http.Response {
			response := nativeHTTPSSEReply(cancelGuardCompletedSSE(t))
			response.Header.Set(openAICodexTurnStateHeader, turnState)
			return response
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	account := openAITokenSourceAccount()
	result, err := gateway.Forward(requestContext.Request.Context(), requestContext, account, body)
	t.Logf("Forward after synthetic writer failure: %v", err)
	require.True(t, writer.failed)
	require.NoError(t, requestContext.Request.Context().Err())
	require.NotNil(t, result)
	require.Equal(t, 7, result.Usage.InputTokens)
	require.Equal(t, 3, result.Usage.OutputTokens)
	// Registration still occurs when the request is healthy at the check.
	require.Equal(t, turnState, forwardCancelGuardEcho(t, gateway, account, turnState))
}

func TestTurnStateCancelGuardPreservesOutsideScope(t *testing.T) {
	for _, scope := range []struct {
		name            string
		fingerprintMode codexFingerprintMode
		accountType     string
		authMode        string
		passthrough     bool
		transport       OpenAIClientTransport
	}{
		{
			name:            "fingerprint off",
			fingerprintMode: codexFingerprintOff,
			accountType:     AccountTypeOAuth,
			transport:       OpenAIClientTransportHTTP,
		},
		{
			name:            "API key",
			fingerprintMode: codexFingerprintDevice,
			accountType:     AccountTypeAPIKey,
			transport:       OpenAIClientTransportHTTP,
		},
		{
			name:            "actual Agent credential",
			fingerprintMode: codexFingerprintDevice,
			accountType:     AccountTypeOAuth,
			authMode:        OpenAIAuthModeAgentIdentity,
			transport:       OpenAIClientTransportHTTP,
		},
		{
			name:            "passthrough",
			fingerprintMode: codexFingerprintDevice,
			accountType:     AccountTypeOAuth,
			passthrough:     true,
			transport:       OpenAIClientTransportHTTP,
		},
		{
			name:            "WebSocket",
			fingerprintMode: codexFingerprintDevice,
			accountType:     AccountTypeOAuth,
			transport:       OpenAIClientTransportWS,
		},
	} {
		t.Run(scope.name, func(t *testing.T) {
			const turnState = "cancel-guard-legacy-session-state"
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = string(scope.fingerprintMode)
			account.Extra["openai_passthrough"] = scope.passthrough
			account.Type = scope.accountType
			account.Credentials["auth_mode"] = scope.authMode
			requestContext, _ := nativeHTTPContext(nil)
			SetOpenAIClientTransport(requestContext, scope.transport)
			downstreamContext, cancelDownstream := context.WithCancel(requestContext.Request.Context())
			requestContext.Request = requestContext.Request.WithContext(downstreamContext)
			cancelDownstream()
			gateway := &OpenAIGatewayService{cfg: &config.Config{}}
			require.False(t, gateway.usesOpenAIHTTPDeviceTurnState(downstreamContext, requestContext, account))
			response := http.Header{}
			response.Set(openAICodexTurnStateHeader, turnState)
			gateway.relayOpenAICodexTurnState(requestContext, account, response)
			echoContext, _ := nativeHTTPContext(nil)
			differentRow := snapshotOAuthRefreshAccount(account)
			differentRow.ID++
			echoHeaders := http.Header{}
			echoHeaders.Set(openAICodexTurnStateHeader, turnState)
			gateway.guardOpenAICodexTurnStateSessionEcho(echoContext, differentRow, echoHeaders)
			require.Empty(t, echoHeaders.Get(openAICodexTurnStateHeader))
		})
	}
}

func TestTurnStateCancelGuardUsesOriginalRequestDeadline(t *testing.T) {
	const turnState = "cancel-guard-expired-request-state"
	requestContext, _ := nativeHTTPContext(nil)
	expiredDeadline := time.Now().Add(-time.Second)
	downstreamContext, cancelDownstream := context.WithDeadline(requestContext.Request.Context(), expiredDeadline)
	defer cancelDownstream()
	requestContext.Request = requestContext.Request.WithContext(downstreamContext)
	require.ErrorIs(t, downstreamContext.Err(), context.DeadlineExceeded)

	processingContext := context.Background()
	response := nativeHTTPJSONResponse(http.StatusOK, cancelGuardCompactJSON)
	response.Header.Set(openAICodexTurnStateHeader, turnState)
	gateway := &OpenAIGatewayService{cfg: &config.Config{}}
	account := openAITokenSourceAccount()
	result, err := gateway.handleNonStreamingResponse(
		processingContext,
		response,
		requestContext,
		account,
		"gpt-5.4",
		"gpt-5.4",
	)
	require.NoError(t, err)
	require.NoError(t, processingContext.Err())
	require.Equal(t, 7, result.usage.InputTokens)
	require.Equal(t, 3, result.usage.OutputTokens)
	require.Empty(t, forwardCancelGuardEcho(t, gateway, account, turnState))
}
