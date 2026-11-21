//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type adminPrivacySourceRepo struct {
	AccountRepository
	OpenAIResultRepository
	mu       sync.Mutex
	current  *Account
	writeErr error
}

func (r *adminPrivacySourceRepo) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr != nil {
		return r.writeErr
	}
	mergeAccountExtra(r.current, updates)
	return nil
}

func (r *adminPrivacySourceRepo) UpdateOpenAIResultUsage(_ context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr != nil {
		return OpenAIResultWrite{}, r.writeErr
	}
	if !MatchOpenAIResultSource(source, r.current, r.current, true) {
		return OpenAIResultWrite{}, nil
	}
	mergeAccountExtra(r.current, updates)
	return OpenAIResultWrite{Matched: true}, nil
}

func TestAdminOpenAIPrivacyPersistsOnlyForItsResultSource(t *testing.T) {
	for _, operation := range []string{"ensure", "force"} {
		for _, scenario := range []string{"unchanged", "same_owner_rotation", "replacement_owner", "write_failure", "legacy"} {
			t.Run(operation+"/"+scenario, func(t *testing.T) {
				account := deviceRefreshAccount()
				if scenario == "legacy" {
					account.Extra = map[string]any{codexFingerprintModeExtraKey: "off"}
				}
				repo := &adminPrivacySourceRepo{current: snapshotOAuthRefreshAccount(account)}
				repo.current.Extra = shallowCopyMap(account.Extra)
				var calls atomic.Int32
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					call := calls.Add(1)
					require.Equal(t, http.MethodPatch, request.Method)
					if call == 1 {
						require.Equal(t, "Bearer owner-A-at", request.Header.Get("Authorization"))
						repo.mu.Lock()
						switch scenario {
						case "same_owner_rotation", "replacement_owner":
							repo.current = snapshotOAuthRefreshAccount(repo.current)
							repo.current.Credentials["access_token"] = "rotated-at"
							repo.current.Credentials["refresh_token"] = "rotated-rt"
							if scenario == "replacement_owner" {
								repo.current.Credentials["chatgpt_account_id"] = "owner-B"
								repo.current.Credentials["chatgpt_user_id"] = "user-B"
							}
						case "write_failure":
							repo.writeErr = errors.New("privacy persistence unavailable")
						}
						repo.mu.Unlock()
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{}`)
				}))
				t.Cleanup(server.Close)
				target, err := url.Parse(server.URL)
				require.NoError(t, err)
				factory := func(string) (*req.Client, error) {
					client := req.C()
					client.GetClient().Transport = req.HttpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
						request = request.Clone(request.Context())
						request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
						return server.Client().Transport.RoundTrip(request)
					})
					return client, nil
				}
				admin := &adminServiceImpl{accountRepo: repo, privacyClientFactory: factory}

				var mode string
				if operation == "ensure" {
					mode = admin.EnsureOpenAIPrivacy(t.Context(), account)
				} else {
					mode = admin.ForceOpenAIPrivacy(t.Context(), account)
				}

				if scenario == "replacement_owner" || scenario == "write_failure" {
					require.Equal(t, PrivacyModeFailed, mode, "an unapplied result must not report completed privacy settings")
					require.Empty(t, repo.current.GetExtraString("privacy_mode"))
					require.Empty(t, account.GetExtraString("privacy_mode"), "an unapplied result must not complete the caller's account view")
					if scenario == "replacement_owner" {
						require.Equal(t, PrivacyModeTrainingOff, admin.EnsureOpenAIPrivacy(t.Context(), repo.current))
						require.EqualValues(t, 2, calls.Load(), "the replacement owner still needs its own privacy request")
					}
				} else {
					require.Equal(t, PrivacyModeTrainingOff, mode)
					require.Equal(t, PrivacyModeTrainingOff, repo.current.GetExtraString("privacy_mode"))
					if operation == "force" {
						require.Equal(t, PrivacyModeTrainingOff, account.GetExtraString("privacy_mode"))
					}
				}
			})
		}
	}
}
