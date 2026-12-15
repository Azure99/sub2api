//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type quotaObservationRepository struct {
	*openAITokenSourceReadRepository
	OpenAIResultRepository
	updates chan map[string]any
}

func (repository *quotaObservationRepository) UpdateOpenAIResultUsage(_ context.Context, _ *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	repository.updates <- updates
	return OpenAIResultWrite{Matched: true}, nil
}

type quotaErrorObservationRepository struct {
	*quotaObservationRepository
	rateLimitSource *OpenAIResultSource
	rateLimitStates []OpenAI429State
}

func (repository *quotaErrorObservationRepository) ApplyOpenAIResult429State(_ context.Context, source *OpenAIResultSource, state OpenAI429State) (OpenAIResultWrite, bool, error) {
	repository.rateLimitSource = source
	repository.rateLimitStates = append(repository.rateLimitStates, state)
	return OpenAIResultWrite{Matched: true}, false, nil
}

func initializeCodexRequestEncoderBeforeSynctest(t *testing.T) {
	t.Helper()
	// Initialize the shared encoder's channels before a virtual-clock bubble can own them.
	encoder, err := codexRequestZstdEncoder()
	require.NoError(t, err)
	encoder.EncodeAll(nil, nil)
}

func TestNativeHTTPQuotaObservationPrecedesResponseBody(t *testing.T) {
	initializeCodexRequestEncoderBeforeSynctest(t)
	synctest.Test(t, func(t *testing.T) {
		account := openAITokenSourceAccount()
		account.Extra[codexFingerprintSeedExtraKey] = "11111111-1111-4111-8111-111111111111"
		repository := &quotaObservationRepository{
			openAITokenSourceReadRepository: &openAITokenSourceReadRepository{account: account},
			updates:                         make(chan map[string]any, 1),
		}
		const resetAfter = 15 * time.Minute
		var headersReceivedAt time.Time
		upstream := &nativeHTTPRecordingUpstream{
			t: t,
			reply: func(int) *http.Response {
				headersReceivedAt = time.Now()
				reader, writer := io.Pipe()
				go func() {
					defer writer.Close()
					// The quota headers arrive before a long-running response finishes.
					time.Sleep(2 * time.Minute)
					const completed = `event: response.completed
data: {"type":"response.completed","response":{"id":"resp_quota_time","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}

`
					_, err := io.WriteString(writer, completed)
					if err != nil {
						t.Errorf("write delayed quota response: %v", err)
					}
				}()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type":                        {"text/event-stream"},
						"X-Codex-Primary-Used-Percent":        {"42"},
						"X-Codex-Primary-Window-Minutes":      {"300"},
						"X-Codex-Primary-Reset-After-Seconds": {"900"},
					},
					Body: reader,
				}
			},
		}
		gateway := &OpenAIGatewayService{
			cfg:                   &config.Config{},
			accountRepo:           repository,
			httpUpstream:          upstream,
			codexSnapshotThrottle: newAccountWriteThrottle(0),
		}
		body := []byte(`{"model":"gpt-6.3-astra","stream":true,"input":"Observe the response headers."}`)
		requestContext, _ := nativeHTTPContext(body)

		result, err := gateway.Forward(context.Background(), requestContext, account, body)

		require.NoError(t, err)
		require.NotNil(t, result)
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
			t.Fatal("successful response did not publish its quota observation")
		}
	})
}
