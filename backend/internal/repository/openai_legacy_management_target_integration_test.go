//go:build integration

package repository

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type legacyManagementTargetUpstream struct {
	selected       *service.Account
	credential     *service.Account
	statusCode     int
	quotaPercent   string
	mode           string
	modelID        string
	expectedURL    string
	beforeResponse func()
	calls          int
	t              *testing.T
}

func (upstream *legacyManagementTargetUpstream) Do(request *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	upstream.t.Helper()
	upstream.calls++
	require.Equal(upstream.t, upstream.selected.ID, accountID)
	require.Equal(upstream.t, http.MethodPost, request.Method)
	expectedURL := "https://chatgpt.com/backend-api/codex/responses"
	if upstream.credential.Type == service.AccountTypeAPIKey {
		expectedURL = "https://api.openai.com/v1/responses"
	}
	if upstream.expectedURL != "" {
		expectedURL = upstream.expectedURL
	}
	require.Equal(upstream.t, expectedURL, request.URL.String())
	if upstream.credential.IsOAuth() {
		require.Equal(upstream.t, upstream.credential.GetChatGPTAccountID(), request.Header.Get("ChatGPT-Account-ID"))
	}
	if upstream.credential.IsOpenAIAgentIdentity() {
		authorization := request.Header.Get("Authorization")
		require.True(upstream.t, strings.HasPrefix(authorization, "AgentAssertion "))
		encodedAssertion := strings.TrimPrefix(authorization, "AgentAssertion ")
		assertionJSON, err := base64.RawURLEncoding.DecodeString(encodedAssertion)
		require.NoError(upstream.t, err)
		var assertion map[string]any
		require.NoError(upstream.t, json.Unmarshal(assertionJSON, &assertion))
		require.Equal(upstream.t, upstream.credential.GetCredential("agent_runtime_id"), assertion["agent_runtime_id"])
		require.Equal(upstream.t, upstream.credential.GetCredential("task_id"), assertion["task_id"])
	} else {
		token := upstream.credential.GetOpenAIAccessToken()
		if upstream.credential.Type == service.AccountTypeAPIKey {
			token = upstream.credential.GetOpenAIProtocolAPIKey()
		}
		require.Equal(upstream.t, "Bearer "+token, request.Header.Get("Authorization"))
	}
	if upstream.beforeResponse != nil {
		upstream.beforeResponse()
	}

	header := make(http.Header)
	header.Set("X-Codex-Primary-Used-Percent", upstream.quotaPercent)
	header.Set("X-Codex-Primary-Window-Minutes", "300")
	header.Set("X-Codex-Primary-Reset-After-Seconds", "900")
	payload := "data: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n"
	header.Set("Content-Type", "text/event-stream")
	switch upstream.statusCode {
	case http.StatusOK:
		if strings.HasSuffix(request.URL.Path, "/chat/completions") {
			payload = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		}
		if upstream.modelID == "gpt-image-2" {
			header.Set("Content-Type", "application/json")
			payload = `{"data":[{"b64_json":"aGVsbG8=","revised_prompt":"local image"}]}`
		}
		if upstream.mode == service.AccountTestModeCompact {
			payload = "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"compaction\",\"id\":\"cmp_legacy_management\",\"encrypted_content\":\"local\"}}\n\n" + payload
		}
	case http.StatusUnauthorized:
		header.Set("Content-Type", "application/json")
		payload = `{"error":{"message":"legacy management authorization rejected"}}`
	case http.StatusTooManyRequests:
		header.Set("Content-Type", "application/json")
		payload = `{"error":{"type":"usage_limit_reached","message":"legacy management quota exhausted","plan_type":"plus"}}`
	default:
		upstream.t.Fatalf("unexpected management status %d", upstream.statusCode)
	}
	return &http.Response{
		Request:    request,
		StatusCode: upstream.statusCode,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(payload)),
	}, nil
}

func (upstream *legacyManagementTargetUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxy, accountID, concurrency)
}

func runLegacyManagementTargetTest(t *testing.T, repository *accountRepository, upstream *legacyManagementTargetUpstream) {
	t.Helper()
	rates := service.NewRateLimitService(repository, nil, nil, nil, nil)
	tests := service.NewAccountTestService(repository, nil, nil, nil, nil, upstream, &config.Config{}, nil)
	handler := adminhandler.NewAccountHandler(nil, nil, nil, nil, nil, nil, rates, nil, tests, nil, nil, nil, nil, nil)
	router := gin.New()
	router.POST("/accounts/:id/test", handler.Test)
	modelID := upstream.modelID
	if modelID == "" {
		modelID = "gpt-5.4"
	}
	var requestBody strings.Builder
	require.NoError(t, json.NewEncoder(&requestBody).Encode(map[string]string{
		"model_id": modelID,
		"mode":     upstream.mode,
	}))
	request := httptest.NewRequest(http.MethodPost, "/accounts/"+strconv.FormatInt(upstream.selected.ID, 10)+"/test", strings.NewReader(requestBody.String()))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, 1, upstream.calls, response.Body.String())
	require.Equal(t, http.StatusOK, response.Code)
	if upstream.statusCode == http.StatusOK {
		require.Contains(t, response.Body.String(), `"type":"test_complete","success":true`)
	} else {
		require.Contains(t, response.Body.String(), `"type":"error"`)
		require.Contains(t, response.Body.String(), "legacy management")
	}
}

func TestOpenAILegacyManagement429AndUsageProtectDeviceTarget(t *testing.T) {
	for _, mode := range []string{service.AccountTestModeDefault, service.AccountTestModeCompact} {
		for _, statusCode := range []int{http.StatusTooManyRequests, http.StatusOK} {
			for _, change := range []openAIRefreshSourceChange{openAIRefreshSourceUnchanged, openAIRefreshNewAuthorization} {
				name := mode + "/" + strconv.Itoa(statusCode) + "/" + string(change)
				t.Run(name, func(t *testing.T) {
					ctx := context.Background()
					repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
					account := createPartialCredentialAccount(t, repository, "off")
					account.Credentials["plan_type"] = "business"
					require.NoError(t, repository.UpdateCredentials(ctx, account.ID, account.Credentials))
					require.NoError(t, repository.SetError(ctx, account.ID, "prior management error"))
					admin := newAdminAccountWriteTestService(repository, repository.client)
					newReset := time.Now().Add(time.Hour)
					const newError = "new device error while management is in flight"
					quotaPercent := "66"
					if statusCode == http.StatusTooManyRequests {
						quotaPercent = "100"
					}
					upstream := &legacyManagementTargetUpstream{
						t:            t,
						selected:     account,
						credential:   account,
						statusCode:   statusCode,
						quotaPercent: quotaPercent,
						mode:         mode,
						beforeResponse: func() {
							require.NoError(t, changeOpenAIRefreshSource(ctx, admin, account, change))
							if change == openAIRefreshNewAuthorization {
								require.NoError(t, repository.SetError(ctx, account.ID, newError))
								require.NoError(t, repository.SetRateLimited(ctx, account.ID, newReset))
								require.NoError(t, repository.UpdateExtra(ctx, account.ID, map[string]any{
									"codex_5h_used_percent":  22,
									"codex_usage_updated_at": time.Now().UTC().Format(time.RFC3339Nano),
								}))
							}
						},
					}
					runLegacyManagementTargetTest(t, repository, upstream)
					stored, err := repository.GetByID(ctx, account.ID)
					require.NoError(t, err)
					if change == openAIRefreshNewAuthorization {
						require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
						require.Equal(t, "new-authorization-access", stored.GetOpenAIAccessToken())
						require.Equal(t, "business", stored.GetCredential("plan_type"))
						require.Equal(t, newError, stored.ErrorMessage)
						require.Equal(t, service.StatusError, stored.Status)
						require.NotNil(t, stored.RateLimitResetAt)
						require.WithinDuration(t, newReset, *stored.RateLimitResetAt, time.Microsecond)
						require.EqualValues(t, 22, stored.Extra["codex_5h_used_percent"])
						require.NotContains(t, stored.Extra, "openai_compact_last_status")
						return
					}
					require.EqualValues(t, "off", stored.GetCodexFingerprintMode())
					if statusCode == http.StatusTooManyRequests {
						require.EqualValues(t, 100, stored.Extra["codex_5h_used_percent"])
					} else {
						require.EqualValues(t, 66, stored.Extra["codex_5h_used_percent"])
					}
					require.Equal(t, service.StatusActive, stored.Status)
					require.Empty(t, stored.ErrorMessage)
					if statusCode == http.StatusTooManyRequests {
						require.Equal(t, "plus", stored.GetCredential("plan_type"))
						require.NotNil(t, stored.RateLimitResetAt)
					} else {
						require.Equal(t, "business", stored.GetCredential("plan_type"))
						require.Nil(t, stored.RateLimitResetAt)
					}
				})
			}
		}
	}
}

func createLegacyManagementAgentAccount(t *testing.T, repository *accountRepository) *service.Account {
	t.Helper()
	account := createPartialCredentialAccount(t, repository, "off")
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	privateKeyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)
	account.Credentials = map[string]any{
		"auth_mode":                  service.OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":           "management-agent-runtime",
		"task_id":                    "management-agent-task",
		"agent_private_key":          base64.StdEncoding.EncodeToString(privateKeyDER),
		"chatgpt_account_id":         "management-agent-workspace",
		"chatgpt_user_id":            "management-agent-user",
		"chatgpt_account_is_fedramp": false,
	}
	require.NoError(t, repository.UpdateCredentials(context.Background(), account.ID, account.Credentials))
	stored, err := repository.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	return stored
}

func TestOpenAILegacyManagementAgentResultsProtectDeviceTarget(t *testing.T) {
	for _, mode := range []string{service.AccountTestModeDefault, service.AccountTestModeCompact} {
		for _, statusCode := range []int{http.StatusUnauthorized, http.StatusOK} {
			for _, change := range []openAIRefreshSourceChange{openAIRefreshSourceUnchanged, openAIRefreshNewAuthorization} {
				t.Run(mode+"/"+strconv.Itoa(statusCode)+"/"+string(change), func(t *testing.T) {
					ctx := context.Background()
					repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
					account := createLegacyManagementAgentAccount(t, repository)
					admin := newAdminAccountWriteTestService(repository, repository.client)
					const storedError = "current management error"
					upstream := &legacyManagementTargetUpstream{
						t:            t,
						selected:     account,
						credential:   account,
						statusCode:   statusCode,
						quotaPercent: "66",
						mode:         mode,
						beforeResponse: func() {
							if change == openAIRefreshNewAuthorization {
								oauth := *account
								oauth.Credentials = copyJSONMap(account.Credentials)
								for _, key := range []string{"auth_mode", "agent_runtime_id", "task_id", "agent_private_key"} {
									delete(oauth.Credentials, key)
								}
								require.NoError(t, changeOpenAIRefreshSource(ctx, admin, &oauth, change))
							}
							require.NoError(t, repository.SetError(ctx, account.ID, storedError))
						},
					}
					runLegacyManagementTargetTest(t, repository, upstream)
					stored, err := repository.GetByID(ctx, account.ID)
					require.NoError(t, err)
					if change == openAIRefreshNewAuthorization {
						require.False(t, stored.IsOpenAIAgentIdentity())
						require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
						require.Equal(t, "new-authorization-access", stored.GetOpenAIAccessToken())
						require.Equal(t, storedError, stored.ErrorMessage)
					} else if statusCode == http.StatusUnauthorized {
						require.True(t, stored.IsOpenAIAgentIdentity())
						require.Contains(t, stored.ErrorMessage, "legacy management authorization rejected")
					} else {
						require.True(t, stored.IsOpenAIAgentIdentity())
						require.Equal(t, service.StatusActive, stored.Status)
						require.Empty(t, stored.ErrorMessage)
					}
				})
			}
		}
	}
}

func TestOpenAILegacyManagementOffShadowKeepsDeviceParent(t *testing.T) {
	for _, statusCode := range []int{http.StatusUnauthorized, http.StatusOK} {
		t.Run(strconv.Itoa(statusCode), func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			parent := createManagementQuotaAccount(t, repository)
			admin := newAdminAccountWriteTestService(repository, repository.client)
			shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := repository.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
				require.NoError(t, err)
			})
			require.NoError(t, repository.UpdateExtra(ctx, shadow.ID, map[string]any{"codex_fingerprint_mode": "off"}))
			shadow, err = repository.GetByID(ctx, shadow.ID)
			require.NoError(t, err)
			parentBefore, err := repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			upstream := &legacyManagementTargetUpstream{
				t:            t,
				selected:     shadow,
				credential:   parent,
				statusCode:   statusCode,
				quotaPercent: "66",
				beforeResponse: func() {
					require.NoError(t, repository.SetError(ctx, shadow.ID, "prior shadow management error"))
				},
			}
			runLegacyManagementTargetTest(t, repository, upstream)
			stored, err := repository.GetByID(ctx, shadow.ID)
			require.NoError(t, err)
			if statusCode == http.StatusUnauthorized {
				require.Contains(t, stored.ErrorMessage, "legacy management authorization rejected")
			} else {
				require.Empty(t, stored.ErrorMessage)
				require.Equal(t, service.StatusActive, stored.Status)
			}
			parentAfter, err := repository.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			require.Equal(t, parentBefore.Credentials, parentAfter.Credentials)
			require.Equal(t, parentBefore.Extra, parentAfter.Extra)
			require.Equal(t, parentBefore.Status, parentAfter.Status)
			require.Equal(t, parentBefore.ErrorMessage, parentAfter.ErrorMessage)
		})
	}
}

func TestOpenAILegacyManagement429WithoutExhaustedWindowKeepsError(t *testing.T) {
	for _, mode := range []string{service.AccountTestModeDefault, service.AccountTestModeCompact} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repository, "off")
			const storedError = "prior management error"
			require.NoError(t, repository.SetError(ctx, account.ID, storedError))
			upstream := &legacyManagementTargetUpstream{
				t:            t,
				selected:     account,
				credential:   account,
				statusCode:   http.StatusTooManyRequests,
				quotaPercent: "66",
				mode:         mode,
			}
			runLegacyManagementTargetTest(t, repository, upstream)
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.EqualValues(t, "off", stored.GetCodexFingerprintMode())
			require.Equal(t, service.StatusError, stored.Status)
			require.Equal(t, storedError, stored.ErrorMessage)
			require.Nil(t, stored.RateLimitResetAt)
			require.Equal(t, "plus", stored.GetCredential("plan_type"))
			require.EqualValues(t, 66, stored.Extra["codex_5h_used_percent"])
		})
	}
}

func TestOpenAILegacyManagement429PreservesConcurrentInactive(t *testing.T) {
	for _, mode := range []string{service.AccountTestModeDefault, service.AccountTestModeCompact} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repository, "off")
			const storedError = "prior management error"
			const inactiveStatus = "inactive"
			require.NoError(t, repository.SetError(ctx, account.ID, storedError))
			upstream := &legacyManagementTargetUpstream{
				t:            t,
				selected:     account,
				credential:   account,
				statusCode:   http.StatusTooManyRequests,
				quotaPercent: "100",
				mode:         mode,
				beforeResponse: func() {
					response := putPartialCredentialAccount(t, repository, account.ID, map[string]any{"status": inactiveStatus})
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				},
			}
			runLegacyManagementTargetTest(t, repository, upstream)
			stored, err := repository.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.EqualValues(t, "off", stored.GetCodexFingerprintMode())
			require.Equal(t, inactiveStatus, stored.Status)
			require.Equal(t, storedError, stored.ErrorMessage)
			require.NotNil(t, stored.RateLimitResetAt)
			require.Equal(t, "plus", stored.GetCredential("plan_type"))
		})
	}
}

func createLegacyManagementTypedAccount(t *testing.T, repository *accountRepository, accountType string) *service.Account {
	t.Helper()
	account := &service.Account{
		Name:        "management original credential type",
		Platform:    service.PlatformOpenAI,
		Type:        accountType,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{},
		Extra: map[string]any{
			"codex_fingerprint_mode": "off",
			"openai_responses_mode":  "force_responses",
			"privacy_mode":           service.PrivacyModeTrainingOff,
		},
	}
	switch accountType {
	case service.AccountTypeSetupToken:
		account.Credentials["access_token"] = "management-setup-token"
		account.Credentials["chatgpt_account_id"] = "management-setup-workspace"
	case service.AccountTypeAPIKey:
		account.Credentials["api_key"] = "management-api-key"
	default:
		t.Fatalf("unexpected management credential type %q", accountType)
	}
	require.NoError(t, repository.Create(context.Background(), account))
	t.Cleanup(func() {
		_, err := repository.client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	return account
}

func replaceLegacyManagementAuthorizationThroughHandler(t *testing.T, repository *accountRepository, account *service.Account) {
	t.Helper()
	handler := adminhandler.NewAccountHandler(newAdminAccountWriteTestService(repository, repository.client), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	method := http.MethodPut
	path := "/accounts/" + strconv.FormatInt(account.ID, 10)
	if account.Type == service.AccountTypeOAuth || account.Type == service.AccountTypeSetupToken {
		method = http.MethodPost
		path += "/apply-oauth-credentials"
		router.POST("/accounts/:id/apply-oauth-credentials", handler.ApplyOAuthCredentials)
	} else {
		router.PUT("/accounts/:id", handler.Update)
	}
	var body strings.Builder
	require.NoError(t, json.NewEncoder(&body).Encode(map[string]any{
		"type": service.AccountTypeOAuth,
		"credentials": map[string]any{
			"access_token":       "management-new-oauth-access",
			"refresh_token":      "management-new-oauth-refresh",
			"chatgpt_account_id": "management-new-workspace",
			"chatgpt_user_id":    "management-new-user",
		},
		"extra": map[string]any{"codex_fingerprint_mode": "device"},
	}))
	request := httptest.NewRequest(method, path, strings.NewReader(body.String()))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	stored, err := repository.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, service.AccountTypeOAuth, stored.Type)
	require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
	require.Equal(t, "management-new-oauth-access", stored.GetOpenAIAccessToken())
	require.Equal(t, "management-new-oauth-refresh", stored.GetOpenAIRefreshToken())
	require.Empty(t, stored.GetCredential("id_token"), "the replacement authorization must not inherit the previous ID token")
}

func TestOpenAILegacyManagementCredentialTypesProtectReauthorizedDevice(t *testing.T) {
	for _, accountType := range []string{service.AccountTypeSetupToken, service.AccountTypeAPIKey} {
		for _, mode := range []string{service.AccountTestModeDefault, service.AccountTestModeCompact} {
			for _, statusCode := range []int{http.StatusUnauthorized, http.StatusOK} {
				t.Run(accountType+"/"+mode+"/"+strconv.Itoa(statusCode), func(t *testing.T) {
					ctx := context.Background()
					repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
					account := createLegacyManagementTypedAccount(t, repository, accountType)
					const newError = "new device error from replacement authorization"
					upstream := &legacyManagementTargetUpstream{
						t:            t,
						selected:     account,
						credential:   account,
						statusCode:   statusCode,
						quotaPercent: "66",
						mode:         mode,
						beforeResponse: func() {
							replaceLegacyManagementAuthorizationThroughHandler(t, repository, account)
							require.NoError(t, repository.SetError(ctx, account.ID, newError))
						},
					}
					runLegacyManagementTargetTest(t, repository, upstream)
					stored, err := repository.GetByID(ctx, account.ID)
					require.NoError(t, err)
					require.Equal(t, service.AccountTypeOAuth, stored.Type)
					require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
					require.Equal(t, "management-new-oauth-access", stored.GetOpenAIAccessToken())
					require.Equal(t, newError, stored.ErrorMessage)
					require.Equal(t, service.StatusError, stored.Status)
					require.NotContains(t, stored.Extra, "openai_compact_last_status")
				})
			}
		}
	}
}

func TestOpenAILegacyManagementChatAndImagesProtectReauthorizedDevice(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		accountType string
		modelID     string
		url         string
		statusCode  int
	}{
		{
			name: "chat401", accountType: service.AccountTypeAPIKey,
			modelID: "gpt-5.4", url: "https://api.openai.com/v1/chat/completions",
			statusCode: http.StatusUnauthorized,
		},
		{
			name: "chat429", accountType: service.AccountTypeAPIKey,
			modelID: "gpt-5.4", url: "https://api.openai.com/v1/chat/completions",
			statusCode: http.StatusTooManyRequests,
		},
		{
			name: "chat success", accountType: service.AccountTypeAPIKey,
			modelID: "gpt-5.4", url: "https://api.openai.com/v1/chat/completions",
			statusCode: http.StatusOK,
		},
		{
			name: "APIkey image success", accountType: service.AccountTypeAPIKey,
			modelID: "gpt-image-2", url: "https://api.openai.com/v1/images/generations",
			statusCode: http.StatusOK,
		},
		{
			name: "OAuth image success", accountType: service.AccountTypeOAuth,
			modelID: "gpt-image-2", url: "https://chatgpt.com/backend-api/codex/images/generations",
			statusCode: http.StatusOK,
		},
	} {
		for _, replaceAuthorization := range []bool{false, true} {
			t.Run(scenario.name+"/replace="+strconv.FormatBool(replaceAuthorization), func(t *testing.T) {
				ctx := context.Background()
				repository := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
				var account *service.Account
				if scenario.accountType == service.AccountTypeOAuth {
					account = createPartialCredentialAccount(t, repository, "off")
				} else {
					account = createLegacyManagementTypedAccount(t, repository, scenario.accountType)
					require.NoError(t, repository.UpdateExtra(ctx, account.ID, map[string]any{"openai_responses_mode": "force_chat_completions"}))
				}
				const currentError = "current authorization error while management request is in flight"
				require.NoError(t, repository.SetError(ctx, account.ID, currentError))
				upstream := &legacyManagementTargetUpstream{
					t: t, selected: account, credential: account,
					statusCode: scenario.statusCode, quotaPercent: "100",
					modelID: scenario.modelID, expectedURL: scenario.url,
					beforeResponse: func() {
						if replaceAuthorization {
							replaceLegacyManagementAuthorizationThroughHandler(t, repository, account)
						}
						require.NoError(t, repository.SetError(ctx, account.ID, currentError))
					},
				}
				runLegacyManagementTargetTest(t, repository, upstream)
				stored, err := repository.GetByID(ctx, account.ID)
				require.NoError(t, err)
				if replaceAuthorization {
					require.Equal(t, service.AccountTypeOAuth, stored.Type)
					require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
					require.Equal(t, currentError, stored.ErrorMessage)
					require.Equal(t, service.StatusError, stored.Status)
					return
				}
				if scenario.statusCode == http.StatusUnauthorized {
					require.Contains(t, stored.ErrorMessage, "Chat Completions authentication failed")
				} else {
					require.Empty(t, stored.ErrorMessage)
					require.Equal(t, service.StatusActive, stored.Status)
				}
			})
		}
	}
}
