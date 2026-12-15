//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestNativeHTTPAlphaSearchPreservesOptionalResidencyHeader(t *testing.T) {
	for _, authentication := range []struct {
		name string
		mode string
	}{
		{name: "OAuth"},
		{name: "PAT", mode: OpenAIAuthModePersonalAccessToken},
	} {
		t.Run(authentication.name, func(t *testing.T) {
			for _, scenario := range []struct {
				name          string
				userAgent     string
				mode          codexFingerprintMode
				passthrough   bool
				residency     string
				expectedValue string
			}{
				{
					name:          "native managed residency",
					userAgent:     "codex_cli_rs/0.177.4",
					mode:          codexFingerprintDevice,
					residency:     "us",
					expectedValue: "us",
				},
				{
					name:      "native without managed residency",
					userAgent: "codex_cli_rs/0.177.4",
					mode:      codexFingerprintDevice,
				},
				{
					name:      "unlisted client",
					userAgent: "custom-client/1.0",
					mode:      codexFingerprintDevice,
					residency: "us",
				},
				{
					name:      "non-device account",
					userAgent: "codex_cli_rs/0.177.4",
					mode:      codexFingerprintOff,
					residency: "us",
				},
				{
					name:        "passthrough account",
					userAgent:   "codex_cli_rs/0.177.4",
					mode:        codexFingerprintDevice,
					passthrough: true,
					residency:   "us",
				},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					account := openAITokenSourceAccount()
					account.Extra[codexFingerprintModeExtraKey] = string(scenario.mode)
					account.Extra["openai_passthrough"] = scenario.passthrough
					account.Extra[codexFingerprintSeedExtraKey] = "11111111-1111-4111-8111-111111111111"
					if authentication.mode != "" {
						account.Credentials["auth_mode"] = authentication.mode
						account.Credentials["access_token"] = "at-native-residency-test"
						delete(account.Credentials, "refresh_token")
					}
					upstream := &httpUpstreamRecorder{
						resp: nativeHTTPSSEReply(alphaSearchResponsesSSE("search result")),
					}
					if authentication.mode == "" {
						upstream.resp = nativeHTTPJSONResponse(http.StatusOK, `{"output":"search result"}`)
					}
					gateway := &OpenAIGatewayService{
						cfg:          &config.Config{},
						accountRepo:  &openAITokenSourceReadRepository{account: account},
						httpUpstream: upstream,
					}
					body := []byte(`{"model":"gpt-6.3-astra","id":"native-search","commands":{"search_query":[{"q":"OpenAI"}]}}`)
					requestContext, _ := nativeHTTPContext(body)
					requestContext.Request.URL.Path = "/v1/alpha/search"
					requestContext.Request.Header.Set("User-Agent", scenario.userAgent)
					if scenario.residency != "" {
						requestContext.Request.Header.Set("x-openai-internal-codex-residency", scenario.residency)
					}
					requestContext.Request.Header.Set("x-openai-unlisted-debug-id", "unlisted-value")

					result, _, err := gateway.ForwardAlphaSearch(context.Background(), requestContext, account, body)

					require.NoError(t, err)
					require.NotNil(t, result)
					require.Len(t, upstream.requests, 1)
					sent := upstream.requests[0]
					require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), sent.Header.Get("Authorization"))
					require.Equal(t, scenario.expectedValue, sent.Header.Get("x-openai-internal-codex-residency"))
					require.Empty(t, sent.Header.Values("x-openai-unlisted-debug-id"))
					if authentication.mode == "" {
						require.Equal(t, "/backend-api/codex/alpha/search", sent.URL.Path)
					} else {
						require.Equal(t, "/backend-api/codex/responses", sent.URL.Path)
					}
				})
			}
		})
	}
}
