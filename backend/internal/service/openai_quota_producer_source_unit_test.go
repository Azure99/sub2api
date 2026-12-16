//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestQuotaAgentResultsRetainEachSigningCredential(t *testing.T) {
	key, privateKey := newTestAgentIdentityKey(t)
	account := &Account{
		ID:       703,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"auth_mode":          OpenAIAuthModeAgentIdentity,
			"agent_runtime_id":   key.runtimeID,
			"agent_private_key":  privateKey,
			"task_id":            "prepared-agent-task",
			"chatgpt_account_id": "agent-workspace",
		},
	}
	repository := &credentialWriterRepository{current: snapshotOAuthRefreshAccount(account)}
	mainCredential := snapshotOAuthRefreshAccount(account)
	mainCredential.Credentials["task_id"] = "main-get-agent-task"
	cardCredential := snapshotOAuthRefreshAccount(account)
	cardCredential.Credentials["task_id"] = "card-get-agent-task"
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		if request.URL.Path == manualResetCreditsPath {
			require.Equal(t, "card-get-agent-task", decodeAgentAssertionTask(t, request.Header.Get("Authorization")))
			_, _ = response.Write([]byte(`{"available_count":0,"credits":[]}`))
			return
		}
		require.Equal(t, "main-get-agent-task", decodeAgentAssertionTask(t, request.Header.Get("Authorization")))
		repository.replace(cardCredential)
		_, _ = response.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	redirect := newQuotaRedirectingFactory(upstream)
	factory := func(proxyURL string) (*req.Client, error) {
		repository.replace(mainCredential)
		return redirect(proxyURL)
	}
	quota := NewOpenAIQuotaService(repository, nil, nil, factory, nil)

	usage, err := quota.QueryUsage(context.Background(), account.ID)

	require.NoError(t, err)
	require.Equal(t, "main-get-agent-task", usage.resultSource.Credential.GetCredential("task_id"))
	require.Equal(t, "card-get-agent-task", usage.RateLimitResetCredits.resultSource.Credential.GetCredential("task_id"))
	require.Empty(t, usage.resultSource.SentBearer)
	require.Empty(t, usage.RateLimitResetCredits.resultSource.SentBearer)
	require.Nil(t, OpenAIStrictResultSource(usage.resultSource))
	require.Equal(t, "prepared-agent-task", account.GetCredential("task_id"))
}

func TestQuotaAgentMainResultDoesNotReplacePreparedCardBearer(t *testing.T) {
	bearerAccount := quotaSourceTestAccount()
	bearerAccount.Extra["codex_fingerprint_mode"] = "off"
	bearerAccount.Credentials["access_token"] = "prepared-card-bearer"
	key, privateKey := newTestAgentIdentityKey(t)
	agentAccount := snapshotOAuthRefreshAccount(bearerAccount)
	agentAccount.Credentials = map[string]any{
		"auth_mode":          OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":   key.runtimeID,
		"agent_private_key":  privateKey,
		"task_id":            "main-request-agent-task",
		"chatgpt_account_id": bearerAccount.GetChatGPTAccountID(),
	}
	repository := &credentialWriterRepository{current: snapshotOAuthRefreshAccount(bearerAccount)}
	wireHeaders := make(chan http.Header, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		wireHeaders <- request.Header.Clone()
		response.Header().Set("Content-Type", "application/json")
		if request.URL.Path == manualResetCreditsPath {
			_, _ = response.Write([]byte(`{"available_count":0,"credits":[]}`))
			return
		}
		repository.replace(bearerAccount)
		_, _ = response.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	redirect := newQuotaRedirectingFactory(upstream)
	factory := func(proxyURL string) (*req.Client, error) {
		repository.replace(agentAccount)
		return redirect(proxyURL)
	}
	cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(bearerAccount): bearerAccount.GetOpenAIAccessToken()}}
	quota := NewOpenAIQuotaService(repository, nil, NewOpenAITokenProvider(repository, cache, nil), factory, nil)

	usage, err := quota.QueryUsage(context.Background(), bearerAccount.ID)

	require.NoError(t, err)
	require.Len(t, wireHeaders, 2)
	mainHeaders := <-wireHeaders
	cardHeaders := <-wireHeaders
	require.Equal(t, "main-request-agent-task", decodeAgentAssertionTask(t, mainHeaders.Get("Authorization")))
	require.Equal(t, "Bearer prepared-card-bearer", cardHeaders.Get("Authorization"))
	require.Equal(t, "main-request-agent-task", usage.resultSource.Credential.GetCredential("task_id"))
	require.Empty(t, usage.resultSource.SentBearer)
	cardSource := usage.RateLimitResetCredits.resultSource
	require.Equal(t, bearerAccount.Credentials, cardSource.Credential.Credentials)
	require.Equal(t, "prepared-card-bearer", cardSource.SentBearer)
	require.False(t, cardSource.Credential.IsOpenAIAgentIdentity())
}

func TestOpenAIReferralRejectsDeviceCredentialsAdoptedDuringLegacyPreparation(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		adoptAtCacheRead int
	}{
		{name: "eligibility query adopts device credentials", adoptAtCacheRead: 1},
		{name: "invite preparation adopts device credentials", adoptAtCacheRead: 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			capacity := 1
			client := &referralClientStub{eligibility: &OpenAIReferralEligibility{
				ShouldShow:            true,
				RemainingSendCapacity: &capacity,
			}}
			quota, _ := referralTestService(t, "plus", client)
			account := quotaSourceTestAccount()
			account.Extra["codex_fingerprint_mode"] = "off"
			account.Credentials["plan_type"] = "plus"
			account.Credentials["_token_version"] = time.Now().UnixMilli()
			repository := &credentialWriterRepository{current: snapshotOAuthRefreshAccount(account)}
			cacheReads := 0
			cache := &quotaVersionReadTokenCache{
				stubQuotaTokenCache: &stubQuotaTokenCache{tokens: map[string]string{}},
				beforeCacheMiss: func() {
					cacheReads++
					if cacheReads != scenario.adoptAtCacheRead {
						return
					}
					current, err := repository.GetByID(context.Background(), account.ID)
					require.NoError(t, err)
					current.Extra["codex_fingerprint_mode"] = "device"
					current.Credentials["access_token"] = "adopted-device-bearer"
					current.Credentials["_token_version"] = account.Credentials["_token_version"].(int64) + 1
					repository.replace(current)
				},
			}
			client.onQuery = func() {
				if scenario.adoptAtCacheRead != 1 {
					return
				}
				current, err := repository.GetByID(context.Background(), account.ID)
				require.NoError(t, err)
				current.Extra["codex_fingerprint_mode"] = "off"
				repository.replace(current)
			}
			quota.accountRepo = repository
			quota.tokenProvider = NewOpenAITokenProvider(repository, cache, nil)

			result, err := quota.SendReferralInvite(context.Background(), account.ID, OpenAIReferralSendRequest{
				Email:     "friend@example.com",
				ProgramID: openAIReferralConsumer,
				Confirmed: true,
			})

			require.Equal(t, "OPENAI_REFERRAL_SOURCE_CHANGED", infraerrors.Reason(err))
			require.Nil(t, result)
			require.Equal(t, 2, cacheReads)
			require.Len(t, client.calls, 1, "only the eligibility query may reach the referral client")
			require.Empty(t, client.emails)
		})
	}
}
