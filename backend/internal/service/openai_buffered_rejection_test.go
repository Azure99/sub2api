//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestBufferedResponsesExplicitRejectionPreservesError(t *testing.T) {
	const hookDenialPayload = `{
	  "type": "response.failed",
	  "response": {
	    "id": "resp_hook_denied",
	    "status": "failed",
	    "error": {
	      "code": "inference_hook_denied",
	      "type": "invalid_request_error",
	      "message": "Hook rejected",
	      "param": "input",
	      "misalignment": {
	        "detail": "private review detail"
	      }
	    }
	  }
	}`
	var hookDenialJSON bytes.Buffer
	require.NoError(t, json.Compact(&hookDenialJSON, []byte(hookDenialPayload)))
	hookDenialSSE := "event: response.failed\ndata: " + hookDenialJSON.String() + "\n\n"
	const ordinaryRequest = `{"model":"gpt-5.4","input":"hello","stream":false}`
	const expectedPromptError = `{"error":{"code":"invalid_prompt","type":"invalid_request_error","message":"Request refused","param":"input"}}`
	tests := []struct {
		name                 string
		requestPath          string
		requestBody          string
		upstreamContentType  string
		upstreamBody         string
		expectedStatus       int
		expectedErrorJSON    string
		expectedInputTokens  int
		expectedOutputTokens int
	}{
		{
			name:                "buffered SSE hook denial defaults to 403",
			requestPath:         "/v1/responses",
			requestBody:         ordinaryRequest,
			upstreamContentType: "text/event-stream",
			upstreamBody:        hookDenialSSE,
			expectedStatus:      http.StatusForbidden,
			expectedErrorJSON:   `{"error":{"code":"inference_hook_denied","type":"invalid_request_error","message":"Hook rejected","param":"input"}}`,
		},
		{
			name:                "unary failed response without usage",
			requestPath:         "/v1/responses",
			requestBody:         ordinaryRequest,
			upstreamContentType: "application/json",
			upstreamBody: `{
			  "id": "resp_unary_denied",
			  "status": "failed",
			  "error": {
			    "code": "invalid_prompt",
			    "type": "invalid_request_error",
			    "message": "Request refused",
			    "param": "input",
			    "misalignment": {
			      "detail": "private review detail"
			    }
			  },
			  "output": []
			}`,
			expectedStatus:    http.StatusBadRequest,
			expectedErrorJSON: expectedPromptError,
		},
		{
			name:                "unary failed response with usage",
			requestPath:         "/v1/responses",
			requestBody:         ordinaryRequest,
			upstreamContentType: "application/json",
			upstreamBody: `{
			  "id": "resp_unary_denied",
			  "status": "failed",
			  "error": {
			    "code": "invalid_prompt",
			    "type": "invalid_request_error",
			    "message": "Request refused",
			    "param": "input",
			    "misalignment": {
			      "detail": "private review detail"
			    }
			  },
			  "output": [],
			  "usage": {
			    "input_tokens": 19,
			    "output_tokens": 31
			  }
			}`,
			expectedStatus:       http.StatusBadRequest,
			expectedErrorJSON:    expectedPromptError,
			expectedInputTokens:  19,
			expectedOutputTokens: 31,
		},
		{
			name:                "path-based compact failed JSON is not wrapped as completed",
			requestPath:         "/v1/responses/compact",
			requestBody:         `{"model":"gpt-5.4","input":[{"role":"user","content":"hello"}]}`,
			upstreamContentType: "application/json",
			upstreamBody: `{
			  "id": "resp_compact_denied",
			  "status": "failed",
			  "error": {
			    "code": "invalid_prompt",
			    "type": "invalid_request_error",
			    "message": "Request refused",
			    "param": "input",
			    "misalignment": {
			      "detail": "private review detail"
			    }
			  },
			  "output": [],
			  "usage": {
			    "input_tokens": 19,
			    "output_tokens": 31
			  }
			}`,
			expectedStatus:       http.StatusBadRequest,
			expectedErrorJSON:    expectedPromptError,
			expectedInputTokens:  19,
			expectedOutputTokens: 31,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					response := nativeHTTPJSONResponse(http.StatusOK, test.upstreamBody)
					response.Header.Set("Content-Type", test.upstreamContentType)
					return response
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := []byte(test.requestBody)
			ginContext, recorder := nativeHTTPContext(body)
			ginContext.Request.URL.Path = test.requestPath
			result, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.Equal(t, test.expectedStatus, recorder.Code)
			require.Contains(t, recorder.Result().Header.Get("Content-Type"), "application/json")
			decodeImagesRejectionJSON(t, recorder.Body.String())
			require.JSONEq(t, test.expectedErrorJSON, recorder.Body.String())
			require.NotContains(t, recorder.Body.String(), "private review detail")
			require.True(t, IsResponseCommitted(ginContext))
			if test.expectedInputTokens > 0 || test.expectedOutputTokens > 0 {
				require.NotNil(t, result, "observed usage must remain available to the handler")
			}
			if result != nil {
				require.Equal(t, test.expectedInputTokens, result.Usage.InputTokens)
				require.Equal(t, test.expectedOutputTokens, result.Usage.OutputTokens)
			}
		})
	}
}
