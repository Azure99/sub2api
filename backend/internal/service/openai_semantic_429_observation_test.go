//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type semantic429ModelCooldownWrite struct {
	Source  *OpenAIResultSource
	Model   string
	ResetAt time.Time
}

type semantic429ObservationRepository struct {
	*quotaErrorObservationRepository
	modelCooldownWrites []semantic429ModelCooldownWrite
}

func (repository *semantic429ObservationRepository) SetOpenAIResultModelRateLimit(_ context.Context, source *OpenAIResultSource, model string, resetAt time.Time, _ string) (OpenAIResultWrite, error) {
	repository.modelCooldownWrites = append(repository.modelCooldownWrites, semantic429ModelCooldownWrite{
		Source:  source,
		Model:   model,
		ResetAt: resetAt,
	})
	return OpenAIResultWrite{Matched: true}, nil
}

func TestNativeHTTPSemantic429UsesHeaderObservationForSparkCooldown(t *testing.T) {
	initializeCodexRequestEncoderBeforeSynctest(t)
	failedEvent, err := json.Marshal(map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"id":     "resp_semantic_quota",
			"status": "failed",
			"error": map[string]string{
				"type":    "rate_limit_error",
				"code":    "rate_limit_exceeded",
				"message": "The model request was rate limited.",
			},
		},
	})
	require.NoError(t, err)
	const sparkModel = "gpt-5.3-codex-spark"
	const responseDelay = 2 * time.Minute
	for _, scenario := range []struct {
		name       string
		protocol   string
		model      string
		stream     bool
		resetAfter time.Duration
	}{
		{
			name:       "Responses streaming keeps a future reset deadline",
			protocol:   APIProtocolResponses,
			model:      sparkModel,
			stream:     true,
			resetAfter: 15 * time.Minute,
		},
		{
			name:       "Responses buffered does not revive an expired quota window",
			protocol:   APIProtocolResponses,
			model:      sparkModel,
			resetAfter: time.Minute,
		},
		{
			name:       "Chat streaming does not revive an expired quota window",
			protocol:   APIProtocolChatCompletions,
			model:      sparkModel,
			stream:     true,
			resetAfter: time.Minute,
		},
		{
			name:       "Chat buffered keeps a future reset deadline",
			protocol:   APIProtocolChatCompletions,
			model:      sparkModel,
			resetAfter: 15 * time.Minute,
		},
		{
			name:       "Messages streaming keeps a future reset deadline",
			protocol:   APIProtocolAnthropic,
			model:      sparkModel,
			stream:     true,
			resetAfter: 15 * time.Minute,
		},
		{
			name:       "Messages buffered does not revive an expired quota window",
			protocol:   APIProtocolAnthropic,
			model:      sparkModel,
			resetAfter: time.Minute,
		},
		{
			name:       "ordinary Astra semantic 429 ignores global HTTP 200 quota headers",
			protocol:   APIProtocolResponses,
			model:      "gpt-6.3-astra",
			stream:     true,
			resetAfter: 15 * time.Minute,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := openAITokenSourceAccount()
				account.Extra[codexFingerprintSeedExtraKey] = "11111111-1111-4111-8111-111111111111"
				repository := &semantic429ObservationRepository{
					quotaErrorObservationRepository: &quotaErrorObservationRepository{
						quotaObservationRepository: &quotaObservationRepository{
							openAITokenSourceReadRepository: &openAITokenSourceReadRepository{account: account},
							updates:                         make(chan map[string]any, 2),
						},
					},
				}
				var headersReceivedAt time.Time
				upstream := &nativeHTTPRecordingUpstream{
					t: t,
					reply: func(int) *http.Response {
						headersReceivedAt = time.Now()
						reader, writer := io.Pipe()
						go func() {
							defer writer.Close()
							time.Sleep(responseDelay)
							_, err := fmt.Fprintf(writer, "event: response.failed\ndata: %s\n\n", failedEvent)
							if err != nil {
								t.Errorf("write delayed semantic 429: %v", err)
							}
						}()
						return &http.Response{
							StatusCode: http.StatusOK,
							Header: http.Header{
								"Content-Type":                        {"text/event-stream"},
								"X-Codex-Primary-Used-Percent":        {"100"},
								"X-Codex-Primary-Window-Minutes":      {"300"},
								"X-Codex-Primary-Reset-After-Seconds": {strconv.FormatInt(int64(scenario.resetAfter/time.Second), 10)},
							},
							Body: reader,
						}
					},
				}
				configuration := &config.Config{}
				gateway := &OpenAIGatewayService{
					cfg:              configuration,
					accountRepo:      repository,
					httpUpstream:     upstream,
					rateLimitService: NewRateLimitService(repository, nil, configuration, nil, nil),
				}
				gateway.rateLimitService.SetAccountRuntimeBlocker(gateway)
				request := map[string]any{
					"model":  scenario.model,
					"stream": scenario.stream,
				}
				if scenario.protocol == APIProtocolResponses {
					request["input"] = "Check the model quota."
				} else {
					request["messages"] = []map[string]string{{"role": "user", "content": "Check the model quota."}}
				}
				if scenario.protocol == APIProtocolAnthropic {
					request["max_tokens"] = 64
				}
				body, err := json.Marshal(request)
				require.NoError(t, err)
				requestContext, _ := nativeHTTPContext(body)

				switch scenario.protocol {
				case APIProtocolResponses:
					_, err = gateway.Forward(context.Background(), requestContext, account, body)
				case APIProtocolChatCompletions:
					requestContext.Request.URL.Path = "/v1/chat/completions"
					_, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, account, body, "", "")
				case APIProtocolAnthropic:
					requestContext.Request.URL.Path = "/v1/messages"
					_, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, account, body, "", "")
				default:
					t.Fatalf("unsupported request protocol %q", scenario.protocol)
				}

				require.Error(t, err)
				synctest.Wait()
				require.Len(t, upstream.requests, 1)
				require.Equal(t, account.ID, upstream.requests[0].accountID)
				require.Equal(t, scenario.model, gjson.GetBytes(upstream.requests[0].body, "model").String())
				require.True(t, gjson.GetBytes(upstream.requests[0].body, "input").Exists(), "the final transport must receive Responses input")
				require.False(t, gjson.GetBytes(upstream.requests[0].body, "messages").Exists(), "the bridge must not use a raw Chat Completions transport")
				require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), upstream.requests[0].headers.Get("Authorization"))
				if scenario.model != sparkModel {
					require.Empty(t, repository.modelCooldownWrites)
					require.Empty(t, repository.rateLimitStates)
					require.Empty(t, repository.updates, "semantic Astra 429 must not publish the global HTTP 200 quota snapshot")
					require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
					return
				}
				if scenario.resetAfter < responseDelay {
					t.Logf("headers=%s terminal=%s expired_reset=%s model_cooldown_writes=%v", headersReceivedAt, time.Now(), headersReceivedAt.Add(scenario.resetAfter), repository.modelCooldownWrites)
					require.Empty(t, repository.modelCooldownWrites, "the observed quota window expired before the failure arrived")
					return
				}
				require.Len(t, repository.modelCooldownWrites, 1)
				write := repository.modelCooldownWrites[0]
				require.NotNil(t, write.Source)
				require.Equal(t, account.ID, write.Source.Selected.ID)
				require.Equal(t, scenario.model, write.Model)
				t.Logf("headers=%s terminal=%s wanted_reset=%s actual_reset=%s", headersReceivedAt, time.Now(), headersReceivedAt.Add(scenario.resetAfter), write.ResetAt)
				require.Equal(t, headersReceivedAt.Add(scenario.resetAfter).UTC(), write.ResetAt.UTC())
			})
		})
	}
}
