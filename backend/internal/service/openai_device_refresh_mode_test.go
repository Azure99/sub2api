//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

// These entry points receive a previously selected account. A row reread must
// not let that selection consume credentials belonging to another auth mode.
func TestDeviceRefreshRereadDoesNotConsumeReplacementModeRT(t *testing.T) {
	for _, entry := range []string{"coordinator", "manager", "getter", "source_getter"} {
		for _, rotated := range []bool{false, true} {
			name := entry + "/same_rt"
			if rotated {
				name = entry + "/new_rt"
			}
			t.Run(name, func(t *testing.T) {
				before := deviceRefreshAccount()
				current := snapshotOAuthRefreshAccount(before)
				current.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
				if rotated {
					current.Credentials["refresh_token"] = "replacement-mode-rt"
				}
				expectedRT := current.GetOpenAIRefreshToken()
				repo := newDeviceRefreshRepo(current)
				oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
				_, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)
				t.Logf("entry=%s rotated=%v token_calls=%d auxiliary_calls=%d error=%v", entry, rotated, client.calls.Load(), auxiliaryCalls.Load(), err)
				require.Error(t, err, "a changed authentication mode requires a fresh account selection")
				require.Zero(t, client.calls.Load(), "the old selection must not consume a replacement mode's RT")
				require.Zero(t, auxiliaryCalls.Load())
				require.Equal(t, expectedRT, repo.accountsByID[before.ID].GetOpenAIRefreshToken())
			})
		}
	}
}

func TestDeviceRefreshDoesNotReturnReplacementModeAfterPersist(t *testing.T) {
	for _, entry := range []string{"manager", "getter", "source_getter"} {
		t.Run(entry, func(t *testing.T) {
			before := deviceRefreshAccount()
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(before))
			repo.afterTokenPersist = func() {
				repo.accountsByID[before.ID].Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
			}
			oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
			returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)
			t.Logf("entry=%s returned_replacement=%v token_calls=%d auxiliary_calls=%d error=%v", entry, returned != nil && returned.IsOpenAIAgentIdentity(), client.calls.Load(), auxiliaryCalls.Load(), err)
			require.Error(t, err, "the old caller must reselect after a mode change observed after persistence")
			require.Nil(t, returned)
			require.EqualValues(t, 1, client.calls.Load())
			require.Zero(t, auxiliaryCalls.Load(), "old-mode management work must stop before its first auxiliary request")
		})
	}
}

func TestDeviceRefreshRaceRecoveryRejectsReplacementMode(t *testing.T) {
	for _, entry := range []string{"coordinator", "manager", "getter", "source_getter"} {
		t.Run(entry, func(t *testing.T) {
			before := deviceRefreshAccount()
			repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(before))
			oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo)
			client.refresh = func(context.Context) (*openai.TokenResponse, error) {
				repo.mu.Lock()
				current := repo.accountsByID[before.ID]
				current.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
				current.Credentials["access_token"] = "replacement-mode-at"
				current.Credentials["refresh_token"] = "replacement-mode-rt"
				current.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				repo.mu.Unlock()
				return nil, errors.New("invalid_grant: old RT was already consumed")
			}
			returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)
			t.Logf("entry=%s returned_replacement=%v token_calls=%d auxiliary_calls=%d error=%v", entry, returned != nil && returned.IsOpenAIAgentIdentity(), client.calls.Load(), auxiliaryCalls.Load(), err)
			require.Error(t, err, "an invalid_grant race reread must not turn a different auth mode into old-call success")
			require.Nil(t, returned)
			require.EqualValues(t, 1, client.calls.Load())
			require.Zero(t, auxiliaryCalls.Load())
		})
	}
}

func TestDeviceRefreshPreservesUnchangedAgentIdentityCapability(t *testing.T) {
	for _, entry := range []string{"coordinator", "manager", "getter", "source_getter"} {
		t.Run(entry, func(t *testing.T) {
			before := deviceRefreshAccount()
			before.Credentials["auth_mode"] = "  AgEnTiDeNtItY  "
			current := snapshotOAuthRefreshAccount(before)
			current.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
			repo := newDeviceRefreshRepo(current)
			oauth, client, _ := deviceRefreshModeOAuth(t, repo)
			returned, err := deviceRefreshModeEntry(context.Background(), entry, oauth, repo, before)
			t.Logf("entry=%s token_calls=%d error=%v", entry, client.calls.Load(), err)
			require.NoError(t, err, "equivalent existing Agent Identity mode must retain its refresh ability")
			require.NotNil(t, returned)
			require.True(t, returned.IsOpenAIAgentIdentity())
			require.Equal(t, "mode-new-at", returned.GetOpenAIAccessToken())
			require.Equal(t, "mode-new-rt", returned.GetOpenAIRefreshToken())
			require.EqualValues(t, 1, client.calls.Load())
		})
	}
}

type deviceRefreshModeFinalReadFailureRepo struct {
	*deviceRefreshRepo
	replacementSeen bool
	failedReads     int
}

func (r *deviceRefreshModeFinalReadFailureRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	if r.replacementSeen {
		r.failedReads++
		return nil, errors.New("final account reread unavailable")
	}
	current, err := r.deviceRefreshRepo.GetByID(ctx, id)
	if err == nil && current != nil && current.IsOpenAIAgentIdentity() {
		r.replacementSeen = true
	}
	return current, err
}

func TestDeviceRefreshKnownLatestModeChangeSurvivesFinalReadFailure(t *testing.T) {
	before := deviceRefreshAccount()
	repo := newDeviceRefreshRepo(snapshotOAuthRefreshAccount(before))
	failingRepo := &deviceRefreshModeFinalReadFailureRepo{deviceRefreshRepo: repo}
	oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo, func(request *http.Request) {
		if strings.Contains(request.URL.Path, "/accounts/check") {
			repo.mu.Lock()
			repo.accountsByID[before.ID].Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
			repo.mu.Unlock()
		}
	})
	client.refresh = func(context.Context) (*openai.TokenResponse, error) {
		return &openai.TokenResponse{AccessToken: metadataRefreshJWT("owner-A", "user-A"), RefreshToken: "mode-new-rt", ExpiresIn: 3600}, nil
	}
	oauth.deviceRefreshAPI = NewOAuthRefreshAPI(failingRepo, nil)
	returned, err := oauth.RefreshDeviceAccount(context.Background(), before)
	t.Logf("replacement_seen=%v final_failed_reads=%d auxiliary_calls=%d returned_replacement=%v error=%v", failingRepo.replacementSeen, failingRepo.failedReads, auxiliaryCalls.Load(), returned != nil && returned.IsOpenAIAgentIdentity(), err)
	require.True(t, failingRepo.replacementSeen)
	require.Greater(t, failingRepo.failedReads, 0, "the final read failure must exercise the previously observed latest-row fallback")
	require.EqualValues(t, 1, auxiliaryCalls.Load(), "subscriptions and privacy must stop after accounts/check observes the mode transition")
	require.Error(t, err, "a failed final read cannot make the caller forget an already observed mode replacement")
	require.Nil(t, returned)
}

func deviceRefreshModeEntry(ctx context.Context, entry string, oauth *OpenAIOAuthService, repo *deviceRefreshRepo, account *Account) (*Account, error) {
	switch entry {
	case "coordinator":
		result, err := oauth.deviceRefreshAPI.RefreshIfNeeded(ctx, account, NewOpenAITokenRefresher(oauth, repo), time.Hour)
		if err != nil || result == nil {
			return nil, err
		}
		return result.Account, nil
	case "manager":
		return oauth.RefreshDeviceAccount(ctx, account)
	default:
		provider := NewOpenAITokenProvider(repo, nil, oauth)
		provider.SetRefreshAPI(oauth.deviceRefreshAPI, NewOpenAITokenRefresher(oauth, repo))
		if entry == "getter" {
			token, err := provider.GetAccessToken(ctx, account)
			if err != nil {
				return nil, err
			}
			current, err := repo.GetByID(ctx, account.ID)
			if err == nil {
				current.Credentials["access_token"] = token
			}
			return current, err
		}
		_, source, err := provider.GetAccessTokenWithSource(ctx, account)
		return source, err
	}
}

func deviceRefreshModeOAuth(t *testing.T, repo *deviceRefreshRepo, onAuxiliary ...func(*http.Request)) (*OpenAIOAuthService, *deviceRefreshOAuthClient, *atomic.Int32) {
	t.Helper()
	var auxiliaryCalls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		auxiliaryCalls.Add(1)
		if len(onAuxiliary) > 0 {
			onAuxiliary[0](request)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(peer.Close)
	client := &deviceRefreshOAuthClient{refresh: func(context.Context) (*openai.TokenResponse, error) {
		return &openai.TokenResponse{AccessToken: "mode-new-at", RefreshToken: "mode-new-rt", ExpiresIn: 3600}, nil
	}}
	oauth := NewOpenAIOAuthService(nil, client)
	t.Cleanup(oauth.Stop)
	oauth.deviceRefreshAPI = NewOAuthRefreshAPI(repo, nil)
	oauth.SetPrivacyClientFactory(func(string) (*req.Client, error) {
		client := req.C()
		client.Transport.WrapRoundTripFunc(func(_ http.RoundTripper) req.HttpRoundTripFunc {
			return func(request *http.Request) (*http.Response, error) {
				request.URL.Scheme = "http"
				request.URL.Host = peer.Listener.Addr().String()
				return http.DefaultTransport.RoundTrip(request)
			}
		})
		return client, nil
	})
	return oauth, client, &auxiliaryCalls
}
