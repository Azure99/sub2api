//go:build integration

package repository

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type authentication403Upstream struct {
	service.HTTPUpstream
	t               *testing.T
	repo            *accountRepository
	credentialID    int64
	rotate          bool
	stream          bool
	credentialError bool
}

func (u *authentication403Upstream) DoWithTLS(request *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	require.Equal(u.t, "Bearer access-A", request.Header.Get("Authorization"))
	if request.Body != nil {
		_, err := io.Copy(io.Discard, request.Body)
		require.NoError(u.t, err)
		require.NoError(u.t, request.Body.Close())
	}
	if u.rotate {
		current, err := u.repo.GetByID(request.Context(), u.credentialID)
		require.NoError(u.t, err)
		current.Credentials["access_token"] = "access-B"
		current.Credentials["refresh_token"] = "refresh-B"
		require.NoError(u.t, u.repo.UpdateCredentials(request.Context(), current.ID, current.Credentials))
	}
	payload := `{"error":{"type":"authentication_error","code":"invalid_api_key","status_code":403,"message":"credential rejected"}}`
	if !u.credentialError {
		payload = `{"error":{"type":"permission_error","code":"forbidden","status_code":403,"message":"account quota forbidden"}}`
	}
	if u.stream {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("event: error\ndata: " + payload + "\n\n"))}, nil
	}
	return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}, nil
}

func TestOpenAIAuthentication403UsesActualBearer(t *testing.T) {
	for _, tc := range []struct {
		name, entry                             string
		stream, shadow, rotate, credentialError bool
		ruleScope                               string
	}{
		{"responses_http_rotated_auth", "responses", false, false, true, true, ""},
		{"responses_sse_rotated_auth", "responses", true, false, true, true, ""},
		{"chat_sse_rotated_auth", "chat", true, false, true, true, ""},
		{"messages_sse_rotated_auth", "messages", true, false, true, true, ""},
		{"shadow_responses_sse_rotated_auth", "responses", true, true, true, true, ""},
		{"responses_http_rotated_auth_account_rule", "responses", false, false, true, true, "account"},
		{"responses_http_rotated_auth_model_rule", "responses", false, false, true, true, "model"},
		{"input_tokens_http_rotated_auth", "input_tokens", false, false, true, true, ""},
		{"responses_http_same_auth", "responses", false, false, false, true, ""},
		{"responses_http_same_auth_account_rule", "responses", false, false, false, true, "account"},
		{"responses_http_same_auth_model_rule", "responses", false, false, false, true, "model"},
		{"responses_http_rotated_nonauth", "responses", false, false, true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo, parent := newOpenAIResultTestAccount(t)
			if tc.ruleScope != "" {
				parent.Credentials["temp_unschedulable_enabled"] = true
				parent.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
					"error_code": float64(403), "keywords": []any{"credential rejected"},
					"duration_minutes": float64(10), "scope": tc.ruleScope,
				}}
				require.NoError(t, repo.UpdateCredentials(ctx, parent.ID, parent.Credentials))
			}
			selected := parent
			if tc.shadow {
				selected = &service.Account{Name: "authentication-403-shadow", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Status: service.StatusActive, Schedulable: true, ParentAccountID: &parent.ID, QuotaDimension: service.QuotaDimensionSpark,
					Credentials: map[string]any{}, Extra: map[string]any{"codex_fingerprint_mode": "device"}}
				require.NoError(t, repo.Create(ctx, selected))
				t.Cleanup(func() {
					_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id=$1", selected.ID)
					require.NoError(t, err)
					_, err = integrationDB.ExecContext(context.Background(), "DELETE FROM accounts WHERE id=$1", selected.ID)
					require.NoError(t, err)
				})
			}
			cfg := &config.Config{}
			rate := service.NewRateLimitService(repo, nil, cfg, nil, nil)
			counter := NewOpenAI403CounterCache(testRedis(t))
			rate.SetOpenAI403CounterCache(counter)
			upstream := &authentication403Upstream{t: t, repo: repo, credentialID: parent.ID, rotate: tc.rotate, stream: tc.stream, credentialError: tc.credentialError}
			gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, rate, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
			t.Cleanup(gateway.CloseOpenAIWSPool)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
			var requestErr error
			switch tc.entry {
			case "input_tokens":
				requestErr = gateway.ForwardResponsesInputTokens(ctx, c, selected, []byte(`{"model":"gpt-6-sol","input":"hello"}`))
			case "chat":
				_, requestErr = gateway.ForwardAsChatCompletions(ctx, c, selected, []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":%t,"messages":[{"role":"user","content":"hello"}]}`, tc.stream)), "", "")
			case "messages":
				_, requestErr = gateway.ForwardAsAnthropic(ctx, c, selected, []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":%t,"max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`, tc.stream)), "", "")
			default:
				_, requestErr = gateway.Forward(ctx, c, selected, []byte(fmt.Sprintf(`{"model":"gpt-6-sol","stream":%t,"input":"hello"}`, tc.stream)))
			}
			require.Error(t, requestErr)
			current, err := repo.GetByID(ctx, selected.ID)
			require.NoError(t, err)
			credential, err := repo.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			source := &service.OpenAIResultSource{Selected: selected, Credential: parent}
			scope := service.OpenAIResultScope(source)
			count, err := counter.(service.OpenAIResult403CounterCache).IncrementOpenAI403CountForScope(ctx, selected.ID, scope, 180)
			require.NoError(t, err)
			expectedOwnerCount := int64(0)
			if !tc.credentialError && tc.ruleScope == "" {
				expectedOwnerCount = 1
			}
			require.Equal(t, expectedOwnerCount, count-1, "authentication effects must not count against the stable owner namespace")
			authenticationSource := *source
			authenticationSource.RequireCurrentAccessToken = true
			authenticationCount, err := counter.(service.OpenAIResult403CounterCache).IncrementOpenAI403CountForScope(ctx, selected.ID, service.OpenAIResultScope(&authenticationSource), 180)
			require.NoError(t, err)
			expectedAuthenticationCount := int64(0)
			if tc.credentialError && tc.ruleScope == "" {
				expectedAuthenticationCount = 1
			}
			require.Equal(t, expectedAuthenticationCount, authenticationCount-1, "the 403 counter must use the selected row and actual bearer")
			gotPenalty := current.TempUnschedulableUntil != nil || current.Status == service.StatusError || current.Extra["model_rate_limits"] != nil
			t.Logf("entry=%s stream=%t shadow=%t rotate=%t auth=%t actual_AT=%s selected_status=%s selected_penalty=%t parent_penalty=%t source_counter_before_probe=%d err=%v", tc.entry, tc.stream, tc.shadow, tc.rotate, tc.credentialError, credential.GetOpenAIAccessToken(), current.Status, gotPenalty, credential.TempUnschedulableUntil != nil, count-1, requestErr)
			if tc.credentialError && tc.rotate {
				require.False(t, gotPenalty, "an explicit authentication failure for access-A must not penalize access-B")
			} else {
				require.True(t, gotPenalty, "same bearer auth and rotated owner facts must retain their established penalties")
			}
			if !tc.rotate && tc.credentialError && tc.ruleScope == "" {
				recovered, err := rate.RecoverAccountAfterSuccessfulTestForSource(ctx, selected.ID, source, service.AccountRecoveryOptions{})
				require.NoError(t, err)
				require.True(t, recovered.Matched)
				require.True(t, recovered.ClearedRateLimit)
				for _, counterSource := range []*service.OpenAIResultSource{source, &authenticationSource} {
					afterReset, err := counter.(service.OpenAIResult403CounterCache).IncrementOpenAI403CountForScope(ctx, selected.ID, service.OpenAIResultScope(counterSource), 180)
					require.NoError(t, err)
					require.EqualValues(t, 1, afterReset, "successful recovery must reset both owner and bearer-specific 403 counts")
				}
			}
		})
	}
}
