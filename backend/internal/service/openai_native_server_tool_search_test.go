//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeDeviceServerToolSearchReplayAtSocket(t *testing.T) {
	for _, scenario := range []struct {
		name, call, output string
		wantNull           bool
	}{
		{"server_without_ids", `{"type":"tool_search_call","execution":"server","call_id":null,"status":"completed","arguments":{"paths":["crm"]}}`, `{"type":"tool_search_output","execution":"server","call_id":null,"status":"completed","tools":[{"type":"function","name":"crm_lookup","parameters":{"type":"object"}}]}`, true},
		{"server_with_ids", `{"type":"tool_search_call","id":"tsc_server","execution":"server","call_id":null,"status":"completed","arguments":{"paths":["crm"]}}`, `{"type":"tool_search_output","id":"tso_server","execution":"server","call_id":null,"status":"completed","tools":[{"type":"function","name":"crm_lookup","parameters":{"type":"object"}}]}`, true},
		{"server_independent_output", `{"type":"tool_search_call","id":"tsc_independent","execution":"server","call_id":null,"status":"completed","arguments":{"paths":["crm"]}}`, `{"type":"tool_search_output","id":"tso_independent","execution":"server","call_id":"server-output-1","status":"completed","tools":[{"type":"function","name":"crm_lookup","parameters":{"type":"object"}}]}`, false},
		{"client_pair", `{"type":"tool_search_call","id":"tsc_client","execution":"client","call_id":"search-1","status":"completed","arguments":{"query":"crm"}}`, `{"type":"tool_search_output","id":"tso_client","execution":"client","call_id":"search-1","status":"completed","tools":[{"type":"function","name":"crm_lookup","parameters":{"type":"object"}}]}`, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			response := openAICompatSSECompletedResponse("resp-search", "gpt-6-sol")
			gateway, _, received := newDeviceHeaderSocketGateway(t, response)
			account := deviceHeaderAccount(701, "11111111-1111-4111-8111-111111111111")
			body := `{"model":"gpt-6-sol","stream":true,"tool_choice":"auto","parallel_tool_calls":false,"input":[` + scenario.call + `,` + scenario.output + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"continue using the discovered tool"}]}]}`
			for turn := 0; turn < 2; turn++ {
				c, _ := deviceHeaderContext(nil, "/v1/responses", body, http.Header{"User-Agent": {"codex_cli_rs/0.170.0"}, "X-Openai-Internal-Codex-Responses-Lite": {"true"}})
				result, err := gateway.Forward(context.Background(), c, account, []byte(body))
				require.NoError(t, err)
				require.NotNil(t, result)
				wire := receiveDeviceHeaderRequest(t, received)
				output := gjson.GetBytes(wire.body, `input.#(type=="tool_search_output")`)
				require.True(t, output.Exists(), "the native server tool discovery result must reach the upstream on replay")
				require.Equal(t, "crm_lookup", output.Get("tools.0.name").String())
				if scenario.wantNull {
					call := gjson.GetBytes(wire.body, `input.#(type=="tool_search_call")`)
					require.Equal(t, "null", call.Get("call_id").Raw)
					require.Equal(t, "null", output.Get("call_id").Raw)
				} else {
					require.Equal(t, gjson.Get(scenario.output, "call_id").String(), output.Get("call_id").String())
				}
				require.Equal(t, gjson.Get(scenario.output, "id").String(), output.Get("id").String())
				require.Equal(t, gjson.Get(scenario.call, "id").String(), gjson.GetBytes(wire.body, `input.#(type=="tool_search_call").id`).String())
			}
		})
	}
}
