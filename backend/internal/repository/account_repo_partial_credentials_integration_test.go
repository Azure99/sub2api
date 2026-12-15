//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func createPartialCredentialAccount(t *testing.T, repo *accountRepository, mode string) *service.Account {
	t.Helper()
	idToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "owner-user", "chatgpt_account_id": "owner-workspace"},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	account := &service.Account{
		Name: "partial-credential-policy", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"access_token": "initial-access", "refresh_token": "initial-refresh", "id_token": idToken,
			"chatgpt_account_id": "owner-workspace", "chatgpt_user_id": "owner-user",
		},
		Extra: map[string]any{"codex_fingerprint_mode": mode, "privacy_mode": service.PrivacyModeTrainingOff},
	}
	require.NoError(t, repo.Create(context.Background(), account))
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	stored, err := repo.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	return stored
}

func putPartialCredentialAccount(t *testing.T, repo *accountRepository, accountID int64, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	require.NoError(t, json.NewEncoder(&body).Encode(payload))
	handler := adminhandler.NewAccountHandler(newAdminAccountWriteTestService(repo, repo.client), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.PUT("/accounts/:id", handler.Update)
	request := httptest.NewRequest(http.MethodPut, "/accounts/"+strconv.FormatInt(accountID, 10), &body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestPartialCredentialPUTRejectsOldIdentityAndReadsBackOriginal(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	for _, mode := range []string{"device", "off", "session", "full"} {
		t.Run(mode, func(t *testing.T) {
			account := createPartialCredentialAccount(t, repo, mode)
			response := putPartialCredentialAccount(t, repo, account.ID, map[string]any{
				"notes": "must not be saved",
				"credentials": map[string]any{
					"access_token":       "replacement-access",
					"chatgpt_account_id": "owner-workspace",
				},
			})
			require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "OPENAI_PARTIAL_CREDENTIAL_OWNER_UNCONFIRMED")
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, account.Credentials, stored.Credentials)
			require.Equal(t, account.Extra, stored.Extra)
			require.Equal(t, account.Notes, stored.Notes)
		})
	}
}

func TestPartialCredentialPUTSameOwnerInheritsLockedLatestRefresh(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createPartialCredentialAccount(t, repo, "device")
	stale, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	rotated := copyJSONMap(account.Credentials)
	rotated["access_token"] = "rotated-access"
	rotated["refresh_token"] = "latest-refresh"
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, rotated))
	input := &service.UpdateAccountInput{
		CredentialsUpdateMode: service.AccountCredentialsAdminEdit,
		Credentials: map[string]any{
			"access_token":       "manual-access",
			"chatgpt_account_id": "owner-workspace",
			"chatgpt_user_id":    "owner-user",
		},
	}
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, stale, service.AccountBillingSettingsUpdate{AdminInput: input}))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "manual-access", stored.GetCredential("access_token"))
	require.Equal(t, "latest-refresh", stored.GetCredential("refresh_token"))
	require.True(t, stored.IsPrivacySet())
	response := putPartialCredentialAccount(t, repo, account.ID, map[string]any{"credentials": map[string]any{
		"access_token":       "manual-with-id-access",
		"id_token":           account.GetCredential("id_token"),
		"chatgpt_account_id": "owner-workspace",
	}})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	stored, err = repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "manual-with-id-access", stored.GetCredential("access_token"))
	require.Equal(t, "latest-refresh", stored.GetCredential("refresh_token"))
}

func TestPartialCredentialPUTIndependentAndUnknownAuthorization(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	for _, owner := range []string{"different", "unknown"} {
		t.Run(owner, func(t *testing.T) {
			account := createPartialCredentialAccount(t, repo, "device")
			incoming := map[string]any{
				"access_token":  "independent-access",
				"refresh_token": nil,
				"id_token":      nil,
			}
			if owner == "different" {
				incoming["chatgpt_account_id"] = "other-workspace"
				incoming["chatgpt_user_id"] = "other-user"
				incoming["refresh_token"] = "independent-refresh"
			}
			response := putPartialCredentialAccount(t, repo, account.ID, map[string]any{"credentials": incoming})
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "independent-access", stored.GetCredential("access_token"))
			require.Empty(t, stored.GetCredential("id_token"))
			require.False(t, stored.IsPrivacySet())
			if owner == "unknown" {
				late, err := repo.UpdateOpenAIResultUsage(ctx, &service.OpenAIResultSource{Selected: account, Credential: account}, map[string]any{"privacy_mode": service.PrivacyModeTrainingOff})
				require.NoError(t, err)
				require.False(t, late.Matched)
				stored, err = repo.GetByID(ctx, account.ID)
				require.NoError(t, err)
				require.False(t, stored.IsPrivacySet())
			}
		})
	}
}

func TestPartialCredentialBulkRejectsAllBeforeWriting(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	matched := createPartialCredentialAccount(t, repo, "device")
	ambiguous := createPartialCredentialAccount(t, repo, "off")
	ambiguous.Credentials["chatgpt_user_id"] = "other-user"
	require.NoError(t, repo.UpdateCredentials(ctx, ambiguous.ID, ambiguous.Credentials))
	beforeMatched, err := repo.GetByID(ctx, matched.ID)
	require.NoError(t, err)
	beforeAmbiguous, err := repo.GetByID(ctx, ambiguous.ID)
	require.NoError(t, err)
	beforeOutbox := countPartialCredentialBulkEvents(t, matched.ID, ambiguous.ID)
	changedName := "must not be saved"
	_, err = repo.BulkUpdate(ctx, []int64{matched.ID, ambiguous.ID}, service.AccountBulkUpdate{
		Name: &changedName,
		Credentials: map[string]any{
			"access_token":       "bulk-access",
			"chatgpt_account_id": "owner-workspace",
			"chatgpt_user_id":    "owner-user",
		},
	})
	require.ErrorContains(t, err, "OPENAI_PARTIAL_CREDENTIAL_OWNER_UNCONFIRMED")
	for _, before := range []*service.Account{beforeMatched, beforeAmbiguous} {
		stored, err := repo.GetByID(ctx, before.ID)
		require.NoError(t, err)
		require.Equal(t, before.Credentials, stored.Credentials)
		require.Equal(t, before.Extra, stored.Extra)
		require.Equal(t, before.Name, stored.Name)
	}
	afterOutbox := countPartialCredentialBulkEvents(t, matched.ID, ambiguous.ID)
	require.Equal(t, beforeOutbox, afterOutbox)
	_, err = repo.BulkUpdate(ctx, []int64{matched.ID}, service.AccountBulkUpdate{Credentials: map[string]any{
		"access_token":       "allowed-bulk-access",
		"chatgpt_account_id": "owner-workspace",
		"chatgpt_user_id":    "owner-user",
	}})
	require.NoError(t, err)
	require.Equal(t, beforeOutbox+1, countPartialCredentialBulkEvents(t, matched.ID, ambiguous.ID))
}

func countPartialCredentialBulkEvents(t *testing.T, accountIDs ...int64) int {
	t.Helper()
	var eventCount int
	for _, accountID := range accountIDs {
		payload, err := json.Marshal(map[string]any{"account_ids": []int64{accountID}})
		require.NoError(t, err)
		var count int
		require.NoError(t, integrationDB.QueryRow(`
			SELECT count(*) FROM scheduler_outbox WHERE event_type = $1 AND payload @> $2::jsonb
		`, service.SchedulerOutboxEventAccountBulkChanged, string(payload)).Scan(&count))
		eventCount += count
	}
	return eventCount
}

func TestPartialCredentialBulkIndependentUnknownAndPAT(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	for _, authMode := range []string{"", service.OpenAIAuthModePersonalAccessToken} {
		t.Run(authMode, func(t *testing.T) {
			account := createPartialCredentialAccount(t, repo, "device")
			account.Credentials["auth_mode"] = authMode
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, account.Credentials))
			_, err := repo.BulkUpdate(ctx, []int64{account.ID}, service.AccountBulkUpdate{Credentials: map[string]any{
				"access_token":       "independent-bulk-access",
				"refresh_token":      nil,
				"id_token":           nil,
				"chatgpt_account_id": nil,
				"chatgpt_user_id":    nil,
				"auth_mode":          authMode,
			}})
			require.NoError(t, err)
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "independent-bulk-access", stored.GetCredential("access_token"))
			require.Empty(t, stored.GetCredential("refresh_token"))
			require.Empty(t, stored.GetCredential("chatgpt_user_id"))
		})
	}
}

func TestPartialCredentialPUTInternalModesCannotBeBound(t *testing.T) {
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createPartialCredentialAccount(t, repo, "device")
	for _, mode := range []string{string(service.AccountCredentialsAdminEdit), string(service.AccountCredentialsOAuthReauthorization)} {
		response := putPartialCredentialAccount(t, repo, account.ID, map[string]any{
			"credentials_update_mode": mode,
			"credentials":             map[string]any{"access_token": "replacement-access"},
		})
		require.Equal(t, http.StatusBadRequest, response.Code)
	}
}

func TestPartialCredentialScopedPUTUsesUnmergedInput(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createPartialCredentialAccount(t, repo, "device")
	principal := &adminaccess.Principal{
		Policy: adminaccess.Policy{
			Rules: []adminaccess.Rule{
				{
					Permissions:      []string{"accounts.credentials"},
					IncludeUngrouped: true,
					AccountTypes:     []string{"oauth"},
					Platforms:        []string{"openai"},
				},
			},
		},
	}
	ctx = adminaccess.WithPrincipal(ctx, principal)
	api, supportsScopedWrites := newAdminAccountWriteTestService(repo, repo.client).(service.ScopedAdminAccounts)
	require.True(t, supportsScopedWrites)
	fields := map[string]json.RawMessage{"credentials": json.RawMessage(`{"access_token":"scoped-new-access"}`)}
	_, err := api.ScopedAdminWrite(ctx, account.ID, "", fields, nil)
	require.Equal(t, http.StatusConflict, infraerrors.Code(err))
	stored, err := repo.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, account.Credentials, stored.Credentials)
	require.True(t, stored.IsPrivacySet())
	fields["credentials"] = json.RawMessage(`{"access_token":"scoped-new-access","chatgpt_user_id":"owner-user","chatgpt_account_id":"owner-workspace"}`)
	_, err = api.ScopedAdminWrite(ctx, account.ID, "", fields, nil)
	require.NoError(t, err)
	stored, err = repo.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, "scoped-new-access", stored.GetCredential("access_token"))
	require.Equal(t, "initial-refresh", stored.GetCredential("refresh_token"))
}

func TestPartialCredentialScopedHTTPBulkKeepsPerRowTransactions(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	matched := createPartialCredentialAccount(t, repo, "device")
	ambiguous := createPartialCredentialAccount(t, repo, "device")
	ambiguous.Credentials["chatgpt_user_id"] = "different-user"
	require.NoError(t, repo.UpdateCredentials(ctx, ambiguous.ID, ambiguous.Credentials))
	require.NoError(t, repo.UpdateExtra(ctx, ambiguous.ID, map[string]any{"privacy_mode": service.PrivacyModeTrainingOff}))
	principal := &adminaccess.Principal{
		Policy: adminaccess.Policy{
			Rules: []adminaccess.Rule{
				{
					Permissions:      []string{"accounts.credentials"},
					IncludeUngrouped: true,
					AccountTypes:     []string{"oauth"},
					Platforms:        []string{"openai"},
				},
			},
		},
	}
	handler := adminhandler.NewAccountHandler(newAdminAccountWriteTestService(repo, repo.client), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), principal))
	})
	router.Use(handler.ScopedAdminKeyAccounts)
	router.PUT("/api/v1/admin/accounts/:id", handler.Update)
	router.POST("/api/v1/admin/accounts/bulk-update", handler.BulkUpdate)
	var body bytes.Buffer
	require.NoError(t, json.NewEncoder(&body).Encode(map[string]any{
		"account_ids": []int64{matched.ID, ambiguous.ID},
		"credentials": map[string]any{
			"access_token":       "scoped-bulk-access",
			"chatgpt_user_id":    "owner-user",
			"chatgpt_account_id": "owner-workspace",
		},
	}))
	request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/bulk-update", &body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result struct {
		Data service.BulkUpdateAccountsResult `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Equal(t, []int64{matched.ID}, result.Data.SuccessIDs)
	require.Equal(t, []int64{ambiguous.ID}, result.Data.FailedIDs)
	var ambiguousResult *service.BulkUpdateAccountResult
	for resultIndex := range result.Data.Results {
		accountResult := &result.Data.Results[resultIndex]
		if accountResult.AccountID == ambiguous.ID {
			ambiguousResult = accountResult
			break
		}
	}
	require.NotNil(t, ambiguousResult, "bulk result must include the ambiguous account")
	require.Contains(t, ambiguousResult.Error, "本次授权")
	require.NotContains(t, response.Body.String(), "different-user")
	stored, err := repo.GetByID(ctx, matched.ID)
	require.NoError(t, err)
	require.Equal(t, "scoped-bulk-access", stored.GetCredential("access_token"))
	require.Equal(t, "initial-refresh", stored.GetCredential("refresh_token"))
	stored, err = repo.GetByID(ctx, ambiguous.ID)
	require.NoError(t, err)
	require.Equal(t, ambiguous.Credentials, stored.Credentials)
	require.True(t, stored.IsPrivacySet())

	request = httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/"+strconv.FormatInt(ambiguous.ID, 10),
		bytes.NewBufferString(`{"credentials":{"access_token":"scoped-put-access"}}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "本次授权")
	require.NotContains(t, response.Body.String(), "稍后重试")
	stored, err = repo.GetByID(ctx, ambiguous.ID)
	require.NoError(t, err)
	require.Equal(t, ambiguous.Credentials, stored.Credentials)
}

type partialCredentialRefreshClient struct {
	service.OpenAIOAuthClient
	usedRefreshToken string
	response         openai.TokenResponse
}

func (client *partialCredentialRefreshClient) RefreshTokenWithClientID(_ context.Context, refreshToken, _, _ string) (*openai.TokenResponse, error) {
	client.usedRefreshToken = refreshToken
	return &client.response, nil
}

func TestPartialCredentialPolicyPreservesInternalRefreshHandlers(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	for _, entrypoint := range []string{"account management", "OpenAI OAuth"} {
		t.Run(entrypoint, func(t *testing.T) {
			account := createPartialCredentialAccount(t, repo, "off")
			client := &partialCredentialRefreshClient{
				response: openai.TokenResponse{
					AccessToken:  "refreshed-access",
					RefreshToken: "refreshed-refresh",
					ExpiresIn:    3600,
				},
			}
			oauthService := service.NewOpenAIOAuthService(nil, client)
			adminService := newAdminAccountWriteTestService(repo, repo.client)
			gin.SetMode(gin.TestMode)
			router := gin.New()
			var route string
			if entrypoint == "account management" {
				handler := adminhandler.NewAccountHandler(adminService, nil, oauthService, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
				route = "/api/v1/admin/accounts/:id/refresh"
				router.POST(route, handler.Refresh)
			} else {
				handler := adminhandler.NewOpenAIOAuthHandler(oauthService, adminService, nil, nil)
				route = "/api/v1/admin/openai/accounts/:id/refresh"
				router.POST(route, handler.RefreshAccountToken)
			}
			url := strings.Replace(route, ":id", strconv.FormatInt(account.ID, 10), 1)
			request := httptest.NewRequest(http.MethodPost, url, nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, "initial-refresh", client.usedRefreshToken)
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "refreshed-access", stored.GetCredential("access_token"))
			require.Equal(t, "refreshed-refresh", stored.GetCredential("refresh_token"))
		})
	}
}
