//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type accountTestSourceRepository struct {
	*stubQuotaAccountRepo
	OpenAIResultRepository
	extraSources []*OpenAIResultSource
	errorSource  *OpenAIResultSource
	errorPolicy  OpenAIResultMatchPolicy
}

func (repository *accountTestSourceRepository) UpdateOpenAIResultUsage(_ context.Context, source *OpenAIResultSource, _ map[string]any) (OpenAIResultWrite, error) {
	repository.extraSources = append(repository.extraSources, source)
	return OpenAIResultWrite{Matched: true}, nil
}

func (repository *accountTestSourceRepository) SetOpenAIResultError(_ context.Context, source *OpenAIResultSource, _ string, policy OpenAIResultMatchPolicy) (OpenAIResultWrite, error) {
	repository.errorSource = source
	repository.errorPolicy = policy
	return OpenAIResultWrite{Matched: true}, nil
}

func TestAccountTestReturnsSelectedAndActualCredentialSource(t *testing.T) {
	tests := []struct {
		Name                      string
		Model                     string
		Mode                      string
		UpstreamStatus            int
		UpstreamBody              string
		UpstreamEvents            []string
		ExpectError               bool
		ExpectExtra               bool
		ExpectAuthenticationError bool
	}{
		{
			Name:           "responses",
			Model:          "gpt-5.4",
			UpstreamStatus: http.StatusOK,
			UpstreamEvents: []string{
				`{
					"type": "response.completed",
					"response": {"output": []}
				}`,
			},
		},
		{
			Name:           "compact",
			Model:          "gpt-5.4",
			Mode:           AccountTestModeCompact,
			UpstreamStatus: http.StatusOK,
			UpstreamBody:   compactProbeSSESuccessBody,
			ExpectExtra:    true,
		},
		{
			Name:           "image",
			Model:          "gpt-image-1",
			UpstreamStatus: http.StatusOK,
			UpstreamEvents: []string{
				`{
					"type": "response.output_item.done",
					"item": {
						"type": "image_generation_call",
						"result": "aGVsbG8="
					}
				}`,
				`{
					"type": "response.completed",
					"response": {"output": []}
				}`,
			},
		},
		{
			Name:                      "authentication_error",
			Model:                     "gpt-5.4",
			UpstreamStatus:            http.StatusUnauthorized,
			UpstreamBody:              `{"error":{"message":"synthetic authorization failure"}}`,
			ExpectError:               true,
			ExpectAuthenticationError: true,
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			parent := quotaSourceTestAccount()
			parent.Extra["codex_fingerprint_mode"] = "off"
			parent.Credentials["user_agent"] = "codex_cli_rs/0.176.0 (Synthetic Parent) parent-terminal"
			shadow := &Account{
				ID:              705,
				ParentAccountID: &parent.ID,
				Platform:        PlatformOpenAI,
				Type:            AccountTypeOAuth,
				QuotaDimension:  QuotaDimensionSpark,
				Status:          StatusActive,
				Extra:           map[string]any{"codex_fingerprint_mode": "device"},
			}
			repository := &accountTestSourceRepository{
				stubQuotaAccountRepo: &stubQuotaAccountRepo{
					accounts: map[int64]*Account{
						parent.ID: parent,
						shadow.ID: shadow,
					},
				},
			}
			upstreamBody := test.UpstreamBody
			if len(test.UpstreamEvents) > 0 {
				var stream strings.Builder
				for _, event := range test.UpstreamEvents {
					var encoded bytes.Buffer
					require.NoError(t, json.Compact(&encoded, []byte(event)))
					stream.WriteString("data: ")
					stream.Write(encoded.Bytes())
					stream.WriteString("\n\n")
				}
				upstreamBody = stream.String()
			}
			upstream := &queuedHTTPUpstream{
				responses: []*http.Response{
					{
						StatusCode: test.UpstreamStatus,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(upstreamBody)),
					},
				},
			}
			service := &AccountTestService{
				accountRepo:  repository,
				httpUpstream: upstream,
			}
			ginContext, recorder := newTestContext()
			source, err := service.TestAccountConnection(ginContext, shadow.ID, test.Model, "draw", test.Mode)
			if test.ExpectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Contains(t, recorder.Body.String(), `"success":true`)
			}
			require.NotNil(t, source)
			require.Equal(t, shadow.ID, source.Selected.ID)
			require.Equal(t, parent.ID, source.Credential.ID)
			require.Equal(t, parent.GetOpenAIAccessToken(), source.Credential.GetOpenAIAccessToken())
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), upstream.requests[0].Header.Get("Authorization"))
			require.Equal(t, resolveCodexOutboundIdentity("").userAgent, upstream.requests[0].Header.Get("User-Agent"), "device tests force the canonical identity after credential UA and header overrides")
			if test.ExpectExtra {
				require.Equal(t, []*OpenAIResultSource{source}, repository.extraSources)
			}
			if test.ExpectAuthenticationError {
				require.Equal(t, source, repository.errorSource)
				require.Equal(t, OpenAIResultMatchAccessToken, repository.errorPolicy)
				require.Equal(t, shadow.ID, repository.errorSource.Selected.ID)
			}
		})
	}
}
