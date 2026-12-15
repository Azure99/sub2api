//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestCountTokensHTTPErrorQuotaObservationPrecedesDelayedBody(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		resetAfter time.Duration
	}{
		{
			name:       "window has fifteen minutes from headers",
			resetAfter: 15 * time.Minute,
		},
		{
			name:       "window already reset when delayed body arrives",
			resetAfter: time.Second,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := openAITokenSourceAccount()
				account.Extra[codexFingerprintSeedExtraKey] = "11111111-1111-4111-8111-111111111111"
				repository := &quotaErrorObservationRepository{
					quotaObservationRepository: &quotaObservationRepository{
						openAITokenSourceReadRepository: &openAITokenSourceReadRepository{account: account},
						updates:                         make(chan map[string]any, 1),
					},
				}
				resetAfter := scenario.resetAfter
				var headersReceivedAt time.Time
				upstream := &nativeHTTPRecordingUpstream{
					t: t,
					reply: func(int) *http.Response {
						headersReceivedAt = time.Now()
						reader, writer := io.Pipe()
						go func() {
							defer writer.Close()
							time.Sleep(2 * time.Minute)
							err := json.NewEncoder(writer).Encode(map[string]any{
								"error": map[string]any{
									"type":    "rate_limit_error",
									"code":    "rate_limit_exceeded",
									"message": "The observed quota window is exhausted.",
								},
							})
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
								"X-Codex-Primary-Reset-After-Seconds": {strconv.FormatInt(int64(resetAfter/time.Second), 10)},
							},
							Body: reader,
						}
					},
				}
				gateway := &OpenAIGatewayService{
					cfg:              &config.Config{},
					accountRepo:      repository,
					httpUpstream:     upstream,
					rateLimitService: NewRateLimitService(repository, nil, &config.Config{}, nil, nil),
				}
				body, err := json.Marshal(map[string]any{
					"model": "gpt-6.3-astra",
					"messages": []map[string]any{
						{
							"role":    "user",
							"content": "Count this input.",
						},
					},
				})
				require.NoError(t, err)
				requestContext, recorder := nativeHTTPContext(body)
				requestContext.Request.URL.Path = "/v1/messages/count_tokens"

				err = gateway.ForwardCountTokensAsAnthropic(context.Background(), requestContext, account, body, "gpt-6.3-astra")

				require.Error(t, err)
				require.Equal(t, http.StatusTooManyRequests, recorder.Code)
				require.Len(t, upstream.requests, 1)
				require.NotNil(t, repository.rateLimitSource)
				require.Equal(t, account.ID, repository.rateLimitSource.Selected.ID)
				require.Equal(t, account.GetOpenAIAccessToken(), repository.rateLimitSource.Credential.GetOpenAIAccessToken())
				var resetStateObserved bool
				for _, state := range repository.rateLimitStates {
					if state.ResetAt != nil {
						resetStateObserved = true
						require.Equal(t, headersReceivedAt.Add(resetAfter).UTC(), state.ResetAt.UTC())
					}
				}
				require.True(t, resetStateObserved, "the actual 429 state must preserve the observed reset deadline")
				synctest.Wait()
				select {
				case updates := <-repository.updates:
					observedAt, err := time.Parse(time.RFC3339Nano, updates["codex_usage_updated_at"].(string))
					require.NoError(t, err)
					require.Equal(t, headersReceivedAt.UTC(), observedAt.UTC())
					resetAt, err := time.Parse(time.RFC3339, updates["codex_5h_reset_at"].(string))
					require.NoError(t, err)
					require.Equal(t, headersReceivedAt.Add(resetAfter).UTC(), resetAt.UTC())
				default:
					t.Fatal("HTTP error did not publish its source-matched quota observation")
				}
			})
		})
	}
}
