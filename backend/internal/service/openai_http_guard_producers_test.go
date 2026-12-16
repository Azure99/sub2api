//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryHTTPLegacyOAuthCarriesGuardWithoutChangingBearer(t *testing.T) {
	for _, entry := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "Responses",
			path: "/v1/responses",
			body: `{"model":"gpt-5.4","stream":false,"input":"hello"}`,
		},
		{
			name: "Chat bridge",
			path: "/v1/chat/completions",
			body: `{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "Messages bridge",
			path: "/v1/messages",
			body: `{"model":"gpt-5.4","stream":false,"max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "standalone search",
			path: "/v1/alpha/search",
			body: `{"model":"gpt-5.4","commands":{"search_query":[{"q":"guard source"}]}}`,
		},
		{
			name: "OAuth images Responses",
			path: "/v1/images/generations",
			body: `{"model":"gpt-image-1","prompt":"draw a cat","stream":true,"response_format":"b64_json"}`,
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = "off"
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if entry.path == "/v1/alpha/search" {
						return nativeHTTPJSONResponse(http.StatusOK, `{"encrypted_output":"ciphertext","output":"search result"}`)
					}
					if entry.path == "/v1/images/generations" {
						return nativeHTTPSSEReply("data: {\"type\":\"response.completed\",\"response\":{\"created_at\":1710000011,\"usage\":{\"input_tokens\":6,\"output_tokens\":10},\"tool_usage\":{\"image_gen\":{\"images\":1}},\"output\":[{\"type\":\"image_generation_call\",\"result\":\"TXVsdGlsaW5l\",\"output_format\":\"png\"}]}}\n\ndata: [DONE]\n\n")
					}
					return nativeHTTPSSEReply(alphaSearchResponsesSSE("guard reply"))
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(entry.body)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.URL.Path = entry.path
			var result *OpenAIForwardResult
			var searchSource *OpenAIResultSource
			var err error
			switch entry.path {
			case "/v1/responses":
				result, err = gateway.Forward(context.Background(), requestContext, account, body)
			case "/v1/chat/completions":
				result, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, account, body, "", "")
			case "/v1/messages":
				result, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, account, body, "", "")
			case "/v1/alpha/search":
				result, searchSource, err = gateway.ForwardAlphaSearch(context.Background(), requestContext, account, body)
			case "/v1/images/generations":
				requestContext.Request.Header.Set("Content-Type", "application/json")
				parsed, parseErr := gateway.ParseOpenAIImagesRequest(requestContext, body)
				require.NoError(t, parseErr)
				result, err = gateway.ForwardImages(context.Background(), requestContext, account, body, parsed, "")
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, result.ResultSource)
			require.Equal(t, OpenAIResultProtectDeviceTarget, result.ResultSource.Protection)
			require.Nil(t, OpenAIStrictResultSource(result.ResultSource))
			require.Equal(t, account.GetOpenAIAccessToken(), result.ResultSource.SentBearer)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "Bearer "+result.ResultSource.SentBearer, upstream.requests[0].headers.Get("Authorization"))
			require.Equal(t, "off", string(result.ResultSource.Selected.GetCodexFingerprintMode()))
			if entry.path == "/v1/alpha/search" {
				require.Equal(t, result.ResultSource, searchSource)
			}
		})
	}
}

func TestOrdinaryHTTPAPIKeyProducersReturnTheirGuard(t *testing.T) {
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
			account := rawChatCompletionsTestAccount()
			account.Extra = map[string]any{"openai_responses_mode": "force_chat_completions"}
			upstream := &httpUpstreamRecorder{
				resp: nativeHTTPJSONResponse(http.StatusOK, `{"id":"chat_reply","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`),
			}
			if entry.path == "/v1/images/generations" {
				upstream.resp = openAIImagesJSONResponse()
			}
			if entry.path == "/v1/embeddings" {
				upstream.resp = nativeHTTPJSONResponse(http.StatusOK, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			body := []byte(entry.body)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.URL.Path = entry.path
			requestContext.Request.Header.Set("Content-Type", "application/json")
			var result *OpenAIForwardResult
			var err error
			switch entry.path {
			case "/v1/chat/completions":
				result, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, account, body, "", "")
			case "/v1/responses":
				result, err = gateway.Forward(context.Background(), requestContext, account, body)
			case "/v1/messages":
				result, err = gateway.ForwardAsAnthropic(context.Background(), requestContext, account, body, "", "")
			case "/v1/images/generations":
				parsed, parseErr := gateway.ParseOpenAIImagesRequest(requestContext, body)
				require.NoError(t, parseErr)
				result, err = gateway.ForwardImages(context.Background(), requestContext, account, body, parsed, "")
			case "/v1/embeddings":
				result, err = gateway.ForwardEmbeddings(context.Background(), requestContext, account, body, "")
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, result.ResultSource)
			require.Equal(t, OpenAIResultProtectDeviceTarget, result.ResultSource.Protection)
			require.Nil(t, OpenAIStrictResultSource(result.ResultSource))
			require.Equal(t, AccountTypeAPIKey, result.ResultSource.Selected.Type)
			require.Equal(t, account.GetOpenAIApiKey(), result.ResultSource.SentBearer)
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, "Bearer "+result.ResultSource.SentBearer, upstream.lastReq.Header.Get("Authorization"))
			if entry.path == "/v1/responses" || entry.path == "/v1/messages" || entry.path == "/v1/chat/completions" {
				require.Equal(t, "/v1/chat/completions", upstream.lastReq.URL.Path)
			}
		})
	}
}

func TestOrdinaryHTTPCountTokensKeepsTheGuardAtTheRejectionWriter(t *testing.T) {
	for _, path := range []string{"/v1/responses/input_tokens", "/v1/messages/count_tokens"} {
		t.Run(path, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = "off"
			body := []byte(`{"model":"gpt-5.4","input":"hello"}`)
			if path == "/v1/messages/count_tokens" {
				body = []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}]}`)
			}
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.URL.Path = path
			upstream := &httpUpstreamRecorder{
				resp: nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"cyber_policy","message":"blocked by policy"}}`),
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			var err error
			if path == "/v1/responses/input_tokens" {
				err = gateway.ForwardResponsesInputTokens(context.Background(), requestContext, account, body)
			} else {
				err = gateway.ForwardCountTokensAsAnthropic(context.Background(), requestContext, account, body, "")
			}
			require.Error(t, err)
			mark := GetOpsCyberPolicy(requestContext)
			require.NotNil(t, mark)
			require.NotNil(t, mark.ResultSource)
			require.Equal(t, OpenAIResultProtectDeviceTarget, mark.ResultSource.Protection)
			require.Nil(t, OpenAIStrictResultSource(mark.ResultSource))
			require.Equal(t, account.GetOpenAIAccessToken(), mark.ResultSource.SentBearer)
			require.Equal(t, "Bearer "+mark.ResultSource.SentBearer, upstream.lastReq.Header.Get("Authorization"))
		})
	}
}
