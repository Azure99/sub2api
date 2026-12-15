//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestResponsesLiteKeepsCustomOutputIDsWithoutNativeDeviceScope(t *testing.T) {
	for _, scenario := range []struct {
		name string
		lite bool
	}{
		{
			name: "Lite preserves its independent custom-output allowance",
			lite: true,
		},
		{
			name: "ordinary compatibility removes the custom-output ID",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = "off"
			upstream := &httpUpstreamRecorder{
				resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(alphaSearchResponsesSSE("done"))),
				},
			}
			gateway := &OpenAIGatewayService{
				cfg:          &config.Config{},
				httpUpstream: upstream,
			}
			body := []byte(`{
			  "model": "gpt-5.4",
			  "stream": true,
			  "instructions": "test",
			  "input": [
			    {
			      "type": "custom_tool_call",
			      "id": "ctc_example",
			      "call_id": "call_example",
			      "name": "apply_patch",
			      "input": "patch"
			    },
			    {
			      "type": "custom_tool_call_output",
			      "id": "ctco_example",
			      "call_id": "call_example",
			      "output": "done"
			    }
			  ]
			}`)
			requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			requestContext.Request.Header.Set("User-Agent", "unlisted-app-server/0.177.4")
			if scenario.lite {
				requestContext.Request.Header.Set(responsesLiteHeader, "true")
			}
			require.False(t, PreserveOpenAINativeDeviceInput(requestContext, account))

			result, err := gateway.Forward(context.Background(), requestContext, account, body)

			require.NoError(t, err)
			require.NotNil(t, result)
			outputID := gjson.GetBytes(upstream.lastBody, `input.#(type=="custom_tool_call_output").id`)
			if scenario.lite {
				require.Equal(t, "ctco_example", outputID.String())
			} else {
				require.False(t, outputID.Exists())
			}
		})
	}
}

func TestSharedResponsesCompatibilityPreservesTheLiteCustomOutputAllowance(t *testing.T) {
	body := []byte(`{
	  "model": "gpt-5.4",
	  "input": [
	    {
	      "type": "custom_tool_call",
	      "id": "ctc_shared",
	      "call_id": "call_shared",
	      "name": "apply_patch",
	      "input": "patch"
	    },
	    {
	      "type": "custom_tool_call_output",
	      "id": "ctco_shared",
	      "call_id": "call_shared",
	      "output": "done"
	    }
	  ]
	}`)
	account := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
	}
	for _, scenario := range []struct {
		name string
		lite bool
	}{
		{
			name: "Lite shared compatibility",
			lite: true,
		},
		{
			name: "ordinary shared compatibility",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			normalized, _, err := normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, account, openAIResponsesCompatibilityOptions{
				ResponsesLite: scenario.lite,
			})
			require.NoError(t, err)
			output := gjson.GetBytes(normalized, `input.#(type=="custom_tool_call_output")`)
			require.Equal(t, "call_shared", output.Get("call_id").String())
			require.Equal(t, "done", output.Get("output").String())
			if scenario.lite {
				require.Equal(t, "ctco_shared", output.Get("id").String())
			} else {
				require.False(t, output.Get("id").Exists())
			}
		})
	}
}
