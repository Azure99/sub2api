//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Compatibility requests declare web_search for history replay (#7927).
// Strict native device requests preserve the client's disabled search mode.
func TestForward_OAuthWebSearchHistoryRespectsNativeSearchMode(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
		lite        bool
		native      bool
	}{
		{"transform", false, false, false},
		{"passthrough", true, false, false},
		{"transform lite", false, true, false},
		{"passthrough lite", true, true, false},
		{"native device", false, false, true},
		{"native device lite", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			s := newAstraOAuthSetup(t, tc.passthrough)
			if tc.native {
				s.c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
				s.account.Extra[codexFingerprintModeExtraKey] = "device"
				SetOpenAIClientTransport(s.c, OpenAIClientTransportHTTP)
			}
			if tc.lite {
				s.c.Request.Header.Set(responsesLiteHeader, "true")
			}
			inner := `{"id":"resp_test","model":"gpt-5.5","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
			s.upstream.resp = &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(codexCompletedSSE(inner))),
			}
			body, err := sjson.SetRawBytes([]byte(openAIWebSearchHistoryCompactionBody), "input.-1", []byte(`{"type":"compaction_trigger"}`))
			require.NoError(t, err)

			result, err := s.svc.Forward(context.Background(), s.c, s.account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, s.upstream.lastReq)
			require.Equal(t, astraProCodexResponsesURL, s.upstream.lastReq.URL.String())

			forwarded := s.upstream.lastBody
			if s.upstream.lastReq.Header.Get("Content-Encoding") == "zstd" {
				decoder, decodeErr := zstd.NewReader(nil)
				require.NoError(t, decodeErr)
				forwarded, decodeErr = decoder.DecodeAll(forwarded, nil)
				decoder.Close()
				require.NoError(t, decodeErr)
			}
			require.Equal(t, "web_search_call", gjson.GetBytes(forwarded, "input.1.type").String())
			items := gjson.GetBytes(forwarded, "input").Array()
			require.Equal(t, "compaction_trigger", items[len(items)-1].Get("type").String())
			if tc.native {
				require.Equal(t, "auto", gjson.GetBytes(forwarded, "tool_choice").String())
				require.Empty(t, gjson.GetBytes(forwarded, "tools").Array())
				for _, item := range items {
					require.NotEqual(t, "additional_tools", item.Get("type").String())
				}
				return
			}
			require.Equal(t, "none", gjson.GetBytes(forwarded, "tool_choice").String())
			if !tc.lite {
				tools := gjson.GetBytes(forwarded, "tools").Array()
				require.Len(t, tools, 1)
				require.Equal(t, "web_search", tools[0].Get("type").String())
				return
			}
			require.False(t, gjsonToolsContainWebSearch(gjson.GetBytes(forwarded, "tools")))
			additional := items[len(items)-2]
			require.Equal(t, "additional_tools", additional.Get("type").String())
			require.Equal(t, "web_search", additional.Get("tools.0.type").String())
		})
	}
}
