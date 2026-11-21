//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type quotaHeaderReadFailureRepo struct {
	AccountRepository
	account *Account
	fail    atomic.Bool
}

func (r *quotaHeaderReadFailureRepo) GetByID(context.Context, int64) (*Account, error) {
	if r.fail.Load() {
		return nil, errors.New("account read unavailable after usage")
	}
	return r.account, nil
}

func TestOpenAIQuotaDetailsKeepsSelectedDeviceHeadersAfterReadFailure(t *testing.T) {
	for _, scenario := range []string{"device", "device_read_failure", "legacy_read_failure"} {
		t.Run(scenario, func(t *testing.T) {
			account := deviceRefreshAccount()
			account.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
			if scenario == "legacy_read_failure" {
				account.Extra = map[string]any{codexFingerprintModeExtraKey: "off"}
			}
			repo := &quotaHeaderReadFailureRepo{account: account}
			captured := make(chan http.Header, 2)
			peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				captured <- request.Header.Clone()
				if scenario != "device" && strings.HasSuffix(request.URL.Path, "/usage") {
					repo.fail.Store(true)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			}))
			t.Cleanup(peer.Close)
			target, err := url.Parse(peer.URL)
			require.NoError(t, err)
			factory := func(string) (*req.Client, error) {
				client := req.C()
				client.GetClient().Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
					request = request.Clone(request.Context())
					request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
					return peer.Client().Transport.RoundTrip(request)
				})
				return client, nil
			}
			quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, nil, nil), factory, nil)

			_, err = quota.QueryUsage(t.Context(), account.ID)

			require.NoError(t, err, "the existing details request remains available after an unrestricted account read failure")
			usage, details := <-captured, <-captured
			if scenario == "legacy_read_failure" {
				require.Equal(t, "application/json", usage.Get("Accept"))
				require.Equal(t, "application/json", details.Get("Accept"))
				require.Equal(t, openaiQuotaCodexOriginator, details.Get("Originator"))
			} else {
				for _, headers := range []http.Header{usage, details} {
					require.Equal(t, "*/*", headers.Get("Accept"))
					for _, name := range []string{"OpenAI-Beta", "Oai-Language", "Originator", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Priority"} {
						require.Empty(t, headers.Get(name), "device read-only quota requests must omit %s", name)
					}
				}
			}
		})
	}
}
