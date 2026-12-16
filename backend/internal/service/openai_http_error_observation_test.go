//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryHTTPErrorQuotaDeadlinePrecedesTheSlowResponseBody(t *testing.T) {
	for _, entry := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "raw Chat Completions",
			path: "/v1/chat/completions",
			body: `{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "Responses to raw Chat",
			path: "/v1/responses",
			body: `{"model":"gpt-5.4","stream":false,"input":"hello"}`,
		},
		{
			name: "Messages to raw Chat",
			path: "/v1/messages",
			body: `{"model":"gpt-5.4","stream":false,"max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "direct images",
			path: "/v1/images/generations",
			body: `{"model":"gpt-image-2","prompt":"draw a cat","response_format":"b64_json"}`,
		},
		{
			name: "embeddings",
			path: "/v1/embeddings",
			body: `{"model":"text-embedding-3-small","input":"hello"}`,
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := rawChatCompletionsTestAccount()
				account.Extra = map[string]any{"openai_responses_mode": "force_chat_completions"}
				repository := &quotaErrorObservationRepository{
					quotaObservationRepository: &quotaObservationRepository{
						openAITokenSourceReadRepository: &openAITokenSourceReadRepository{account: account},
						updates:                         make(chan map[string]any, 4),
					},
				}
				const resetAfter = 15 * time.Minute
				const bodyDelay = 2 * time.Minute
				var headersReceivedAt time.Time
				upstream := &nativeHTTPRecordingUpstream{
					t: t,
					reply: func(int) *http.Response {
						headersReceivedAt = time.Now()
						reader, writer := io.Pipe()
						go func() {
							defer writer.Close()
							time.Sleep(bodyDelay)
							_, err := io.WriteString(writer, `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Rate limit reached"}}`)
							if err != nil {
								t.Errorf("write delayed HTTP error body: %v", err)
							}
						}()
						return &http.Response{
							StatusCode: http.StatusTooManyRequests,
							Header: http.Header{
								"Content-Type":                        {"application/json"},
								"X-Codex-Primary-Used-Percent":        {"100"},
								"X-Codex-Primary-Window-Minutes":      {"300"},
								"X-Codex-Primary-Reset-After-Seconds": {strconv.Itoa(int(resetAfter.Seconds()))},
							},
							Body: reader,
						}
					},
				}
				gateway := newOpenAIImagesTestService(upstream)
				gateway.cfg.Security.URLAllowlist.AllowInsecureHTTP = true
				gateway.accountRepo = repository
				gateway.rateLimitService = NewRateLimitService(repository, nil, &config.Config{}, nil, nil)
				body := []byte(entry.body)
				requestContext, _ := nativeHTTPContext(body)
				requestContext.Request.URL.Path = entry.path
				requestContext.Request.Header.Set("Content-Type", "application/json")
				var err error
				switch entry.path {
				case "/v1/chat/completions":
					_, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, account, body, "", "")
				case "/v1/responses":
					_, err = gateway.Forward(context.Background(), requestContext, account, body)
				case "/v1/messages":
					_, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, account, body, "", "")
				case "/v1/images/generations":
					parsed, parseErr := gateway.ParseOpenAIImagesRequest(requestContext, body)
					require.NoError(t, parseErr)
					_, err = gateway.ForwardImages(context.Background(), requestContext, account, body, parsed, "")
				case "/v1/embeddings":
					_, err = gateway.ForwardEmbeddings(context.Background(), requestContext, account, body, "")
				}
				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
				require.Equal(t, headersReceivedAt.Add(bodyDelay), time.Now())
				require.Len(t, repository.rateLimitStates, 1)
				require.NotNil(t, repository.rateLimitStates[0].ResetAt)
				require.Equal(t, headersReceivedAt.Add(resetAfter), *repository.rateLimitStates[0].ResetAt)
				require.NotNil(t, repository.rateLimitSource)
				require.Equal(t, OpenAIResultProtectDeviceTarget, repository.rateLimitSource.Protection)
			})
		})
	}
}
