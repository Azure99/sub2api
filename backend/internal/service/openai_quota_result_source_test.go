package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type quotaSourceWriteRepository struct {
	*stubQuotaAccountRepo
	OpenAIResultRepository
	writeResult OpenAIResultWrite
	writes      []*OpenAIResultSource
}

type quotaVersionReadTokenCache struct {
	*stubQuotaTokenCache
	beforeCacheMiss func()
}

func (cache *quotaVersionReadTokenCache) GetAccessToken(ctx context.Context, key string) (string, error) {
	if cache.beforeCacheMiss != nil {
		cache.beforeCacheMiss()
	}
	return cache.stubQuotaTokenCache.GetAccessToken(ctx, key)
}

func (r *quotaSourceWriteRepository) UpdateOpenAIResultUsage(_ context.Context, source *OpenAIResultSource, _ map[string]any) (OpenAIResultWrite, error) {
	r.writes = append(r.writes, source)
	return r.writeResult, nil
}

func quotaSourceTestAccount() *Account {
	return &Account{
		ID:       701,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"access_token":       "synthetic-quota-source-at",
			"refresh_token":      "synthetic-quota-source-rt",
			"chatgpt_account_id": "synthetic-quota-workspace",
			"chatgpt_user_id":    "synthetic-quota-owner",
			"expires_at":         time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
		Extra: map[string]any{
			"codex_fingerprint_mode": "device",
		},
	}
}

func TestQueryUsageCarriesActualSourceAndReadHeaders(t *testing.T) {
	account := quotaSourceTestAccount()
	repo := &stubQuotaAccountRepo{
		accounts: map[int64]*Account{account.ID: account},
	}
	cache := &stubQuotaTokenCache{
		tokens: map[string]string{OpenAITokenCacheKey(account): account.GetOpenAIAccessToken()},
	}
	var paths []string
	var headers []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.Path)
		headers = append(headers, request.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/backend-api/wham/usage" {
			_, _ = w.Write([]byte(`{
				"credits": {
					"has_credits": true,
					"balance": "27.5"
				},
				"rate_limit_reset_credits": {"available_count": 1}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"available_count": 1,
			"credits": [
				{
					"id": "synthetic-credit",
					"expires_at": "2030-01-01T00:00:00Z"
				}
			]
		}`))
	}))
	defer upstream.Close()
	quotaService := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), newQuotaRedirectingFactory(upstream), nil)
	usage, err := quotaService.QueryUsage(context.Background(), account.ID)
	require.NoError(t, err)
	require.NotNil(t, usage.resultSource)
	require.Equal(t, account.ID, usage.resultSource.Selected.ID)
	require.Equal(t, account.GetOpenAIAccessToken(), usage.resultSource.Credential.GetOpenAIAccessToken())
	require.Equal(t, usage.resultSource, usage.RateLimitResetCredits.resultSource)
	require.Equal(t, []string{"/backend-api/wham/usage", manualResetCreditsPath}, paths)
	for _, observed := range headers {
		require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), observed.Get("Authorization"))
		require.Equal(t, "synthetic-quota-workspace", observed.Get("ChatGPT-Account-ID"))
		require.Contains(t, observed.Get("User-Agent"), "0.177.4")
		require.Equal(t, "zstd,gzip", observed.Get("Accept-Encoding"))
		require.Equal(t, "*/*", observed.Get("Accept"))
		require.Empty(t, observed.Get("OpenAI-Beta"))
		require.Empty(t, observed.Get("Originator"))
	}
	encoded, err := json.Marshal(usage)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), account.GetOpenAIAccessToken())
	require.NotContains(t, string(encoded), "resultSource")
	require.Zero(t, repo.extraUpdateCalls)
}

func TestQuotaLegacyUsageRetainsActualBearerWithoutStrictEligibility(t *testing.T) {
	account := quotaSourceTestAccount()
	account.Extra["codex_fingerprint_mode"] = "off"
	const cachedBearer = "cached-legacy-bearer"
	repository := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): cachedBearer}}
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		require.Equal(t, "Bearer "+cachedBearer, request.Header.Get("Authorization"))
		response.Header().Set("Content-Type", "application/json")
		if request.URL.Path == manualResetCreditsPath {
			_, _ = response.Write([]byte(`{"available_count":0,"credits":[]}`))
			return
		}
		_, _ = response.Write([]byte(`{"credits":{"has_credits":true,"balance":"27.50"}}`))
	}))
	defer upstream.Close()
	quota := NewOpenAIQuotaService(repository, nil, NewOpenAITokenProvider(repository, cache, nil), newQuotaRedirectingFactory(upstream), nil)

	usage, err := quota.QueryUsage(context.Background(), account.ID)

	require.NoError(t, err)
	for _, source := range []*OpenAIResultSource{usage.resultSource, usage.RateLimitResetCredits.resultSource} {
		require.NotNil(t, source)
		require.Nil(t, OpenAIStrictResultSource(source))
		require.Equal(t, cachedBearer, source.SentBearer)
		require.Equal(t, account.GetOpenAIAccessToken(), source.Credential.GetOpenAIAccessToken())
		require.Empty(t, openAIAutoResetSourceScope(source))
	}
	require.NoError(t, quota.CacheCreditsSnapshot(context.Background(), account.ID, usage))
	require.Contains(t, repository.extraUpdates[account.ID], openaiQuotaCreditsKey)
}

func TestQuotaLegacyResultUsesProviderSelectedVersion(t *testing.T) {
	for _, scenario := range []struct {
		name               string
		changePreparedData bool
	}{
		{name: "new token version with the same owner and route"},
		{name: "new token version with different owner workspace and route", changePreparedData: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			preparedAccount := quotaSourceTestAccount()
			preparedAccount.Extra["codex_fingerprint_mode"] = "off"
			preparedVersion := time.Now().UnixMilli()
			preparedAccount.Credentials["_token_version"] = preparedVersion
			preparedProxy := &Proxy{ID: 1901, Protocol: "http", Host: "prepared-proxy.invalid", Port: 8080}
			preparedAccount.ProxyID = &preparedProxy.ID
			preparedAccount.Proxy = preparedProxy
			providerAccount := snapshotOAuthRefreshAccount(preparedAccount)
			providerAccount.Credentials["_token_version"] = preparedVersion + 1
			providerAccount.Credentials["access_token"] = "provider-selected-bearer"
			if scenario.changePreparedData {
				providerAccount.Credentials["chatgpt_user_id"] = "provider-selected-owner"
				providerAccount.Credentials["chatgpt_account_id"] = "provider-selected-workspace"
				providerAccount.Credentials["chatgpt_account_is_fedramp"] = true
				providerProxy := &Proxy{ID: 1902, Protocol: "http", Host: "provider-proxy.invalid", Port: 8080}
				providerAccount.ProxyID = &providerProxy.ID
				providerAccount.Proxy = providerProxy
			}
			repository := &referralAccountAfterFirstRead{
				firstReadAccount: preparedAccount,
				currentAccount:   providerAccount,
			}
			wireHeaders := make(chan http.Header, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				wireHeaders <- request.Header.Clone()
				response.Header().Set("Content-Type", "application/json")
				if request.URL.Path == manualResetCreditsPath {
					_, _ = response.Write([]byte(`{"available_count":0,"credits":[]}`))
					return
				}
				_, _ = response.Write([]byte(`{}`))
			}))
			defer upstream.Close()
			redirect := newQuotaRedirectingFactory(upstream)
			var preparedProxyURL string
			factory := func(proxyURL string) (*req.Client, error) {
				preparedProxyURL = proxyURL
				return redirect(proxyURL)
			}
			cache := &stubQuotaTokenCache{tokens: map[string]string{}}
			quota := NewOpenAIQuotaService(repository, nil, NewOpenAITokenProvider(repository, cache, nil), factory, nil)

			usage, err := quota.QueryUsage(context.Background(), preparedAccount.ID)

			require.NoError(t, err)
			require.Len(t, wireHeaders, 2)
			for range 2 {
				header := <-wireHeaders
				require.Equal(t, "Bearer provider-selected-bearer", header.Get("Authorization"))
				require.Equal(t, preparedAccount.GetChatGPTAccountID(), header.Get("ChatGPT-Account-ID"))
				require.Empty(t, header.Get("X-OpenAI-Fedramp"))
			}
			require.Equal(t, preparedProxy.URL(), preparedProxyURL)
			for _, source := range []*OpenAIResultSource{usage.resultSource, usage.RateLimitResetCredits.resultSource} {
				require.NotNil(t, source)
				require.Nil(t, OpenAIStrictResultSource(source))
				require.Equal(t, providerAccount.Credentials, source.Credential.Credentials)
				require.Equal(t, providerAccount.ProxyID, source.Credential.ProxyID)
				require.Equal(t, "provider-selected-bearer", source.SentBearer)
			}
			t.Logf("wire_workspace=%s wire_proxy=%s raw_credential_workspace=%s raw_credential_proxy=%v raw_credential_fedramp=%t", preparedAccount.GetChatGPTAccountID(), preparedProxyURL, usage.resultSource.Credential.GetChatGPTAccountID(), usage.resultSource.Credential.ProxyID, usage.resultSource.Credential.IsChatGPTAccountFedRAMP())
		})
	}
}

func TestQuotaEligibilityKeepsLegacyShadowBorrowingDeviceCredentials(t *testing.T) {
	parent := quotaSourceTestAccount()
	shadow := snapshotOAuthRefreshAccount(parent)
	shadow.ID = parent.ID + 1
	shadow.ParentAccountID = &parent.ID
	shadow.Credentials = map[string]any{}
	shadow.Extra["codex_fingerprint_mode"] = "off"
	source := openAIResultSourceForAttempt(shadow, parent)

	require.False(t, openAIResultUsesDeviceCredentialAfterLegacySelection(source))
	require.True(t, openAIQuotaEligibilitySourcesMatch(source, source))
	require.Nil(t, OpenAIStrictResultSource(source))
}

func TestQueryUsageFailureRetainsSourceWithoutPublishingFacts(t *testing.T) {
	account := quotaSourceTestAccount()
	repo := &stubQuotaAccountRepo{
		accounts: map[int64]*Account{account.ID: account},
	}
	cache := &stubQuotaTokenCache{
		tokens: map[string]string{OpenAITokenCacheKey(account): account.GetOpenAIAccessToken()},
	}
	var requestCount int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requestCount++
		http.Error(w, "synthetic failure", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	quotaService := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), newQuotaRedirectingFactory(upstream), nil)
	usage, err := quotaService.QueryUsage(context.Background(), account.ID)
	require.Error(t, err)
	require.NotNil(t, usage)
	require.NotNil(t, usage.resultSource)
	require.Equal(t, account.GetOpenAIAccessToken(), usage.resultSource.Credential.GetOpenAIAccessToken())
	require.Zero(t, usage.FetchedAt)
	require.Equal(t, 1, requestCount)
	require.Zero(t, repo.extraUpdateCalls)
}

// Repository matching is covered by the real repository tests. This consumer
// test controls only its result and rejects an unconditional UpdateExtra path.
func TestQuotaSnapshotsUseConditionalResultRepository(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		matched bool
	}{
		{
			name:    "matched",
			matched: true,
		},
		{
			name:    "changed source",
			matched: false,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			account := quotaSourceTestAccount()
			source := openAIAuxResultSource(account, account)
			repo := &quotaSourceWriteRepository{
				stubQuotaAccountRepo: &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}},
				writeResult:          OpenAIResultWrite{Matched: scenario.matched},
			}
			quotaService := &OpenAIQuotaService{accountRepo: repo}
			credits := &OpenAIRateLimitResetCredits{
				AvailableCount: 1,
				Credits: []OpenAIRateLimitResetCreditDetail{
					{ExpiresAt: "2030-01-01T00:00:00Z"},
				},
				resultSource: source,
			}
			usage := &OpenAIQuotaUsage{resultSource: source}
			writeErrors := []error{
				quotaService.CacheCreditsSnapshot(context.Background(), account.ID, usage),
				quotaService.CacheResetCreditsSnapshot(context.Background(), account.ID, credits),
			}
			for _, err := range writeErrors {
				if scenario.matched {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			}
			require.Equal(t, []*OpenAIResultSource{source, source}, repo.writes)
			require.Zero(t, repo.extraUpdateCalls)
		})
	}
}

func TestResetCreditTargetedChecksQueryOwnerBeforePOST(t *testing.T) {
	tests := []struct {
		Name           string
		CurrentOwner   string
		HasQuerySource bool
		ExpectError    bool
	}{
		{
			Name:           "same_owner_rotation",
			CurrentOwner:   "synthetic-quota-owner",
			HasQuerySource: true,
		},
		{
			Name:           "replacement_owner",
			CurrentOwner:   "replacement-quota-owner",
			HasQuerySource: true,
			ExpectError:    true,
		},
		{
			Name:         "missing_query_source",
			CurrentOwner: "synthetic-quota-owner",
			ExpectError:  true,
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			queriedAccount := quotaSourceTestAccount()
			querySource := openAIAuxResultSource(queriedAccount, queriedAccount)
			currentAccount := snapshotOAuthRefreshAccount(queriedAccount)
			currentAccount.Credentials["access_token"] = "synthetic-current-quota-at"
			currentAccount.Credentials["chatgpt_user_id"] = test.CurrentOwner
			if !test.HasQuerySource {
				querySource = nil
			}
			repo := &stubQuotaAccountRepo{
				accounts: map[int64]*Account{
					currentAccount.ID: currentAccount,
				},
			}
			cache := &stubQuotaTokenCache{
				tokens: map[string]string{
					OpenAITokenCacheKey(currentAccount): currentAccount.GetOpenAIAccessToken(),
				},
			}
			var requests []*http.Request
			upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				requests = append(requests, request)
				response.Header().Set("Content-Type", "application/json")
				_, _ = response.Write([]byte(`{
					"code": "success",
					"windows_reset": 1
				}`))
			}))
			defer upstream.Close()
			quotaService := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), newQuotaRedirectingFactory(upstream), nil)
			result, err := quotaService.ResetCreditTargeted(context.Background(), currentAccount.ID, "synthetic-credit", "synthetic-redeem", querySource)
			if test.ExpectError {
				require.Error(t, err)
				require.Nil(t, result)
				require.Empty(t, requests)
				return
			}
			require.NoError(t, err)
			require.Len(t, requests, 1)
			require.Equal(t, http.MethodPost, requests[0].Method)
			require.Equal(t, "Bearer synthetic-current-quota-at", requests[0].Header.Get("Authorization"))
			require.Equal(t, currentAccount.GetOpenAIAccessToken(), result.resultSource.Credential.GetOpenAIAccessToken())
		})
	}
}

func TestQueryUsageMalformedSuccessReturnsOnlyCapturedSource(t *testing.T) {
	account := quotaSourceTestAccount()
	repo := &stubQuotaAccountRepo{
		accounts: map[int64]*Account{account.ID: account},
	}
	cache := &stubQuotaTokenCache{
		tokens: map[string]string{OpenAITokenCacheKey(account): account.GetOpenAIAccessToken()},
	}
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.Path)
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{
			"plan_type": "partial",
			"credits": {
				"has_credits": true,
				"balance": "29"
			},
			"rate_limit_reset_credits": {"available_count": "invalid"}
		}`))
	}))
	defer upstream.Close()
	quotaService := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), newQuotaRedirectingFactory(upstream), nil)
	usage, err := quotaService.QueryUsage(context.Background(), account.ID)
	require.Error(t, err)
	require.NotNil(t, usage.resultSource)
	require.Empty(t, usage.PlanType)
	require.Nil(t, usage.Credits)
	require.Nil(t, usage.RateLimitResetCredits)
	require.Zero(t, usage.FetchedAt)
	require.Equal(t, []string{"/backend-api/wham/usage"}, paths)
}

func TestQuotaCapturedBearerDoesNotRecoverReplacementAgent(t *testing.T) {
	for _, operation := range []string{"usage", "manual_reset"} {
		t.Run(operation, func(t *testing.T) {
			account := quotaSourceTestAccount()
			repo := &stubQuotaAccountRepo{
				accounts: map[int64]*Account{account.ID: account},
			}
			cache := &stubQuotaTokenCache{
				tokens: map[string]string{OpenAITokenCacheKey(account): account.GetOpenAIAccessToken()},
			}
			var requests []*http.Request
			upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				requests = append(requests, request)
				require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), request.Header.Get("Authorization"))
				response.Header().Set("Content-Type", "application/json")
				if request.URL.Path == manualResetCreditsPath {
					_, _ = response.Write([]byte(`{
						"available_count": 0,
						"credits": []
					}`))
					return
				}
				response.WriteHeader(http.StatusUnauthorized)
				_, _ = response.Write([]byte(`{"error":{"code":"invalid_task_id"}}`))
			}))
			defer upstream.Close()
			redirectFactory := newQuotaRedirectingFactory(upstream)
			factory := func(proxyURL string) (*req.Client, error) {
				// Capture has completed. Force the narrow pre-send source window;
				// the HTTP response still belongs to the ordinary bearer above.
				replacement := snapshotOAuthRefreshAccount(account)
				replacement.Credentials = map[string]any{
					"auth_mode":          OpenAIAuthModeAgentIdentity,
					"task_id":            "replacement-agent-task",
					"chatgpt_account_id": "replacement-agent-workspace",
				}
				repo.accounts[account.ID] = replacement
				return redirectFactory(proxyURL)
			}
			quotaService := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), factory, nil)
			if operation == "usage" {
				_, err := quotaService.QueryUsage(context.Background(), account.ID)
				require.Equal(t, "OPENAI_QUOTA_UPSTREAM_ERROR", infraerrors.Reason(err))
				require.Len(t, requests, 1)
				return
			}
			_, err := quotaService.ResetCredit(context.Background(), account.ID)
			require.Equal(t, "OPENAI_QUOTA_RESET_UPSTREAM_ERROR", infraerrors.Reason(err))
			require.Len(t, requests, 2)
			require.Equal(t, http.MethodGet, requests[0].Method)
			require.Equal(t, http.MethodPost, requests[1].Method)
		})
	}
}

func TestQuotaReadHeadersFollowSelectedAgentMode(t *testing.T) {
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)
	for _, mode := range []string{"off", "device"} {
		t.Run(mode, func(t *testing.T) {
			account := &Account{
				ID:       702,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Credentials: map[string]any{
					"auth_mode":          OpenAIAuthModeAgentIdentity,
					"agent_runtime_id":   "synthetic-quota-agent-runtime",
					"agent_private_key":  base64.StdEncoding.EncodeToString(der),
					"task_id":            "synthetic-quota-agent-task",
					"chatgpt_account_id": "synthetic-quota-agent-workspace",
				},
				Extra: map[string]any{"codex_fingerprint_mode": mode},
			}
			repo := &stubQuotaAccountRepo{
				accounts: map[int64]*Account{account.ID: account},
			}
			var headers []http.Header
			upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				headers = append(headers, request.Header.Clone())
				response.Header().Set("Content-Type", "application/json")
				_, _ = response.Write([]byte(`{}`))
			}))
			defer upstream.Close()
			quotaService := NewOpenAIQuotaService(repo, nil, nil, newQuotaRedirectingFactory(upstream), nil)
			usage, err := quotaService.QueryUsage(context.Background(), account.ID)
			require.NoError(t, err)
			require.NotNil(t, usage.resultSource)
			require.Nil(t, OpenAIStrictResultSource(usage.resultSource))
			require.Empty(t, usage.resultSource.SentBearer)
			require.Equal(t, "synthetic-quota-agent-task", usage.resultSource.Credential.GetCredential("task_id"))
			require.Len(t, headers, 2)
			for _, header := range headers {
				require.True(t, strings.HasPrefix(header.Get("Authorization"), "AgentAssertion "))
				if mode == "device" {
					require.Contains(t, header.Get("User-Agent"), "0.177.4")
					require.Equal(t, "*/*", header.Get("Accept"))
					require.Empty(t, header.Get("OpenAI-Beta"))
					require.Empty(t, header.Get("Originator"))
					continue
				}
				require.Equal(t, "application/json", header.Get("Accept"))
				require.Equal(t, openaiQuotaCodexBeta, header.Get("OpenAI-Beta"))
				require.Equal(t, openaiQuotaCodexOriginator, header.Get("Originator"))
			}
		})
	}
}
