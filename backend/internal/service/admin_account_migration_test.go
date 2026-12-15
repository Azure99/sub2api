package service

import (
	"encoding/json"
	"maps"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestBuildAccountDeviceMigrationQualification(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		platform      string
		accountType   string
		mode          string
		credentials   map[string]any
		expectedError string
	}{
		{
			name:        "opaque access token without owner or ID token",
			credentials: map[string]any{"access_token": "opaque-access"},
		},
		{
			name:        "refresh token without access token",
			credentials: map[string]any{"refresh_token": "opaque-refresh"},
		},
		{
			name: "null access token remains RT-only",
			credentials: map[string]any{
				"access_token":  nil,
				"refresh_token": "opaque-refresh",
			},
		},
		{
			name: "null refresh token remains AT-only",
			credentials: map[string]any{
				"access_token":  "opaque-access",
				"refresh_token": nil,
			},
		},
		{
			name: "unused non-string value is not sent as a bearer",
			credentials: map[string]any{
				"access_token":  false,
				"refresh_token": "opaque-refresh",
			},
		},
		{
			name: "PAT with access token",
			credentials: map[string]any{
				"auth_mode":    OpenAIAuthModePersonalAccessToken,
				"access_token": "opaque-pat-access",
			},
		},
		{
			name: "legacy PAT with access token",
			credentials: map[string]any{
				"openai_auth_mode": OpenAIAuthModePersonalAccessToken,
				"access_token":     "opaque-pat-access",
			},
		},
		{
			name: "PAT refresh token is not its bearer",
			credentials: map[string]any{
				"auth_mode":     OpenAIAuthModePersonalAccessToken,
				"refresh_token": "unused-refresh",
			},
			expectedError: "ACCOUNT_DEVICE_MIGRATION_CREDENTIALS_MISSING",
		},
		{
			name: "numeric access token is not authorization material",
			credentials: map[string]any{
				"access_token":  json.Number("123"),
				"refresh_token": float64(456),
			},
			expectedError: "ACCOUNT_DEVICE_MIGRATION_TOKEN_TYPE_INVALID",
		},
		{
			name: "numeric bearer would override a valid refresh token",
			credentials: map[string]any{
				"access_token":  float64(123),
				"refresh_token": "opaque-refresh",
			},
			expectedError: "ACCOUNT_DEVICE_MIGRATION_TOKEN_TYPE_INVALID",
		},
		{
			name: "numeric refresh token would be used after a valid bearer",
			credentials: map[string]any{
				"access_token":  "opaque-access",
				"refresh_token": json.Number("456"),
			},
			expectedError: "ACCOUNT_DEVICE_MIGRATION_TOKEN_TYPE_INVALID",
		},
		{
			name: "PAT does not consume a residual numeric refresh token",
			credentials: map[string]any{
				"auth_mode":     OpenAIAuthModePersonalAccessToken,
				"access_token":  "opaque-pat-access",
				"refresh_token": float64(456),
			},
		},
		{
			name: "blank tokens are not authorization material",
			credentials: map[string]any{
				"access_token":  " \t",
				"refresh_token": "\n",
			},
			expectedError: "ACCOUNT_DEVICE_MIGRATION_CREDENTIALS_MISSING",
		},
		{
			name: "agent signature mode ignores a residual bearer",
			credentials: map[string]any{
				"auth_mode":    OpenAIAuthModeAgentIdentity,
				"access_token": "residual-access",
			},
			expectedError: "ACCOUNT_DEVICE_MIGRATION_NOT_ELIGIBLE",
		},
		{
			name:          "other platform",
			platform:      PlatformAnthropic,
			expectedError: "ACCOUNT_DEVICE_MIGRATION_NOT_ELIGIBLE",
		},
		{
			name:          "setup token",
			accountType:   AccountTypeSetupToken,
			expectedError: "ACCOUNT_DEVICE_MIGRATION_NOT_ELIGIBLE",
		},
		{
			name:          "API key",
			accountType:   AccountTypeAPIKey,
			expectedError: "ACCOUNT_DEVICE_MIGRATION_NOT_ELIGIBLE",
		},
		{
			name:          "session mode",
			mode:          "session",
			expectedError: "ACCOUNT_DEVICE_MIGRATION_NOT_ELIGIBLE",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			input := &CreateAccountInput{
				CreationMode: AccountCreationDeviceIdentityMigration,
				Platform:     PlatformOpenAI,
				Type:         AccountTypeOAuth,
				Credentials:  scenario.credentials,
				Extra: map[string]any{
					codexFingerprintModeExtraKey: "device",
					codexFingerprintSeedExtraKey: "\u2003" + testCodexFingerprintSeed + "\n",
				},
			}
			if scenario.platform != "" {
				input.Platform = scenario.platform
			}
			if scenario.accountType != "" {
				input.Type = scenario.accountType
			}
			if scenario.mode != "" {
				input.Extra[codexFingerprintModeExtraKey] = scenario.mode
			}
			created, err := buildAccountForCreate(input, maps.Clone(input.Extra))
			if scenario.expectedError != "" {
				require.Equal(t, scenario.expectedError, infraerrors.Reason(err))
				require.Nil(t, created)
				return
			}
			require.NoError(t, err)
			require.Equal(t, testCodexFingerprintSeed, created.Extra[codexFingerprintSeedExtraKey])
			require.Equal(t, input.Credentials, created.Credentials)
		})
	}
}

func TestBuildAccountDeviceMigrationRejectsMissingOrInvalidSeed(t *testing.T) {
	for _, scenario := range []struct {
		name string
		seed any
	}{
		{
			name: "missing",
		},
		{
			name: "blank",
			seed: " ",
		},
		{
			name: "malformed",
			seed: "not-a-seed",
		},
		{
			name: "nil UUID",
			seed: "00000000-0000-0000-0000-000000000000",
		},
		{
			name: "noncanonical uppercase",
			seed: "7C055F22-A817-4F1F-8E71-B714D2CF37A1",
		},
		{
			name: "non-string",
			seed: 42,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			input := &CreateAccountInput{
				CreationMode: AccountCreationDeviceIdentityMigration,
				Platform:     PlatformOpenAI,
				Type:         AccountTypeOAuth,
				Credentials:  map[string]any{"access_token": "opaque-access"},
				Extra: map[string]any{
					codexFingerprintModeExtraKey: "device",
					codexFingerprintSeedExtraKey: scenario.seed,
				},
			}
			created, err := buildAccountForCreate(input, maps.Clone(input.Extra))
			require.Equal(t, "ACCOUNT_DEVICE_MIGRATION_SEED_INVALID", infraerrors.Reason(err))
			require.Nil(t, created)
		})
	}
}
