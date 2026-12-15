//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeHTTPMemgenHeaderPreservesOnlyExplicitInput(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		memgenValues []string
	}{
		{
			name:         "memory consolidation producer",
			memgenValues: []string{"true"},
		},
		{
			name: "ordinary request omits memgen",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.4","input":"Consolidate existing memories.","stream":false}`)
			requestContext, _ := nativeHTTPContext(body)
			for _, value := range scenario.memgenValues {
				requestContext.Request.Header.Add("x-openai-memgen-request", value)
			}
			requestContext.Request.Header.Set("x-unknown-native-field", "do-not-forward")
			const memoryResponse = `{
			  "id": "resp_memgen",
			  "output": [],
			  "usage": {
			    "input_tokens": 1,
			    "output_tokens": 1
			  }
			}`
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					return nativeHTTPJSONResponse(http.StatusOK, memoryResponse)
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			_, err := gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, scenario.memgenValues, upstream.requests[0].headers.Values("x-openai-memgen-request"))
			require.Empty(t, upstream.requests[0].headers.Values("x-unknown-native-field"))
			require.False(t, gjson.GetBytes(upstream.requests[0].body, "memories").Exists())
			require.Empty(t, upstream.requests[0].headers.Values("x-codex-guardian"))
		})
	}
}
