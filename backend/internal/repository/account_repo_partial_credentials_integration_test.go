//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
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
