package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeDeviceCompactFallbackReevaluatesVerbosity(t *testing.T) {
	for _, tc := range []struct {
		name, firstModel, fallback, failure string
		firstVerbosity, fallbackVerbosity   bool
	}{
		{"same client to unsupported fallback", "gpt-6-sol", "gpt-5.2", "sse", true, false},
		{"channel mapping falls back to client", "gpt-5.2", "gpt-6-sol", "http", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(call int) (*http.Response, error) {
				if call == 1 {
					const failure = `{"code":"context_length_exceeded","message":"context window exceeded"}`
					if tc.failure == "http" {
						return encodingHTTP(http.StatusBadRequest, `{"error":`+failure+`}`), nil
					}
					response := encodingHTTP(http.StatusOK, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_failed\",\"status\":\"failed\",\"error\":"+failure+"}}\n\n")
					response.Header.Set("Content-Type", "text/event-stream")
					return response, nil
				}
				const checkpoint = `{"type":"compaction","id":"cmp_test","encrypted_content":"checkpoint"}`
				success := "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":" + checkpoint + "}\n\n" +
					fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_compact\",\"status\":\"completed\",\"model\":%q,\"output\":[%s],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n", tc.fallback, checkpoint)
				response := encodingHTTP(http.StatusOK, success)
				response.Header.Set("Content-Type", "text/event-stream")
				return response, nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: tc.fallback}}, httpUpstream: upstream}
			c := nativeDevicePreferenceContext(t, true)
			ctx := context.WithValue(c.Request.Context(), ctxkey.Model, "gpt-6-sol")
			c.Request = c.Request.WithContext(ctx)
			MarkOpenAINativeCompactionV2(c)
			body := []byte(fmt.Sprintf(`{"model":%q,"stream":true,"instructions":"compact instructions","text":{"verbosity":"low"},"input":[{"role":"user","content":"compact history"},{"type":"compaction_trigger"}]}`, tc.firstModel))
			result, err := svc.Forward(ctx, c, nativeDevicePreferenceAccount(), body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.raw, 2)
			for i, want := range []struct {
				model     string
				verbosity bool
			}{{tc.firstModel, tc.firstVerbosity}, {tc.fallback, tc.fallbackVerbosity}} {
				require.Equal(t, want.model, gjson.GetBytes(upstream.raw[i], "model").String())
				require.Equal(t, want.verbosity, gjson.GetBytes(upstream.raw[i], "text.verbosity").Exists())
				if want.verbosity {
					require.Equal(t, "low", gjson.GetBytes(upstream.raw[i], "text.verbosity").String())
				}
				require.True(t, HasCompactionTriggerInInput(upstream.raw[i]))
			}
		})
	}
}
