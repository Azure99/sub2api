//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// The gateway still builds and compresses its real request. Only the final
// socket destination is redirected to a local server for header observation.
type bridgeOwnerSocketUpstream struct {
	client   *http.Client
	endpoint *url.URL
}

func (upstream *bridgeOwnerSocketUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	localRequest := request.Clone(request.Context())
	localURL := *request.URL
	localURL.Scheme = upstream.endpoint.Scheme
	localURL.Host = upstream.endpoint.Host
	localRequest.URL = &localURL
	return upstream.client.Do(localRequest)
}

func (upstream *bridgeOwnerSocketUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxyURL, accountID, concurrency)
}

func newBridgeOwnerSocketGateway(t *testing.T) (*OpenAIGatewayService, <-chan http.Header) {
	t.Helper()
	received := make(chan http.Header, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		received <- request.Header.Clone()
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.Header().Set(openAICodexTurnStateHeader, "bridge-owner-state")
		_, _ = io.WriteString(writer, bufferedItemsSSE(bufferedHostedItemsCompleted))
	}))
	t.Cleanup(server.Close)
	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	gateway := &OpenAIGatewayService{
		cfg: &config.Config{},
		httpUpstream: &bridgeOwnerSocketUpstream{
			client:   server.Client(),
			endpoint: endpoint,
		},
	}
	t.Cleanup(gateway.CloseOpenAIWSPool)
	return gateway, received
}

const bridgeOwnerMessagesBody = `{
  "model": "gpt-6.2-sol",
  "stream": false,
  "max_tokens": 64,
  "messages": [
    {
      "role": "user",
      "content": "continue"
    }
  ]
}`

func TestDeviceMessagesContinuationUsesActualOwnerAtSocket(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		shadow           bool
		initialUser      string
		initialWorkspace string
		replacementUser  string
		unknownUser      bool
		wantState        string
	}{
		{
			name:      "direct same owner token rotation",
			wantState: "bridge-owner-state",
		},
		{
			name:            "direct replacement owner",
			replacementUser: "replacement-user",
		},
		{
			name:        "direct unknown owner",
			unknownUser: true,
		},
		{
			name:        "blank owner cannot establish a continuation binding",
			initialUser: " \t ",
		},
		{
			name:             "blank workspace cannot establish a continuation binding",
			initialWorkspace: " \t ",
		},
		{
			name:      "shadow same parent owner token rotation",
			shadow:    true,
			wantState: "bridge-owner-state",
		},
		{
			name:            "shadow replacement parent owner",
			shadow:          true,
			replacementUser: "replacement-user",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			gateway, received := newBridgeOwnerSocketGateway(t)
			credential := openAITokenSourceAccount()
			if scenario.initialUser != "" {
				credential.Credentials["chatgpt_user_id"] = scenario.initialUser
			}
			if scenario.initialWorkspace != "" {
				credential.Credentials["chatgpt_account_id"] = scenario.initialWorkspace
			}
			selected := credential
			if scenario.shadow {
				selected = snapshotOAuthRefreshAccount(credential)
				selected.ID++
				selected.ParentAccountID = &credential.ID
				selected.QuotaDimension = "spark"
				selected.Credentials = nil
				gateway.accountRepo = &httpRecoveryReadRepository{
					accounts: map[int64]*Account{
						selected.ID:   selected,
						credential.ID: credential,
					},
				}
			}
			forward := func() http.Header {
				requestContext, _ := nativeHTTPContext([]byte(bridgeOwnerMessagesBody))
				requestContext.Request.URL.Path = "/v1/messages"
				result, err := gateway.ForwardAsAnthropic(context.Background(), requestContext, selected, []byte(bridgeOwnerMessagesBody), "bridge-owner-cache", "")
				require.NoError(t, err)
				require.NotNil(t, result)
				return <-received
			}
			require.Empty(t, forward().Get(openAICodexTurnStateHeader))
			credential.Credentials["access_token"] = "rotated-owner-token"
			if scenario.replacementUser != "" {
				credential.Credentials["chatgpt_user_id"] = scenario.replacementUser
			}
			if scenario.unknownUser {
				delete(credential.Credentials, "chatgpt_user_id")
			}
			wire := forward()
			require.Equal(t, "Bearer rotated-owner-token", wire.Get("Authorization"))
			require.Equal(t, scenario.wantState, wire.Get(openAICodexTurnStateHeader))
		})
	}
}

func TestDeviceMessagesInternalContinuationDoesNotAuthorizeNativeEcho(t *testing.T) {
	gateway, received := newBridgeOwnerSocketGateway(t)
	account := openAITokenSourceAccount()
	body := []byte(bridgeOwnerMessagesBody)
	requestContext, recorder := nativeHTTPContext(body)
	_, err := gateway.ForwardAsAnthropic(context.Background(), requestContext, account, body, "bridge-only-cache", "")
	require.NoError(t, err)
	require.Empty(t, (<-received).Get(openAICodexTurnStateHeader))
	require.Empty(t, recorder.Header().Get(openAICodexTurnStateHeader))

	chatBody := []byte(`{
	  "model": "gpt-6.2-sol",
	  "stream": false,
	  "messages": [
	    {
	      "role": "user",
	      "content": "continue"
	    }
	  ]
	}`)
	requestContext, _ = nativeHTTPContext(chatBody)
	requestContext.Request.Header.Set(openAICodexTurnStateHeader, "bridge-owner-state")
	_, err = gateway.ForwardAsChatCompletions(context.Background(), requestContext, account, chatBody, "", "")
	require.NoError(t, err)
	require.Empty(t, (<-received).Get(openAICodexTurnStateHeader), "an internal bridge binding cannot authorize a client echo")
}

func TestDeviceHTTPNativeTurnStateRejectsBlankOwnerAtSocket(t *testing.T) {
	gateway, received := newBridgeOwnerSocketGateway(t)
	account := openAITokenSourceAccount()
	account.Credentials["chatgpt_user_id"] = " \t "
	body := []byte(`{
	  "model": "gpt-6.2-sol",
	  "stream": false,
	  "input": "hello"
	}`)
	requestContext, recorder := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Empty(t, (<-received).Get(openAICodexTurnStateHeader))
	require.Equal(t, "bridge-owner-state", recorder.Header().Get(openAICodexTurnStateHeader))

	requestContext, _ = nativeHTTPContext(body)
	requestContext.Request.Header.Set(openAICodexTurnStateHeader, "bridge-owner-state")
	_, err = gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Empty(t, (<-received).Get(openAICodexTurnStateHeader), "a delivered blob still needs a confirmed owner")
}

func TestDeviceHTTPCipherRecoveryDoesNotRememberLineageForBlankOwner(t *testing.T) {
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(attempt int) *http.Response {
			if attempt == 1 {
				return nativeHTTPJSONResponse(http.StatusBadRequest, `{
				  "error": {
				    "type": "invalid_request_error",
				    "code": "invalid_encrypted_content",
				    "message": "The encrypted content could not be verified."
				  }
				}`)
			}
			return nativeHTTPSSEReply(bufferedItemsSSE(bufferedHostedItemsCompleted))
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	account := openAITokenSourceAccount()
	account.Credentials["chatgpt_user_id"] = " \t "
	body := []byte(`{
	  "model": "gpt-6.2-sol",
	  "stream": false,
	  "input": [
	    {
	      "type": "reasoning",
	      "id": "rs_unknown_owner",
	      "summary": [],
	      "encrypted_content": "unknown-owner-cipher",
	      "content": [
	        {
	          "type": "reasoning_text",
	          "text": "preserved reasoning"
	        }
	      ]
	    },
	    {
	      "type": "message",
	      "role": "user",
	      "content": "continue"
	    }
	  ]
	}`)
	requestContext, _ := nativeHTTPContext(body)
	_, err := gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 2)
	require.False(t, gjson.GetBytes(upstream.requests[1].body, "input.0.encrypted_content").Exists())

	requestContext, _ = nativeHTTPContext(body)
	_, err = gateway.Forward(context.Background(), requestContext, account, body)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 3)
	require.Equal(t, "unknown-owner-cipher", gjson.GetBytes(upstream.requests[2].body, "input.0.encrypted_content").String())
}

func TestDeviceMessagesContinuationRetainsOwnerWhenOtherBindingFieldsChange(t *testing.T) {
	gateway := &OpenAIGatewayService{}
	t.Cleanup(gateway.CloseOpenAIWSPool)
	owner := openAITokenSourceAccount()
	replacement := snapshotOAuthRefreshAccount(owner)
	replacement.Credentials["chatgpt_user_id"] = "replacement-user"
	requestContext, _ := nativeHTTPContext(nil)
	ctx := context.Background()
	const cacheKey = "binding-fields-cache"
	const state = "original-owner-state"
	gateway.bindOpenAICompatSessionTurnState(ctx, requestContext, owner, cacheKey, state)

	gateway.bindOpenAICompatSessionResponseID(ctx, requestContext, replacement, cacheKey, "replacement-response")
	require.Empty(t, gateway.getOpenAICompatSessionTurnState(ctx, requestContext, replacement, cacheKey))
	require.Equal(t, state, gateway.getOpenAICompatSessionTurnState(ctx, requestContext, owner, cacheKey))

	gateway.disableOpenAICompatSessionContinuation(ctx, requestContext, replacement, cacheKey)
	require.Empty(t, gateway.getOpenAICompatSessionTurnState(ctx, requestContext, replacement, cacheKey))
	require.Equal(t, state, gateway.getOpenAICompatSessionTurnState(ctx, requestContext, owner, cacheKey))

	gateway.deleteOpenAICompatSessionResponseID(ctx, requestContext, replacement, cacheKey)
	require.Empty(t, gateway.getOpenAICompatSessionTurnState(ctx, requestContext, replacement, cacheKey))
	require.Equal(t, state, gateway.getOpenAICompatSessionTurnState(ctx, requestContext, owner, cacheKey))
}

type identityRefreshRepository struct {
	*refreshAPIAccountRepo
}

func (repository *identityRefreshRepository) GetByID(ctx context.Context, id int64) (*Account, error) {
	account, err := repository.refreshAPIAccountRepo.GetByID(ctx, id)
	return snapshotOAuthRefreshAccount(account), err
}

func (repository *identityRefreshRepository) UpdateOpenAIDeviceRefreshIfUnchanged(ctx context.Context, id int64, expected map[string]any, expectedProxy *int64, credentials map[string]any, _ map[string]any) (bool, error) {
	merged := MergeCredentials(repository.account.Credentials, credentials)
	return repository.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, &Account{ID: id, Credentials: expected, ProxyID: expectedProxy}, merged)
}

func newIdentityLearningProvider(t *testing.T) (*Account, *identityRefreshRepository, *OpenAITokenProvider) {
	t.Helper()
	selected := openAITokenSourceAccount()
	selected.Credentials["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	delete(selected.Credentials, "chatgpt_account_id")
	delete(selected.Credentials, "chatgpt_user_id")
	repository := &identityRefreshRepository{
		refreshAPIAccountRepo: &refreshAPIAccountRepo{account: snapshotOAuthRefreshAccount(selected)},
	}
	executor := &refreshAPIExecutorStub{
		needsRefresh: true,
		credentials: MergeCredentials(selected.Credentials, map[string]any{
			"access_token":       "learned-owner-token",
			"refresh_token":      "learned-refresh-token",
			"expires_at":         time.Now().Add(time.Hour).Format(time.RFC3339),
			"chatgpt_account_id": "learned-workspace",
			"chatgpt_user_id":    "learned-user",
		}),
	}
	api := NewOAuthRefreshAPI(repository, nil)
	oauth := NewOpenAIOAuthService(nil, nil)
	oauth.deviceRefreshAPI = api
	t.Cleanup(oauth.Stop)
	provider := NewOpenAITokenProvider(repository, nil, oauth)
	provider.SetRefreshAPI(api, executor)
	return selected, repository, provider
}

func TestDeviceMessagesContinuationBindsTheOwnerLearnedByItsGetter(t *testing.T) {
	selected, repository, provider := newIdentityLearningProvider(t)
	gateway, received := newBridgeOwnerSocketGateway(t)
	gateway.accountRepo = repository
	gateway.openAITokenProvider = provider
	forward := func(account *Account) http.Header {
		requestContext, _ := nativeHTTPContext([]byte(bridgeOwnerMessagesBody))
		_, err := gateway.ForwardAsAnthropic(context.Background(), requestContext, account, []byte(bridgeOwnerMessagesBody), "learned-owner-cache", "")
		require.NoError(t, err)
		return <-received
	}
	first := forward(selected)
	require.Equal(t, "Bearer learned-owner-token", first.Get("Authorization"))
	require.Equal(t, "learned-workspace", first.Get("ChatGPT-Account-ID"))
	require.Empty(t, first.Get(openAICodexTurnStateHeader))
	require.Empty(t, selected.GetChatGPTUserID())
	current, err := repository.GetByID(context.Background(), selected.ID)
	require.NoError(t, err)
	require.Equal(t, "bridge-owner-state", forward(current).Get(openAICodexTurnStateHeader))
}

func TestPluginOutboundIdentityUsesTheBearerCredentialSnapshot(t *testing.T) {
	selected, repository, provider := newIdentityLearningProvider(t)
	gateway := &OpenAIGatewayService{
		accountRepo:         repository,
		openAITokenProvider: provider,
	}
	scope := newPluginAccountScope(pluginAccountScopeEntry{
		Platform:    PlatformOpenAI,
		AccountType: AccountTypeOAuth,
	})
	identity, err := gateway.ResolvePluginOutboundIdentity(context.Background(), scope, selected.ID)
	require.NoError(t, err)
	require.NotNil(t, identity)
	require.Equal(t, "learned-owner-token", identity.Token)
	require.Equal(t, "learned-workspace", identity.Headers.Get("ChatGPT-Account-ID"))
	require.Equal(t, selected.ID, identity.AccountID)
	require.Empty(t, selected.GetChatGPTAccountID())
}

func TestPluginOutboundIdentityKeepsLegacyCacheSemanticsOutsideDeviceMode(t *testing.T) {
	for _, scenario := range []struct {
		name            string
		fingerprintMode string
		authMode        string
	}{
		{
			name:            "non-device OAuth",
			fingerprintMode: "off",
		},
		{
			name:            "non-device PAT",
			fingerprintMode: "off",
			authMode:        OpenAIAuthModePersonalAccessToken,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = scenario.fingerprintMode
			if scenario.authMode != "" {
				account.Credentials["auth_mode"] = scenario.authMode
			}
			repository := &openAITokenSourceReadRepository{account: account}
			cache := newOpenAITokenCacheStub()
			cache.tokens[OpenAITokenCacheKey(account)] = "legacy-cached-access-token"
			gateway := &OpenAIGatewayService{
				accountRepo:         repository,
				openAITokenProvider: NewOpenAITokenProvider(repository, cache, nil),
			}
			scope := newPluginAccountScope(pluginAccountScopeEntry{
				Platform:    PlatformOpenAI,
				AccountType: AccountTypeOAuth,
			})
			identity, err := gateway.ResolvePluginOutboundIdentity(context.Background(), scope, account.ID)
			require.NoError(t, err)
			require.NotNil(t, identity)
			require.Equal(t, "legacy-cached-access-token", identity.Token)
			require.Equal(t, account.GetChatGPTAccountID(), identity.Headers.Get("ChatGPT-Account-ID"))
		})
	}
}

func TestPluginDevicePATIgnoresThePriorOwnersCachedBearer(t *testing.T) {
	current := openAITokenSourceAccount()
	current.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
	delete(current.Credentials, "refresh_token")
	current.Credentials["access_token"] = "replacement-owner-pat"
	current.Credentials["chatgpt_user_id"] = "replacement-user"
	current.Credentials["chatgpt_account_id"] = "replacement-workspace"
	repository := &openAITokenSourceReadRepository{account: current}
	cache := newOpenAITokenCacheStub()
	cache.tokens[OpenAITokenCacheKey(current)] = "prior-owner-pat"
	gateway := &OpenAIGatewayService{
		accountRepo:         repository,
		openAITokenProvider: NewOpenAITokenProvider(repository, cache, nil),
	}
	scope := newPluginAccountScope(pluginAccountScopeEntry{Platform: PlatformOpenAI, AccountType: AccountTypeOAuth})

	identity, err := gateway.ResolvePluginOutboundIdentity(context.Background(), scope, current.ID)

	require.NoError(t, err)
	require.NotNil(t, identity)
	require.Equal(t, current.GetOpenAIAccessToken(), identity.Token)
	require.Equal(t, current.GetChatGPTAccountID(), identity.Headers.Get("ChatGPT-Account-ID"))
}

func TestPluginDevicePATRejectsOwnerChangeDuringVersionLookup(t *testing.T) {
	selected := openAITokenSourceAccount()
	selected.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
	delete(selected.Credentials, "refresh_token")
	current := snapshotOAuthRefreshAccount(selected)
	current.Credentials["access_token"] = "replacement-owner-pat"
	current.Credentials["chatgpt_user_id"] = "replacement-user"
	current.Credentials["chatgpt_account_id"] = "replacement-workspace"
	const replacementTokenVersion int64 = 1
	current.Credentials["_token_version"] = replacementTokenVersion
	directory := &openAITokenSourceReadRepository{account: selected}
	durable := &openAITokenSourceReadRepository{account: current}
	gateway := &OpenAIGatewayService{
		accountRepo:         directory,
		openAITokenProvider: NewOpenAITokenProvider(durable, newOpenAITokenCacheStub(), nil),
	}
	scope := newPluginAccountScope(pluginAccountScopeEntry{Platform: PlatformOpenAI, AccountType: AccountTypeOAuth})

	identity, err := gateway.ResolvePluginOutboundIdentity(context.Background(), scope, selected.ID)

	require.ErrorIs(t, err, errOpenAIDeviceRefreshStateChanged)
	require.Nil(t, identity)
}

func TestPluginDevicePATUsesTheBearerCredentialSnapshot(t *testing.T) {
	const priorToken = "same-owner-prior-pat"
	const currentToken = "same-owner-current-pat"
	for _, scenario := range []struct {
		name                string
		directoryHasCurrent bool
		cachedToken         string
	}{
		{name: "cache matches current row", directoryHasCurrent: true, cachedToken: currentToken},
		{name: "cache predates current row", directoryHasCurrent: true, cachedToken: priorToken},
		{name: "version reread adopts current token and headers"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			prior := openAITokenSourceAccount()
			prior.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
			delete(prior.Credentials, "refresh_token")
			prior.Credentials["access_token"] = priorToken
			prior.Credentials["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			current := snapshotOAuthRefreshAccount(prior)
			current.Credentials["access_token"] = currentToken
			const currentTokenVersion int64 = 1
			current.Credentials["_token_version"] = currentTokenVersion
			current.Credentials["chatgpt_account_is_fedramp"] = true
			directoryAccount := prior
			if scenario.directoryHasCurrent {
				directoryAccount = current
			}
			directory := &openAITokenSourceReadRepository{account: directoryAccount}
			durable := &openAITokenSourceReadRepository{account: current}
			cache := newOpenAITokenCacheStub()
			if scenario.cachedToken != "" {
				cache.tokens[OpenAITokenCacheKey(current)] = scenario.cachedToken
			}
			executor := &refreshAPIExecutorStub{needsRefresh: true, err: errors.New("PAT must not use RT refresh")}
			provider := NewOpenAITokenProvider(durable, cache, nil)
			provider.SetRefreshAPI(NewOAuthRefreshAPI(durable, nil), executor)
			gateway := &OpenAIGatewayService{accountRepo: directory, openAITokenProvider: provider}
			scope := newPluginAccountScope(pluginAccountScopeEntry{Platform: PlatformOpenAI, AccountType: AccountTypeOAuth})

			identity, err := gateway.ResolvePluginOutboundIdentity(context.Background(), scope, current.ID)

			require.NoError(t, err)
			require.NotNil(t, identity)
			require.Equal(t, currentToken, identity.Token)
			require.Equal(t, current.GetChatGPTAccountID(), identity.Headers.Get("ChatGPT-Account-ID"))
			require.Equal(t, "true", identity.Headers.Get("X-OpenAI-FedRAMP"))
			require.Zero(t, executor.refreshCalls)
		})
	}
}
