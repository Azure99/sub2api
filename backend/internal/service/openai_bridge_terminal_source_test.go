//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type bridgeTerminalAccountRepository struct {
	AccountRepository
	OpenAIResultRepository
	current *Account
}

func (repository *bridgeTerminalAccountRepository) GetByID(context.Context, int64) (*Account, error) {
	return snapshotOAuthRefreshAccount(repository.current), nil
}

func (repository *bridgeTerminalAccountRepository) SetTempUnschedulable(_ context.Context, _ int64, until time.Time, reason string) error {
	repository.current.TempUnschedulableUntil = &until
	repository.current.TempUnschedulableReason = reason
	return nil
}

func (repository *bridgeTerminalAccountRepository) SetError(_ context.Context, _ int64, reason string) error {
	repository.current.Status = StatusError
	repository.current.ErrorMessage = reason
	return nil
}

func (repository *bridgeTerminalAccountRepository) SetOpenAIResult401(ctx context.Context, source *OpenAIResultSource, diagnosis OpenAI401Diagnosis) (OpenAI401Effect, error) {
	if !MatchOpenAIResultSource(source, repository.current, repository.current, OpenAIResultMatchAccessToken) {
		return OpenAI401Effect{}, nil
	}
	effect := diagnosis.Resolve(repository.current)
	effect.Matched = true
	if effect.Permanent {
		return effect, repository.SetError(ctx, repository.current.ID, effect.Reason)
	}
	return effect, repository.SetTempUnschedulable(ctx, repository.current.ID, effect.Until, effect.Reason)
}

func (repository *bridgeTerminalAccountRepository) SetOpenAIResultError(ctx context.Context, source *OpenAIResultSource, reason string, policy OpenAIResultMatchPolicy) (OpenAIResultWrite, error) {
	if !MatchOpenAIResultSource(source, repository.current, repository.current, policy) {
		return OpenAIResultWrite{}, nil
	}
	return OpenAIResultWrite{Matched: true}, repository.SetError(ctx, repository.current.ID, reason)
}

type bridgeTerminalResponseWriter struct {
	*httptest.ResponseRecorder
	afterPartialOutput func()
}

func (writer *bridgeTerminalResponseWriter) Write(body []byte) (int, error) {
	written, err := writer.ResponseRecorder.Write(body)
	if writer.afterPartialOutput != nil && bytes.Contains(body[:written], []byte("partial")) {
		afterOutput := writer.afterPartialOutput
		writer.afterPartialOutput = nil
		afterOutput()
	}
	return written, err
}

func TestBridgeStreamTerminalEffectsKeepTheirActualSourceAfterOutput(t *testing.T) {
	for _, bridge := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: `{
			  "model": "gpt-5.4",
			  "stream": true,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ]
			}`,
		},
		{
			name: "messages",
			path: "/v1/messages",
			body: `{
			  "model": "gpt-5.4",
			  "stream": true,
			  "max_tokens": 128,
			  "messages": [
			    {
			      "role": "user",
			      "content": "hello"
			    }
			  ]
			}`,
		},
	} {
		for _, failure := range []struct {
			name       string
			errorType  string
			statusCode int
		}{
			{
				name:       "semantic 401",
				errorType:  "authentication_error",
				statusCode: http.StatusUnauthorized,
			},
			{
				name:       "credential 403",
				errorType:  "permission_error",
				statusCode: http.StatusForbidden,
			},
		} {
			for _, replacement := range []struct {
				name              string
				replaceTokens     bool
				replaceOwner      bool
				wantSourceEffects bool
			}{
				{
					name:              "unchanged source",
					replaceTokens:     false,
					replaceOwner:      false,
					wantSourceEffects: true,
				},
				{
					name:              "same owner new token",
					replaceTokens:     true,
					replaceOwner:      false,
					wantSourceEffects: false,
				},
				{
					name:              "new owner",
					replaceTokens:     true,
					replaceOwner:      true,
					wantSourceEffects: false,
				},
			} {
				t.Run(bridge.name+"/"+failure.name+"/"+replacement.name, func(t *testing.T) {
					errorJSON, err := json.Marshal(struct {
						StatusCode int    `json:"status_code"`
						Type       string `json:"type"`
						Code       string `json:"code"`
						Message    string `json:"message"`
					}{
						StatusCode: failure.statusCode,
						Type:       failure.errorType,
						Code:       "invalid_api_key",
						Message:    "upstream credentials rejected",
					})
					require.NoError(t, err)
					failedResponse := struct {
						Type     string `json:"type"`
						Response struct {
							ID     string          `json:"id"`
							Status string          `json:"status"`
							Error  json.RawMessage `json:"error"`
							Usage  struct {
								InputTokens  int `json:"input_tokens"`
								OutputTokens int `json:"output_tokens"`
							} `json:"usage"`
						} `json:"response"`
					}{}
					failedResponse.Type = "response.failed"
					failedResponse.Response.ID = "resp_bridge_source"
					failedResponse.Response.Status = "failed"
					failedResponse.Response.Error = errorJSON
					failedResponse.Response.Usage.InputTokens = 10
					failedResponse.Response.Usage.OutputTokens = 2
					failedResponseJSON, err := json.Marshal(failedResponse)
					require.NoError(t, err)
					account := openAITokenSourceAccount()
					repository := &bridgeTerminalAccountRepository{
						current: snapshotOAuthRefreshAccount(account),
					}
					cache := newOpenAITokenCacheStub()
					cacheKey := OpenAITokenCacheKey(account)
					cache.tokens[cacheKey] = account.GetOpenAIAccessToken()
					configuration := &config.Config{}
					rateLimits := NewRateLimitService(repository, nil, configuration, nil, nil)
					rateLimits.tokenCacheInvalidator = NewCompositeTokenCacheInvalidator(cache)
					upstream := &nativeHTTPRecordingUpstream{
						t: t,
						reply: func(int) *http.Response {
							return nativeHTTPSSEReply(strings.Join([]string{
								`data: {"type":"response.created","response":{"id":"resp_bridge_source","model":"gpt-5.4","status":"in_progress","output":[]}}`,
								"",
								`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"partial"}`,
								"",
								"data: " + string(failedResponseJSON),
								"",
								"",
							}, "\n"))
						},
					}
					gateway := &OpenAIGatewayService{
						cfg:              configuration,
						accountRepo:      repository,
						httpUpstream:     upstream,
						rateLimitService: rateLimits,
					}
					rotatedAfterOutput := false
					writer := &bridgeTerminalResponseWriter{
						ResponseRecorder: httptest.NewRecorder(),
						afterPartialOutput: func() {
							rotatedAfterOutput = true
							if !replacement.replaceTokens {
								return
							}
							repository.current.Credentials["access_token"] = "replacement-access-token"
							repository.current.Credentials["refresh_token"] = "replacement-refresh-token"
							if replacement.replaceOwner {
								repository.current.Credentials["chatgpt_user_id"] = "replacement-user"
							}
							cache.tokens[cacheKey] = repository.current.GetOpenAIAccessToken()
						},
					}
					requestContext, _ := gin.CreateTestContext(writer)
					requestContext.Request = httptest.NewRequest(http.MethodPost, bridge.path, strings.NewReader(bridge.body))
					var result *OpenAIForwardResult
					if bridge.path == "/v1/chat/completions" {
						result, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, account, []byte(bridge.body), "", "")
					} else {
						result, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, account, []byte(bridge.body), "", "")
					}

					require.True(t, rotatedAfterOutput, "the fixture must reach actual partial output before the account mutation")
					require.ErrorContains(t, err, "upstream response failed")
					var failover *UpstreamFailoverError
					require.False(t, errors.As(err, &failover), "committed output cannot be replayed")
					require.Len(t, upstream.requests, 1)
					require.Contains(t, writer.Body.String(), "partial")
					require.Contains(t, writer.Body.String(), "upstream credentials rejected")
					require.NotNil(t, result)
					require.Equal(t, 10, result.Usage.InputTokens)
					require.Equal(t, 2, result.Usage.OutputTokens)
					require.Equal(t, account.GetOpenAIAccessToken(), result.ResultSource.Credential.GetOpenAIAccessToken())
					cachedToken, cacheErr := cache.GetAccessToken(context.Background(), cacheKey)
					require.NoError(t, cacheErr)
					if !replacement.wantSourceEffects {
						require.Equal(t, StatusActive, repository.current.Status)
						require.Nil(t, repository.current.TempUnschedulableUntil)
						require.Empty(t, repository.current.ErrorMessage)
						require.Equal(t, "replacement-access-token", cachedToken)
						return
					}
					if failure.statusCode == http.StatusUnauthorized {
						require.NotNil(t, repository.current.TempUnschedulableUntil)
						require.Empty(t, cachedToken)
					} else {
						require.Equal(t, StatusError, repository.current.Status)
						require.Contains(t, repository.current.ErrorMessage, "upstream credentials rejected")
					}
				})
			}
		}
	}
}
