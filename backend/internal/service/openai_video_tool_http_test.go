//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestForwardHTTPVideoToolContinuation(t *testing.T) {
	clients := []struct {
		name                     string
		userAgent                string
		replayEncryptedReasoning bool
	}{
		{
			name:                     "constructed Codex headers",
			userAgent:                "codex_vscode/0.177.4",
			replayEncryptedReasoning: true,
		},
		{
			name:      "ordinary HTTP headers",
			userAgent: "video-http-test",
		},
	}
	for _, client := range clients {
		t.Run(client.name, func(t *testing.T) {
			metadataCall := map[string]any{
				"type":      "video_metadata_call",
				"id":        "vmc_original",
				"call_id":   "call_metadata_original",
				"execution": "client",
				"video_id":  "clip",
			}
			readCall := map[string]any{
				"type":          "video_read_call",
				"id":            "vrc_original",
				"call_id":       "call_read_original",
				"execution":     "client",
				"video_id":      "clip",
				"status":        "completed",
				"start_seconds": 1,
				"end_seconds":   2,
				"modalities":    []any{"frames"},
				"frames": map[string]any{
					"fps": 1,
					"size": map[string]any{
						"width":  768,
						"height": 432,
					},
				},
				"compression": 0.05,
			}
			finalMessage := map[string]any{
				"type":   "message",
				"id":     "msg_video_answer",
				"role":   "assistant",
				"status": "completed",
				"content": []any{map[string]any{
					"type": "output_text",
					"text": "The player returns the ball.",
				}},
			}
			metadataOutput := []any{metadataCall}
			if client.replayEncryptedReasoning {
				metadataOutput = []any{
					map[string]any{
						"type":              "reasoning",
						"id":                "rs_video_metadata",
						"summary":           []any{},
						"encrypted_content": "synthetic-video-reasoning-cipher",
					},
					metadataCall,
				}
			}
			rounds := []struct {
				upstreamOutput []any
				clientOutput   map[string]any
			}{
				{
					upstreamOutput: metadataOutput,
					clientOutput: map[string]any{
						"type":      "video_metadata_call_output",
						"id":        "metadata_result_original",
						"call_id":   "call_metadata_original",
						"execution": "client",
						"output": map[string]any{
							"duration_seconds": 12,
							"width":            1920,
							"height":           1080,
							"source_fps":       30,
							"has_audio":        false,
						},
					},
				},
				{
					upstreamOutput: []any{readCall},
					clientOutput: map[string]any{
						"type":      "video_read_call_output",
						"id":        "read_result_original",
						"call_id":   "call_read_original",
						"execution": "client",
						"status":    "completed",
						"output": map[string]any{
							"frames": []any{map[string]any{
								"timestamp_seconds": 1,
								"image_url":         "data:image/png;base64,aW1hZ2U=",
							}},
						},
					},
				},
				{
					upstreamOutput: []any{finalMessage},
				},
			}
			history := []any{map[string]any{
				"type": "message",
				"id":   "msg_video_question",
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "input_text",
						"text": "What happens after the first bounce?",
					},
					map[string]any{
						"type":      "input_video_reference",
						"execution": "client",
						"video_id":  "clip",
					},
				},
			}}
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(requestNumber int) *http.Response {
					require.LessOrEqual(t, requestNumber, len(rounds), "video continuation must not add retries")
					output := rounds[requestNumber-1].upstreamOutput
					var events []string
					if requestNumber == 1 {
						// Exercise ordered raw-item rebuilding from an empty terminal output.
						for outputIndex, item := range output {
							event, err := json.Marshal(map[string]any{
								"type":         "response.output_item.done",
								"output_index": outputIndex,
								"item":         item,
							})
							require.NoError(t, err)
							events = append(events, string(event))
						}
						output = []any{}
					}
					terminal, err := json.Marshal(map[string]any{
						"type": "response.completed",
						"response": map[string]any{
							"id":     "resp_video",
							"status": "completed",
							"model":  "gpt-6.3-astra",
							"output": output,
							"usage": map[string]any{
								"input_tokens":  1,
								"output_tokens": 1,
							},
						},
					})
					require.NoError(t, err)
					events = append(events, string(terminal))
					return bufferedHostedItemsSSEResponse(bufferedItemsSSE(events...))
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			for roundNumber, round := range rounds {
				body, err := json.Marshal(map[string]any{
					"model":        "gpt-6.3-astra",
					"stream":       false,
					"store":        false,
					"include":      []any{"reasoning.encrypted_content"},
					"instructions": "Inspect the supplied video.",
					"tools": []any{map[string]any{
						"type":      "video_read",
						"execution": "client",
					}},
					"input": history,
				})
				require.NoError(t, err)
				requestContext, recorder := nativeHTTPContext(body)
				requestContext.Request.Header.Set("User-Agent", client.userAgent)

				_, err = gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)

				require.NoError(t, err)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Len(t, upstream.requests, roundNumber+1)
				outbound := upstream.requests[roundNumber].body
				expectedInput, err := json.Marshal(history)
				require.NoError(t, err)
				require.JSONEq(t, string(expectedInput), gjson.GetBytes(outbound, "input").Raw)
				require.True(t, gjson.GetBytes(outbound, "stream").Bool(), "OAuth requests a streaming upstream response")
				require.False(t, gjson.GetBytes(outbound, "store").Bool())
				require.Contains(t, gjson.GetBytes(outbound, "include").Raw, "reasoning.encrypted_content")
				var response struct {
					Output []any `json:"output"`
				}
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
				expectedOutput, err := json.Marshal(round.upstreamOutput)
				require.NoError(t, err)
				actualOutput, err := json.Marshal(response.Output)
				require.NoError(t, err)
				require.JSONEq(t, string(expectedOutput), string(actualOutput))
				history = append(history, response.Output...)
				if round.clientOutput != nil {
					history = append(history, round.clientOutput)
				}
			}
		})
	}
}

func TestForwardHTTPVideoItemIDsWithoutToolDeclaration(t *testing.T) {
	input := []any{
		map[string]any{
			"type":      "video_metadata_call",
			"id":        "metadata_item",
			"call_id":   "call_metadata",
			"video_id":  "clip",
			"execution": "client",
		},
		map[string]any{
			"type":      "video_metadata_call_output",
			"id":        "metadata_output_item",
			"call_id":   "call_metadata",
			"execution": "client",
			"output":    "metadata unavailable",
		},
		map[string]any{
			"type":      "video_read_call",
			"id":        "read_item",
			"call_id":   "call_read",
			"video_id":  "clip",
			"execution": "client",
		},
		map[string]any{
			"type":      "video_read_call_output",
			"id":        "read_output_item",
			"call_id":   "call_read",
			"execution": "client",
			"output":    "segment unavailable",
		},
	}
	upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
		return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_video_ids","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}}
	requestBody, err := json.Marshal(map[string]any{
		"model":        "gpt-6.3-astra",
		"stream":       false,
		"instructions": "Inspect video.",
		"input":        input,
	})
	require.NoError(t, err)
	requestContext, _ := nativeHTTPContext(requestBody)
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

	_, err = gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), requestBody)

	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	expected, err := json.Marshal(input)
	require.NoError(t, err)
	require.JSONEq(t, string(expected), gjson.GetBytes(upstream.requests[0].body, "input").Raw)
}

func TestForwardHTTPVideoItemReferences(t *testing.T) {
	clients := []struct {
		name      string
		userAgent string
	}{
		{name: "constructed Codex headers", userAgent: "codex_vscode/0.177.4"},
		{name: "ordinary HTTP headers", userAgent: "video-http-test"},
	}
	for _, client := range clients {
		t.Run(client.name, func(t *testing.T) {
			input := []any{
				map[string]any{
					"type":      "video_metadata_call",
					"id":        "vmc_separate_item",
					"call_id":   "call_collision",
					"video_id":  "clip",
					"execution": "client",
				},
				map[string]any{
					"type":      "function_call",
					"id":        "fc_ordinary",
					"call_id":   "call_collision",
					"name":      "ordinary",
					"arguments": "{}",
				},
				map[string]any{
					"type":      "video_read_call",
					"id":        "vrc_separate_item",
					"call_id":   "call_video_only",
					"video_id":  "clip",
					"execution": "client",
				},
				map[string]any{
					"type": "item_reference",
					"id":   "vmc_separate_item",
				},
				map[string]any{
					"type": "item_reference",
					"id":   "call_collision",
				},
				map[string]any{
					"type": "item_reference",
					"id":   "call_video_only",
				},
			}
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_video_refs","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
			}}
			body, err := json.Marshal(map[string]any{
				"model":        "gpt-6.3-astra",
				"stream":       false,
				"instructions": "Inspect video.",
				"input":        input,
			})
			require.NoError(t, err)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.Header.Set("User-Agent", client.userAgent)
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			_, err = gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			items := gjson.GetBytes(upstream.requests[0].body, "input").Array()
			require.Len(t, items, len(input))
			var metadataCall, readCall gjson.Result
			var itemTypes, referenceIDs []string
			for _, item := range items {
				itemType := item.Get("type").String()
				itemTypes = append(itemTypes, itemType)
				switch itemType {
				case "video_metadata_call":
					metadataCall = item
				case "video_read_call":
					readCall = item
				case "item_reference":
					referenceIDs = append(referenceIDs, item.Get("id").String())
				}
				if strings.HasPrefix(itemType, "video_") {
					require.False(t, item.Get("name").Exists())
				}
			}
			require.Equal(t, []string{
				"video_metadata_call", "function_call", "video_read_call",
				"item_reference", "item_reference", "item_reference",
			}, itemTypes)
			require.Equal(t, "vmc_separate_item", metadataCall.Get("id").String())
			require.Equal(t, "call_collision", metadataCall.Get("call_id").String())
			require.Equal(t, "vrc_separate_item", readCall.Get("id").String())
			require.Equal(t, "call_video_only", readCall.Get("call_id").String())
			require.Equal(t, []string{"vmc_separate_item", "call_collision", "call_video_only"}, referenceIDs)
		})
	}
}

func TestForwardHTTPVideoCallsDoNotAuthorizeOrphanFunctionOutputs(t *testing.T) {
	clients := []struct {
		name      string
		userAgent string
	}{
		{name: "constructed Codex headers", userAgent: "codex_vscode/0.177.4"},
		{name: "ordinary HTTP headers", userAgent: "video-http-test"},
	}
	for _, client := range clients {
		t.Run(client.name, func(t *testing.T) {
			videoCall := map[string]any{
				"type":      "video_read_call",
				"id":        "vrc_only",
				"call_id":   "call_video_only",
				"video_id":  "clip",
				"execution": "client",
			}
			input := []any{
				videoCall,
				map[string]any{
					"type":    "function_call_output",
					"call_id": "call_video_only",
					"output":  "unrelated same-ID function result",
				},
				map[string]any{
					"type":    "function_call_output",
					"call_id": "call_other",
					"output":  "unrelated other-ID function result",
				},
			}
			upstream := &nativeHTTPRecordingUpstream{t: t, reply: func(int) *http.Response {
				return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_video_orphans","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
			}}
			body, err := json.Marshal(map[string]any{
				"model":        "gpt-6.3-astra",
				"stream":       false,
				"instructions": "Inspect video.",
				"input":        input,
			})
			require.NoError(t, err)
			requestContext, _ := nativeHTTPContext(body)
			requestContext.Request.Header.Set("User-Agent", client.userAgent)
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			_, err = gateway.Forward(context.Background(), requestContext, openAITokenSourceAccount(), body)

			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			items := gjson.GetBytes(upstream.requests[0].body, "input").Array()
			require.Len(t, items, 1, "neither orphan function result can borrow a video's call ID")
			expected, err := json.Marshal(videoCall)
			require.NoError(t, err)
			require.JSONEq(t, string(expected), items[0].Raw)
		})
	}

	videoAndOrphan := []byte(`{
	  "input": [
	    {
	      "type": "video_read_call",
	      "id": "vrc_only",
	      "call_id": "call_video_only",
	      "video_id": "clip",
	      "execution": "client"
	    },
	    {
	      "type": "function_call_output",
	      "call_id": "call_video_only",
	      "output": "unrelated function result"
	    },
	    {
	      "type": "function_call_output",
	      "call_id": "call_other",
	      "output": "another unrelated result"
	    }
	  ]
	}`)
	for _, validation := range []FunctionCallOutputValidation{
		ValidateFunctionCallOutputContextBytes(videoAndOrphan),
		ValidateNativeFunctionCallOutputContextBytes(videoAndOrphan),
	} {
		require.True(t, validation.HasFunctionCallOutput)
		require.False(t, validation.HasToolCallContext, "video calls cannot satisfy function-output prevalidation")
		require.False(t, validation.HasItemReferenceForAllCallIDs)
	}
}
