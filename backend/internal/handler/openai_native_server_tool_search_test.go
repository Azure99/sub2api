//go:build unit

package handler

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestNativeServerToolSearchHandlerGate(t *testing.T) {
	for _, scenario := range []struct {
		name, items                  string
		preserveNative, wantAccepted bool
	}{
		{"server_null_call_id", `{"type":"tool_search_call","status":"completed","execution":"server","call_id":null,"arguments":{"paths":["crm"]}},{"type":"tool_search_output","status":"completed","execution":"server","call_id":null,"tools":[]}`, true, true},
		{"server_independent_call_id", `{"type":"tool_search_output","status":"completed","execution":"server","call_id":"server-search-1","tools":[]}`, true, true},
		{"client_pair", `{"type":"tool_search_call","status":"completed","execution":"client","call_id":"search-1","arguments":{"query":"crm"}},{"type":"tool_search_output","status":"completed","execution":"client","call_id":"search-1","tools":[]}`, true, true},
		{"client_missing_call_id", `{"type":"tool_search_output","status":"completed","execution":"client","call_id":null,"tools":[]}`, true, false},
		{"client_orphan_call_id", `{"type":"tool_search_output","status":"completed","execution":"client","call_id":"search-orphan","tools":[]}`, true, false},
		{"server_execution_whitespace", `{"type":"tool_search_output","status":"completed","execution":"server ","call_id":null,"tools":[]}`, true, false},
		{"server_execution_is_exact", `{"type":"tool_search_output","status":"completed","execution":"Server","call_id":null,"tools":[]}`, true, false},
		{"non_native_unchanged", `{"type":"tool_search_output","status":"completed","execution":"server","call_id":null,"tools":[]}`, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6-sol","input":[{"type":"function_call_output","name":"browser_info","namespace":"agent","output":"active tab"},` + scenario.items + `]}`)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			handler := &OpenAIGatewayHandler{}
			accepted := handler.validateFunctionCallOutputRequest(c, body, zap.NewNop(), scenario.preserveNative)
			t.Logf("accepted=%t status=%d response=%s", accepted, recorder.Code, recorder.Body.String())
			require.Equal(t, scenario.wantAccepted, accepted, "server tool discovery does not require a caller-supplied pair; client outputs retain existing validation")
			if accepted {
				require.False(t, c.Writer.Written())
			} else {
				require.Equal(t, 400, recorder.Code)
			}
		})
	}
}
