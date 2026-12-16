//go:build unit

package handler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const recoveryProbeCapacityFailure = "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"type\":\"server_error\",\"message\":\"Model is overloaded\"}}}\n\n"

const recoveryProbeSuccess = "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"recovered after heartbeat\"}\n\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_recovered\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"recovered after heartbeat\"}]}],\"usage\":{\"input_tokens\":3,\"output_tokens\":4}}}\n\n"

type genericRecoveryProbeUpstream struct {
	requests []recoveryUpstreamRequest
	reply    func(attempt int) *http.Response
}

func (upstream *genericRecoveryProbeUpstream) Do(request *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	if request.Body != nil {
		_, _ = io.Copy(io.Discard, request.Body)
	}
	upstream.requests = append(upstream.requests, recoveryUpstreamRequest{
		AccountID:     accountID,
		Authorization: request.Header.Get("Authorization"),
	})
	return upstream.reply(len(upstream.requests)), nil
}

func (upstream *genericRecoveryProbeUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxyURL, accountID, concurrency)
}

type genericDeviceRecoveryHarness struct {
	pool       *compositePoolMessagesHarness
	openAI     *OpenAIGatewayHandler
	repository *grokCredentialHandlerRepo
	account    *service.Account
}

func newGenericDeviceRecoveryHarness(t *testing.T, upstream service.HTTPUpstream) *genericDeviceRecoveryHarness {
	t.Helper()
	account := &service.Account{
		ID:          1,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "owner-access",
			"refresh_token":      "owner-refresh",
			"chatgpt_account_id": "owner-workspace",
			"chatgpt_user_id":    "owner-user",
		},
		Extra: map[string]any{"codex_fingerprint_mode": "device"},
	}
	pool := newCompositePoolMessagesHarness(t, []*service.Account{account})
	pool.group.AllowMessagesDispatch = true
	openAI, repository := newSolToolsFailoverHandler(t, []service.Account{*account}, upstream)
	openAI.cfg.Gateway.StreamKeepaliveInterval = 1
	pool.handler.openAIHandler = openAI
	pool.handler.openAIGatewayService = openAI.gatewayService
	return &genericDeviceRecoveryHarness{pool: pool, openAI: openAI, repository: repository, account: account}
}

func (harness *genericDeviceRecoveryHarness) request(t *testing.T, path, mode string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	requestBody := map[string]any{"model": "gpt-5.4", "stream": mode == "stream"}
	if path == "/v1/responses" {
		requestBody["input"] = "hello"
	} else {
		requestBody["messages"] = []any{map[string]any{"role": "user", "content": "hello"}}
		if path == "/v1/messages" {
			requestBody["max_tokens"] = 64
		}
	}
	body, err := json.Marshal(requestBody)
	require.NoError(t, err)
	return harness.pool.newRequest(t, path, string(body), service.PlatformAnthropic, service.PlatformOpenAI)
}

func (harness *genericDeviceRecoveryHarness) serve(request *gin.Context) {
	switch request.Request.URL.Path {
	case "/v1/messages":
		harness.pool.handler.Messages(request)
	case "/v1/responses":
		harness.pool.handler.Responses(request)
	case "/v1/chat/completions":
		harness.pool.handler.ChatCompletions(request)
	}
}

func TestGenericDeviceRecoveryCancellationBeforeSecondTimeout(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/responses", "/v1/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			upstream := &genericRecoveryProbeUpstream{}
			harness := newGenericDeviceRecoveryHarness(t, upstream)
			request, recorder := harness.request(t, path, "buffered")
			requestContext, cancel := context.WithCancel(request.Request.Context())
			defer cancel()
			request.Request = request.Request.WithContext(requestContext)
			upstream.reply = func(attempt int) *http.Response {
				if attempt == 2 {
					cancel()
				}
				return &http.Response{
					StatusCode: http.StatusRequestTimeout,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"server_error","message":"request timeout"}}`)),
				}
			}

			harness.serve(request)

			expectedAccountIDs := []int64{harness.account.ID, harness.account.ID}
			require.Len(t, upstream.requests, len(expectedAccountIDs))
			for index, expectedAccountID := range expectedAccountIDs {
				require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
			}
			require.Equal(t, statusClientClosedRequest, request.Writer.Status())
			require.Empty(t, recorder.Body.String())
			require.Zero(t, harness.openAI.gatewayService.SnapshotOpenAIAccountSchedulerMetrics().AccountSwitchTotal)
		})
	}
}

func TestGenericDeviceRecoveryCancellationPrecedesBudgetAndSwitch(t *testing.T) {
	for _, failureKind := range []string{"exhausted timeout", "exhausted capacity"} {
		t.Run(failureKind, func(t *testing.T) {
			upstream := &genericRecoveryProbeUpstream{}
			harness := newGenericDeviceRecoveryHarness(t, upstream)
			const sessionUnbound = false
			state := NewFailoverState(3, sessionUnbound)
			counts := openAIHTTPRecoveryCounts{RequestTimeout: 1, Capacity: 4}
			recovery := &openAIHTTPRecovery{
				Attempt: service.OpenAIHTTPAttempt{FirstAccountID: harness.account.ID},
				Counts:  map[int64]openAIHTTPRecoveryCounts{harness.account.ID: counts},
			}
			failure := &service.UpstreamFailoverError{RetryableOnSameAccount: true}
			if failureKind == "exhausted timeout" {
				failure.StatusCode = http.StatusRequestTimeout
				failure.DeviceHTTPRequestTimeout = true
			} else {
				failure.StatusCode = http.StatusServiceUnavailable
				failure.DeviceHTTPCapacity = true
			}
			requestContext, cancel := context.WithCancel(context.Background())
			cancel()

			action, err := recovery.consumeGenericForwardFailure(requestContext, harness.pool.handler, state, harness.account, failure)

			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, openAIHTTPRecoveryStop, action)
			require.Equal(t, counts, recovery.Counts[harness.account.ID])
			require.Nil(t, state.LastFailoverErr)
			require.Nil(t, recovery.Failure)
			require.Zero(t, state.SwitchCount)
			require.Empty(t, state.FailedAccountIDs)
			require.Zero(t, harness.openAI.gatewayService.SnapshotOpenAIAccountSchedulerMetrics().AccountSwitchTotal)
		})
	}
}

type recoveryHeartbeatWriter struct {
	gin.ResponseWriter
	recorder *httptest.ResponseRecorder
	seen     chan struct{}
	once     sync.Once
}

func (writer *recoveryHeartbeatWriter) Flush() {
	writer.ResponseWriter.Flush()
	body := writer.recorder.Body.String()
	if strings.Contains(body, ":\n\n") || strings.Contains(body, "event: ping\n") {
		writer.once.Do(func() { close(writer.seen) })
	}
}

func TestDeviceRecoveryHeartbeatAndSemanticOutputBoundaries(t *testing.T) {
	for _, endpoint := range []struct {
		name          string
		path          string
		dedicatedChat bool
	}{
		{name: "generic messages", path: "/v1/messages"},
		{name: "generic responses", path: "/v1/responses"},
		{name: "generic chat", path: "/v1/chat/completions"},
		{name: "dedicated chat", path: "/v1/chat/completions", dedicatedChat: true},
	} {
		for _, outcome := range []string{"recover after heartbeat", "semantic output before heartbeat", "unavailable after heartbeat"} {
			t.Run(endpoint.name+"/"+outcome, func(t *testing.T) {
				upstream := &genericRecoveryProbeUpstream{}
				harness := newGenericDeviceRecoveryHarness(t, upstream)
				request, recorder := harness.request(t, endpoint.path, "stream")
				if endpoint.dedicatedChat {
					body, err := io.ReadAll(request.Request.Body)
					require.NoError(t, err)
					request, recorder = newAstraProFailoverContext(t, string(body))
					request.Request.URL.Path = endpoint.path
				}
				heartbeat := &recoveryHeartbeatWriter{
					ResponseWriter: request.Writer,
					recorder:       recorder,
					seen:           make(chan struct{}),
				}
				request.Writer = heartbeat
				upstream.reply = func(attempt int) *http.Response {
					if attempt > 1 {
						return preContentSSEResponse(io.NopCloser(strings.NewReader(recoveryProbeSuccess)))
					}
					reader, writer := io.Pipe()
					t.Cleanup(func() { _ = reader.Close() })
					go func() {
						defer writer.Close()
						if outcome == "semantic output before heartbeat" {
							_, _ = io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"partial actual output\"}\n\n")
						}
						select {
						case <-heartbeat.seen:
						case <-time.After(3 * time.Second):
						}
						if outcome == "unavailable after heartbeat" {
							harness.repository.mu.Lock()
							harness.repository.missingOnGet = map[int64]bool{harness.account.ID: true}
							harness.repository.mu.Unlock()
						}
						_, _ = io.WriteString(writer, recoveryProbeCapacityFailure)
					}()
					return preContentSSEResponse(reader)
				}

				if endpoint.dedicatedChat {
					harness.openAI.ChatCompletions(request)
				} else {
					harness.serve(request)
				}

				select {
				case <-heartbeat.seen:
				default:
					t.Fatalf("the upstream failure must follow an actual flushed heartbeat: status=%d calls=%v body=%s", request.Writer.Status(), upstream.requests, recorder.Body.String())
				}
				body := recorder.Body.String()
				for _, line := range strings.Split(body, "\n") {
					require.False(t, strings.HasPrefix(line, "{"), "bare JSON must not be appended after a flushed SSE heartbeat")
				}
				if outcome == "recover after heartbeat" {
					expectedAccountIDs := []int64{harness.account.ID, harness.account.ID}
					require.Len(t, upstream.requests, len(expectedAccountIDs))
					for index, expectedAccountID := range expectedAccountIDs {
						require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
					}
					require.Contains(t, body, "recovered after heartbeat")
					return
				}
				expectedAccountIDs := []int64{harness.account.ID}
				require.Len(t, upstream.requests, len(expectedAccountIDs))
				for index, expectedAccountID := range expectedAccountIDs {
					require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
				}
				require.Contains(t, body, "error")
				if outcome == "semantic output before heartbeat" {
					require.Contains(t, body, "partial actual output")
				} else {
					require.NotEmpty(t, harness.repository.missingReadIDs, "the recovery admission must check the changed account")
					if endpoint.path == "/v1/responses" {
						require.Contains(t, body, `"type":"response.failed"`)
					} else {
						require.Contains(t, body, `"error":{`)
					}
				}
			})
		}
	}
}

func TestDeviceShadowHeartbeatRecoveryUsesActualCredentialMode(t *testing.T) {
	for _, endpoint := range []struct {
		name          string
		path          string
		dedicatedChat bool
	}{
		{name: "generic messages", path: "/v1/messages"},
		{name: "generic responses", path: "/v1/responses"},
		{name: "generic chat", path: "/v1/chat/completions"},
		{name: "dedicated chat", path: "/v1/chat/completions", dedicatedChat: true},
	} {
		for _, credentialMode := range []string{"bearer parent", "Agent parent"} {
			t.Run(endpoint.name+"/"+credentialMode, func(t *testing.T) {
				upstream := &genericRecoveryProbeUpstream{}
				harness := newGenericDeviceRecoveryHarness(t, upstream)
				alternate := *harness.account
				alternate.ID = 3
				alternate.Priority = 1
				parent := *harness.account
				parent.ID = 2
				parent.Schedulable = false
				parent.Extra = map[string]any{"codex_fingerprint_mode": "off"}
				if credentialMode == "Agent parent" {
					_, privateKey, err := ed25519.GenerateKey(rand.Reader)
					require.NoError(t, err)
					privateKeyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
					require.NoError(t, err)
					parent.Credentials = map[string]any{
						"auth_mode":          service.OpenAIAuthModeAgentIdentity,
						"agent_runtime_id":   "heartbeat-runtime",
						"agent_private_key":  base64.StdEncoding.EncodeToString(privateKeyDER),
						"task_id":            "heartbeat-task",
						"chatgpt_account_id": "agent-workspace",
					}
				}
				harness.account.ParentAccountID = &parent.ID
				harness.account.Credentials = map[string]any{
					"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
				}
				harness.pool = newCompositePoolMessagesHarness(t, []*service.Account{harness.account, &parent, &alternate})
				harness.pool.group.AllowMessagesDispatch = true
				harness.pool.handler.openAIHandler = harness.openAI
				harness.pool.handler.openAIGatewayService = harness.openAI.gatewayService
				harness.repository.accounts = []service.Account{*harness.account, parent, alternate}
				request, recorder := harness.request(t, endpoint.path, "stream")
				if endpoint.dedicatedChat {
					body, err := io.ReadAll(request.Request.Body)
					require.NoError(t, err)
					request, recorder = newAstraProFailoverContext(t, string(body))
					request.Request.URL.Path = endpoint.path
				}
				heartbeat := &recoveryHeartbeatWriter{
					ResponseWriter: request.Writer,
					recorder:       recorder,
					seen:           make(chan struct{}),
				}
				request.Writer = heartbeat
				upstream.reply = func(attempt int) *http.Response {
					if attempt > 1 {
						return preContentSSEResponse(io.NopCloser(strings.NewReader(recoveryProbeSuccess)))
					}
					reader, writer := io.Pipe()
					t.Cleanup(func() { _ = reader.Close() })
					go func() {
						defer writer.Close()
						select {
						case <-heartbeat.seen:
						case <-time.After(3 * time.Second):
						}
						_, _ = io.WriteString(writer, "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"type\":\"server_error\",\"message\":\"upstream unavailable\"}}}\n\n")
					}()
					return preContentSSEResponse(reader)
				}

				if endpoint.dedicatedChat {
					harness.openAI.ChatCompletions(request)
				} else {
					harness.serve(request)
				}

				select {
				case <-heartbeat.seen:
				default:
					t.Fatalf("ordinary 500 must follow a flushed heartbeat: calls=%v body=%s", upstream.requests, recorder.Body.String())
				}
				require.NotEmpty(t, upstream.requests, "the actual credential must reach business transport")
				if credentialMode == "Agent parent" {
					require.True(t, strings.HasPrefix(upstream.requests[0].Authorization, "AgentAssertion "))
					expectedAccountIDs := []int64{harness.account.ID}
					require.Len(t, upstream.requests, len(expectedAccountIDs))
					for index, expectedAccountID := range expectedAccountIDs {
						require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
					}
					require.NotContains(t, recorder.Body.String(), "recovered after heartbeat")
					if endpoint.path == "/v1/responses" {
						require.Equal(t, ":\n\n", recorder.Body.String(), "the excluded Agent path keeps its existing raw-write terminal behavior")
					}
					return
				}
				require.Equal(t, "Bearer owner-access", upstream.requests[0].Authorization)
				expectedAccountIDs := []int64{harness.account.ID, alternate.ID}
				require.Len(t, upstream.requests, len(expectedAccountIDs))
				for index, expectedAccountID := range expectedAccountIDs {
					require.Equal(t, expectedAccountID, upstream.requests[index].AccountID)
				}
				require.Contains(t, recorder.Body.String(), "recovered after heartbeat")
			})
		}
	}
}

func TestGenericRecoveryQueueHeartbeatTerminalScope(t *testing.T) {
	deviceAccount := &service.Account{
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Extra:    map[string]any{"codex_fingerprint_mode": "device"},
	}
	for _, credential := range []struct {
		name         string
		source       *service.OpenAIResultSource
		chatTerminal bool
	}{
		{name: "excluded nondevice or Agent"},
		{name: "device bearer", source: &service.OpenAIResultSource{Selected: deviceAccount, Credential: deviceAccount}, chatTerminal: true},
	} {
		for _, endpoint := range []string{"chat", "responses"} {
			t.Run(credential.name+"/"+endpoint, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				request, _ := gin.CreateTestContext(recorder)
				const heartbeat = ": queued\n\n"
				written, err := io.WriteString(request.Writer, heartbeat)
				require.NoError(t, err)
				recordGatewayStreamHeartbeat(request, written)
				request.Writer.Flush()
				failure := &service.UpstreamFailoverError{
					StatusCode:   http.StatusBadGateway,
					ResultSource: credential.source,
				}
				if endpoint == "chat" {
					(&GatewayHandler{}).handleCCFailoverExhausted(request, failure, true)
					if credential.chatTerminal {
						require.Contains(t, recorder.Body.String(), `data: {"type":"error"`)
					} else {
						require.Equal(t, heartbeat, recorder.Body.String())
					}
					return
				}
				(&GatewayHandler{}).handleResponsesFailoverExhausted(request, failure, true)
				require.Contains(t, recorder.Body.String(), "event: response.failed")
			})
		}
	}
}
