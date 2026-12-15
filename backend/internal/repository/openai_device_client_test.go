package repository

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestOpenAIDeviceTLSDoesNotReuseEditableTemplateWithBuiltinName(t *testing.T) {
	upstream, isHTTPUpstreamService := NewHTTPUpstream(nil).(*httpUpstreamService)
	require.True(t, isHTTPUpstreamService)
	ordinaryTemplate := &tlsfingerprint.Profile{Name: tlsfingerprint.Codex0177.Name}
	const accountID int64 = 101
	const concurrency = 1
	markInFlight := false
	enforceClientLimit := true
	const httpsProxyURL = "https://proxy.example:443"
	_, err := upstream.getClientEntryWithTLS(httpsProxyURL, accountID, concurrency, ordinaryTemplate, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
	require.NoError(t, err)
	_, err = upstream.getClientEntryWithTLS(httpsProxyURL, accountID, concurrency, tlsfingerprint.Codex0177, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
	require.ErrorContains(t, err, "HTTPS proxies")
}

func TestOpenAIDeviceTLSAndEditableTemplateKeepSeparateRedirectPolicies(t *testing.T) {
	for _, creationOrder := range []struct {
		name     string
		profiles []*tlsfingerprint.Profile
	}{
		{
			name: "template first",
			profiles: []*tlsfingerprint.Profile{
				{Name: tlsfingerprint.Codex0177.Name},
				tlsfingerprint.Codex0177,
			},
		},
		{
			name: "device first",
			profiles: []*tlsfingerprint.Profile{
				tlsfingerprint.Codex0177,
				{Name: tlsfingerprint.Codex0177.Name},
			},
		},
	} {
		t.Run(creationOrder.name, func(t *testing.T) {
			upstream, isHTTPUpstreamService := NewHTTPUpstream(nil).(*httpUpstreamService)
			require.True(t, isHTTPUpstreamService)
			const accountID int64 = 101
			markInFlight := false
			enforceClientLimit := true
			for _, profile := range creationOrder.profiles {
				entry, err := upstream.getClientEntryWithTLS("", accountID, 0, profile, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
				require.NoError(t, err)
				if profile == tlsfingerprint.Codex0177 {
					require.NotNil(t, entry.client.CheckRedirect)
					redirect, err := http.NewRequest(http.MethodGet, "http://chatgpt.com/plaintext", nil)
					require.NoError(t, err)
					require.ErrorContains(t, entry.client.CheckRedirect(redirect, nil), "plaintext HTTP")
				} else {
					require.Nil(t, entry.client.CheckRedirect, "editable templates retain their ordinary redirect policy")
					updatedTemplate := &tlsfingerprint.Profile{Name: profile.Name}
					reused, err := upstream.getClientEntryWithTLS("", accountID, 0, updatedTemplate, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
					require.NoError(t, err)
					require.Same(t, entry, reused, "ordinary template cache identity still follows its name")
				}
			}
		})
	}
}

func TestOpenAIOAuthRequestsDoNotReplayCredentialsAcrossRedirects(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, operation := range []string{"authorization code", "form refresh", "device refresh"} {
			t.Run(fmt.Sprintf("%s/%d", operation, status), func(t *testing.T) {
				upstream, isHTTPUpstreamService := NewHTTPUpstream(nil).(*httpUpstreamService)
				require.True(t, isHTTPUpstreamService)
				const accountID int64 = 101
				markInFlight := false
				enforceClientLimit := true
				entry, err := upstream.getClientEntryWithTLS("", accountID, 0, tlsfingerprint.Codex0177, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
				require.NoError(t, err)
				var initialBody string
				var redirectedBodies []string
				// Replace only socket I/O. The real req client, OAuth encoders and
				// shared upstream clients still perform their redirect handling.
				entry.client.Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(request.Body)
					if err != nil {
						return nil, err
					}
					if request.URL.Host == "auth.example.invalid" {
						initialBody = string(body)
						return &http.Response{
							StatusCode: status,
							Header:     http.Header{"Location": {"https://credential-sink.example.invalid/token"}},
							Body:       http.NoBody,
							Request:    request,
						}, nil
					}
					redirectedBodies = append(redirectedBodies, string(body))
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"test-access","refresh_token":"test-next-refresh"}`)),
						Request:    request,
					}, nil
				})
				client := &openaiOAuthService{
					tokenURL:      "https://auth.example.invalid/token",
					clientFactory: NewOpenAIPrivacyClientFactory(upstream),
				}
				ctx := service.WithOpenAIHTTPAccount(t.Context(), accountID)
				switch operation {
				case "authorization code":
					_, err = client.ExchangeCode(ctx, "test-authorization-code", "test-pkce-verifier", "", "", "")
					require.Contains(t, initialBody, "code=test-authorization-code")
					require.Contains(t, initialBody, "code_verifier=test-pkce-verifier")
				case "form refresh":
					_, err = client.RefreshToken(ctx, "test-refresh-token", "")
					require.Contains(t, initialBody, "refresh_token=test-refresh-token")
				case "device refresh":
					oauth := service.NewOpenAIOAuthService(nil, client)
					t.Cleanup(oauth.Stop)
					_, err = oauth.RefreshAccountToken(ctx, &service.Account{
						ID:          accountID,
						Platform:    service.PlatformOpenAI,
						Type:        service.AccountTypeOAuth,
						Extra:       map[string]any{"codex_fingerprint_mode": "device"},
						Credentials: map[string]any{"refresh_token": "test-refresh-token"},
					})
					var refreshPayload map[string]string
					require.NoError(t, json.Unmarshal([]byte(initialBody), &refreshPayload))
					require.Equal(t, map[string]string{
						"grant_type":     "refresh_token",
						"refresh_token":  "test-refresh-token",
						"client_id":      openai.ClientID,
						"refresh_reason": "forced",
					}, refreshPayload)
				}
				require.Empty(t, redirectedBodies, "redirected requests must not receive the OAuth request body")
				require.ErrorContains(t, err, fmt.Sprintf("status %d", status))
				requireNoUpstreamInFlight(t, upstream)
			})
		}
	}
}

func TestOpenAIDeviceCookieLifecycle(t *testing.T) {
	configuration := &config.Config{}
	configuration.Gateway.MaxUpstreamClients = 1
	upstream, isHTTPUpstreamService := NewHTTPUpstream(configuration).(*httpUpstreamService)
	require.True(t, isHTTPUpstreamService)
	endpoint, err := url.Parse("https://chatgpt.com/backend-api/codex/models")
	require.NoError(t, err)
	clientForAccount := func(accountID int64, concurrency int) *http.Client {
		markInFlight := false
		enforceClientLimit := true
		entry, err := upstream.getClientEntryWithTLS("", accountID, concurrency, tlsfingerprint.Codex0177, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
		require.NoError(t, err)
		return entry.client
	}
	requestCookie := func(client *http.Client) string {
		outboundClient := *client
		cookieHeader := ""
		outboundClient.Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			cookieHeader = request.Header.Get("Cookie")
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    request,
			}, nil
		})
		request, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer refreshed-token")
		response, err := outboundClient.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return cookieHeader
	}
	const firstAccountID = int64(101)
	const secondAccountID = int64(102)
	const initialConcurrency = 3
	firstClient := clientForAccount(firstAccountID, initialConcurrency)
	firstClient.Jar.SetCookies(endpoint, []*http.Cookie{
		{Name: "__oailb", Value: "first-account", Path: "/", Secure: true},
		{Name: "session", Value: "forbidden", Path: "/", Secure: true},
		{Name: "__cf_bm", Value: "expired", Path: "/", Expires: time.Now().Add(-time.Hour)},
	})
	require.Equal(t, "__oailb=first-account", requestCookie(clientForAccount(firstAccountID, 0)), "pool rebuild and token rotation retain the row jar")
	require.Empty(t, requestCookie(clientForAccount(secondAccountID, initialConcurrency)), "another row cannot inherit cookies")
	require.Equal(t, "__oailb=first-account", requestCookie(clientForAccount(firstAccountID, initialConcurrency)), "LRU eviction preserves device state")
	upstream.mu.Lock()
	upstream.evictIdleLocked(time.Now().Add(24 * time.Hour))
	upstream.mu.Unlock()
	require.Equal(t, "__oailb=first-account", requestCookie(clientForAccount(firstAccountID, initialConcurrency)), "transport expiry preserves live cookies")
	firstClient.Jar.SetCookies(endpoint, []*http.Cookie{{Name: "__oailb", MaxAge: -1, Path: "/"}})
	require.Empty(t, requestCookie(clientForAccount(firstAccountID, initialConcurrency)), "server cookie deletion is honored")
	require.Nil(t, clientForAccount(0, 0).Jar, "pre-import calls have no shared row-zero jar")
}

func TestOpenAIDeviceTLSRejectsProxyFallbackAndRedirectDowngrade(t *testing.T) {
	upstream, isHTTPUpstreamService := NewHTTPUpstream(nil).(*httpUpstreamService)
	require.True(t, isHTTPUpstreamService)
	const accountID = int64(101)
	const concurrency = 1
	markInFlight := false
	enforceClientLimit := true
	_, err := upstream.getClientEntryWithTLS("https://proxy.example:443", accountID, concurrency, tlsfingerprint.Codex0177, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
	require.ErrorContains(t, err, "HTTPS proxies")
	entry, err := upstream.getClientEntryWithTLS("http://proxy.example:8080", accountID, concurrency, tlsfingerprint.Codex0177, service.HTTPUpstreamProfileOpenAI, markInFlight, enforceClientLimit)
	require.NoError(t, err)
	for _, target := range []string{"http://chatgpt.com/plaintext", "https://127.0.0.1/private"} {
		transportCalls := 0
		client := *entry.client
		client.Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			transportCalls++
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {target}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    request,
			}, nil
		})
		ctx := service.WithHTTPUpstreamPublicHostsOnly(t.Context())
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/start", nil)
		require.NoError(t, err)
		response, err := client.Do(request)
		require.Error(t, err)
		if response != nil {
			_ = response.Body.Close()
		}
		require.Equal(t, 1, transportCalls, "a rejected redirect does not reach another transport")
	}
}
