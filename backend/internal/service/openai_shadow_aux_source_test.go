//go:build unit

package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func shadowAuxSourceFixture(mode string, childProxy bool) (*Account, *Account, *stubQuotaAccountRepo) {
	parent := deviceRefreshAccount()
	parent.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	parent.Credentials["user_agent"] = "codex_cli_rs/0.170.0 (Parent OS) parent-terminal"
	parentProxyID := int64(21)
	parent.ProxyID = &parentProxyID
	parent.Proxy = &Proxy{ID: parentProxyID, Protocol: "http", Host: "parent.example.invalid", Port: 8111}
	shadow := &Account{ID: 932, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, QuotaDimension: QuotaDimensionSpark,
		Extra: map[string]any{codexFingerprintModeExtraKey: mode}}
	if childProxy {
		childProxyID := int64(22)
		shadow.ProxyID = &childProxyID
		shadow.Proxy = &Proxy{ID: childProxyID, Protocol: "http", Host: "child.example.invalid", Port: 8222}
	}
	return shadow, parent, &stubQuotaAccountRepo{accounts: map[int64]*Account{shadow.ID: shadow, parent.ID: parent}}
}

func TestOpenAIShadowAuxiliaryCallsUseSelectedModeProxy(t *testing.T) {
	for _, mode := range []string{"off", "session", "full", "device"} {
		for _, childProxy := range []bool{false, true} {
			name := mode + "/direct_child"
			if childProxy {
				name = mode + "/proxied_child"
			}
			t.Run(name, func(t *testing.T) {
				shadow, parent, repo := shadowAuxSourceFixture(mode, childProxy)
				captured := make(chan http.Header, 2)
				peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					captured <- request.Header.Clone()
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{}`)
				}))
				t.Cleanup(peer.Close)
				target, err := url.Parse(peer.URL)
				require.NoError(t, err)
				var proxyCalls []string
				factory := func(proxy string) (*req.Client, error) {
					proxyCalls = append(proxyCalls, proxy)
					client := req.C()
					client.GetClient().Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
						request = request.Clone(request.Context())
						request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
						return peer.Client().Transport.RoundTrip(request)
					})
					return client, nil
				}
				referrals := &referralClientStub{eligibility: &OpenAIReferralEligibility{}}
				quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, nil, nil), factory, referrals)
				expectedProxy := parent.Proxy.URL()
				if mode == "device" {
					expectedProxy = ""
					if shadow.Proxy != nil {
						expectedProxy = shadow.Proxy.URL()
					}
				}

				usage, err := quota.QueryUsage(t.Context(), shadow.ID)

				require.NoError(t, err)
				require.Equal(t, []string{expectedProxy}, proxyCalls, "usage and reset-credit details must share the client configured with the selected proxy")
				for range 2 {
					headers := <-captured
					require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), headers.Get("Authorization"))
					require.Equal(t, parent.GetChatGPTAccountID(), headers.Get("ChatGPT-Account-ID"))
				}
				if mode == "device" {
					require.Equal(t, shadow.ID, usage.resultSource.Selected.ID)
					require.Equal(t, parent.ID, usage.resultSource.Credential.ID)
				}

				_, err = quota.QueryReferralEligibility(t.Context(), shadow.ID)

				require.NoError(t, err)
				require.Len(t, referrals.calls, 1)
				require.Equal(t, expectedProxy, referrals.calls[0].ProxyURL)
				require.Equal(t, shadow.ID, referrals.calls[0].LocalAccountID)
			})
		}
	}
}

func TestOpenAIShadowModelsUsesCredentialUAOutsideDevice(t *testing.T) {
	for _, mode := range []string{"off", "session", "full", "device"} {
		for _, forceCLI := range []bool{false, true} {
			name := mode + "/default"
			if forceCLI {
				name = mode + "/force_cli"
			}
			t.Run(name, func(t *testing.T) {
				shadow, parent, repo := shadowAuxSourceFixture(mode, false)
				captured := make(chan http.Header, 1)
				peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					captured <- request.Header.Clone()
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6-sol"}]}`)
				}))
				t.Cleanup(peer.Close)
				originalURL := chatgptCodexModelsURL
				chatgptCodexModelsURL = peer.URL
				t.Cleanup(func() { chatgptCodexModelsURL = originalURL })
				cfg := &config.Config{}
				cfg.Gateway.ForceCodexCLI = forceCLI
				upstream := &codexModelsHTTPUpstreamStub{do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					return peer.Client().Do(request)
				}}
				gateway := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, httpUpstream: upstream}

				_, err := gateway.FetchCodexModelsManifest(t.Context(), shadow, "0.170.0", "")

				require.NoError(t, err)
				headers := <-captured
				require.Equal(t, "Bearer "+parent.GetOpenAIAccessToken(), headers.Get("Authorization"))
				require.Equal(t, parent.GetChatGPTAccountID(), headers.Get("ChatGPT-Account-ID"))
				if mode == "device" {
					require.Equal(t, codexCLIUserAgent, headers.Get("User-Agent"))
				} else {
					require.Equal(t, parent.GetOpenAIUserAgent(), headers.Get("User-Agent"), "non-device models must preserve the credential account's configured identity")
				}
			})
		}
	}
}
