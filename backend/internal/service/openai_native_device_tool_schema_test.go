package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeDeviceToolInputSchemaRemainsUnchanged(t *testing.T) {
	for _, schema := range []struct {
		name, input, compatibility string
	}{
		{
			// Codex app-server dynamicTools accepts an object-only union
			// without a root type and sends it unchanged.
			"dynamic tool union",
			`{"anyOf":[{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]},{"type":"object","properties":{"count":{"type":"integer"}},"required":["count"]}]}`,
			`{"type":"object","anyOf":[{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]},{"type":"object","properties":{"count":{"type":"integer"}},"required":["count"]}]}`,
		},
		{
			// This constructed schema exercises the other compatibility
			// rules covered by the selected whole-sanitizer bypass.
			"null and regex compatibility",
			`{"type":null,"required":null,"properties":{"value":{"type":"string","pattern":"(?=x)x"}},"patternProperties":{"(?=x)x":{"type":"string"}},"additionalProperties":false}`,
			`{"type":"object","properties":{"value":{"type":"string"}},"patternProperties":{},"additionalProperties":true}`,
		},
	} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%v", schema.name, native), func(t *testing.T) {
				upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
					return encodingHTTP(http.StatusOK, `{"id":"resp_schema","usage":{"input_tokens":1,"output_tokens":1}}`), nil
				}}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				body := []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":false,"tools":[{"type":"function","name":"schema_probe","parameters":%s}],"input":[{"role":"user","content":"continue"}]}`, schema.input))
				_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, native), nativeDevicePreferenceAccount(), body)
				require.NoError(t, err)
				require.Len(t, upstream.raw, 1)
				want := schema.compatibility
				if native {
					want = schema.input
				}
				require.JSONEq(t, want, gjson.GetBytes(upstream.raw[0], "tools.0.parameters").Raw)
			})
		}
	}
}

// The rejection is synthetic. It verifies that an explicit schema error does
// not re-enable compatibility changes after the native first request.
func TestNativeDeviceToolInputSchemaRejectionDoesNotRetry(t *testing.T) {
	const schema = `{"anyOf":[{"type":"object"},{"type":"object","properties":{"value":{"type":"string"}}}]}`
	upstream := &encodingContractUpstream{t: t, reply: func(call int) (*http.Response, error) {
		if call == 1 {
			return encodingHTTP(http.StatusBadRequest, `{"error":{"code":"invalid_function_parameters","message":"Invalid schema for function 'schema_probe': got 'type: \"None\"'.","param":"tools[0].parameters"}}`), nil
		}
		return encodingHTTP(http.StatusOK, `{"id":"resp_schema_retry","usage":{"input_tokens":1,"output_tokens":1}}`), nil
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-6-sol","stream":false,"tools":[{"type":"function","name":"schema_probe","parameters":` + schema + `}],"input":[{"role":"user","content":"continue"}]}`)
	_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), nativeDevicePreferenceAccount(), body)
	require.Error(t, err)
	require.Len(t, upstream.raw, 1, "a native schema rejection must not trigger a compatibility rewrite and retry")
	require.JSONEq(t, schema, gjson.GetBytes(upstream.raw[0], "tools.0.parameters").Raw)
}

func TestNativeDeviceToolInputSchemaPreservesNestedCarriers(t *testing.T) {
	const schema = `{"anyOf":[{"type":"object"},{"type":"object","properties":{"value":{"type":"string"}}}]}`
	upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
		return encodingHTTP(http.StatusOK, `{"id":"resp_nested_schema","usage":{"input_tokens":1,"output_tokens":1}}`), nil
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	body := []byte(`{"model":"gpt-6-sol","stream":false,"tools":[{"type":"namespace","name":"workspace_tools","tools":[{"type":"function","name":"current_probe","parameters":` + schema + `}]}],"input":[{"type":"tool_search_output","id":"tso_history","execution":"server","call_id":null,"status":"completed","tools":[{"type":"function","name":"history_probe","parameters":` + schema + `}]},{"role":"user","content":"continue"}]}`)
	_, err := svc.Forward(context.Background(), nativeDevicePreferenceContext(t, true), nativeDevicePreferenceAccount(), body)
	require.NoError(t, err)
	require.Len(t, upstream.raw, 1)
	for _, path := range []string{"tools.0.tools.0.parameters", `input.#(type=="tool_search_output").tools.0.parameters`} {
		require.JSONEq(t, schema, gjson.GetBytes(upstream.raw[0], path).Raw, path)
	}
}
