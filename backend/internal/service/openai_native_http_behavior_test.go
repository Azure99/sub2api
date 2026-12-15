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
