//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

type codexImportAfterCandidateRead struct {
	service.AdminService
	afterRead func() error
}

func (s *codexImportAfterCandidateRead) ListAccounts(ctx context.Context, page, pageSize int, platform, kind, status, search string, groupID int64, privacy, sortBy, sortOrder string) ([]service.Account, int64, error) {
	accounts, total, err := s.AdminService.ListAccounts(ctx, page, pageSize, platform, kind, status, search, groupID, privacy, sortBy, sortOrder)
	if err != nil {
		return nil, 0, err
	}
	if err := s.afterRead(); err != nil {
		return nil, 0, err
	}
	return accounts, total, nil
}

func importCodexAccountThroughHandler(t *testing.T, admin service.AdminService, credentials map[string]any) *httptest.ResponseRecorder {
	return importCodexAccountForPrincipal(t, admin, credentials, nil)
}

func importCodexAccountForPrincipal(t *testing.T, admin service.AdminService, credentials map[string]any, principal *adminaccess.Principal) *httptest.ResponseRecorder {
	t.Helper()
	content, err := json.Marshal(credentials)
	require.NoError(t, err)
	var body bytes.Buffer
	input := adminhandler.CodexSessionImportRequest{
		Content:  string(content),
		GroupIDs: []int64{},
	}
	if principal == nil {
		skipDefaultGroupBind := true
		input.SkipDefaultGroupBind = &skipDefaultGroupBind
	}
	require.NoError(t, json.NewEncoder(&body).Encode(input))
	handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	if principal != nil {
		router.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), principal))
		})
		router.Use(handler.ScopedAdminKeyAccounts)
	}
	const path = "/api/v1/admin/accounts/import/codex-session"
	router.POST(path, handler.ImportCodexSession)
	request := httptest.NewRequest(http.MethodPost, path, &body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

type codexImportAfterScopedCandidateRead struct {
	service.AdminService
	service.ScopedAdminCodexAccounts
	afterRead func() error
}

func (s *codexImportAfterScopedCandidateRead) ScopedAdminCodexCandidates(ctx context.Context, identity service.ScopedCodexIdentity) ([]service.Account, error) {
	accounts, err := s.ScopedAdminCodexAccounts.ScopedAdminCodexCandidates(ctx, identity)
	if err != nil {
		return nil, err
	}
	if err := s.afterRead(); err != nil {
		return nil, err
	}
	return accounts, nil
}

func TestCodexSessionImportUsesTheSamePartialReplacementPolicyForBothAdministrators(t *testing.T) {
	for _, entry := range []struct {
		name      string
		principal *adminaccess.Principal
	}{
		{name: "full administrator"},
		{
			name: "restricted administrator",
			principal: &adminaccess.Principal{
				KeyID: "codex-session-choice-fixture",
				Policy: adminaccess.Policy{Rules: []adminaccess.Rule{{
					Permissions: []string{
						"accounts.create", "accounts.credentials", "accounts.schedule", "accounts.network",
					},
					IncludeUngrouped: true,
					AccountTypes:     []string{service.AccountTypeOAuth},
					Platforms:        []string{service.PlatformOpenAI},
				}}},
			},
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			for _, scenario := range []struct {
				name         string
				user         string
				initialAT    string
				refreshToken string
				omitStoredID bool
				includeID    bool
				wantFailed   bool
			}{
				{
					name:         "new token with missing raw user cannot inherit old identity",
					initialAT:    "initial-access",
					refreshToken: "imported-refresh",
					wantFailed:   true,
				},
				{
					name:         "missing stored ID token still cannot justify inherited user",
					initialAT:    "initial-access",
					refreshToken: "imported-refresh",
					omitStoredID: true,
					wantFailed:   true,
				},
				{
					name: "same access token only can be imported again",
				},
				{
					name:      "confirmed same owner ID replacement inherits locked latest refresh token",
					user:      "owner-user",
					includeID: true,
				},
				{
					name:       "unconfirmed ID replacement cannot claim refresh inheritance",
					includeID:  true,
					wantFailed: true,
				},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					ctx := context.Background()
					repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
					account := createPartialCredentialAccount(t, repo, "device")
					incoming := map[string]any{
						"access_token": syntheticCodexImportToken(t, scenario.user),
					}
					if scenario.refreshToken != "" {
						incoming["refresh_token"] = scenario.refreshToken
					}
					if scenario.includeID {
						incoming["id_token"] = syntheticCodexImportToken(t, scenario.user)
					}
					initial := copyJSONMap(account.Credentials)
					if scenario.omitStoredID {
						delete(initial, "id_token")
					}
					initial["access_token"] = incoming["access_token"]
					if scenario.initialAT != "" {
						initial["access_token"] = scenario.initialAT
					}
					require.NoError(t, repo.UpdateCredentials(ctx, account.ID, initial))
					require.NoError(t, repo.SetError(ctx, account.ID, "keep existing error"))
					admin := newAdminAccountWriteTestService(repo, repo.client)
					rotateBeforeLock := func() error {
						latest := copyJSONMap(initial)
						latest["refresh_token"] = "locked-latest-refresh"
						latest["client_id"] = "locked-latest-client"
						return repo.UpdateCredentials(ctx, account.ID, latest)
					}
					var writer service.AdminService = &codexImportAfterCandidateRead{
						AdminService: admin,
						afterRead:    rotateBeforeLock,
					}
					if entry.principal != nil {
						writer = &codexImportAfterScopedCandidateRead{
							AdminService:             admin,
							ScopedAdminCodexAccounts: admin.(service.ScopedAdminCodexAccounts),
							afterRead:                rotateBeforeLock,
						}
					}
					response := importCodexAccountForPrincipal(t, writer, incoming, entry.principal)
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
					stored, err := repo.GetByID(ctx, account.ID)
					require.NoError(t, err)
					require.Equal(t, "locked-latest-refresh", stored.GetCredential("refresh_token"))
					require.Equal(t, "locked-latest-client", stored.GetCredential("client_id"))
					expectedID := initial["id_token"]
					if scenario.includeID && !scenario.wantFailed {
						expectedID = incoming["id_token"]
					}
					require.Equal(t, expectedID, stored.Credentials["id_token"])
					require.Equal(t, service.StatusError, stored.Status)
					require.Equal(t, "keep existing error", stored.ErrorMessage)
					if scenario.wantFailed {
						require.Contains(t, response.Body.String(), `"failed":1`)
						require.Equal(t, initial["access_token"], stored.GetCredential("access_token"))
						require.Equal(t, account.Extra, stored.Extra)
						require.NotContains(t, response.Body.String(), "本次 accessToken-only 导入已保留自动续期凭据")
						require.NotContains(t, response.Body.String(), "已按共享的 chatgpt_account_id 匹配并回填")
					} else {
						require.Contains(t, response.Body.String(), `"updated":1`)
						require.Equal(t, incoming["access_token"], stored.GetCredential("access_token"))
					}
				})
			}
		})
	}
}

func TestCodexSessionImportCreatesUnknownOwnerWithoutBorrowingAuthentication(t *testing.T) {
	for _, entry := range []struct {
		name      string
		principal *adminaccess.Principal
	}{
		{name: "full administrator"},
		{
			name:      "restricted administrator",
			principal: adminaccess.FromContext(scopedAccountCommitContext()),
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			response := importCodexAccountForPrincipal(t, newAdminAccountWriteTestService(repo, repo.client), map[string]any{
				"access_token":  "new-unknown-owner-access",
				"refresh_token": "new-unknown-owner-refresh",
			}, entry.principal)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var body struct {
				Data adminhandler.CodexSessionImportResult `json:"data"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.Equal(t, 1, body.Data.Created)
			require.Zero(t, body.Data.Failed)
			require.Len(t, body.Data.Items, 1)
			id := body.Data.Items[0].AccountID
			t.Cleanup(func() {
				_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(id)).Exec(context.Background())
				require.NoError(t, err)
			})
			stored, err := repo.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "new-unknown-owner-access", stored.GetCredential("access_token"))
			require.Equal(t, "new-unknown-owner-refresh", stored.GetCredential("refresh_token"))
			require.Empty(t, stored.GetCredential("id_token"))
			require.Empty(t, stored.GetCredential("chatgpt_user_id"))
		})
	}
}

func syntheticCodexImportToken(t *testing.T, user string) string {
	t.Helper()
	auth := map[string]any{"chatgpt_account_id": "owner-workspace"}
	if user != "" {
		auth["chatgpt_user_id"] = user
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"exp":                         time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": auth,
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	return token
}

func TestCodexSessionImportInheritsRefreshFromLockedLatestRow(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createPartialCredentialAccount(t, repo, "device")
	accessToken := syntheticCodexImportToken(t, "owner-user")
	initial := copyJSONMap(account.Credentials)
	initial["access_token"] = accessToken
	initial["client_id"] = "initial-client"
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, initial))
	admin := &codexImportAfterCandidateRead{
		AdminService: newAdminAccountWriteTestService(repo, repo.client),
		afterRead: func() error {
			rotated := copyJSONMap(initial)
			rotated["refresh_token"] = "latest-refresh"
			rotated["client_id"] = "latest-client"
			return repo.UpdateCredentials(ctx, account.ID, rotated)
		},
	}
	response := importCodexAccountThroughHandler(t, admin, map[string]any{"access_token": accessToken})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"updated":1`)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "latest-refresh", stored.GetCredential("refresh_token"))
	require.Equal(t, "latest-client", stored.GetCredential("client_id"))
	require.Equal(t, account.GetCredential("id_token"), stored.GetCredential("id_token"))
}

func TestCodexSessionImportRejectsUnconfirmedOwnerInheritance(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createPartialCredentialAccount(t, repo, "device")
	response := importCodexAccountThroughHandler(t, newAdminAccountWriteTestService(repo, repo.client), map[string]any{
		"access_token":  syntheticCodexImportToken(t, ""),
		"refresh_token": "new-import-refresh",
	})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"failed":1`)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, account.Credentials, stored.Credentials)
	require.Equal(t, account.Extra, stored.Extra)
}
