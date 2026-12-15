//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestNativeHTTPPreservesOptionalInferenceTraceReference(t *testing.T) {
	const inferenceCallID = "b00f9d75-08c8-46cb-b557-b15be124585b"
	for _, scenario := range []struct {
		name          string
		userAgent     string
		authMode      string
		traceID       string
		expectedTrace string
	}{
		{
			name:          "native OAuth trace",
			userAgent:     "codex_cli_rs/0.177.4",
			traceID:       inferenceCallID,
			expectedTrace: inferenceCallID,
		},
		{
			name:          "native PAT trace",
			userAgent:     "codex_cli_rs/0.177.4",
			authMode:      OpenAIAuthModePersonalAccessToken,
			traceID:       inferenceCallID,
			expectedTrace: inferenceCallID,
		},
		{
			name:      "native trace disabled",
			userAgent: "codex_cli_rs/0.177.4",
		},
		{
			name:      "unlisted client",
			userAgent: "custom-client/1.0",
			traceID:   inferenceCallID,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintSeedExtraKey] = "11111111-1111-4111-8111-111111111111"
			if scenario.authMode != "" {
				account.Credentials["auth_mode"] = scenario.authMode
				account.Credentials["access_token"] = "at-native-trace-test"
				delete(account.Credentials, "refresh_token")
			}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPSSEReply(`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_trace","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}

`)
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				accountRepo:  &openAITokenSourceReadRepository{account: account},
				httpUpstream: upstream,
			}
			body := []byte(`{"model":"gpt-6.3-astra","stream":true,"store":false,"input":[{"role":"user","content":"Reply briefly."}]}`)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.Header.Set("User-Agent", scenario.userAgent)
			if scenario.traceID != "" {
				requestContext.Request.Header.Set("x-codex-inference-call-id", scenario.traceID)
			}
			requestContext.Request.Header.Set("x-codex-unlisted-debug-id", "unlisted-value")

			result, err := gateway.Forward(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requests, 1)
			sent := upstream.requests[0]
			require.Equal(t, account.ID, sent.accountID)
			require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), sent.headers.Get("Authorization"))
			require.Equal(t, scenario.expectedTrace, sent.headers.Get("x-codex-inference-call-id"))
			require.Empty(t, sent.headers.Get("x-codex-unlisted-debug-id"))
		})
	}
}
