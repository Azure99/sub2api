//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

// The repository fixture returns an account with its proxy association loaded.
// Like accountRepository.Update, Update does not reload that association.
type crsProxyBindingAccountRepo struct {
	AccountRepository
	account *Account
}

func (r *crsProxyBindingAccountRepo) GetByCRSAccountID(context.Context, string) (*Account, error) {
	return r.account, nil
}

func (r *crsProxyBindingAccountRepo) Update(context.Context, *Account) error {
	return nil
}

func (r *crsProxyBindingAccountRepo) ListShadowsByParent(context.Context, int64) ([]*Account, error) {
	return nil, nil
}

type crsProxyBindingProxyRepo struct {
	ProxyRepository
	proxies []Proxy
}

func (r *crsProxyBindingProxyRepo) ListActive(context.Context) ([]Proxy, error) {
	return r.proxies, nil
}

func (r *crsProxyBindingProxyRepo) GetByID(_ context.Context, id int64) (*Proxy, error) {
	for i := range r.proxies {
		if r.proxies[i].ID == id {
			return &r.proxies[i], nil
		}
	}
	return nil, ErrProxyNotFound
}

// OAuth refresh is mocked at the client boundary; no OAuth request is sent.
type crsProxyBindingOAuthClient struct {
	OpenAIOAuthClient
	proxyURLs []string
}

func (c *crsProxyBindingOAuthClient) RefreshTokenWithClientID(_ context.Context, _, proxyURL, _ string) (*openai.TokenResponse, error) {
	c.proxyURLs = append(c.proxyURLs, proxyURL)
	return &openai.TokenResponse{AccessToken: "refreshed-access-token", RefreshToken: "refreshed-refresh-token", ExpiresIn: 3600}, nil
}

func TestCRSSyncOpenAIOAuthRefreshUsesSyncedProxy(t *testing.T) {
	proxyA := Proxy{ID: 11, Protocol: "http", Host: "127.0.0.1", Port: 18111}
	proxyB := Proxy{ID: 22, Protocol: "http", Host: "127.0.0.1", Port: 18222}
	for _, test := range []struct {
		name        string
		syncProxies bool
		sourceProxy Proxy
		wantProxy   Proxy
	}{
		{name: "changed proxy", syncProxies: true, sourceProxy: proxyB, wantProxy: proxyB},
		{name: "unchanged proxy", syncProxies: true, sourceProxy: proxyA, wantProxy: proxyA},
		{name: "proxy sync disabled", sourceProxy: proxyB, wantProxy: proxyA},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := &Account{
				ID: 41, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				ProxyID: &proxyA.ID, Proxy: &proxyA,
				Credentials: map[string]any{"access_token": "source-access-token", "refresh_token": "source-refresh-token"},
				Extra:       map[string]any{"crs_account_id": "crs-openai-1"},
			}
			client := &crsProxyBindingOAuthClient{}

			syncCRSOpenAIProxyBinding(t, account, []Proxy{proxyA, proxyB}, test.sourceProxy, test.syncProxies, client)

			t.Logf("OAuth client proxy URLs: %v", client.proxyURLs)
			require.Equal(t, test.wantProxy.ID, *account.ProxyID)
			require.Equal(t, []string{test.wantProxy.URL()}, client.proxyURLs)
			require.Equal(t, "refreshed-access-token", account.GetOpenAIAccessToken())
		})
	}
}

func TestCRSSyncOpenAIDevicePATWhoamiUsesSyncedProxy(t *testing.T) {
	// Both local HTTP proxies answer whoami themselves; neither forwards to OpenAI.
	var proxyACalls, proxyBCalls atomic.Int32
	newProxy := func(id int64, calls *atomic.Int32) Proxy {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			require.Equal(t, "http://127.0.0.1:1/whoami", r.URL.String())
			require.Equal(t, "Bearer at-local-test", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"email":"local@example.com","chatgpt_user_id":"local-user","chatgpt_account_id":"local-account","chatgpt_plan_type":"plus","chatgpt_account_is_fedramp":false}`))
		}))
		t.Cleanup(server.Close)
		address := server.Listener.Addr().(*net.TCPAddr)
		return Proxy{ID: id, Protocol: "http", Host: address.IP.String(), Port: address.Port}
	}
	proxyA := newProxy(11, &proxyACalls)
	proxyB := newProxy(22, &proxyBCalls)
	previousWhoamiURL := openAICodexPATWhoamiURL
	openAICodexPATWhoamiURL = "http://127.0.0.1:1/whoami"
	t.Cleanup(func() { openAICodexPATWhoamiURL = previousWhoamiURL })
	account := &Account{
		ID: 41, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		ProxyID: &proxyA.ID, Proxy: &proxyA,
		Credentials: map[string]any{"access_token": "at-local-test", "auth_mode": OpenAIAuthModePersonalAccessToken},
		Extra:       map[string]any{"crs_account_id": "crs-openai-1", codexFingerprintModeExtraKey: "device"},
	}
	require.Equal(t, codexFingerprintDevice, account.GetCodexFingerprintMode())
	require.False(t, account.IsOpenAIDeviceRefresh(), "PAT validation must use whoami rather than the OAuth coordinator")
	client := &crsProxyBindingOAuthClient{}

	syncCRSOpenAIProxyBinding(t, account, []Proxy{proxyA, proxyB}, proxyB, true, client)

	t.Logf("local proxy requests: A=%d B=%d", proxyACalls.Load(), proxyBCalls.Load())
	require.Equal(t, proxyB.ID, *account.ProxyID)
	require.Zero(t, proxyACalls.Load(), "whoami must not use the previous proxy")
	require.Equal(t, int32(1), proxyBCalls.Load())
	require.Empty(t, client.proxyURLs, "PAT validation must not call OAuth refresh")
	require.Equal(t, "local-user", account.GetChatGPTUserID())
}

func syncCRSOpenAIProxyBinding(t *testing.T, account *Account, proxies []Proxy, sourceProxy Proxy, syncProxies bool, client OpenAIOAuthClient) {
	t.Helper()
	require.NotNil(t, account.ProxyID)
	require.NotNil(t, account.Proxy)
	require.Equal(t, *account.ProxyID, account.Proxy.ID)
	loadedProxyID := account.Proxy.ID
	export := crsExportResponse{Success: true}
	export.Data.OpenAIOAuthAccounts = []crsOpenAIOAuthAccount{{
		ID: "crs-openai-1", Kind: "openai", Name: "OpenAI CRS", IsActive: true, Schedulable: true,
		Credentials: account.Credentials, Extra: account.Extra,
		Proxy: &crsProxy{Protocol: sourceProxy.Protocol, Host: sourceProxy.Host, Port: sourceProxy.Port},
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/web/auth/login":
			_, _ = w.Write([]byte(`{"success":true,"token":"local-crs-token"}`))
		case "/admin/sync/export-accounts":
			require.NoError(t, json.NewEncoder(w).Encode(export))
		default:
			t.Errorf("unexpected CRS path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	proxyRepo := &crsProxyBindingProxyRepo{proxies: proxies}
	oauth := NewOpenAIOAuthService(proxyRepo, client)
	t.Cleanup(oauth.Stop)
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	syncService := NewCRSSyncService(&crsProxyBindingAccountRepo{account: account}, proxyRepo, nil, oauth, nil, cfg)

	result, err := syncService.SyncFromCRS(t.Context(), SyncFromCRSInput{
		BaseURL: server.URL, Username: "local-admin", Password: "local-password", SyncProxies: syncProxies,
	})

	require.NoError(t, err)
	require.Equal(t, 1, result.Updated)
	require.Zero(t, result.Failed)
	var remainingAssociationID any
	if account.Proxy != nil {
		remainingAssociationID = account.Proxy.ID
	}
	t.Logf("CRS fixture loaded proxy=%d; synced ProxyID=%d; remaining association=%v", loadedProxyID, *account.ProxyID, remainingAssociationID)
}
