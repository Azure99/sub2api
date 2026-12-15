//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

type openAIRefreshResultClient struct {
	beforeResult func() error
	refreshCalls int
}

func (client *openAIRefreshResultClient) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	return nil, fmt.Errorf("unexpected authorization code exchange")
}

func (client *openAIRefreshResultClient) RefreshToken(ctx context.Context, token, proxy string) (*openai.TokenResponse, error) {
	return client.RefreshTokenWithClientID(ctx, token, proxy, "")
}

func (client *openAIRefreshResultClient) RefreshTokenWithClientID(context.Context, string, string, string) (*openai.TokenResponse, error) {
	client.refreshCalls++
	if client.beforeResult != nil {
		if err := client.beforeResult(); err != nil {
			return nil, err
		}
	}
	return &openai.TokenResponse{
		AccessToken:  "refreshed-access",
		RefreshToken: "refreshed-refresh",
		ExpiresIn:    3600,
	}, nil
}

type openAIRefreshSourceChange string

const (
	openAIRefreshSourceUnchanged  openAIRefreshSourceChange = "same authorization"
	openAIRefreshNewAuthorization openAIRefreshSourceChange = "new authorization"
	openAIRefreshModeChanged      openAIRefreshSourceChange = "same credentials enter device mode"
)

func changeOpenAIRefreshSource(ctx context.Context, admin service.AdminService, account *service.Account, change openAIRefreshSourceChange) error {
	switch change {
	case openAIRefreshSourceUnchanged:
		return nil
	case openAIRefreshNewAuthorization:
		credentials := copyJSONMap(account.Credentials)
		credentials["access_token"] = "new-authorization-access"
		credentials["refresh_token"] = "new-authorization-refresh"
		credentials["chatgpt_user_id"] = "new-authorization-user"
		credentials["chatgpt_account_id"] = "new-authorization-workspace"
		idToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_user_id":    "new-authorization-user",
				"chatgpt_account_id": "new-authorization-workspace",
			},
		}).SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			return err
		}
		credentials["id_token"] = idToken
		_, err = admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
			Credentials: credentials,
			Extra: map[string]any{
				"codex_fingerprint_mode": "device",
			},
		})
		return err
	case openAIRefreshModeChanged:
		_, err := admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
			Extra: map[string]any{
				"codex_fingerprint_mode": "device",
			},
		})
		return err
	default:
		return fmt.Errorf("unexpected refresh source change %q", change)
	}
}

func requireOpenAIRefreshSourceResult(t *testing.T, repo *accountRepository, original *service.Account, change openAIRefreshSourceChange) {
	t.Helper()
	stored, err := repo.GetByID(context.Background(), original.ID)
	require.NoError(t, err)
	switch change {
	case openAIRefreshSourceUnchanged:
		require.Equal(t, "refreshed-access", stored.GetCredential("access_token"))
		require.Equal(t, "refreshed-refresh", stored.GetCredential("refresh_token"))
		require.EqualValues(t, "off", stored.GetCodexFingerprintMode())
	case openAIRefreshNewAuthorization:
		require.Equal(t, "new-authorization-access", stored.GetCredential("access_token"))
		require.Equal(t, "new-authorization-refresh", stored.GetCredential("refresh_token"))
		require.Equal(t, "new-authorization-user", stored.GetCredential("chatgpt_user_id"))
		require.Equal(t, "new-authorization-workspace", stored.GetCredential("chatgpt_account_id"))
		require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
	case openAIRefreshModeChanged:
		require.Equal(t, original.Credentials, stored.Credentials)
		require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
	}
}

func TestOpenAIManagementRefreshRejectsLateResultsFromAnotherSource(t *testing.T) {
	for _, endpoint := range []struct {
		name              string
		route             string
		handler           func(*adminhandler.OpenAIOAuthHandler, *adminhandler.AccountHandler) gin.HandlerFunc
		requestPath       func(int64) string
		requestBody       func(int64) map[string]any
		rejectedStatus    int
		rejectedBodyField string
	}{
		{
			name:  "OpenAI OAuth endpoint",
			route: "/accounts/:id/refresh",
			handler: func(oauth *adminhandler.OpenAIOAuthHandler, accounts *adminhandler.AccountHandler) gin.HandlerFunc {
				return oauth.RefreshAccountToken
			},
			requestPath: func(id int64) string {
				return "/accounts/" + strconv.FormatInt(id, 10) + "/refresh"
			},
			rejectedStatus: http.StatusConflict,
		},
		{
			name:  "single account endpoint",
			route: "/accounts/:id/refresh",
			handler: func(oauth *adminhandler.OpenAIOAuthHandler, accounts *adminhandler.AccountHandler) gin.HandlerFunc {
				return accounts.Refresh
			},
			requestPath: func(id int64) string {
				return "/accounts/" + strconv.FormatInt(id, 10) + "/refresh"
			},
			rejectedStatus: http.StatusConflict,
		},
		{
			name:  "batch endpoint",
			route: "/accounts/batch-refresh",
			handler: func(oauth *adminhandler.OpenAIOAuthHandler, accounts *adminhandler.AccountHandler) gin.HandlerFunc {
				return accounts.BatchRefresh
			},
			requestPath: func(int64) string {
				return "/accounts/batch-refresh"
			},
			requestBody: func(id int64) map[string]any {
				return map[string]any{"account_ids": []int64{id}}
			},
			rejectedStatus:    http.StatusOK,
			rejectedBodyField: `"failed":1`,
		},
	} {
		for _, change := range []openAIRefreshSourceChange{
			openAIRefreshSourceUnchanged,
			openAIRefreshNewAuthorization,
			openAIRefreshModeChanged,
		} {
			t.Run(endpoint.name+"/"+string(change), func(t *testing.T) {
				ctx := context.Background()
				repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
				account := createPartialCredentialAccount(t, repo, "off")
				admin := newAdminAccountWriteTestService(repo, repo.client)
				upstream := &openAIRefreshResultClient{
					beforeResult: func() error {
						return changeOpenAIRefreshSource(ctx, admin, account, change)
					},
				}
				oauth := service.ProvideOpenAIOAuthService(nil, upstream, nil, service.NewOAuthRefreshAPI(repo, nil))
				t.Cleanup(oauth.Stop)
				accountHandler := adminhandler.NewAccountHandler(admin, nil, oauth, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
				oauthHandler := adminhandler.NewOpenAIOAuthHandler(oauth, admin, nil, nil)
				gin.SetMode(gin.TestMode)
				router := gin.New()
				var body bytes.Buffer
				if endpoint.requestBody != nil {
					require.NoError(t, json.NewEncoder(&body).Encode(endpoint.requestBody(account.ID)))
				}
				router.POST(endpoint.route, endpoint.handler(oauthHandler, accountHandler))
				request := httptest.NewRequest(http.MethodPost, endpoint.requestPath(account.ID), &body)
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				require.Equal(t, 1, upstream.refreshCalls)
				requireOpenAIRefreshSourceResult(t, repo, account, change)
				if change == openAIRefreshSourceUnchanged {
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				} else {
					require.Equal(t, endpoint.rejectedStatus, response.Code, response.Body.String())
					if endpoint.rejectedBodyField != "" {
						require.Contains(t, response.Body.String(), endpoint.rejectedBodyField)
					}
				}
			})
		}
	}
}

func TestOpenAIRefreshAPIMatchesEffectiveSourceModeAndAuthorization(t *testing.T) {
	for _, change := range []openAIRefreshSourceChange{
		openAIRefreshSourceUnchanged,
		openAIRefreshNewAuthorization,
		openAIRefreshModeChanged,
	} {
		t.Run(string(change), func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repo, "off")
			require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{
				"email": "confirmed-owner@example.invalid",
				"codex_referral_snapshot": map[string]any{
					"eligible": true,
				},
			}))
			credentials := copyJSONMap(account.Credentials)
			credentials["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
			account, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			admin := newAdminAccountWriteTestService(repo, repo.client)
			upstream := &openAIRefreshResultClient{
				beforeResult: func() error {
					return changeOpenAIRefreshSource(ctx, admin, account, change)
				},
			}
			api := service.NewOAuthRefreshAPI(repo, nil)
			oauth := service.ProvideOpenAIOAuthService(nil, upstream, nil, api)
			t.Cleanup(oauth.Stop)
			result, err := api.RefreshIfNeeded(ctx, account, service.NewOpenAITokenRefresher(oauth, repo), time.Minute)
			require.NoError(t, err)
			require.Equal(t, 1, upstream.refreshCalls)
			requireOpenAIRefreshSourceResult(t, repo, account, change)
			require.Equal(t, change == openAIRefreshSourceUnchanged, result.Refreshed)
			if change == openAIRefreshSourceUnchanged {
				stored, err := repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.Equal(t, service.PrivacyModeTrainingOff, stored.Extra["privacy_mode"])
				require.Equal(t, "confirmed-owner@example.invalid", stored.Extra["email"])
				require.Equal(t, map[string]any{"eligible": true}, stored.Extra["codex_referral_snapshot"])
			}
		})
	}
}

func TestCRSOptionalOpenAIRefreshPreservesANewerAuthorization(t *testing.T) {
	for _, change := range []openAIRefreshSourceChange{
		openAIRefreshSourceUnchanged,
		openAIRefreshNewAuthorization,
		openAIRefreshModeChanged,
	} {
		t.Run(string(change), func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repo, "off")
			const crsAccountID = "source-refresh-crs-account"
			require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{
				"crs_account_id": crsAccountID,
			}))
			admin := newAdminAccountWriteTestService(repo, repo.client)
			var primarySource *service.Account
			upstream := &openAIRefreshResultClient{
				beforeResult: func() error {
					var readError error
					primarySource, readError = repo.GetByID(ctx, account.ID)
					if readError != nil {
						return readError
					}
					return changeOpenAIRefreshSource(ctx, admin, primarySource, change)
				},
			}
			oauth := service.ProvideOpenAIOAuthService(nil, upstream, nil, service.NewOAuthRefreshAPI(repo, nil))
			t.Cleanup(oauth.Stop)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				if request.URL.Path == "/web/auth/login" {
					_ = json.NewEncoder(writer).Encode(map[string]any{
						"success": true,
						"token":   "synthetic-crs-login",
					})
					return
				}
				_ = json.NewEncoder(writer).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"openaiOAuthAccounts": []map[string]any{{
							"id":          crsAccountID,
							"name":        "CRS primary update committed",
							"kind":        "openai-oauth",
							"isActive":    true,
							"schedulable": true,
							"credentials": account.Credentials,
							"extra": map[string]any{
								"codex_fingerprint_mode": "off",
							},
						}},
					},
				})
			}))
			t.Cleanup(server.Close)
			cfg := &config.Config{}
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			cfg.Security.URLAllowlist.AllowPrivateHosts = true
			crs := service.NewCRSSyncService(repo, nil, nil, oauth, nil, cfg)
			result, err := crs.SyncFromCRS(ctx, service.SyncFromCRSInput{
				BaseURL:  server.URL,
				Username: "synthetic-user",
				Password: "synthetic-password",
			})
			require.NoError(t, err)
			require.Equal(t, 1, upstream.refreshCalls)
			require.Equal(t, 1, result.Updated)
			require.Zero(t, result.Failed)
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "CRS primary update committed", stored.Name)
			require.NotNil(t, primarySource)
			require.Equal(t, "Bearer", primarySource.GetCredential("token_type"), "the primary CRS update normalizes credentials before optional refresh")
			requireOpenAIRefreshSourceResult(t, repo, primarySource, change)
		})
	}
}

func TestOpenAIRefreshSaveKeepsOuterRollbackAndCommitVisibility(t *testing.T) {
	ctx := context.Background()
	cache := &schedulerCacheRecorder{}
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, cache)
	account := createPartialCredentialAccount(t, repo, "off")
	credentials := copyJSONMap(account.Credentials)
	credentials["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
	account, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	tokenCache := NewGeminiTokenCache(integrationRedis)
	cacheKey := service.OpenAITokenCacheKey(account)
	require.NoError(t, tokenCache.SetAccessToken(ctx, cacheKey, account.GetCredential("access_token"), time.Minute))
	t.Cleanup(func() { require.NoError(t, tokenCache.DeleteAccessToken(ctx, cacheKey)) })
	upstream := &openAIRefreshResultClient{}
	api := service.NewOAuthRefreshAPI(repo, tokenCache)
	oauth := service.ProvideOpenAIOAuthService(nil, upstream, nil, api)
	t.Cleanup(oauth.Stop)
	tx, err := repo.client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	txctx := dbent.NewTxContext(ctx, tx)
	cache.setAccounts = nil
	result, err := api.RefreshIfNeeded(txctx, account, service.NewOpenAITokenRefresher(oauth, repo), time.Minute)
	require.NoError(t, err)
	require.True(t, result.Refreshed)
	inside, err := repo.GetByID(txctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "refreshed-access", inside.GetCredential("access_token"))
	outside, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, account.Credentials, outside.Credentials)
	cachedToken, err := tokenCache.GetAccessToken(ctx, cacheKey)
	require.NoError(t, err)
	require.Equal(t, account.GetCredential("access_token"), cachedToken)
	require.Empty(t, cache.setAccounts)
	require.NoError(t, tx.Rollback())
	outside, err = repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, account.Credentials, outside.Credentials)
}

func TestOpenAIRefreshCASOnlyEnqueuesAnAppliedCredentialWrite(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createPartialCredentialAccount(t, repo, "off")
	countEvents := func() int {
		var count int
		require.NoError(t, integrationDB.QueryRowContext(ctx,
			"SELECT count(*) FROM scheduler_outbox WHERE account_id = $1", account.ID).Scan(&count))
		return count
	}
	initialEvents := countEvents()
	credentials := copyJSONMap(account.Credentials)
	credentials["access_token"] = "conditional-refresh-access"
	applied, err := repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, account, credentials)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, initialEvents+1, countEvents())
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, credentials, stored.Credentials)
	applied, err = repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, account, credentials)
	require.NoError(t, err)
	require.False(t, applied)
	require.Equal(t, initialEvents+1, countEvents())
}

func TestOpenAIRefreshOutboxFailureRollsBackTheCredentialWrite(t *testing.T) {
	ctx := context.Background()
	cache := &schedulerCacheRecorder{}
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, cache)
	account := createPartialCredentialAccount(t, repo, "off")
	credentials := copyJSONMap(account.Credentials)
	credentials["access_token"] = "must-not-commit-refresh-access"
	tx, err := repo.client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	txctx := dbent.NewTxContext(ctx, tx)
	// This transaction owns the fault constraint and rolls it back with the
	// failed write. Existing outbox rows are deliberately not revalidated.
	_, err = tx.Client().ExecContext(txctx, `ALTER TABLE scheduler_outbox
		ADD CONSTRAINT openai_refresh_outbox_failure CHECK (false) NOT VALID`)
	require.NoError(t, err)
	cache.setAccounts = nil
	applied, err := repo.UpdateOpenAIOAuthCredentialsIfUnchanged(txctx, account, credentials)
	require.Error(t, err)
	require.False(t, applied)
	require.NoError(t, tx.Rollback())
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, account.Credentials, stored.Credentials)
	require.Empty(t, cache.setAccounts)
}

func TestOpenAIPATValidationSaveMatchesModeAndKeepsOwnerFactRules(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		resultUser       string
		resultWorkspace  string
		modeBeforeSave   string
		expectConflict   bool
		expectOwnerFacts bool
	}{
		{
			name:             "same owner keeps its confirmed facts",
			resultUser:       "owner-user",
			resultWorkspace:  "owner-workspace",
			expectOwnerFacts: true,
		},
		{
			name:            "validated different owner discards previous facts",
			resultUser:      "replacement-user",
			resultWorkspace: "replacement-workspace",
		},
		{
			name:            "PAT fingerprint mode change rejects late validation",
			resultUser:      "owner-user",
			resultWorkspace: "owner-workspace",
			modeBeforeSave:  "device",
			expectConflict:  true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repo, "off")
			patCredentials := map[string]any{
				"access_token":       "at-synthetic-validated-pat",
				"auth_mode":          service.OpenAIAuthModePersonalAccessToken,
				"chatgpt_user_id":    "owner-user",
				"chatgpt_account_id": "owner-workspace",
			}
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, patCredentials))
			facts := map[string]any{
				"privacy_mode": service.PrivacyModeTrainingOff,
				"email":        "confirmed-owner@example.invalid",
				"codex_referral_snapshot": map[string]any{
					"eligible": true,
				},
			}
			require.NoError(t, repo.UpdateExtra(ctx, account.ID, facts))
			account, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			admin := newAdminAccountWriteTestService(repo, repo.client)
			if scenario.modeBeforeSave != "" {
				require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{
					"codex_fingerprint_mode": scenario.modeBeforeSave,
				}))
			}
			_, saveErr := admin.SaveOpenAIRefreshResult(ctx, account, &service.OpenAITokenInfo{
				AccessToken:      account.GetOpenAIAccessToken(),
				AuthMode:         service.OpenAIAuthModePersonalAccessToken,
				ChatGPTUserID:    scenario.resultUser,
				ChatGPTAccountID: scenario.resultWorkspace,
			})
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if scenario.expectConflict {
				require.Error(t, saveErr)
				require.Equal(t, account.Credentials, stored.Credentials)
				require.EqualValues(t, scenario.modeBeforeSave, stored.GetCodexFingerprintMode())
				return
			}
			require.NoError(t, saveErr)
			require.Equal(t, scenario.resultUser, stored.GetChatGPTUserID())
			require.Equal(t, scenario.resultWorkspace, stored.GetChatGPTAccountID())
			for key, value := range facts {
				if scenario.expectOwnerFacts {
					require.Equal(t, value, stored.Extra[key])
				} else {
					require.NotContains(t, stored.Extra, key)
				}
			}
			for _, key := range []string{"refresh_token", "id_token", "client_id", "expires_at"} {
				require.NotContains(t, stored.Credentials, key)
			}
		})
	}
}
