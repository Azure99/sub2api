//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAdminReauthorizationDeviceSeedExportsAndMigrates(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createPartialCredentialAccount(t, repo, "off")
	require.NotContains(t, account.Extra, "codex_fingerprint_seed")
	admin := newDeviceMigrationTestService(repo.client, repo, nil)
	router := deviceMigrationRouter(admin)
	handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router.POST("/accounts/:id/apply-oauth-credentials", handler.ApplyOAuthCredentials)
	var body bytes.Buffer
	require.NoError(t, json.NewEncoder(&body).Encode(adminhandler.ApplyOAuthCredentialsRequest{
		Type:        service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "reauthorized-access"},
		Extra: map[string]any{
			"codex_fingerprint_mode": "device",
			"email":                  "reauthorized@example.invalid",
			"privacy_mode":           service.PrivacyModeTrainingOff,
		},
	}))
	request := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/accounts/%d/apply-oauth-credentials", account.ID), &body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "device", stored.Extra["codex_fingerprint_mode"])
	require.Equal(t, "reauthorized-access", stored.GetCredential("access_token"))
	require.Equal(t, "reauthorized@example.invalid", stored.Extra["email"])
	require.Equal(t, service.PrivacyModeTrainingOff, stored.Extra["privacy_mode"])
	seed := requireCanonicalReauthorizationDeviceSeed(t, stored)

	exported := httptest.NewRecorder()
	router.ServeHTTP(exported, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/accounts/data?ids=%d&include_proxies=false", stored.ID), nil))
	require.Equal(t, http.StatusOK, exported.Code, exported.Body.String())
	var exportEnvelope struct {
		Data adminhandler.DataPayload `json:"data"`
	}
	require.NoError(t, json.Unmarshal(exported.Body.Bytes(), &exportEnvelope))
	require.Len(t, exportEnvelope.Data.Accounts, 1)
	exportedAccount := &exportEnvelope.Data.Accounts[0]
	require.Equal(t, seed, exportedAccount.Extra["codex_fingerprint_seed"])
	require.Equal(t, stored.Credentials, exportedAccount.Credentials)

	// The disposable database represents both instances. Remove the source
	// fixture after export so it does not conflict with the target identity.
	_, err = repo.client.Account.Delete().Where(dbaccount.IDEQ(stored.ID)).Exec(ctx)
	require.NoError(t, err)
	exportedAccount.Name = "reauthorized-device-migration-" + uuid.NewString()
	cleanupDeviceMigrationAccounts(t, repo, exportedAccount.Name)
	skipDefaultGroupBind := true
	imported := importDeviceMigrationAccounts(t, router, adminhandler.DataImportRequest{
		Data:                   exportEnvelope.Data,
		SkipDefaultGroupBind:   &skipDefaultGroupBind,
		PreserveDeviceIdentity: true,
	}, "reauthorized-device-migration-"+uuid.NewString())
	require.Equal(t, http.StatusOK, imported.Code, imported.Body.String())
	var importEnvelope struct {
		Data adminhandler.DataImportResult `json:"data"`
	}
	require.NoError(t, json.Unmarshal(imported.Body.Bytes(), &importEnvelope))
	require.Equal(t, 1, importEnvelope.Data.AccountCreated, imported.Body.String())
	require.Zero(t, importEnvelope.Data.AccountFailed, imported.Body.String())
	migrated, err := repo.client.Account.Query().Where(dbaccount.NameEQ(exportedAccount.Name)).Only(ctx)
	require.NoError(t, err)
	require.Equal(t, seed, migrated.Extra["codex_fingerprint_seed"])
	require.Equal(t, stored.Credentials, migrated.Credentials)
}
