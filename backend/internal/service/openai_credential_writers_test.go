//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// This repository models concurrent account edits; PostgreSQL tests cover the
// actual conditional write and metadata merge transactions.
type credentialWriterRepository struct {
	AccountRepository
	OpenAIResultRepository
	OpenAIOAuthRefreshSuccessRepository
	mu       sync.Mutex
	current  *Account
	readErr  error
	writeErr error
}

func (repository *credentialWriterRepository) GetByID(context.Context, int64) (*Account, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	return snapshotOAuthRefreshAccount(repository.current), repository.readErr
}

func (repository *credentialWriterRepository) replace(account *Account) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.current = snapshotOAuthRefreshAccount(account)
}

func (repository *credentialWriterRepository) UpdateCredentials(_ context.Context, _ int64, credentials map[string]any) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.writeErr != nil {
		return repository.writeErr
	}
	repository.current.Credentials = shallowCopyMap(credentials)
	return nil
}

func (repository *credentialWriterRepository) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, expected *Account, credentials map[string]any) (bool, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.writeErr != nil {
		return false, repository.writeErr
	}
	if !reflect.DeepEqual(repository.current.Credentials, expected.Credentials) {
		return false, nil
	}
	if !matchOpenAIResultRoute(expected, repository.current) {
		return false, nil
	}
	repository.current.Credentials = shallowCopyMap(credentials)
	return true, nil
}

func (repository *credentialWriterRepository) MergeOpenAIResultPATMetadata(_ context.Context, source *OpenAIResultSource, updates map[string]any) (OpenAIResultWrite, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.writeErr != nil {
		return OpenAIResultWrite{}, repository.writeErr
	}
	if !MatchOpenAIResultSource(source, repository.current, repository.current, OpenAIResultMatchAccessToken) {
		return OpenAIResultWrite{}, nil
	}
	for key, value := range updates {
		repository.current.Credentials[key] = value
	}
	return OpenAIResultWrite{Matched: true}, nil
}

func TestAgentTaskRegistrationKeepsConcurrentAuthorization(t *testing.T) {
	for _, scenario := range []string{"stable", "reauthorized during registration", "fingerprint mode changed during registration", "mode changed before registration", "reread failed", "save failed"} {
		t.Run(scenario, func(t *testing.T) {
			key, privateKey := newTestAgentIdentityKey(t)
			account := &Account{ID: 9013, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
				"auth_mode":         OpenAIAuthModeAgentIdentity,
				"agent_runtime_id":  key.runtimeID,
				"agent_private_key": privateKey,
			}}
			originalCredentials := shallowCopyMap(account.Credentials)
			repository := &credentialWriterRepository{current: snapshotOAuthRefreshAccount(account)}
			replacement := snapshotOAuthRefreshAccount(account)
			replacement.Credentials = map[string]any{"access_token": "replacement-access", "refresh_token": "replacement-refresh"}
			if scenario == "fingerprint mode changed during registration" {
				replacement.Credentials = shallowCopyMap(account.Credentials)
				replacement.Extra = map[string]any{codexFingerprintModeExtraKey: "device"}
			}
			if scenario == "mode changed before registration" {
				repository.replace(replacement)
			}
			if scenario == "reread failed" {
				repository.readErr = errors.New("account read failed")
			}
			if scenario == "save failed" {
				repository.writeErr = errors.New("credential write failed")
			}
			registerCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				registerCalls++
				if scenario == "reauthorized during registration" || scenario == "fingerprint mode changed during registration" {
					repository.replace(replacement)
				}
				_, _ = io.WriteString(writer, `{"task_id":"registered-task"}`)
			}))
			t.Cleanup(server.Close)
			previousURL := openAIAgentIdentityAuthAPIBaseURL
			openAIAgentIdentityAuthAPIBaseURL = server.URL
			t.Cleanup(func() { openAIAgentIdentityAuthAPIBaseURL = previousURL })
			invalidator := &agentIdentityWSInvalidationRecorder{}

			headers, err := buildAgentIdentityAuthenticationHeaders(context.Background(), repository, invalidator, &sync.Mutex{}, account)

			if scenario == "stable" {
				require.NoError(t, err)
				require.Equal(t, "registered-task", decodeAgentAssertionTask(t, headers.Get("Authorization")))
				require.Equal(t, "registered-task", account.GetCredential("task_id"))
				require.Equal(t, "registered-task", repository.current.GetCredential("task_id"))
				require.Equal(t, []int64{account.ID}, invalidator.accountIDs)
				return
			}
			require.Error(t, err)
			require.Nil(t, headers, "failed registration cannot construct an old assertion")
			require.Equal(t, originalCredentials, account.Credentials)
			require.Empty(t, invalidator.accountIDs)
			if scenario == "mode changed before registration" || scenario == "reread failed" {
				require.Zero(t, registerCalls)
			} else {
				require.Equal(t, 1, registerCalls)
			}
			if scenario == "reauthorized during registration" || scenario == "mode changed before registration" || scenario == "fingerprint mode changed during registration" {
				require.Equal(t, replacement.Credentials, repository.current.Credentials)
			} else {
				require.Equal(t, originalCredentials, repository.current.Credentials)
			}
		})
	}
}

func TestLegacyPATMetadataUsesActualBearerAndPreservesCurrentCredentials(t *testing.T) {
	for _, scenario := range []string{"stable", "stored PAT has trailing whitespace", "reauthorized during whoami", "configuration edited during whoami", "cache bearer differs"} {
		t.Run(scenario, func(t *testing.T) {
			account := openAITokenSourceAccount()
			account.Extra[codexFingerprintModeExtraKey] = "off"
			account.Credentials = map[string]any{"auth_mode": OpenAIAuthModePersonalAccessToken, "access_token": "at-original-pat"}
			if scenario == "stored PAT has trailing whitespace" {
				account.Credentials["access_token"] = "at-original-pat \t"
			}
			originalCredentials := shallowCopyMap(account.Credentials)
			repository := &credentialWriterRepository{current: snapshotOAuthRefreshAccount(account)}
			replacement := snapshotOAuthRefreshAccount(account)
			if scenario == "reauthorized during whoami" {
				replacement.Extra[codexFingerprintModeExtraKey] = "device"
				replacement.Credentials = map[string]any{"access_token": "reauthorized-access", "refresh_token": "reauthorized-refresh"}
			}
			if scenario == "configuration edited during whoami" {
				replacement.Credentials["model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4-mini"}
			}
			var whoamiCalls atomic.Int32
			var whoamiAuthorization atomic.Value
			whoami := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				whoamiCalls.Add(1)
				whoamiAuthorization.Store(request.Header.Get("Authorization"))
				if scenario == "reauthorized during whoami" || scenario == "configuration edited during whoami" {
					repository.replace(replacement)
				}
				writer.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(writer, `{"email":"fixture@example.test","chatgpt_account_id":"validated-workspace","chatgpt_user_id":"validated-user","chatgpt_plan_type":"plus","chatgpt_account_is_fedramp":false}`)
			}))
			t.Cleanup(whoami.Close)
			previousURL := openAICodexPATWhoamiURL
			openAICodexPATWhoamiURL = whoami.URL
			t.Cleanup(func() { openAICodexPATWhoamiURL = previousURL })
			oauth := NewOpenAIOAuthService(nil, nil)
			t.Cleanup(oauth.Stop)
			cache := newOpenAITokenCacheStub()
			if scenario == "cache bearer differs" {
				cache.tokens[OpenAITokenCacheKey(account)] = "at-different-cached-pat"
			}
			if scenario == "stored PAT has trailing whitespace" {
				cache.tokens[OpenAITokenCacheKey(account)] = "at-original-pat"
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(bytes.NewBufferString(alphaSearchResponsesSSE("metadata search"))),
			}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repository, httpUpstream: upstream,
				openAITokenProvider: NewOpenAITokenProvider(repository, cache, oauth)}
			body := []byte(`{"model":"gpt-5.4","commands":{"search_query":[{"q":"metadata source"}]}}`)
			requestContext, _ := gin.CreateTestContext(httptest.NewRecorder())
			requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))

			result, source, err := gateway.ForwardAlphaSearch(context.Background(), requestContext, account, body)

			if scenario == "reauthorized during whoami" || scenario == "cache bearer differs" {
				require.Error(t, err)
				require.Nil(t, source)
				require.Nil(t, result)
				require.Empty(t, upstream.requests)
				require.Equal(t, originalCredentials, account.Credentials)
				if scenario == "cache bearer differs" {
					require.Zero(t, whoamiCalls.Load())
					require.Nil(t, whoamiAuthorization.Load())
					require.Equal(t, originalCredentials, repository.current.Credentials)
				} else {
					require.EqualValues(t, 1, whoamiCalls.Load())
					require.Equal(t, "Bearer at-original-pat", whoamiAuthorization.Load())
					require.Equal(t, replacement.Credentials, repository.current.Credentials)
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, source)
			require.Equal(t, result.ResultSource, source)
			require.Nil(t, OpenAIStrictResultSource(source))
			require.Equal(t, OpenAIResultProtectDeviceTarget, source.Protection)
			require.Equal(t, "at-original-pat", source.SentBearer)
			require.EqualValues(t, 1, whoamiCalls.Load())
			require.Equal(t, "Bearer at-original-pat", whoamiAuthorization.Load())
			require.Equal(t, "validated-workspace", upstream.lastReq.Header.Get("ChatGPT-Account-ID"))
			require.Equal(t, "Bearer at-original-pat", upstream.lastReq.Header.Get("Authorization"))
			require.Equal(t, "validated-workspace", repository.current.GetChatGPTAccountID())
			require.Equal(t, "at-original-pat", repository.current.GetOpenAIAccessToken())
			if scenario == "configuration edited during whoami" {
				require.Equal(t, replacement.Credentials["model_mapping"], repository.current.Credentials["model_mapping"])
			}
		})
	}
}
