//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func adminUpdatedOpenAITestCredentials(t *testing.T, before *Account, credentials map[string]any) *Account {
	t.Helper()
	previous := snapshotOAuthRefreshAccount(before)
	repo := &longContextBillingRepoStub{account: snapshotOAuthRefreshAccount(before)}
	admin := &adminServiceImpl{accountRepo: repo}
	updated, err := admin.UpdateAccount(context.Background(), before.ID, &UpdateAccountInput{Credentials: credentials})
	require.NoError(t, err, "the replacement credentials must be accepted by the management producer")
	require.Equal(t, previous.Credentials, before.Credentials, "management must not mutate the request's captured credentials")
	return snapshotOAuthRefreshAccount(updated)
}

// The lock and race-recovery reads succeed; the later token-version read fails.
type refreshRaceVersionReadFailureRepo struct {
	*deviceRefreshRepo
	reads int
}

func (r *refreshRaceVersionReadFailureRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	r.reads++
	if r.reads >= 3 {
		return nil, errors.New("token-version read unavailable")
	}
	return r.deviceRefreshRepo.GetByID(ctx, id)
}

func TestDeviceForwardRefreshRaceDoesNotForgetObservedSourceChange(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		unknownOwner bool
		replace      bool
	}{
		{name: "same source retains unexpired token fallback"},
		{name: "unknown owner replacement", unknownOwner: true, replace: true},
		{name: "different confirmed owner", replace: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			before := deviceRefreshAccount()
			before.Credentials["expires_at"] = time.Now().Add(time.Minute).Format(time.RFC3339)
			if scenario.unknownOwner {
				delete(before.Credentials, "chatgpt_user_id")
			}
			repo := &refreshRaceVersionReadFailureRepo{deviceRefreshRepo: newDeviceRefreshRepo(snapshotOAuthRefreshAccount(before))}
			oauth, client, auxiliaryCalls := deviceRefreshModeOAuth(t, repo.deviceRefreshRepo)
			client.refresh = func(context.Context) (*openai.TokenResponse, error) {
				if scenario.replace {
					current := snapshotOAuthRefreshAccount(before)
					current.Credentials["access_token"] = "replacement-at"
					current.Credentials["refresh_token"] = "replacement-rt"
					if !scenario.unknownOwner {
						current.Credentials["chatgpt_user_id"] = "replacement-user"
					}
					current = adminUpdatedOpenAITestCredentials(t, before, current.Credentials)
					repo.mu.Lock()
					repo.accountsByID[before.ID] = current
					repo.mu.Unlock()
				}
				return nil, errors.New("invalid_grant: refresh token rejected")
			}
			cache := newOpenAITokenCacheStub()
			provider := NewOpenAITokenProvider(repo, cache, oauth)
			provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), NewOpenAITokenRefresher(oauth, repo))
			upstream := &httpUpstreamRecorder{resp: encodingHTTP(http.StatusOK, `{"id":"response","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`)}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream,
				toolCorrector: NewCodexToolCorrector(), openAITokenProvider: provider}
			c, _ := newTurnStateTestContext(t, 7, "refresh-race-source")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

			_, err := gateway.Forward(context.Background(), c, before, []byte(`{"model":"gpt-6-sol","stream":false,"input":"hello"}`))

			t.Logf("reads=%d refresh_calls=%d cache_writes=%d upstream_sent=%v error=%v", repo.reads, client.calls.Load(), cache.setCalled, upstream.lastReq != nil, err)
			require.EqualValues(t, 1, client.calls.Load())
			require.Zero(t, auxiliaryCalls.Load())
			if scenario.replace {
				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
				require.Nil(t, upstream.lastReq, "observing a different source must stop the old selection")
				require.Zero(t, cache.setCalled, "the rejected selection must not publish its old AT")
				require.Equal(t, 2, repo.reads, "a known source change must stop before a later read can obscure it")
				return
			}
			require.NoError(t, err, "ordinary refresh failure still permits the unexpired AT")
			require.Equal(t, 3, repo.reads, "the control must reach the failing version read")
			require.EqualValues(t, 1, cache.setCalled)
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, "Bearer "+before.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
		})
	}
}

func TestDeviceForwardTokenVersionRequiresConfirmedOwnerForRotation(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		unknownOwner bool
		rotate       bool
		pat          bool
	}{
		{name: "unknown unchanged", unknownOwner: true},
		{name: "unknown replacement", unknownOwner: true, rotate: true},
		{name: "unknown PAT replacement", unknownOwner: true, rotate: true, pat: true},
		{name: "confirmed owner rotation", rotate: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			before := deviceRefreshAccount()
			before.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
			if scenario.unknownOwner {
				delete(before.Credentials, "chatgpt_user_id")
			}
			if scenario.pat {
				before.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			}
			current := snapshotOAuthRefreshAccount(before)
			if scenario.rotate {
				// Management replacement need not increase _token_version.
				current.Credentials["access_token"] = "replacement-at"
				current.Credentials["refresh_token"] = "replacement-rt"
				current = adminUpdatedOpenAITestCredentials(t, before, current.Credentials)
			}
			repo := &shadowAttemptRepository{first: current, current: current}
			cache := newOpenAITokenCacheStub()
			upstream := &httpUpstreamRecorder{resp: encodingHTTP(http.StatusOK, `{"id":"response","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`)}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream,
				toolCorrector: NewCodexToolCorrector(), openAITokenProvider: NewOpenAITokenProvider(repo, cache, nil)}
			c, _ := newTurnStateTestContext(t, 7, "source-adoption")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)

			_, err := gateway.Forward(context.Background(), c, before, []byte(`{"model":"gpt-6-sol","stream":false,"input":"hello"}`))

			t.Logf("version_reads=%d upstream_sent=%v error=%v", repo.reads, upstream.lastReq != nil, err)
			require.Equal(t, 1, repo.reads, "the non-expiring cache miss must reach the existing token-version read")
			if scenario.unknownOwner && scenario.rotate {
				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
				require.Nil(t, upstream.lastReq, "an unconfirmed replacement must stop before HTTP send")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, "Bearer "+current.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
		})
	}
}
