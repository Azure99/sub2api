//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type shadowAttemptRepository struct {
	AccountRepository
	first, current *Account
	reads          int
}

func (r *shadowAttemptRepository) GetByID(context.Context, int64) (*Account, error) {
	r.reads++
	if r.reads == 1 {
		return r.first, nil
	}
	return r.current, nil
}

func TestDeviceShadowAttemptKeepsAuthenticationAndReplayOwnerTogether(t *testing.T) {
	for _, test := range []struct {
		name         string
		parentMode   string
		cachedToken  string
		cacheHit     bool
		replacement  bool
		rotate       bool
		unknownOwner bool
		parentPAT    bool
		changeMode   bool
	}{
		{name: "replacement without token cache", replacement: true},
		{name: "replacement on token cache hit", replacement: true, cacheHit: true},
		{name: "same owner token rotation", rotate: true},
		{name: "same owner token cache hit", cacheHit: true},
		{name: "stale owner token cache", cachedToken: "previous-owner-at"},
		{name: "unknown owner replacement on cache hit", unknownOwner: true, replacement: true, cacheHit: true},
		{name: "unknown owner replacement on version read", unknownOwner: true, replacement: true, cachedToken: "stale-at"},
		{name: "OAuth to PAT on cache hit", changeMode: true, cacheHit: true},
		{name: "PAT to OAuth on cache hit", parentPAT: true, changeMode: true, cacheHit: true},
		{name: "same PAT mode on cache hit", parentPAT: true, cacheHit: true},
		{name: "parent off replacement without token cache", parentMode: "off", replacement: true},
		{name: "parent off replacement on token cache hit", parentMode: "off", replacement: true, cacheHit: true},
		{name: "parent off same owner token rotation", parentMode: "off", rotate: true},
		{name: "parent off same owner token cache hit", parentMode: "off", cacheHit: true},
		{name: "parent off stale owner token cache", parentMode: "off", cachedToken: "previous-owner-at"},
		{name: "parent off unknown replacement on version read", parentMode: "off", unknownOwner: true, replacement: true, cachedToken: "stale-at"},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := deviceRefreshAccount()
			if test.parentMode != "" {
				parent.Extra[codexFingerprintModeExtraKey] = test.parentMode
			}
			parent.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
			if test.unknownOwner {
				delete(parent.Credentials, "chatgpt_user_id")
			}
			if test.parentPAT {
				// Generic management accepts this future expiry on PAT credentials.
				parent.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			}
			current := snapshotOAuthRefreshAccount(parent)
			if test.replacement {
				if !test.unknownOwner {
					current.Credentials["chatgpt_account_id"] = "owner-B"
					current.Credentials["chatgpt_user_id"] = "user-B"
				}
				current.Credentials["access_token"] = "owner-B-at"
				current.Credentials["refresh_token"] = "owner-B-rt"
			} else if test.rotate {
				current.Credentials["access_token"] = "rotated-owner-A-at"
			}
			if test.changeMode {
				if test.parentPAT {
					delete(current.Credentials, "auth_mode")
				} else {
					current.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
				}
			} else if test.parentPAT {
				current.Credentials["auth_mode"] = "  PeRsOnAl_AcCeSs_ToKeN  "
			}
			if test.changeMode || test.unknownOwner || test.parentPAT {
				current = adminUpdatedOpenAITestCredentials(t, parent, current.Credentials)
			}
			repo := &shadowAttemptRepository{first: parent, current: current}
			shadow := &Account{ID: 932, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Extra: map[string]any{codexFingerprintModeExtraKey: "device"}}
			var tokenCache OpenAITokenCache
			if test.cacheHit || test.rotate || test.cachedToken != "" {
				cache := newOpenAITokenCacheStub()
				if test.cacheHit {
					cache.tokens[OpenAITokenCacheKey(parent)] = parent.GetOpenAIAccessToken()
				}
				if test.cachedToken != "" {
					cache.tokens[OpenAITokenCacheKey(parent)] = test.cachedToken
				}
				tokenCache = cache
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": {"application/json"}, "X-Codex-Turn-State": {"next-state"}},
				Body:   io.NopCloser(strings.NewReader(`{"id":"response","output":[],"usage":{"input_tokens":1,"output_tokens":0}}`))}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream,
				toolCorrector: NewCodexToolCorrector(), openAITokenProvider: NewOpenAITokenProvider(repo, tokenCache, nil)}
			c, _ := newTurnStateTestContext(t, 7, "session")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
			c.Request.Header.Set(openAICodexTurnStateHeader, "owner-A-state")
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			c.Set(codexAccountIdentitySourceContextKey, parent)
			svc.noteOpenAICodexTurnStateProvenance(c, shadow, "owner-A-state")

			_, err := svc.Forward(context.Background(), c, shadow,
				[]byte(`{"model":"gpt-6-sol","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`))
			if test.replacement || test.changeMode {
				t.Logf("parent_reads=%d upstream_sent=%v error=%v", repo.reads, upstream.lastReq != nil, err)
				require.GreaterOrEqual(t, repo.reads, 2, "the changed parent must have been read")
				require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
				require.Nil(t, upstream.lastReq, "a changed credential source must be rejected before any upstream send")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, "Bearer "+current.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
			require.Equal(t, parent.GetChatGPTAccountID(), upstream.lastReq.Header.Get("chatgpt-account-id"))
			require.Equal(t, "owner-A-state", upstream.lastReq.Header.Get(openAICodexTurnStateHeader))
			origin, ok := svc.openaiCodexTurnStateOrigins.Load(openAICodexTurnStateBlobKey("next-state"))
			require.True(t, ok)
			require.Equal(t, openAICodexTurnStateAuthOwner(c, shadow), origin.(openAICodexTurnStateOrigin).authOwner)
		})
	}
}

func TestDeviceShadowParentOffTokenReturnsKeepAttemptSource(t *testing.T) {
	for _, path := range []string{"version check", "refresh", "refresh lock wait", "legacy lock wait"} {
		for _, replacement := range []bool{false, true} {
			name := path + map[bool]string{false: "/same owner", true: "/different owner"}[replacement]
			t.Run(name, func(t *testing.T) {
				original := deviceRefreshAccount()
				original.Extra[codexFingerprintModeExtraKey] = "off"
				if path == "version check" {
					original.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				}
				current := snapshotOAuthRefreshAccount(original)
				current.Credentials["access_token"] = "current-owner-A-at"
				current.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				if replacement {
					current.Credentials["chatgpt_account_id"] = "owner-B"
					current.Credentials["chatgpt_user_id"] = "user-B"
					current.Credentials["access_token"] = "current-owner-B-at"
				}
				executor := &refreshAPIExecutorStub{needsRefresh: true, credentials: current.Credentials}
				durable := current
				if path == "refresh" {
					durable = snapshotOAuthRefreshAccount(original)
				}
				repo := newDeviceRefreshRepo(durable)
				cache := newOpenAITokenCacheStub()
				cache.tokens[OpenAITokenCacheKey(original)] = "unrelated-cached-token"
				cache.simulateLockRace = strings.Contains(path, "lock wait")
				provider := NewOpenAITokenProvider(repo, cache, nil)
				if path == "refresh" || path == "refresh lock wait" {
					provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, cache), executor)
				}
				shadow := &Account{ID: 932, ParentAccountID: &original.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Extra: map[string]any{codexFingerprintModeExtraKey: "device"}}
				ctx := withOpenAIAttemptCredentials(context.Background(), shadow, original)
				token, err := provider.GetAccessToken(ctx, original)
				if replacement {
					require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
					require.Empty(t, token)
				} else {
					require.NoError(t, err)
					require.Equal(t, current.GetOpenAIAccessToken(), token, "a cache wake-up must use the verified current row's token")
				}
				if path == "refresh" {
					require.Equal(t, 1, executor.refreshCalls)
				} else {
					require.Zero(t, executor.refreshCalls)
				}
			})
		}
	}
}

func TestDeviceAlphaSearchShadowAttemptKeepsAuthenticationTogether(t *testing.T) {
	for _, parentMode := range []string{"device", "off"} {
		for _, test := range []struct {
			name        string
			cacheHit    bool
			replacement bool
			rotate      bool
			parentPAT   bool
			changeMode  bool
		}{
			{name: "stable warm cache", cacheHit: true},
			{name: "replacement warm cache", cacheHit: true, replacement: true},
			{name: "replacement cold cache", replacement: true},
			{name: "same owner rotation", rotate: true},
			{name: "OAuth to PAT warm cache", cacheHit: true, changeMode: true},
			{name: "PAT to OAuth warm cache", cacheHit: true, parentPAT: true, changeMode: true},
		} {
			t.Run(parentMode+"/"+test.name, func(t *testing.T) {
				parent := deviceRefreshAccount()
				parent.Extra[codexFingerprintModeExtraKey] = parentMode
				parent.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
				if test.parentPAT {
					parent.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
				}
				current := snapshotOAuthRefreshAccount(parent)
				if test.replacement {
					current.Credentials["chatgpt_account_id"] = "owner-B"
					current.Credentials["chatgpt_user_id"] = "user-B"
					current.Credentials["access_token"] = "owner-B-at"
				} else if test.rotate {
					current.Credentials["access_token"] = "rotated-owner-A-at"
				}
				if test.changeMode {
					if test.parentPAT {
						delete(current.Credentials, "auth_mode")
					} else {
						current.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
					}
					current = adminUpdatedOpenAITestCredentials(t, parent, current.Credentials)
				}
				repo := &shadowAttemptRepository{first: parent, current: current}
				shadow := &Account{ID: 932, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Extra: map[string]any{codexFingerprintModeExtraKey: "device"}}
				cache := newOpenAITokenCacheStub()
				if test.cacheHit {
					cache.tokens[OpenAITokenCacheKey(parent)] = parent.GetOpenAIAccessToken()
				}
				upstream := &httpUpstreamRecorder{resp: encodingHTTP(http.StatusOK, `{"output":"search result","results":[]}`)}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream,
					openAITokenProvider: NewOpenAITokenProvider(repo, cache, nil)}
				c, _ := newTurnStateTestContext(t, 7, "session")
				c.Request.URL.Path = "/v1/alpha/search"
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
				c.Request.Header.Set("Originator", "codex_cli_rs")
				_, _, err := svc.ForwardAlphaSearch(context.Background(), c, shadow,
					[]byte(`{"model":"gpt-6-sol","commands":{"search_query":[{"q":"test query"}]}}`))
				if test.replacement || test.changeMode {
					t.Logf("parent_reads=%d upstream_sent=%v error=%v", repo.reads, upstream.lastReq != nil, err)
					require.GreaterOrEqual(t, repo.reads, 2, "the changed parent must have been read")
					require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
					require.Nil(t, upstream.lastReq, "a changed credential source must be rejected before alpha/search sends")
					return
				}
				require.NoError(t, err)
				require.NotNil(t, upstream.lastReq)
				require.Equal(t, "Bearer "+current.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
				require.Equal(t, parent.GetChatGPTAccountID(), upstream.lastReq.Header.Get("ChatGPT-Account-ID"))
			})
		}
	}
}
