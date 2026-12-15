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
