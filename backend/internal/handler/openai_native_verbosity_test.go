//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeVerbosityFollowsHandlerChannelAccountModelChain(t *testing.T) {
	for _, tc := range []struct {
		name, inbound, public, channel, accountTarget string
		keep                                          bool
	}{
		{"unchanged", " gpt-5.2 ", "", "", "", true},
		{"channel switch", "public-alias", "", "gpt-5.2", "", false},
		{"account restores client", "gpt-5.2", "", "channel-model", "gpt-5.2", true},
		{"composite switch before handler", "gpt-5.2", "public-alias", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &queuedCiphertextUpstream{t: t, respond: func(int) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"resp_ok","usage":{"input_tokens":1,"output_tokens":1}}`))}
			}}
			gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, &config.Config{}, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
			t.Cleanup(gateway.CloseOpenAIWSPool)
			account := &service.Account{ID: 91, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "synthetic-at", "chatgpt_account_id": "workspace", "chatgpt_user_id": "owner"},
				Extra:       map[string]any{"codex_fingerprint_mode": "device"}}
			if tc.accountTarget != "" {
				account.Credentials["model_mapping"] = map[string]any{tc.channel: tc.accountTarget}
			}
			c, _ := newQueuedCiphertextContext(t, false)
			if tc.public != "" {
				c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{Matched: true, PublicModel: tc.public, UpstreamModel: tc.inbound, TargetPlatform: service.PlatformOpenAI}))
			}
			body := []byte(fmt.Sprintf(`{"model":%q,"stream":false,"text":{"verbosity":"high"},"input":[{"role":"user","content":"hello"}]}`, tc.inbound))
			setOpsRequestContext(c, tc.inbound, false)
			forwardBody := openAIModelMappedBody(body, tc.channel != "", tc.channel, gateway.ReplaceModelInBody)
			_, err := gateway.Forward(c.Request.Context(), c, account, forwardBody)
			require.NoError(t, err)
			require.Len(t, upstream.bodies, 1)
			require.Equal(t, "gpt-5.2", gjson.GetBytes(upstream.bodies[0], "model").String())
			require.Equal(t, tc.keep, gjson.GetBytes(upstream.bodies[0], "text.verbosity").Exists())
		})
	}
}
