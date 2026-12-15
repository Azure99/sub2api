package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexModelsNativeResidencyReachesPinnedAndScheduledTransport(t *testing.T) {
	for _, discovery := range []string{"pinned", "scheduled"} {
		for _, scenario := range []struct {
			name          string
			accountType   string
			authMode      string
			deviceMode    string
			userAgent     string
			residency     string
			passthrough   bool
			expectedValue string
		}{
			{
				name:          "OAuth native device",
				accountType:   service.AccountTypeOAuth,
				deviceMode:    "device",
				userAgent:     "codex_cli_rs/0.177.4",
				residency:     "us",
				expectedValue: "us",
			},
			{
				name:          "PAT native device",
				accountType:   service.AccountTypeOAuth,
				authMode:      service.OpenAIAuthModePersonalAccessToken,
				deviceMode:    "device",
				userAgent:     "codex_cli_rs/0.177.4",
				residency:     "us",
				expectedValue: "us",
			},
			{
				name:        "missing residency",
				accountType: service.AccountTypeOAuth,
				deviceMode:  "device",
				userAgent:   "codex_cli_rs/0.177.4",
			},
			{
				name:        "unlisted client",
				accountType: service.AccountTypeOAuth,
				deviceMode:  "device",
				userAgent:   "other-client/1",
				residency:   "us",
			},
			{
				name:        "device mode off",
				accountType: service.AccountTypeOAuth,
				deviceMode:  "off",
				userAgent:   "codex_cli_rs/0.177.4",
				residency:   "us",
			},
			{
				name:        "passthrough",
				accountType: service.AccountTypeOAuth,
				deviceMode:  "device",
				userAgent:   "codex_cli_rs/0.177.4",
				residency:   "us",
				passthrough: true,
			},
			{
				name:        "API key upstream",
				accountType: service.AccountTypeAPIKey,
				deviceMode:  "device",
				userAgent:   "codex_cli_rs/0.177.4",
				residency:   "us",
			},
		} {
			t.Run(discovery+"/"+scenario.name, func(t *testing.T) {
				proxyServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					t.Error("the recorded transport must handle every catalog request")
					writer.WriteHeader(http.StatusBadGateway)
				}))
				t.Cleanup(proxyServer.Close)
				proxyURL, err := url.Parse(proxyServer.URL)
				require.NoError(t, err)
				proxyPort, err := strconv.Atoi(proxyURL.Port())
				require.NoError(t, err)
				const accountID = int64(1)
				const groupID = int64(42)
				proxyID := accountID
				account := service.Account{
					ID:          accountID,
					Platform:    service.PlatformOpenAI,
					Type:        scenario.accountType,
					Status:      service.StatusActive,
					Schedulable: true,
					Concurrency: 1,
					Credentials: map[string]any{
						"access_token":       "models-residency-token",
						"chatgpt_account_id": "models-residency-workspace",
						"auth_mode":          scenario.authMode,
						"api_key":            "models-api-key",
						"base_url":           "https://upstream.example/v1",
					},
					Extra: map[string]any{
						"codex_fingerprint_mode": scenario.deviceMode,
						"openai_passthrough":     scenario.passthrough,
					},
					ProxyID: &proxyID,
					Proxy: &service.Proxy{
						ID:       proxyID,
						Protocol: "http",
						Host:     proxyURL.Hostname(),
						Port:     proxyPort,
					},
				}
				upstream := &codexModelsPinnedHTTPUpstream{
					bodies: map[int64]string{accountID: `{"models":[{"slug":"gpt-5.6-sol"}]}`},
				}
				client, err := httpclient.GetClient(httpclient.Options{
					ProxyURL:              account.Proxy.URL(),
					Timeout:               15 * time.Second,
					ResponseHeaderTimeout: 10 * time.Second,
				})
				require.NoError(t, err)
				originalTransport := client.Transport
				client.Transport = codexModelsTestRoundTrip(func(request *http.Request) (*http.Response, error) {
					return upstream.Do(request, account.Proxy.URL(), account.ID, account.Concurrency)
				})
				t.Cleanup(func() { client.Transport = originalTransport })
				handler := newPinnedCodexTestHandler([]service.Account{account}, upstream, 1)
				group := &service.Group{
					ID:       groupID,
					Platform: service.PlatformOpenAI,
				}
				if discovery == "pinned" {
					group.CodexModelsManifestConfig = service.GroupCodexModelsManifestConfig{
						Enabled:    true,
						AccountIDs: []int64{accountID},
					}
				}
				recorder := httptest.NewRecorder()
				requestContext, _ := gin.CreateTestContext(recorder)
				requestContext.Request = httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.177.4", nil)
				requestContext.Request.Header.Set("User-Agent", scenario.userAgent)
				if scenario.residency != "" {
					requestContext.Request.Header.Set("x-openai-internal-codex-residency", scenario.residency)
				}
				requestContext.Request.Header.Set("x-openai-unlisted-debug-id", "must-not-forward")
				requestContext.Request.Header.Set("x-codex-inference-call-id", "responses-only-reference")
				requestContext.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
					GroupID: &group.ID,
					Group:   group,
				})

				handler.CodexModels(requestContext)

				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				requests := upstream.sentRequests()
				require.Len(t, requests, 1)
				sent := requests[0]
				require.Equal(t, http.MethodGet, sent.Method)
				require.Equal(t, "0.177.4", sent.URL.Query().Get("client_version"))
				require.Equal(t, scenario.expectedValue, sent.Header.Get("x-openai-internal-codex-residency"))
				require.Empty(t, sent.Header.Values("x-openai-unlisted-debug-id"))
				require.Empty(t, sent.Header.Values("x-codex-inference-call-id"))
				if scenario.accountType == service.AccountTypeOAuth {
					require.Equal(t, "Bearer models-residency-token", sent.Header.Get("Authorization"))
					require.Equal(t, "/backend-api/codex/models", sent.URL.Path)
				} else {
					require.Equal(t, "Bearer models-api-key", sent.Header.Get("Authorization"))
					require.Equal(t, "/v1/models", sent.URL.Path)
				}
			})
		}
	}
}
