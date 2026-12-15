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

type codexModelsTestRoundTrip func(*http.Request) (*http.Response, error)

func (roundTrip codexModelsTestRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestCodexModelsFreshEmptyManifestKeepsItsFetchedCredentialMode(t *testing.T) {
	for _, testCase := range []struct {
		name              string
		fetchedMode       string
		currentMode       string
		wantLocalFallback bool
	}{
		{
			name:        "device manifest after configuration changes to off",
			fetchedMode: "device",
			currentMode: "off",
		},
		{
			name:              "off manifest after configuration changes to device",
			fetchedMode:       "off",
			currentMode:       "device",
			wantLocalFallback: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			// This test stays serial and replaces only its unique proxy client.
			proxyServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				t.Error("the synthetic transport must handle every upstream request")
				writer.WriteHeader(http.StatusBadGateway)
			}))
			t.Cleanup(proxyServer.Close)
			proxyAddress, err := url.Parse(proxyServer.URL)
			require.NoError(t, err)
			proxyPort, err := strconv.Atoi(proxyAddress.Port())
			require.NoError(t, err)
			const accountID = int64(1)
			const groupID = int64(42)
			proxyID := accountID
			account := service.Account{
				ID:          accountID,
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Status:      service.StatusActive,
				Schedulable: true,
				Concurrency: 1,
				Credentials: map[string]any{
					"access_token":       "models-mode-access-token",
					"chatgpt_account_id": "models-mode-workspace",
				},
				Extra: map[string]any{
					"codex_fingerprint_mode": testCase.fetchedMode,
				},
				ProxyID: &proxyID,
				Proxy: &service.Proxy{
					ID:       proxyID,
					Protocol: "http",
					Host:     proxyAddress.Hostname(),
					Port:     proxyPort,
				},
			}
			upstream := &codexModelsPinnedHTTPUpstream{
				bodies: map[int64]string{
					accountID: `{"models":[]}`,
				},
			}
			client, err := httpclient.GetClient(httpclient.Options{
				ProxyURL:              account.Proxy.URL(),
				Timeout:               15 * time.Second,
				ResponseHeaderTimeout: 10 * time.Second,
			})
			require.NoError(t, err)
			originalTransport := client.Transport
			client.Transport = codexModelsTestRoundTrip(func(request *http.Request) (*http.Response, error) {
				require.Equal(t, "0.177.4", request.URL.Query().Get("client_version"))
				return upstream.Do(request, account.Proxy.URL(), account.ID, account.Concurrency)
			})
			t.Cleanup(func() { client.Transport = originalTransport })
			handler := newPinnedCodexTestHandler([]service.Account{account}, upstream, 1)
			group := &service.Group{
				ID:       groupID,
				Platform: service.PlatformOpenAI,
			}
			for _, mode := range []string{testCase.fetchedMode, testCase.currentMode} {
				account.Extra["codex_fingerprint_mode"] = mode
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.177.4", nil)
				c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
					GroupID: &group.ID,
					Group:   group,
				})

				handler.CodexModels(c)

				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, []int64{accountID}, upstream.accountIDs(), "both requests must use the one fetched manifest")
				if testCase.wantLocalFallback {
					require.NotEmpty(t, codexHandlerManifestSlugs(t, recorder))
				} else {
					require.Empty(t, codexHandlerManifestSlugs(t, recorder))
				}
			}
		})
	}
}

func TestCodexModelsFallsBackToLocalManifestWhenUpstreamCannotServeModels(t *testing.T) {
	cases := []struct {
		name        string
		firstStatus int
		firstBody   string
	}{
		{name: "upstream 5xx", firstStatus: http.StatusServiceUnavailable},
		{name: "empty manifest", firstStatus: http.StatusOK, firstBody: `{"models":[]}`},
		{name: "non JSON body", firstStatus: http.StatusOK, firstBody: `not-json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, upstream, groupID := newCodexModelsFailoverTestHandlerWithAccountCount(tc.firstStatus, 1, 3)
			upstream.firstBody = tc.firstBody

			recorder := performCodexModelsRequest(t, handler, groupID)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.NotEmpty(t, recorder.Header().Get("ETag"))
			slugs := codexHandlerManifestSlugs(t, recorder)
			require.Contains(t, slugs, "gpt-5.6-sol")
			require.NotContains(t, slugs, "gpt-image-2")
		})
	}
}

func TestCodexModelsFallsBackToLocalManifestAfterAllCandidatesFail(t *testing.T) {
	handler, upstream, groupID := newCodexModelsFailoverTestHandler(http.StatusServiceUnavailable)
	upstream.statuses = map[int64]int{
		1: http.StatusServiceUnavailable,
		2: http.StatusServiceUnavailable,
	}

	recorder := performCodexModelsRequest(t, handler, groupID)

	require.Equal(t, []int64{1, 2}, upstream.calls())
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, codexHandlerManifestSlugs(t, recorder), "gpt-5.6-sol")
}

func TestCodexModelsFallbackPrefersGroupModelsListConfig(t *testing.T) {
	handler, upstream, groupID := newCodexModelsFailoverTestHandler(http.StatusServiceUnavailable)
	upstream.statuses = map[int64]int{
		1: http.StatusServiceUnavailable,
		2: http.StatusServiceUnavailable,
	}
	group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI}
	group.ModelAllowlist = service.GroupModelAllowlist{
		Enabled: true,
		Models:  []string{"gpt-5.6-luna", "gpt-6.2-sol"},
	}

	recorder := performCodexModelsRequestForGroup(t, handler, group, "")

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.ElementsMatch(t, []string{"gpt-5.6-luna", "gpt-6.2-sol"}, codexHandlerManifestSlugs(t, recorder))
}

func TestCodexModelsUpstreamManifestWinsOverLocalFallback(t *testing.T) {
	handler, upstream, groupID := newCodexModelsFailoverTestHandlerWithAccountCount(http.StatusOK, 1, 3)
	upstream.firstBody = `{"models":[{"slug":"upstream-only-model"}]}`

	recorder := performCodexModelsRequest(t, handler, groupID)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{"upstream-only-model"}, codexHandlerManifestSlugs(t, recorder))
}

func TestCodexModelsFallbackSupportsETagRevalidation(t *testing.T) {
	handler, upstream, groupID := newCodexModelsFailoverTestHandlerWithAccountCount(http.StatusServiceUnavailable, 1, 3)
	group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI}

	first := performCodexModelsRequestForGroup(t, handler, group, "")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	etag := first.Header().Get("ETag")
	require.NotEmpty(t, etag)
	require.NotEmpty(t, upstream.calls())

	second := performCodexModelsRequestForGroup(t, handler, group, etag)
	require.Equal(t, http.StatusNotModified, second.Code, second.Body.String())
	require.Empty(t, second.Body.Bytes())
}

func TestCodexModelsKeepsUpstreamErrorWhenLocalFallbackIsEmpty(t *testing.T) {
	handler, upstream, groupID := newCodexModelsFailoverTestHandlerWithAccountCount(http.StatusServiceUnavailable, 1, 3)
	group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI}
	// Dedicated image models are dropped from Codex manifests, so the local
	// list is empty and the original upstream error must be preserved.
	group.ModelAllowlist = service.GroupModelAllowlist{Enabled: true, Models: []string{"gpt-image-2"}}

	recorder := performCodexModelsRequestForGroup(t, handler, group, "")

	require.Equal(t, http.StatusBadGateway, recorder.Code, recorder.Body.String())
	require.NotEmpty(t, upstream.calls())
}

// codexModelsGroupWithoutLocalFallback configures a model list that Codex
// cannot advertise (image-generation only). The #5252 local fallback therefore
// stays empty and tests can still observe the original upstream error.
func codexModelsGroupWithoutLocalFallback(groupID int64) *service.Group {
	return &service.Group{
		ID:       groupID,
		Platform: service.PlatformOpenAI,
		ModelAllowlist: service.GroupModelAllowlist{
			Enabled: true,
			Models:  []string{"gpt-image-2"},
		},
	}
}
