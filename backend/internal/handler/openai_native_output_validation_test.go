//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

func TestNativeOutputValidationPreservesNamedInputsAndRejectsMalformedNames(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		body    string
		allowed bool
	}{
		{
			name: "native named standalone input",
			body: `{
			  "input": [
			    {
			      "type": "function_call_output",
			      "name": "send_message_to_thread",
			      "namespace": "codex_app",
			      "output": "delegation"
			    }
			  ]
			}`,
			allowed: true,
		},
		{
			name: "numeric name is not a standalone input",
			body: `{
			  "input": [
			    {
			      "type": "function_call_output",
			      "name": 42,
			      "output": "invalid name"
			    }
			  ]
			}`,
		},
		{
			name: "unrelated malformed output remains invalid",
			body: `{
			  "input": [
			    {
			      "type": "function_call_output",
			      "name": "send_message_to_thread",
			      "output": "delegation"
			    },
			    {
			      "type": "function_call_output",
			      "output": "missing call and name"
			    }
			  ]
			}`,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			requestContext.Request.Header.Set("User-Agent", "codex_vscode/0.177.4")
			account := &service.Account{
				Platform: service.PlatformOpenAI,
				Type:     service.AccountTypeOAuth,
				Extra:    map[string]any{"codex_fingerprint_mode": "device"},
			}
			allowed := (&OpenAIGatewayHandler{}).validateFunctionCallOutputRequestForAccount(requestContext, []byte(scenario.body), zap.NewNop(), account)
			require.Equal(t, scenario.allowed, allowed)
			if !scenario.allowed {
				require.Equal(t, http.StatusBadRequest, recorder.Code)
			}
		})
	}
}

func TestNativeOutputValidationAfterQueueHeartbeatUsesResponsesFailure(t *testing.T) {
	recorder := httptest.NewRecorder()
	requestContext, _ := gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	requestContext.Writer.Header().Set("Content-Type", "text/event-stream")
	_, _ = requestContext.Writer.WriteString(": waiting\n\n")
	requestContext.Writer.Flush()
	allowed := (&OpenAIGatewayHandler{}).validateFunctionCallOutputRequestForAccount(requestContext, []byte(`{"input":[{"type":"function_call_output","output":"missing call"}]}`), zap.NewNop(), nil)
	require.False(t, allowed)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.True(t, service.IsResponseCommitted(requestContext))
	_, event, found := strings.Cut(recorder.Body.String(), "data: ")
	require.True(t, found)
	require.Equal(t, "response.failed", gjson.Get(event, "type").String())
}
