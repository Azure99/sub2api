//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestForwardResponsesFailedRuleAfterHeartbeat(t *testing.T) {
	for _, test := range []struct {
		name               string
		heartbeatCommitted bool
	}{
		{name: "before heartbeat"},
		{name: "after heartbeat", heartbeatCommitted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
			ginContext, recorder := nativeHTTPContext(body)
			bindCompatRejectionDisplayRule(ginContext)
			const heartbeat = ": queued\n\n"
			upstream := &nativeHTTPRecordingUpstream{
				t: t,
				reply: func(int) *http.Response {
					if test.heartbeatCommitted {
						ginContext.Header("Content-Type", "text/event-stream")
						written, err := io.WriteString(ginContext.Writer, heartbeat)
						require.NoError(t, err)
						recordOpenAIStreamKeepaliveBytes(ginContext, written)
						ginContext.Writer.Flush()
					}
					return nativeHTTPSSEReply("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"invalid_prompt\",\"type\":\"invalid_request_error\",\"status_code\":422,\"message\":\"Request rejected\",\"misalignment\":{\"detail\":\"private review detail\"}}}}\n\n")
				},
			}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			_, err := gateway.Forward(context.Background(), ginContext, openAITokenSourceAccount(), body)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.True(t, IsResponseCommitted(ginContext))
			var errorPayload string
			if test.heartbeatCommitted {
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
				require.True(t, strings.HasPrefix(recorder.Body.String(), heartbeat))
				dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
				require.Len(t, dispatches, 1)
				require.Equal(t, "response.failed", dispatches[0].eventName)
				terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
				require.Equal(t, "response.failed", terminal.Get("type").String())
				require.Equal(t, "failed", terminal.Get("response.status").String())
				errorPayload = terminal.Get("response.error").Raw
				streamError, recorded := GetOpsStreamError(ginContext)
				require.True(t, recorded)
				require.Equal(t, http.StatusServiceUnavailable, streamError.IntendedStatus)
			} else {
				require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				require.Contains(t, recorder.Result().Header.Get("Content-Type"), "application/json")
				response := decodeImagesRejectionJSON(t, recorder.Body.String())
				errorPayload = response.Get("error").Raw
			}
			clientError := decodeImagesRejectionJSON(t, errorPayload)
			require.Equal(t, "upstream_error", clientError.Get("type").String())
			require.Equal(t, "The administrator declined this request", clientError.Get("message").String())
			if test.heartbeatCommitted {
				require.Equal(t, "upstream_error", clientError.Get("code").String())
			} else {
				require.False(t, clientError.Get("code").Exists())
			}
			require.NotContains(t, recorder.Body.String(), "private review detail")
			require.True(t, ginContext.GetBool(OpsSkipPassthroughKey))
			upstreamStatus, recorded := ginContext.Get(OpsUpstreamStatusCodeKey)
			require.True(t, recorded)
			require.Equal(t, http.StatusOK, upstreamStatus)
			rawEvents, exists := ginContext.Get(OpsUpstreamErrorsKey)
			require.True(t, exists)
			events, valid := rawEvents.([]*OpsUpstreamErrorEvent)
			require.True(t, valid)
			require.Len(t, events, 1)
		})
	}
}
