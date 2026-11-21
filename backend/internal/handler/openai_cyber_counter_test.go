//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type cyberCounterUpstream struct {
	service.HTTPUpstream
	endpoint *url.URL
}

func (u *cyberCounterUpstream) send(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.URL.Scheme, request.URL.Host = u.endpoint.Scheme, u.endpoint.Host
	return http.DefaultClient.Do(request)
}

func (u *cyberCounterUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.send(request)
}

func (u *cyberCounterUpstream) DoWithTLS(request *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.send(request)
}

type cyberCounterUsageLogs struct {
	service.UsageLogRepository
	written chan *service.UsageLog
}

func (r *cyberCounterUsageLogs) Create(_ context.Context, entry *service.UsageLog) (bool, error) {
	r.written <- entry
	return true, nil
}

func TestCyberUsageResetsOnlyActualRequestSourceCounter(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, mode string
		stream, upstreamSSE  bool
	}{
		{"legacy Responses HTTP", "/v1/responses", "off", false, false},
		{"device Responses HTTP", "/v1/responses", "device", false, false},
		{"device Responses SSE", "/v1/responses", "device", true, true},
		{"device Chat HTTP error", "/v1/chat/completions", "device", false, false},
		{"device Chat buffered", "/v1/chat/completions", "device", false, true},
		{"device Chat stream", "/v1/chat/completions", "device", true, true},
		{"device Messages buffered", "/v1/messages", "device", false, true},
		{"device Messages stream", "/v1/messages", "device", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { require.NoError(t, rdb.Close()) })
			counter := repository.NewOpenAI403CounterCache(rdb)
			scoped := counter.(service.OpenAIResult403CounterCache)
			account := service.Account{ID: 91, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"access_token": "synthetic-cyber-at", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"},
				Extra:       map[string]any{"codex_fingerprint_mode": tc.mode}}
			scope := service.OpenAIResultScope(&service.OpenAIResultSource{Selected: &account, Credential: &account})
			for attempt := 0; attempt < 2; attempt++ {
				_, err := counter.IncrementOpenAI403Count(ctx, account.ID, 180)
				require.NoError(t, err)
				if tc.mode == "device" {
					_, err = scoped.IncrementOpenAI403CountForScope(ctx, account.ID, scope, 180)
					require.NoError(t, err)
				}
			}
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				if _, err := io.Copy(io.Discard, request.Body); err != nil {
					t.Errorf("read upstream request: %v", err)
				}
				if authorization := request.Header.Get("Authorization"); authorization != "Bearer synthetic-cyber-at" {
					t.Errorf("upstream Authorization = %q", authorization)
				}
				body := `{"error":{"code":"cyber_policy","message":"synthetic cyber rejection"}}`
				w.Header().Set("Content-Type", "application/json")
				if tc.upstreamSSE {
					w.Header().Set("Content-Type", "text/event-stream")
					body = "event: response.failed\ndata: " + `{"type":"response.failed","response":{"id":"resp_cyber","status":"failed","output":[],"error":{"code":"cyber_policy","message":"synthetic cyber rejection"}}}` + "\n\n"
				} else {
					w.WriteHeader(http.StatusBadRequest)
				}
				if _, err := io.WriteString(w, body); err != nil {
					t.Errorf("write upstream response: %v", err)
				}
			}))
			t.Cleanup(upstream.Close)
			endpoint, err := url.Parse(upstream.URL)
			require.NoError(t, err)
			repo := &openAIImagesFailoverAccountRepo{accounts: []service.Account{account}}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Default.RateMultiplier = 1
			rateLimit := service.NewRateLimitService(repo, nil, cfg, nil, nil)
			rateLimit.SetOpenAI403CounterCache(counter)
			usageLogs := &cyberCounterUsageLogs{written: make(chan *service.UsageLog, 1)}
			gateway := service.NewOpenAIGatewayService(repo, usageLogs, nil, nil, nil, nil, nil, cfg, nil, nil,
				service.NewBillingService(cfg, nil), rateLimit, nil, &cyberCounterUpstream{endpoint: endpoint}, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			t.Cleanup(gateway.CloseOpenAIWSPool)
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			handler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			request, response := newOpenAIResponsesFailoverTestContext(t, ctx)
			apiKey, ok := middleware.GetAPIKeyFromContext(request)
			require.True(t, ok)
			apiKey.Group.AllowMessagesDispatch = true
			body := fmt.Sprintf(`{"model":"gpt-5.1","stream":%t,"messages":[{"role":"user","content":"hello"}],"max_tokens":8}`, tc.stream)
			if tc.endpoint == "/v1/responses" {
				body = fmt.Sprintf(`{"model":"gpt-5.1","stream":%t,"input":"hello"}`, tc.stream)
			}
			request.Request = httptest.NewRequest(http.MethodPost, tc.endpoint, strings.NewReader(body))
			request.Request.Header.Set("Content-Type", "application/json")
			request.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			service.SetOpenAIClientTransport(request, service.OpenAIClientTransportHTTP)
			switch tc.endpoint {
			case "/v1/responses":
				handler.Responses(request)
			case "/v1/chat/completions":
				handler.ChatCompletions(request)
			case "/v1/messages":
				handler.Messages(request)
			}
			require.EqualValues(t, 1, calls.Load(), response.Body.String())
			require.Contains(t, response.Body.String(), "synthetic cyber rejection")
			select {
			case entry := <-usageLogs.written:
				require.Equal(t, service.RequestTypeCyberBlocked, entry.RequestType)
			case <-time.After(3 * time.Second):
				t.Fatal("the handler did not finish its cyber usage write")
			}
			legacyCount, err := counter.IncrementOpenAI403Count(ctx, account.ID, 180)
			require.NoError(t, err)
			if tc.mode == "off" {
				require.EqualValues(t, 1, legacyCount)
				return
			}
			scopedCount, err := scoped.IncrementOpenAI403CountForScope(ctx, account.ID, scope, 180)
			require.NoError(t, err)
			require.EqualValues(t, 1, scopedCount, "cyber usage must reset the actual request owner's counter")
			require.EqualValues(t, 3, legacyCount, "cyber usage must preserve the unrelated legacy counter")
		})
	}
}
