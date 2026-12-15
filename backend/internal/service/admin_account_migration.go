package service

import (
	"context"
	"strings"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type AccountCreationMode string

// The zero value retains ordinary creation's fresh, system-managed seed.
const AccountCreationDeviceIdentityMigration AccountCreationMode = "device_identity_migration"

var errAccountDeviceIdentityExists = infraerrors.Conflict(
	"ACCOUNT_DEVICE_IDENTITY_EXISTS",
	"an account already holds this device identity; migration does not merge or overwrite existing accounts",
)

func prepareAccountCreationFingerprint(input *CreateAccountInput, extra map[string]any) (map[string]any, error) {
	switch input.CreationMode {
	case "":
		return prepareCodexFingerprintExtraForCreate(input.Platform, input.Type, extra), nil
	case AccountCreationDeviceIdentityMigration:
	default:
		return nil, infraerrors.BadRequest("ACCOUNT_CREATION_MODE_INVALID", "invalid account creation mode")
	}

	account := &Account{Platform: input.Platform, Type: input.Type, Credentials: input.Credentials, Extra: extra}
	if !account.IsOpenAIOAuth() || account.GetCodexFingerprintMode() != codexFingerprintDevice || account.IsOpenAIAgentIdentity() {
		return nil, infraerrors.BadRequest("ACCOUNT_DEVICE_MIGRATION_NOT_ELIGIBLE", "device identity migration requires an OpenAI OAuth account in device mode with its own OAuth credentials")
	}
	accessToken, accessTokenIsString := input.Credentials["access_token"].(string)
	refreshToken, refreshTokenIsString := input.Credentials["refresh_token"].(string)
	if !accessTokenIsString && account.GetOpenAIAccessToken() != "" {
		return nil, infraerrors.BadRequest("ACCOUNT_DEVICE_MIGRATION_TOKEN_TYPE_INVALID", "device identity migration cannot use a non-string access token")
	}
	if !account.IsOpenAIPersonalAccessToken() && !refreshTokenIsString && account.GetOpenAIRefreshToken() != "" {
		return nil, infraerrors.BadRequest("ACCOUNT_DEVICE_MIGRATION_TOKEN_TYPE_INVALID", "device identity migration cannot use a non-string refresh token")
	}
	hasAccessToken := strings.TrimSpace(accessToken) != ""
	hasRefreshToken := strings.TrimSpace(refreshToken) != ""
	if !hasAccessToken && (account.IsOpenAIPersonalAccessToken() || !hasRefreshToken) {
		return nil, infraerrors.BadRequest("ACCOUNT_DEVICE_MIGRATION_CREDENTIALS_MISSING", "device identity migration requires an access or refresh token; personal access token accounts require an access token")
	}
	seed, valid := codexFingerprintSeed(extra)
	if !valid {
		return nil, infraerrors.BadRequest("ACCOUNT_DEVICE_MIGRATION_SEED_INVALID", "device identity migration requires the exported account's valid fingerprint seed")
	}
	prepared := shallowCopyMap(extra)
	prepared[codexFingerprintSeedExtraKey] = seed
	return prepared, nil
}

// The target database lock serializes migrations. Ordinary and CRS writers keep
// their existing contracts; this does not establish permanent global uniqueness.
func lockAndCheckMigratedDeviceIdentity(ctx context.Context, tx *dbent.Tx, account *Account) error {
	seed, _ := codexFingerprintSeed(account.Extra)
	installationID := resolveConvergedInstallationID(account, seed)
	if _, err := tx.Client().ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "codex_device_migration:"+installationID); err != nil {
		return err
	}

	// Query after the lock is acquired so READ COMMITTED sees a migration that
	// committed while this request waited. Do not load existing bearer material.
	existing, err := tx.Client().Account.Query().
		Where(dbaccount.DeletedAtIsNil(), dbaccount.PlatformEQ(PlatformOpenAI), dbaccount.TypeIn(AccountTypeOAuth, AccountTypeSetupToken)).
		Select(dbaccount.FieldID, dbaccount.FieldPlatform, dbaccount.FieldType, dbaccount.FieldExtra).
		All(ctx)
	if err != nil {
		return err
	}
	for _, row := range existing {
		candidate := &Account{ID: row.ID, Platform: row.Platform, Type: row.Type, Extra: row.Extra}
		candidateSeed, valid := codexFingerprintSeed(candidate.Extra)
		if !valid {
			continue
		}
		if candidateSeed == seed {
			return errAccountDeviceIdentityExists
		}
		if candidate.GetCodexFingerprintMode() == codexFingerprintOff {
			continue
		}
		if resolveConvergedInstallationID(candidate, candidateSeed) == installationID {
			return errAccountDeviceIdentityExists
		}
	}
	return nil
}
