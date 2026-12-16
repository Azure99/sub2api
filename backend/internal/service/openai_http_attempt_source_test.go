//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type nativeHTTPAuthChangingTokenCache struct {
	*openAITokenCacheStub
	onBearerRead func()
}

func (cache *nativeHTTPAuthChangingTokenCache) GetAccessToken(ctx context.Context, key string) (string, error) {
	token, err := cache.openAITokenCacheStub.GetAccessToken(ctx, key)
	if err == nil && token != "" {
		cache.onBearerRead()
	}
	return token, err
}

func TestNativeHTTPCompatibilityRetryRestoresTheOriginalBearerSourceAfterAgent(t *testing.T) {
	key, privateKey := newTestAgentIdentityKey(t)
	bearerParent := openAITokenSourceAccount()
	bearerParent.Extra[codexFingerprintModeExtraKey] = "off"
	agentParent := snapshotOAuthRefreshAccount(bearerParent)
	agentParent.Credentials = map[string]any{
		"auth_mode":          OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":   key.runtimeID,
		"agent_private_key":  privateKey,
		"task_id":            key.taskID,
		"chatgpt_account_id": bearerParent.GetChatGPTAccountID(),
	}
	selected := snapshotOAuthRefreshAccount(bearerParent)
	selected.ID++
	selected.ParentAccountID = &bearerParent.ID
	selected.Credentials = map[string]any{}
	repository := &httpRecoveryReadRepository{
		accounts: map[int64]*Account{
			bearerParent.ID: bearerParent,
			selected.ID:     selected,
		},
	}
	cache := &nativeHTTPAuthChangingTokenCache{
		openAITokenCacheStub: newOpenAITokenCacheStub(),
		onBearerRead: func() {
			repository.accounts[bearerParent.ID] = agentParent
		},
	}
	cache.tokens[OpenAITokenCacheKey(bearerParent)] = bearerParent.GetOpenAIAccessToken()
	upstream := &nativeHTTPRecordingUpstream{
		t: t,
		reply: func(attempt int) *http.Response {
			if attempt == 1 {
				repository.accounts[bearerParent.ID] = bearerParent
				return nativeHTTPJSONResponse(http.StatusBadRequest, `{"error":{"code":"unknown_parameter","message":"Unknown parameter: 'input[0].namespace'.","param":"input[0].namespace"}}`)
			}
			return nativeHTTPJSONResponse(http.StatusOK, `{"id":"resp_auth_retry","usage":{"input_tokens":1,"output_tokens":1}}`)
		},
	}
	gateway := &OpenAIGatewayService{
		cfg:                 &config.Config{},
		accountRepo:         repository,
		openAITokenProvider: NewOpenAITokenProvider(repository, cache, nil),
		httpUpstream:        upstream,
	}
	body := []byte(`{
	  "model": "gpt-5.4",
	  "stream": false,
	  "input": [{"type":"function_call_output","name":"automation_update","namespace":"codex_app","output":"standalone native input"}]
	}`)
	requestContext, _ := nativeHTTPContext(body)
	requestContext.Request.Header.Set("User-Agent", "compatibility-client/1.0")

	result, err := gateway.Forward(context.Background(), requestContext, selected, body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.requests, 2)
	require.Equal(t, key.taskID, decodeAgentAssertionTask(t, upstream.requests[0].headers.Get("Authorization")))
	require.Equal(t, "Bearer "+bearerParent.GetOpenAIAccessToken(), upstream.requests[1].headers.Get("Authorization"))
	require.Equal(t, "codex_app", gjson.GetBytes(upstream.requests[0].body, "input.0.namespace").String())
	require.False(t, gjson.GetBytes(upstream.requests[1].body, "input.0.namespace").Exists())
	require.EqualValues(t, 1, cache.getCalled)
	require.NotNil(t, result.ResultSource)
	require.Nil(t, OpenAIStrictResultSource(result.ResultSource))
	require.Equal(t, bearerParent.GetOpenAIAccessToken(), result.ResultSource.SentBearer)
	require.False(t, result.ResultSource.Credential.IsOpenAIAgentIdentity())
	require.Equal(t, bearerParent.ID, result.ResultSource.Credential.ID)
	require.Equal(t, bearerParent.GetOpenAIAccessToken(), result.ResultSource.Credential.GetOpenAIAccessToken())
}
