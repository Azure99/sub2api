package repository

import (
	"io"
	"net/http"
	"strings"
	"testing"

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
