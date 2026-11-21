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

func TestNativeDeviceOutputSchemaRemainsUnchanged(t *testing.T) {
	const schema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"result","minProperties":1,"properties":{"count":{"type":"integer","default":3},"nested":{"properties":{"value":{"type":"string","default":"x"}}}},"required":["count"],"additionalProperties":false}`
	for _, tc := range []struct {
		name           string
		native, reject bool
	}{
		{"native accepted", true, false},
		{"native rejected", true, true},
		{"compatibility", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
				if tc.reject {
					return encodingHTTP(http.StatusBadRequest, `{"error":{"code":"invalid_json_schema","message":"schema rejected","param":"text.format.schema"}}`), nil
				}
				return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-6-sol","stream":false,"text":{"format":{"type":"json_schema","name":"result","strict":true,"schema":` + schema + `}},"input":[{"role":"user","content":"respond"}]}`)
			_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, tc.native), nativeDevicePreferenceAccount(), body)
			if tc.reject {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, upstream.raw, 1)
			sent := gjson.GetBytes(upstream.raw[0], "text.format.schema")
			if tc.native {
				require.JSONEq(t, schema, sent.Raw)
			} else {
				require.Equal(t, "object", sent.Get("type").String())
				require.False(t, sent.Get("minProperties").Exists())
			}
		})
	}
}

func TestNativeDevicePreservesMinimalAndSparkInstructions(t *testing.T) {
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
				return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(`{"model":"gpt-5.3-codex-spark","stream":false,"instructions":"client instructions","reasoning":{"effort":"minimal"},"input":[{"role":"user","content":"hello"}]}`)
			_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, native), nativeDevicePreferenceAccount(), body)
			require.NoError(t, err)
			require.Len(t, upstream.raw, 1)
			if native {
				require.Equal(t, "minimal", gjson.GetBytes(upstream.raw[0], "reasoning.effort").String())
				require.Equal(t, "client instructions", gjson.GetBytes(upstream.raw[0], "instructions").String())
			} else {
				require.Equal(t, "none", gjson.GetBytes(upstream.raw[0], "reasoning.effort").String())
				require.Contains(t, gjson.GetBytes(upstream.raw[0], "instructions").String(), codexSparkImageUnsupportedMarker)
			}
		})
	}
}

func TestNativeDeviceToolNamesSkipAliasAndReverse(t *testing.T) {
	for _, native := range []bool{true, false} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("native=%v/stream=%v", native, stream), func(t *testing.T) {
				const output = `{"id":"resp_ok","output":[{"type":"function_call","id":"fc_result","call_id":"call_result","name":"python__sub2api","arguments":"{}","status":"completed"}],"usage":{"input_tokens":1,"output_tokens":1}}`
				upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
					if stream {
						response := encodingHTTP(http.StatusOK, "data: {\"type\":\"response.completed\",\"response\":"+output+"}\n\ndata: [DONE]\n\n")
						response.Header.Set("Content-Type", "text/event-stream")
						return response, nil
					}
					return encodingHTTP(http.StatusOK, output), nil
				}}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}
				c, recorder := newTurnStateTestContext(t, 7, "native-tool-names")
				c.Request.Header.Set("User-Agent", "compat-client/1.0")
				if native {
					c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
				}
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				// An earlier attempt's mapping must not rename this response.
				setCodexToolNameReverse(c, map[string]string{codexPythonToolAlias: "python"})
				body := []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":%v,"tools":[{"type":"function","name":"python","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"python"},"input":[{"type":"function_call","call_id":"call_previous","name":"python","arguments":"{}"},{"type":"function_call_output","call_id":"call_previous","output":"done"},{"role":"user","content":"continue"}]}`, stream))
				_, err := svc.Forward(context.Background(), c, nativeDevicePreferenceAccount(), body)
				require.NoError(t, err)
				require.Len(t, upstream.raw, 1)
				wantName, wantResponseName := codexPythonToolAlias, "python"
				if native {
					wantName, wantResponseName = "python", codexPythonToolAlias
				}
				for _, path := range []string{"tools.0.name", "tool_choice.name", "input.0.name"} {
					require.Equal(t, wantName, gjson.GetBytes(upstream.raw[0], path).String(), path)
				}
				if stream {
					require.Contains(t, recorder.Body.String(), `"name":"`+wantResponseName+`"`)
				} else {
					require.Equal(t, wantResponseName, gjson.Get(recorder.Body.String(), "output.0.name").String())
				}
			})
		}
	}
}

func TestNativeDeviceToolAliasCollisionIsLeftToUpstream(t *testing.T) {
	upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
		return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-6-sol","stream":false,"tools":[{"type":"function","name":"python","parameters":{"type":"object"}},{"type":"function","name":"python__sub2api","parameters":{"type":"object"}}],"input":[{"role":"user","content":"hello"}]}`)
	_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), nativeDevicePreferenceAccount(), body)
	require.NoError(t, err)
	require.Len(t, upstream.raw, 1)
	require.Equal(t, "python", gjson.GetBytes(upstream.raw[0], "tools.0.name").String())
	require.Equal(t, codexPythonToolAlias, gjson.GetBytes(upstream.raw[0], "tools.1.name").String())
}

func TestNativeDeviceVerbosityUsesClientAndFinalModels(t *testing.T) {
	for _, tc := range []struct {
		name, client, forwarded, public, accountTarget, final string
		native, keep                                          bool
	}{
		{"unchanged", "gpt-5.2", "gpt-5.2", "", "", "gpt-5.2", true, true},
		{"trimmed", " gpt-5.2 ", " gpt-5.2 ", "", "", "gpt-5.2", true, true},
		{"channel switch", "client-alias", "gpt-5.2", "", "", "gpt-5.2", true, false},
		{"account switch", "gpt-5.1", "gpt-5.1", "", "gpt-5.2", "gpt-5.2", true, false},
		{"channel then account restores client", "gpt-5.2", "channel-model", "", "gpt-5.2", "gpt-5.2", true, true},
		{"composite switch", "gpt-5.2", "gpt-5.2", "public-alias", "", "gpt-5.2", true, false},
		{"composite then account restores client", "composite-model", "composite-model", "gpt-5.2", "gpt-5.2", "gpt-5.2", true, true},
		{"codex normalization switch", "gpt-5.2-codex", "gpt-5.2-codex", "", "", "gpt-5.2", true, false},
		{"compatibility", "gpt-5.2", "gpt-5.2", "", "", "gpt-5.2", false, false},
		{"compatible target supports verbosity", "client-alias", "gpt-6-sol", "", "", "gpt-6-sol", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
				return encodingHTTP(http.StatusOK, `{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`), nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := nativeDevicePreferenceAccount()
			if tc.accountTarget != "" {
				account.Credentials["model_mapping"] = map[string]any{tc.forwarded: tc.accountTarget}
			}
			c := nativeDevicePreferenceContext(t, tc.native)
			ctx := context.WithValue(c.Request.Context(), ctxkey.Model, tc.client)
			if tc.public != "" {
				ctx = WithCompositeRouteDecision(ctx, CompositeRouteDecision{Matched: true, PublicModel: tc.public, UpstreamModel: tc.client, TargetPlatform: PlatformOpenAI})
			}
			c.Request = c.Request.WithContext(ctx)
			body := []byte(fmt.Sprintf(`{"model":%q,"stream":false,"text":{"verbosity":"high"},"input":[{"role":"user","content":"hello"}]}`, tc.forwarded))
			_, err := svc.Forward(ctx, c, account, body)
			require.NoError(t, err)
			require.Len(t, upstream.raw, 1)
			require.Equal(t, tc.final, gjson.GetBytes(upstream.raw[0], "model").String())
			require.Equal(t, tc.keep, gjson.GetBytes(upstream.raw[0], "text.verbosity").Exists())
		})
	}
}
