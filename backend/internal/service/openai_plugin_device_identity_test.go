//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	pluginv1 "github.com/Wei-Shaw/sub2api/pkg/pluginapi/v1"
	"github.com/stretchr/testify/require"
)

type pluginDeviceIdentityRepo struct {
	*deviceRefreshRepo
	afterErrorCAS func()
}

func (r *pluginDeviceIdentityRepo) SetOpenAIDeviceRefreshErrorIfUnchanged(ctx context.Context, account *Account, reason string) (bool, error) {
	applied, err := r.deviceRefreshRepo.SetOpenAIDeviceRefreshErrorIfUnchanged(ctx, account, reason)
	if applied && err == nil && r.afterErrorCAS != nil {
		r.afterErrorCAS()
	}
	return applied, err
}

type pluginDeviceIdentityCache struct {
	*openAITokenCacheStub
}

func (c *pluginDeviceIdentityCache) DeleteAccessTokenIfEqual(_ context.Context, key, token string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens[key] == token {
		delete(c.tokens, key)
	}
	return nil
}

func TestPluginDeviceIdentityUsesWorkspaceLearnedByRefresh(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	account, repo := deviceLearningProvider(t, gateway, "workspace")
	proxyID := int64(41)
	account.ProxyID = &proxyID
	account.Proxy = &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.example.test", Port: 8080}
	repo.accountsByID[account.ID] = snapshotOAuthRefreshAccount(account)
	scope := newPluginAccountScope(pluginAccountScopeEntry{Platform: PlatformOpenAI, AccountType: AccountTypeOAuth})
	host := newPluginHostServiceServer("test.oauth.plugin", nil, gateway, scope)

	response, err := host.ResolveOutboundIdentity(context.Background(), &pluginv1.ResolveOutboundIdentityRequest{AccountId: account.ID})

	require.NoError(t, err)
	require.True(t, response.Found)
	require.Equal(t, "learned-at", response.Token)
	require.Equal(t, "owner-A", headersFromPlugin(response.Headers).Get("Chatgpt-Account-Id"))
	require.Equal(t, account.ID, response.AccountId)
	require.Equal(t, PlatformOpenAI, response.Platform)
	require.Equal(t, AccountTypeOAuth, response.AccountType)
	require.Equal(t, "http://proxy.example.test:8080", response.ProxyUrl)
	require.Equal(t, "learned-rt", repo.accountsByID[account.ID].GetOpenAIRefreshToken())
	require.Empty(t, account.GetChatGPTAccountID(), "the plugin initially selected an account without a workspace")
}

func TestPluginDeviceIdentityLateFailurePreservesReplacementToken(t *testing.T) {
	ctx := context.Background()
	original := deviceRefreshAccount()
	original.Schedulable = true
	delete(original.Credentials, "refresh_token")
	replacement := snapshotOAuthRefreshAccount(original)
	replacement.Credentials = map[string]any{
		"access_token":       "replacement-B-access",
		"refresh_token":      "replacement-B-refresh",
		"chatgpt_account_id": "workspace-B",
		"chatgpt_user_id":    "user-B",
		"expires_at":         time.Now().Add(time.Hour).Format(time.RFC3339),
	}
	repo := &pluginDeviceIdentityRepo{
		deviceRefreshRepo: newDeviceRefreshRepo(snapshotOAuthRefreshAccount(original)),
	}
	cache := &pluginDeviceIdentityCache{newOpenAITokenCacheStub()}
	provider := NewOpenAITokenProvider(repo, cache, nil)
	gateway := &OpenAIGatewayService{accountRepo: repo, openAITokenProvider: provider}
	provider.SetAccountRuntimeBlocker(gateway)
	scope := newPluginAccountScope(pluginAccountScopeEntry{Platform: PlatformOpenAI, AccountType: AccountTypeOAuth})
	host := newPluginHostServiceServer("test.oauth.plugin", nil, gateway, scope)
	request := &pluginv1.ResolveOutboundIdentityRequest{AccountId: original.ID}
	casObserved := false
	repo.afterErrorCAS = func() {
		// A's error CAS has completed. Before its local cleanup, the admin
		// finishes reauthorization and a second HostService call publishes B.
		require.Equal(t, StatusError, repo.accountsByID[original.ID].Status)
		require.NotEmpty(t, repo.accountsByID[original.ID].ErrorMessage)
		casObserved = true
		repo.accountsByID[original.ID] = snapshotOAuthRefreshAccount(replacement)
		current, err := host.ResolveOutboundIdentity(ctx, request)
		require.NoError(t, err)
		require.True(t, current.Found)
		require.Equal(t, replacement.GetOpenAIAccessToken(), current.Token)
	}

	response, err := host.ResolveOutboundIdentity(ctx, request)
	require.ErrorContains(t, err, "refresh_token is missing")
	require.Nil(t, response)
	require.True(t, casObserved)
	require.Equal(t, 1, repo.stateWrites)
	current, err := repo.GetByID(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, StatusActive, current.Status)
	require.Empty(t, current.ErrorMessage)
	require.Equal(t, replacement.Credentials, current.Credentials)
	require.False(t, gateway.isOpenAIAccountRequestRuntimeBlocked(current, ""))
	require.True(t, current.IsSchedulable())
	cached, err := cache.GetAccessToken(ctx, OpenAITokenCacheKey(original))
	require.NoError(t, err)
	require.Equal(t, replacement.GetOpenAIAccessToken(), cached, "A's late failure cleanup must retain B's published bearer")
	next, err := host.ResolveOutboundIdentity(ctx, request)
	require.NoError(t, err)
	require.True(t, next.Found)
	require.Equal(t, replacement.GetOpenAIAccessToken(), next.Token)
	require.Equal(t, "workspace-B", headersFromPlugin(next.Headers).Get("Chatgpt-Account-Id"))
}
