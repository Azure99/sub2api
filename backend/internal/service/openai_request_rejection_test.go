//go:build unit

package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseOpenAIRequestRejection(t *testing.T) {
	tests := []struct {
		name              string
		payload           string
		eventType         string
		transportStatus   int
		expectedRejection bool
		expectedCode      string
		expectedType      string
		expectedStatus    int
		expectedMessage   string
	}{
		{
			name:              "invalid prompt without message",
			payload:           `{"error":{"code":"invalid_prompt","type":"invalid_request_error"}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "invalid_prompt",
			expectedType:      "invalid_request_error",
			expectedStatus:    http.StatusBadRequest,
		},
		{
			name:              "failed policy error keeps explicit 400 despite context advice",
			payload:           `{"type":"response.failed","response":{"status":"failed","error":{"code":"misalignment_policy_violation","type":"policy_error","status_code":400,"message":"Context window exceeded; retry"}}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "misalignment_policy_violation",
			expectedType:      "policy_error",
			expectedStatus:    http.StatusBadRequest,
			expectedMessage:   "Context window exceeded; retry",
		},
		{
			name:              "event-named flat policy error needs no JSON type",
			payload:           `{"code":"content_policy_violation","message":"Model is overloaded; retry"}`,
			eventType:         "error",
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "content_policy_violation",
			expectedStatus:    http.StatusBadRequest,
			expectedMessage:   "Model is overloaded; retry",
		},
		{
			name:              "cyber HTTP status overrides body status",
			payload:           `{"error":{"code":"cyber_policy","status_code":403,"message":"Request rejected"}}`,
			transportStatus:   http.StatusBadRequest,
			expectedRejection: true,
			expectedCode:      "cyber_policy",
			expectedStatus:    http.StatusBadRequest,
			expectedMessage:   "Request rejected",
		},
		{
			name:              "failed bio policy keeps explicit 503",
			payload:           `{"type":"response.failed","response":{"error":{"code":"bio_policy","type":"invalid_request_error","status_code":503,"message":"Temporary failure; retry"}}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "bio_policy",
			expectedType:      "invalid_request_error",
			expectedStatus:    http.StatusServiceUnavailable,
			expectedMessage:   "Temporary failure; retry",
		},
		{
			name:              "flat hook error defaults to 403 and excludes envelope type",
			payload:           `{"type":"error","code":"inference_hook_denied"}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "inference_hook_denied",
			expectedStatus:    http.StatusForbidden,
		},
		{
			name:              "invalid access program preserves HTTP 403",
			payload:           `{"error":{"code":"invalid_access_program","message":"Program rejected","status":503}}`,
			transportStatus:   http.StatusForbidden,
			expectedRejection: true,
			expectedCode:      "invalid_access_program",
			expectedStatus:    http.StatusForbidden,
			expectedMessage:   "Program rejected",
		},
		{
			name:              "unsupported program defaults to 400",
			payload:           `{"error":{"code":"unsupported_access_program","message":"Program unsupported"}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "unsupported_access_program",
			expectedStatus:    http.StatusBadRequest,
			expectedMessage:   "Program unsupported",
		},
		{
			name:              "request budget defaults to 400",
			payload:           `{"error":{"code":"budget_reached","message":"Request budget reached"}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "budget_reached",
			expectedStatus:    http.StatusBadRequest,
			expectedMessage:   "Request budget reached",
		},
		{
			name:              "named flat error preserves its real error type and root status",
			payload:           `{"type":"validation_error","code":"invalid_prompt","status":403,"message":"Prompt rejected","param":"input"}`,
			eventType:         "error",
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "invalid_prompt",
			expectedType:      "validation_error",
			expectedStatus:    http.StatusForbidden,
			expectedMessage:   "Prompt rejected",
		},
		{
			name:              "selected error status precedes root status",
			payload:           `{"status_code":503,"error":{"code":"invalid_prompt","status":403,"message":"Prompt rejected"}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "invalid_prompt",
			expectedStatus:    http.StatusForbidden,
			expectedMessage:   "Prompt rejected",
		},
		{
			name:              "failed envelope chooses response error before unrelated outer error",
			payload:           `{"type":"response.failed","error":{"code":"invalid_prompt"},"response":{"error":{"code":"bio_policy","type":"policy_error","message":"Response rejected"}}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "bio_policy",
			expectedType:      "policy_error",
			expectedStatus:    http.StatusBadRequest,
			expectedMessage:   "Response rejected",
		},
		{
			name:              "unary failed response has an error context",
			payload:           `{"status":"failed","error":{"code":"invalid_prompt","message":"Prompt rejected"}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "invalid_prompt",
			expectedStatus:    http.StatusBadRequest,
			expectedMessage:   "Prompt rejected",
		},
		{
			name:              "nested real error type is not an event envelope",
			payload:           `{"type":"error","error":{"code":"invalid_prompt","type":"error"}}`,
			transportStatus:   http.StatusOK,
			expectedRejection: true,
			expectedCode:      "invalid_prompt",
			expectedType:      "error",
			expectedStatus:    http.StatusBadRequest,
		},
		{
			name:            "successful business code is not an error",
			payload:         `{"type":"response.completed","code":"invalid_prompt","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"inference_hook_denied"}]}]}`,
			transportStatus: http.StatusOK,
		},
		{
			name:            "successful metadata is not an error",
			payload:         `{"status":"completed","metadata":{"error":{"code":"cyber_policy"},"code":"budget_reached"}}`,
			transportStatus: http.StatusOK,
		},
		{
			name:            "quota error retains its account semantics",
			payload:         `{"error":{"code":"insufficient_quota","message":"Quota exhausted"}}`,
			transportStatus: http.StatusTooManyRequests,
		},
		{
			name:            "authentication error retains its account semantics",
			payload:         `{"error":{"code":"invalid_api_key","message":"Authentication failed"}}`,
			transportStatus: http.StatusUnauthorized,
		},
		{
			name:            "workspace error retains its account semantics",
			payload:         `{"error":{"code":"deactivated_workspace","message":"Workspace deactivated"}}`,
			transportStatus: http.StatusForbidden,
		},
		{
			name:              "program not enabled returns the selected request refusal",
			payload:           `{"error":{"code":"access_program_not_enabled","message":"Program not enabled"}}`,
			transportStatus:   http.StatusForbidden,
			expectedRejection: true,
			expectedCode:      "access_program_not_enabled",
			expectedStatus:    http.StatusForbidden,
			expectedMessage:   "Program not enabled",
		},
		{
			name:            "real context failure is not classified by its message",
			payload:         `{"error":{"code":"context_length_exceeded","message":"Prompt rejected"}}`,
			transportStatus: http.StatusBadRequest,
		},
		{
			name:            "unknown capacity error is not a request rejection",
			payload:         `{"error":{"code":"server_is_overloaded","message":"Model is overloaded"}}`,
			transportStatus: http.StatusBadRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rejection, rejected := parseOpenAIRequestRejection([]byte(test.payload), test.eventType, test.transportStatus)
			require.Equal(t, test.expectedRejection, rejected)
			if !test.expectedRejection {
				return
			}
			require.Equal(t, test.expectedCode, rejection.Error.Get("code").String())
			require.Equal(t, test.expectedType, rejection.ErrorType)
			require.Equal(t, test.expectedStatus, rejection.StatusCode)
			require.Equal(t, test.expectedMessage, rejection.Error.Get("message").String())
		})
	}
}
