//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createManagementQuotaAccount(t *testing.T, repository *accountRepository) *service.Account {
	t.Helper()
	account := &service.Account{
		Name:        "management-quota",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "local-management-access",
			"refresh_token":      "local-management-refresh",
			"chatgpt_account_id": "local-management-workspace",
			"chatgpt_user_id":    "local-management-owner",
			"expires_at":         time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
		Extra: map[string]any{
			"codex_fingerprint_mode": "device",
			"privacy_mode":           service.PrivacyModeTrainingOff,
		},
	}
	require.NoError(t, repository.Create(context.Background(), account))
	t.Cleanup(func() {
		_, err := repository.client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	return account
}

type accountHTTPTestUpstream struct {
	roundTrip func(*http.Request) (*http.Response, error)
}

func (upstream *accountHTTPTestUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return upstream.roundTrip(request)
}

func (upstream *accountHTTPTestUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func managementQuotaLocalUpstream(t *testing.T, server *httptest.Server) *accountHTTPTestUpstream {
	t.Helper()
	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	return &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
		localRequest := request.Clone(request.Context())
		localRequest.URL.Scheme = endpoint.Scheme
		localRequest.URL.Host = endpoint.Host
		return server.Client().Do(localRequest)
	}}
}

func newManagementQuotaService(repository *accountRepository, upstream service.HTTPUpstream) *service.OpenAIQuotaService {
	return service.NewOpenAIQuotaService(
		repository,
		nil,
		service.NewOpenAITokenProvider(repository, nil, nil),
		NewOpenAIPrivacyClientFactory(upstream),
		nil,
	)
}

func TestOpenAIManagementTestsKeepSparkQuotaDimension(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		mode       string
		model      string
		status     int
		testParent bool
	}{
		{name: "ordinary default model success", status: http.StatusOK},
		{name: "ordinary spark model global limit", model: "gpt-5.3-codex-spark", status: http.StatusTooManyRequests},
		{name: "compact spark model success", mode: service.AccountTestModeCompact, model: "gpt-5.3-codex-spark", status: http.StatusOK},
		{name: "compact default model global limit", mode: service.AccountTestModeCompact, status: http.StatusTooManyRequests},
		{name: "ordinary authentication error remains visible", status: http.StatusUnauthorized},
		{name: "parent ordinary success updates global quota", status: http.StatusOK, testParent: true},
		{name: "parent compact global limit updates state", mode: service.AccountTestModeCompact, status: http.StatusTooManyRequests, testParent: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			parent := createManagementQuotaAccount(t, repository)
			admin := newAdminAccountWriteTestService(repository, repository.client)
			shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := repository.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(ctx)
				require.NoError(t, err)
			})
			require.NoError(t, repository.UpdateExtra(ctx, shadow.ID, map[string]any{"codex_fingerprint_mode": "device"}))
			models := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				assert.Equal(t, "Bearer local-management-access", request.Header.Get("Authorization"))
				switch request.URL.Path {
				case "/backend-api/wham/usage":
					writer.Header().Set("Content-Type", "application/json")
					_, _ = writer.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":96,"limit_window_seconds":18000,"reset_after_seconds":900}},"additional_rate_limits":[{"metered_feature":"codex_bengalfox","rate_limit":{"primary_window":{"used_percent":7,"limit_window_seconds":18000,"reset_after_seconds":1200}}}]}`))
				case "/backend-api/wham/rate-limit-reset-credits":
					writer.Header().Set("Content-Type", "application/json")
					_, _ = writer.Write([]byte(`{"available_count":0,"credits":[]}`))
				case "/backend-api/codex/responses":
					assert.Equal(t, http.MethodPost, request.Method)
					var bodyReader io.Reader = request.Body
					if request.Header.Get("Content-Encoding") == "zstd" {
						decoder, decodeErr := zstd.NewReader(request.Body)
						if !assert.NoError(t, decodeErr) {
							writer.WriteHeader(http.StatusInternalServerError)
							return
						}
						defer decoder.Close()
						bodyReader = decoder
					}
					var payload struct {
						Model string `json:"model"`
					}
					assert.NoError(t, json.NewDecoder(bodyReader).Decode(&payload))
					models <- payload.Model
					writer.Header().Set("X-Codex-Primary-Used-Percent", "100")
					writer.Header().Set("X-Codex-Primary-Window-Minutes", "300")
					writer.Header().Set("X-Codex-Primary-Reset-After-Seconds", "900")
					writer.Header().Set("Content-Type", "text/event-stream")
					writer.WriteHeader(scenario.status)
					switch scenario.status {
					case http.StatusOK:
						if scenario.mode == service.AccountTestModeCompact {
							_, _ = writer.Write([]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"compaction\",\"id\":\"cmp_local\",\"encrypted_content\":\"local\"}}\n\n"))
						}
						_, _ = writer.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n"))
					case http.StatusTooManyRequests:
						_, _ = writer.Write([]byte(`{"error":{"type":"usage_limit_reached","message":"global quota exhausted","plan_type":"plus"}}`))
					case http.StatusUnauthorized:
						_, _ = writer.Write([]byte(`{"error":{"message":"local authentication rejected"}}`))
					}
				default:
					t.Errorf("unexpected local request: %s %s", request.Method, request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			upstream := managementQuotaLocalUpstream(t, server)
			quota := newManagementQuotaService(repository, upstream)
			usageService := service.NewAccountUsageService(repository, nil, nil, nil, nil, nil, nil, quota, nil, nil, nil)
			usage, err := usageService.GetUsage(ctx, shadow.ID, true)
			require.NoError(t, err)
			require.Equal(t, "active", usage.Source)
			require.Eventually(t, func() bool {
				stored, readErr := repository.GetByID(ctx, shadow.ID)
				return readErr == nil && stored.Extra["codex_5h_used_percent"] == float64(7)
			}, 5*time.Second, 10*time.Millisecond)

			selectedID := shadow.ID
			if scenario.testParent {
				selectedID = parent.ID
			}
			require.NoError(t, repository.SetError(ctx, selectedID, "existing account error"))
			before, err := repository.GetByID(ctx, selectedID)
			require.NoError(t, err)
			parentBefore, err := repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			tests := service.NewAccountTestService(repository, nil, nil, nil, nil, upstream, &config.Config{}, nil)
			rateLimits := service.NewRateLimitService(repository, nil, &config.Config{}, nil, nil)
			handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, rateLimits, nil, tests, nil, nil, nil, nil, nil)
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.POST("/accounts/:id/test", handler.Test)
			var body bytes.Buffer
			require.NoError(t, json.NewEncoder(&body).Encode(map[string]string{"mode": scenario.mode, "model_id": scenario.model}))
			request := httptest.NewRequest(http.MethodPost, "/accounts/"+strconv.FormatInt(selectedID, 10)+"/test", &body)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			if scenario.status == http.StatusOK {
				assert.Contains(t, response.Body.String(), `"success":true`)
			} else {
				assert.Contains(t, response.Body.String(), "API returned "+strconv.Itoa(scenario.status))
			}
			expectedModel := scenario.model
			if expectedModel == "" {
				expectedModel = openai.DefaultTestModel
			}
			assert.Equal(t, expectedModel, <-models)
			stored, err := repository.GetByID(ctx, selectedID)
			require.NoError(t, err)
			if scenario.testParent {
				assert.EqualValues(t, 100, stored.Extra["codex_5h_used_percent"])
			} else {
				for key, value := range before.Extra {
					if strings.HasPrefix(key, "codex_") {
						assert.Equal(t, value, stored.Extra[key], key)
					}
				}
				parentAfter, readErr := repository.GetByID(ctx, parent.ID)
				require.NoError(t, readErr)
				assert.Equal(t, parentBefore.Extra, parentAfter.Extra)
				assert.Equal(t, parentBefore.Status, parentAfter.Status)
				assert.Equal(t, parentBefore.RateLimitResetAt, parentAfter.RateLimitResetAt)
			}
			switch scenario.status {
			case http.StatusOK:
				assert.Equal(t, service.StatusActive, stored.Status, "successful management tests retain their recovery behavior")
				assert.Empty(t, stored.ErrorMessage)
			case http.StatusTooManyRequests:
				if scenario.testParent {
					assert.NotNil(t, stored.RateLimitResetAt)
					assert.Equal(t, service.StatusActive, stored.Status)
				} else {
					assert.Equal(t, before.RateLimitResetAt, stored.RateLimitResetAt)
					assert.Equal(t, before.Status, stored.Status)
					assert.Equal(t, before.ErrorMessage, stored.ErrorMessage)
				}
			case http.StatusUnauthorized:
				assert.Equal(t, service.StatusError, stored.Status)
				assert.Contains(t, stored.ErrorMessage, "Authentication failed (401)")
			}
			if scenario.mode == service.AccountTestModeCompact {
				assert.EqualValues(t, scenario.status, stored.Extra["openai_compact_last_status"])
				if scenario.status == http.StatusOK {
					assert.Equal(t, true, stored.Extra["openai_compact_supported"])
				}
			}
			t.Logf("model=%s mode=%s status=%d selected=%d quota=%v row_status=%s reset=%v", expectedModel, scenario.mode, scenario.status, selectedID, stored.Extra["codex_5h_used_percent"], stored.Status, stored.RateLimitResetAt)
		})
	}
}

func TestOpenAIManagementRefreshKeepsNewestCreditsObservation(t *testing.T) {
	ctx := context.Background()
	repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createManagementQuotaAccount(t, repository)
	firstDetailsStarted := make(chan struct{})
	releaseFirstDetails := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirstDetails) }) }
	defer release()
	var usageRequests atomic.Int32
	var detailRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, http.MethodGet, request.Method)
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/backend-api/wham/usage":
			switch usageRequests.Add(1) {
			case 1:
				_, _ = writer.Write([]byte(`{"credits":{"has_credits":true,"balance":"11.25"}}`))
			case 2:
				_, _ = writer.Write([]byte(`{"credits":{"has_credits":true,"balance":"22.50"}}`))
			default:
				_, _ = writer.Write([]byte(`{}`))
			}
		case "/backend-api/wham/rate-limit-reset-credits":
			if detailRequests.Add(1) == 1 {
				close(firstDetailsStarted)
				select {
				case <-releaseFirstDetails:
				case <-request.Context().Done():
					return
				}
				_, _ = writer.Write([]byte(`{"available_count":1,"credits":[{"expires_at":"2030-01-01T00:00:00Z"}]}`))
				return
			}
			_, _ = writer.Write([]byte(`{"available_count":0,"credits":[]}`))
		default:
			t.Errorf("unexpected local request: %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		release()
		server.Close()
	}()
	quota := newManagementQuotaService(repository, managementQuotaLocalUpstream(t, server))
	handler := adminhandler.NewOpenAIOAuthHandler(nil, nil, quota, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/openai/accounts/:id/quota/refresh", handler.RefreshQuota)
	refresh := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/openai/accounts/"+strconv.FormatInt(account.ID, 10)+"/quota/refresh", nil)
		router.ServeHTTP(response, request)
		return response
	}
	firstCompleted := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstCompleted <- refresh() }()
	select {
	case <-firstDetailsStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first usage query did not reach its detail request")
	}
	// The existing balance timestamp has second precision. Cross the boundary
	// after the first main response has already been decoded and timestamped.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	secondResponse := refresh()
	require.Equal(t, http.StatusOK, secondResponse.Code, secondResponse.Body.String())
	var second struct {
		Data service.OpenAIQuotaUsage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(secondResponse.Body.Bytes(), &second))
	require.NotNil(t, second.Data.Credits)
	require.Equal(t, "22.50", *second.Data.Credits.Balance)
	release()
	var firstResponse *httptest.ResponseRecorder
	select {
	case firstResponse = <-firstCompleted:
	case <-time.After(5 * time.Second):
		t.Fatal("first refresh did not finish after releasing its details")
	}
	require.Equal(t, http.StatusOK, firstResponse.Code, firstResponse.Body.String())
	var first struct {
		Data service.OpenAIQuotaUsage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(firstResponse.Body.Bytes(), &first))
	require.Less(t, first.Data.FetchedAt, second.Data.FetchedAt)
	stored, err := repository.GetByID(ctx, account.ID)
	require.NoError(t, err)
	snapshot := stored.Extra["codex_credits_snapshot"].(map[string]any)
	assert.EqualValues(t, second.Data.FetchedAt, snapshot["fetched_at"])
	assert.Equal(t, "22.50", snapshot["credits"].(map[string]any)["balance"])
	assert.EqualValues(t, 1, stored.Extra["codex_reset_credit_snapshot"].(map[string]any)["available_count"], "detail snapshots keep their existing independent write behavior")
	t.Logf("first_fetched_at=%d second_fetched_at=%d committed_snapshot=%v", first.Data.FetchedAt, second.Data.FetchedAt, snapshot)

	unknownResponse := refresh()
	require.Equal(t, http.StatusOK, unknownResponse.Code, unknownResponse.Body.String())
	stored, err = repository.GetByID(ctx, account.ID)
	require.NoError(t, err)
	snapshot = stored.Extra["codex_credits_snapshot"].(map[string]any)
	assert.Nil(t, snapshot["credits"], "a successful observation with missing credits remains unknown")
}
