//go:build unit

package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type metadataRefreshRepo struct {
	*deviceRefreshRepo
	failNextRead   atomic.Bool
	metadataWrites atomic.Int32
}

func (r *metadataRefreshRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	if r.failNextRead.Swap(false) {
		return nil, errors.New("synthetic source read unavailable")
	}
	return r.deviceRefreshRepo.GetByID(ctx, id)
}
func (r *metadataRefreshRepo) UpdateOpenAIDeviceRefreshIfUnchanged(ctx context.Context, id int64, expected map[string]any, proxy *int64, credentials, extra map[string]any) (bool, error) {
	if extra != nil {
		r.metadataWrites.Add(1)
	}
	return r.deviceRefreshRepo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, id, expected, proxy, credentials, extra)
}
func metadataRefreshJWT(owner, user string) string {
	data, _ := json.Marshal(map[string]any{"sub": user, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": owner, "chatgpt_user_id": user, "chatgpt_plan_type": "team"}})
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString(data) + ".synthetic"
}

// This runs the actual manager/provider/background refresh and metadata helpers.
// Only the token endpoint, row storage, and HTTP peer are synthetic.
func TestDeviceRefreshMetadataStopsWhenSourceChanges(t *testing.T) {
	for _, tc := range []struct {
		name, caller, moment, mutation string
		direct                         bool
	}{
		{"manager-source-same-owner-before-first", "manager", "persist", "token", false},
		{"provider-source-same-owner-before-first", "provider", "persist", "token", false},
		{"background-direct-owner-before-first", "background", "persist", "owner", true},
		{"provider-owner-after-check", "provider", "check", "owner", false},
		{"background-owner-after-check", "background", "check", "owner", false},
		{"provider-read-failure-after-check", "provider", "check", "read failure", false},
		{"background-read-failure-after-check", "background", "check", "read failure", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			original := deviceRefreshAccount()
			original.Extra["privacy_mode"] = "training_on"
			repo := &metadataRefreshRepo{deviceRefreshRepo: newDeviceRefreshRepo(snapshotOAuthRefreshAccount(original))}
			var expectedReplacement *Account
			mutate := func() {
				if tc.mutation == "read failure" {
					repo.failNextRead.Store(true)
					return
				}
				replacement := snapshotOAuthRefreshAccount(repo.accountsByID[original.ID])
				if tc.mutation == "owner" {
					replacement.Credentials["chatgpt_account_id"] = "owner-B"
					replacement.Credentials["chatgpt_user_id"] = "user-B"
				}
				replacement.Credentials["access_token"] = "replacement-access"
				replacement.Credentials["refresh_token"] = "replacement-refresh"
				replacement.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				repo.accountsByID[original.ID] = replacement
				expectedReplacement = snapshotOAuthRefreshAccount(replacement)
			}
			if tc.moment == "persist" {
				repo.afterTokenPersist = mutate
			}
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if strings.Contains(r.URL.Path, "/accounts/check") && tc.moment == "check" {
					repo.mu.Lock()
					mutate()
					repo.mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"accounts":{}}`))
			}))
			defer peer.Close()
			client := &deviceRefreshOAuthClient{refresh: func(context.Context) (*openai.TokenResponse, error) {
				at := metadataRefreshJWT("owner-A", "user-A")
				if tc.direct {
					at = "opaque-rotated-access"
				}
				return &openai.TokenResponse{AccessToken: at, RefreshToken: "rotated-refresh", ExpiresIn: 3600}, nil
			}}
			oauth := NewOpenAIOAuthService(nil, client)
			defer oauth.Stop()
			oauth.deviceRefreshAPI = NewOAuthRefreshAPI(repo, nil)
			oauth.SetPrivacyClientFactory(func(string) (*req.Client, error) {
				c := req.C()
				c.Transport.WrapRoundTripFunc(func(_ http.RoundTripper) req.HttpRoundTripFunc {
					return func(r *http.Request) (*http.Response, error) {
						r.URL.Scheme = "http"
						r.URL.Host = peer.Listener.Addr().String()
						return http.DefaultTransport.RoundTrip(r)
					}
				})
				return c, nil
			})
			refresher := NewOpenAITokenRefresher(oauth, repo)
			var err error
			var returned string
			switch tc.caller {
			case "manager":
				var updated *Account
				updated, err = oauth.RefreshDeviceAccount(ctx, original)
				if updated != nil {
					returned = updated.GetOpenAIAccessToken()
				}
			case "provider":
				provider := NewOpenAITokenProvider(repo, nil, oauth)
				provider.SetRefreshAPI(oauth.deviceRefreshAPI, refresher)
				returned, err = provider.GetAccessToken(ctx, original)
			case "background":
				background := &TokenRefreshService{accountRepo: repo, refreshAPI: oauth.deviceRefreshAPI, refreshPolicy: DefaultBackgroundRefreshPolicy(), cfg: &config.TokenRefreshConfig{MaxRetries: 3}}
				err = background.refreshWithRetry(ctx, original, refresher, refresher, time.Hour)
			}
			if tc.caller == "provider" && tc.mutation == "owner" {
				require.Equal(t, "OPENAI_OAUTH_REFRESH_STATE_CHANGED", infraerrors.Reason(err))
			} else {
				require.NoError(t, err)
			}
			require.EqualValues(t, 1, client.calls.Load(), "postprocessing must not consume another RT")
			expectedCalls := int32(1)
			if tc.moment == "persist" {
				expectedCalls = 0
			}
			require.Equal(t, expectedCalls, calls.Load())
			current, readErr := repo.GetByID(ctx, original.ID)
			require.NoError(t, readErr)
			if expectedReplacement != nil {
				require.Equal(t, expectedReplacement.Credentials, current.Credentials)
				require.Equal(t, expectedReplacement.Extra, current.Extra)
				if tc.mutation == "token" && tc.caller != "background" {
					require.Equal(t, "replacement-access", returned)
				}
			} else {
				require.Equal(t, "rotated-refresh", current.GetOpenAIRefreshToken())
				require.Equal(t, "training_on", current.GetExtraString("privacy_mode"))
			}
			require.Zero(t, repo.stateWrites)
			require.Zero(t, repo.setErrorCalls)
			require.Zero(t, repo.setTempUnschedCalls)
			require.Zero(t, repo.metadataWrites.Load(), "stopped metadata must skip its whole local write")
			if tc.mutation == "read failure" {
				// Re-running the internal helper can finish metadata without another RT.
				// This is not an automatic retry by any public refresh entry.
				tc.moment = "recovery"
				oauth.finishDeviceRefresh(ctx, current, current)
				recovered, recoverErr := repo.GetByID(ctx, original.ID)
				require.NoError(t, recoverErr)
				require.Equal(t, PrivacyModeTrainingOff, recovered.GetExtraString("privacy_mode"))
				require.EqualValues(t, 1, client.calls.Load())
			}
		})
	}
}

func TestDeviceATOnlyRefreshRunsMetadataOnceWhileSourceIsCurrent(t *testing.T) {
	for _, opaque := range []bool{false, true} {
		for _, mutation := range []string{"unchanged", "owner after check", "organization after check", "read failure after check"} {
			name := map[bool]string{false: "matching claims", true: "opaque AT"}[opaque] + "/" + mutation
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				original := deviceRefreshAccount()
				delete(original.Credentials, "refresh_token")
				if !opaque {
					original.Credentials["access_token"] = metadataRefreshJWT("owner-A", "user-A")
				}
				if mutation == "organization after check" {
					delete(original.Credentials, "chatgpt_account_id")
					original.Credentials["organization_id"] = "org-A"
				}
				original.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				original.Extra["privacy_mode"] = "training_on"
				repo := &metadataRefreshRepo{deviceRefreshRepo: newDeviceRefreshRepo(snapshotOAuthRefreshAccount(original))}
				var requestsMu sync.Mutex
				var requests []string
				peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "Bearer "+original.GetOpenAIAccessToken() {
						t.Errorf("auxiliary request must use the observed AT-only authentication source")
					}
					requestsMu.Lock()
					requests = append(requests, r.Method+" "+r.URL.Path)
					requestsMu.Unlock()
					if strings.Contains(r.URL.Path, "/accounts/check") {
						switch mutation {
						case "owner after check":
							repo.mu.Lock()
							replacement := snapshotOAuthRefreshAccount(repo.accountsByID[original.ID])
							replacement.Credentials["access_token"] = "replacement-access"
							replacement.Credentials["refresh_token"] = "replacement-refresh"
							replacement.Credentials["chatgpt_account_id"] = "owner-B"
							replacement.Credentials["chatgpt_user_id"] = "user-B"
							repo.accountsByID[original.ID] = replacement
							repo.mu.Unlock()
						case "organization after check":
							repo.mu.Lock()
							replacement := snapshotOAuthRefreshAccount(repo.accountsByID[original.ID])
							replacement.Credentials["organization_id"] = "org-B"
							repo.accountsByID[original.ID] = replacement
							repo.mu.Unlock()
						case "read failure after check":
							repo.failNextRead.Store(true)
						}
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"accounts":{}}`))
				}))
				defer peer.Close()
				client := &deviceRefreshOAuthClient{refresh: func(context.Context) (*openai.TokenResponse, error) {
					t.Error("AT-only management must not call the RT endpoint")
					return nil, errors.New("unexpected RT request")
				}}
				oauth := NewOpenAIOAuthService(nil, client)
				defer oauth.Stop()
				oauth.deviceRefreshAPI = NewOAuthRefreshAPI(repo, nil)
				oauth.SetPrivacyClientFactory(func(string) (*req.Client, error) {
					c := req.C()
					c.Transport.WrapRoundTripFunc(func(_ http.RoundTripper) req.HttpRoundTripFunc {
						return func(r *http.Request) (*http.Response, error) {
							r.URL.Scheme = "http"
							r.URL.Host = peer.Listener.Addr().String()
							return http.DefaultTransport.RoundTrip(r)
						}
					})
					return c, nil
				})
				updated, err := oauth.RefreshDeviceAccount(ctx, original)
				requestsMu.Lock()
				captured := append([]string(nil), requests...)
				requestsMu.Unlock()
				current, readErr := repo.GetByID(ctx, original.ID)
				require.NoError(t, readErr)
				require.Zero(t, client.calls.Load())
				if mutation == "owner after check" {
					require.Equal(t, "OPENAI_OAUTH_REFRESH_STATE_CHANGED", infraerrors.Reason(err))
					require.Equal(t, "replacement-access", current.GetOpenAIAccessToken())
					require.Equal(t, "replacement-refresh", current.GetOpenAIRefreshToken())
				} else if mutation == "organization after check" {
					require.Equal(t, "OPENAI_OAUTH_REFRESH_STATE_CHANGED", infraerrors.Reason(err))
					require.Equal(t, "org-B", current.GetCredential("organization_id"))
					require.Equal(t, original.GetOpenAIAccessToken(), current.GetOpenAIAccessToken())
				} else {
					require.NoError(t, err)
					require.Equal(t, original.GetOpenAIAccessToken(), updated.GetOpenAIAccessToken())
				}
				if mutation == "unchanged" {
					require.Equal(t, []string{"GET /backend-api/accounts/check/v4-2023-04-27", "GET /backend-api/subscriptions", "PATCH /backend-api/settings/account_user_setting"}, captured)
					require.Equal(t, PrivacyModeTrainingOff, current.GetExtraString("privacy_mode"))
					require.EqualValues(t, 1, repo.metadataWrites.Load())
				} else {
					require.Equal(t, []string{"GET /backend-api/accounts/check/v4-2023-04-27"}, captured)
					require.Equal(t, "training_on", current.GetExtraString("privacy_mode"))
					require.Zero(t, repo.metadataWrites.Load())
				}
			})
		}
	}
}
