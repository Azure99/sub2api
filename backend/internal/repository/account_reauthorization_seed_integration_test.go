//go:build integration

package repository

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAdminReauthorizationPreparesFinalDeviceSeed(t *testing.T) {
	const localSeed = "b840207d-0e6d-483a-8d6f-2b0c3a26a779"
	remoteSeed := uuid.NewString()
	for _, scenario := range []struct {
		name         string
		method       string
		existingSeed string
		extra        map[string]any
		wantMode     string
	}{
		{
			name:     "reauthorization enables device for the first time",
			method:   http.MethodPost,
			extra:    map[string]any{"codex_fingerprint_mode": "device"},
			wantMode: "device",
		},
		{
			name:         "reauthorization retains the local seed",
			method:       http.MethodPost,
			existingSeed: localSeed,
			extra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": remoteSeed,
			},
			wantMode: "device",
		},
		{
			name:   "reauthorization cannot select a remote seed",
			method: http.MethodPost,
			extra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": remoteSeed,
			},
			wantMode: "device",
		},
		{
			name:   "ordinary configuration edit enables device",
			method: http.MethodPut,
			extra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": remoteSeed,
			},
			wantMode: "device",
		},
		{
			name:     "reauthorization leaves device disabled unless requested",
			method:   http.MethodPost,
			wantMode: "off",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repo, "off")
			if scenario.existingSeed != "" {
				account.Extra["codex_fingerprint_seed"] = scenario.existingSeed
				require.NoError(t, repo.client.Account.UpdateOneID(account.ID).SetExtra(account.Extra).Exec(ctx))
			} else {
				require.NotContains(t, account.Extra, "codex_fingerprint_seed")
			}
			handler := adminhandler.NewAccountHandler(newAdminAccountWriteTestService(repo, repo.client), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			router := gin.New()
			router.POST("/accounts/:id/apply-oauth-credentials", handler.ApplyOAuthCredentials)
			router.PUT("/accounts/:id", handler.Update)

			var payload any
			path := fmt.Sprintf("/accounts/%d", account.ID)
			if scenario.method == http.MethodPost {
				extra := map[string]any{
					"email":        "reauthorized@example.invalid",
					"privacy_mode": service.PrivacyModeTrainingOff,
				}
				for key, value := range scenario.extra {
					extra[key] = value
				}
				payload = adminhandler.ApplyOAuthCredentialsRequest{
					Type:        service.AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "reauthorized-access"},
					Extra:       extra,
				}
				path += "/apply-oauth-credentials"
			} else {
				payload = adminhandler.UpdateAccountRequest{
					CredentialsUpdateMode: service.AccountCredentialsConfiguration,
					Extra:                 scenario.extra,
				}
			}
			var body bytes.Buffer
			require.NoError(t, json.NewEncoder(&body).Encode(payload))
			request := httptest.NewRequest(scenario.method, path, &body)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())

			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.wantMode, stored.Extra["codex_fingerprint_mode"])
			if scenario.method == http.MethodPost {
				require.Equal(t, "reauthorized-access", stored.GetCredential("access_token"))
				require.Equal(t, "reauthorized@example.invalid", stored.Extra["email"])
				require.Equal(t, service.PrivacyModeTrainingOff, stored.Extra["privacy_mode"])
			}
			if scenario.wantMode == "off" {
				require.NotContains(t, stored.Extra, "codex_fingerprint_seed")
				return
			}
			seed := requireCanonicalReauthorizationDeviceSeed(t, stored)
			require.NotEqual(t, remoteSeed, seed)
			if scenario.existingSeed != "" {
				require.Equal(t, scenario.existingSeed, seed)
			}
		})
	}
}

func TestAdminReauthorizationDeviceSeedUsesCallerTransaction(t *testing.T) {
	for _, outcome := range []string{"commit", "rollback"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createPartialCredentialAccount(t, repo, "off")
			transaction, err := repo.client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			require.NoError(t, err)
			defer func() { _ = transaction.Rollback() }()
			transactionContext := dbent.NewTxContext(ctx, transaction)

			handler := adminhandler.NewAccountHandler(newAdminAccountWriteTestService(repo, repo.client), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			router := gin.New()
			router.POST("/accounts/:id/apply-oauth-credentials", handler.ApplyOAuthCredentials)
			var body bytes.Buffer
			require.NoError(t, json.NewEncoder(&body).Encode(adminhandler.ApplyOAuthCredentialsRequest{
				Type:        service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "transaction-reauthorized-access"},
				Extra:       map[string]any{"codex_fingerprint_mode": "device"},
			}))
			request := httptest.NewRequest(http.MethodPost,
				fmt.Sprintf("/accounts/%d/apply-oauth-credentials", account.ID), &body).WithContext(transactionContext)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			pending, err := repo.GetByID(transactionContext, account.ID)
			require.NoError(t, err)
			seed := requireCanonicalReauthorizationDeviceSeed(t, pending)

			outside, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "off", outside.Extra["codex_fingerprint_mode"])
			require.NotContains(t, outside.Extra, "codex_fingerprint_seed")
			require.Equal(t, "initial-access", outside.GetCredential("access_token"))
			if outcome == "commit" {
				require.NoError(t, transaction.Commit())
			} else {
				require.NoError(t, transaction.Rollback())
			}
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if outcome == "commit" {
				require.Equal(t, seed, stored.Extra["codex_fingerprint_seed"])
				require.Equal(t, "device", stored.Extra["codex_fingerprint_mode"])
				require.Equal(t, "transaction-reauthorized-access", stored.GetCredential("access_token"))
			} else {
				require.Equal(t, "off", stored.Extra["codex_fingerprint_mode"])
				require.NotContains(t, stored.Extra, "codex_fingerprint_seed")
				require.Equal(t, "initial-access", stored.GetCredential("access_token"))
			}
		})
	}
}

func requireCanonicalReauthorizationDeviceSeed(t *testing.T, account *service.Account) string {
	t.Helper()
	seed, ok := account.Extra["codex_fingerprint_seed"].(string)
	require.True(t, ok, "device mode must persist its local fingerprint seed")
	parsed, err := uuid.Parse(seed)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, parsed)
	require.Equal(t, parsed.String(), seed)
	return seed
}
