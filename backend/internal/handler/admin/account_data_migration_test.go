package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestImportDataMigrationPreservesRawCredentialsAndSetsExplicitIntent(t *testing.T) {
	idToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    "token-user",
			"chatgpt_account_id": "token-workspace",
		},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	for _, preserve := range []bool{false, true} {
		name := "ordinary import enriches missing fields"
		if preserve {
			name = "migration keeps the exported map"
		}
		t.Run(name, func(t *testing.T) {
			router, adminSvc := setupAccountDataRouter()
			credentials := map[string]any{
				"access_token":       "opaque-access",
				"refresh_token":      "latest-refresh",
				"id_token":           idToken,
				"chatgpt_account_id": "",
				"chatgpt_user_id":    "",
			}
			payload := DataImportRequest{
				PreserveDeviceIdentity: preserve,
				Data: DataPayload{
					Proxies: []DataProxy{},
					Accounts: []DataAccount{{
						Name:        "imported-device",
						Platform:    service.PlatformOpenAI,
						Type:        service.AccountTypeOAuth,
						Credentials: credentials,
						Extra: map[string]any{
							"codex_fingerprint_mode": "device",
							"codex_fingerprint_seed": "7c055f22-a817-4f1f-8e71-b714d2cf37a1",
						},
					}},
				},
			}
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/data", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Len(t, adminSvc.createdAccounts, 1)
			createdInput := adminSvc.createdAccounts[0]
			if preserve {
				require.Equal(t, service.AccountCreationDeviceIdentityMigration, createdInput.CreationMode)
				require.Equal(t, credentials, createdInput.Credentials)
			} else {
				require.Empty(t, createdInput.CreationMode)
				require.Equal(t, "token-user", createdInput.Credentials["chatgpt_user_id"])
				require.Equal(t, "token-workspace", createdInput.Credentials["chatgpt_account_id"])
			}
		})
	}
}

func TestDataImportMigrationFlagPreservesLegacyIdempotencyFingerprint(t *testing.T) {
	// This is the existing import request contract before the optional flag.
	legacy := struct {
		Data                 DataPayload `json:"data"`
		SkipDefaultGroupBind *bool       `json:"skip_default_group_bind"`
	}{Data: DataPayload{Proxies: []DataProxy{}, Accounts: []DataAccount{}}}
	request := DataImportRequest{Data: legacy.Data}
	legacyFingerprint, err := service.BuildIdempotencyFingerprint(http.MethodPost, "/api/v1/admin/accounts/data", "admin:1", legacy)
	require.NoError(t, err)
	ordinaryFingerprint, err := service.BuildIdempotencyFingerprint(http.MethodPost, "/api/v1/admin/accounts/data", "admin:1", request)
	require.NoError(t, err)
	require.Equal(t, legacyFingerprint, ordinaryFingerprint)

	request.PreserveDeviceIdentity = true
	migrationFingerprint, err := service.BuildIdempotencyFingerprint(http.MethodPost, "/api/v1/admin/accounts/data", "admin:1", request)
	require.NoError(t, err)
	require.NotEqual(t, ordinaryFingerprint, migrationFingerprint)
}
