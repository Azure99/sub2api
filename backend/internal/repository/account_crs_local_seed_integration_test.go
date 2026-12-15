//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	crsLocalSeed      = "a71b9f80-6079-4cab-bf1d-587af91961c8"
	crsRemoteSeed     = "c3b7e03c-7de6-4701-8f43-a6d143c10445"
	crsConcurrentSeed = "e70c7e5e-00d8-45ae-a333-af8e3f48a07b"
)

func syncCRSOpenAILocalSeed(t *testing.T, repo service.AdminAccountRepository, crsID string, remoteExtra map[string]any) *service.SyncFromCRSResult {
	t.Helper()
	return syncCRSLocalSeedExport(t, repo, map[string]any{
		"openaiOAuthAccounts": []map[string]any{
			{
				"id":          crsID,
				"name":        crsID,
				"kind":        "openai-oauth",
				"isActive":    true,
				"schedulable": true,
				"credentials": map[string]any{
					"access_token": "synthetic-crs-local-seed-access",
				},
				"extra": remoteExtra,
			},
		},
	})
}

func syncCRSLocalSeedExport(t *testing.T, repo service.AdminAccountRepository, exportedAccounts map[string]any) *service.SyncFromCRSResult {
	t.Helper()
	crs, input := newCRSLocalSeedSync(t, repo, exportedAccounts)
	result, err := crs.SyncFromCRS(context.Background(), input)
	require.NoError(t, err)
	require.Zero(t, result.Failed, "%+v", result.Items)
	require.Zero(t, result.Skipped)
	return result
}

func newCRSLocalSeedSync(t *testing.T, repo service.AdminAccountRepository, exportedAccounts map[string]any) (*service.CRSSyncService, service.SyncFromCRSInput) {
	t.Helper()
	exportJSON, err := json.Marshal(map[string]any{
		"success": true,
		"data":    exportedAccounts,
	})
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /web/auth/login", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"success":true,"token":"synthetic-local-seed-login"}`))
	})
	mux.HandleFunc("GET /admin/sync/export-accounts", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(exportJSON)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	crs := service.NewCRSSyncService(repo, nil, nil, nil, nil, cfg)
	return crs, service.SyncFromCRSInput{
		BaseURL:  server.URL,
		Username: "synthetic-local-seed-user",
		Password: "synthetic-local-seed-password",
	}
}

func requireCRSGeneratedLocalSeed(t *testing.T, account *service.Account) {
	t.Helper()
	seed, ok := account.Extra["codex_fingerprint_seed"].(string)
	require.True(t, ok, "an enabled fingerprint mode needs a local seed")
	parsed, err := uuid.Parse(seed)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, parsed)
	require.Equal(t, parsed.String(), seed)
	require.NotEqual(t, crsRemoteSeed, seed, "the remote seed must not become the local seed")
}

func TestCRSOpenAICreateUsesLocallyGeneratedSeed(t *testing.T) {
	for _, scenario := range []struct {
		name            string
		remoteExtra     map[string]any
		expectedMode    string
		expectLocalSeed bool
	}{
		{
			name: "device ignores a valid remote seed",
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode:    "device",
			expectLocalSeed: true,
		},
		{
			name: "session ignores an invalid remote seed",
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "session",
				"codex_fingerprint_seed": "invalid-remote-seed",
			},
			expectedMode:    "session",
			expectLocalSeed: true,
		},
		{
			name: "device mode alone creates a local seed",
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "device",
			},
			expectedMode:    "device",
			expectLocalSeed: true,
		},
		{
			name: "full mode alone creates a local seed",
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "full",
			},
			expectedMode:    "full",
			expectLocalSeed: true,
		},
		{
			name: "off ignores a remote seed without creating one",
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "off",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode: "off",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			crsID := "crs-create-local-seed-" + uuid.NewString()
			t.Cleanup(func() {
				_, err := repo.client.Account.Delete().Where(dbaccount.NameEQ(crsID)).Exec(ctx)
				require.NoError(t, err)
			})

			result := syncCRSOpenAILocalSeed(t, repo, crsID, scenario.remoteExtra)

			require.Equal(t, 1, result.Created)
			require.Zero(t, result.Updated)
			stored, err := repo.GetByCRSAccountID(ctx, crsID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, service.PlatformOpenAI, stored.Platform)
			require.Equal(t, service.AccountTypeOAuth, stored.Type)
			require.EqualValues(t, scenario.expectedMode, stored.GetCodexFingerprintMode())
			if scenario.expectLocalSeed {
				requireCRSGeneratedLocalSeed(t, stored)
			} else {
				require.NotContains(t, stored.Extra, "codex_fingerprint_seed")
			}
		})
	}
}

func createCRSLocalSeedAccount(t *testing.T, repo *accountRepository, platform, crsID string, localExtra map[string]any) *service.Account {
	t.Helper()
	ctx := context.Background()
	extra := copyJSONMap(localExtra)
	extra["crs_account_id"] = crsID
	account := &service.Account{
		Name:        "before-crs-local-seed",
		Platform:    platform,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token": "synthetic-existing-local-seed-access",
		},
		Extra: extra,
	}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	return stored
}

func TestCRSOpenAIUpdatePreservesLocalSeedAndInitializesOnlyWhenNeeded(t *testing.T) {
	for _, scenario := range []struct {
		name                string
		platform            string
		localExtra          map[string]any
		remoteExtra         map[string]any
		expectedMode        string
		expectedSeed        string
		expectGeneratedSeed bool
	}{
		{
			name:     "a remote replacement cannot change a valid local seed",
			platform: service.PlatformOpenAI,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": crsLocalSeed,
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "full",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode: "full",
			expectedSeed: crsLocalSeed,
		},
		{
			name:     "omitted remote mode and seed preserve both local values",
			platform: service.PlatformOpenAI,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "session",
				"codex_fingerprint_seed": crsLocalSeed,
			},
			remoteExtra:  map[string]any{},
			expectedMode: "session",
			expectedSeed: crsLocalSeed,
		},
		{
			name:     "turning off retains the valid local seed",
			platform: service.PlatformOpenAI,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": crsLocalSeed,
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "off",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode: "off",
			expectedSeed: crsLocalSeed,
		},
		{
			name:     "enabling device creates a missing local seed",
			platform: service.PlatformOpenAI,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "off",
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode:        "device",
			expectGeneratedSeed: true,
		},
		{
			name:     "an enabled final mode replaces an invalid local seed",
			platform: service.PlatformOpenAI,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "session",
				"codex_fingerprint_seed": "invalid-local-seed",
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_seed": "invalid-remote-seed",
			},
			expectedMode:        "session",
			expectGeneratedSeed: true,
		},
		{
			name:     "an inherited full mode creates a missing local seed",
			platform: service.PlatformOpenAI,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "full",
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode:        "full",
			expectGeneratedSeed: true,
		},
		{
			name:     "off does not initialize a missing local seed",
			platform: service.PlatformOpenAI,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "off",
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode: "off",
		},
		{
			name:     "changing platform preserves a valid local seed",
			platform: service.PlatformAnthropic,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "off",
				"codex_fingerprint_seed": crsLocalSeed,
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "device",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode: "device",
			expectedSeed: crsLocalSeed,
		},
		{
			name:     "changing platform with full mode creates a local seed",
			platform: service.PlatformAnthropic,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "off",
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "full",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode:        "full",
			expectGeneratedSeed: true,
		},
		{
			name:     "changing platform with off mode does not create a seed",
			platform: service.PlatformAnthropic,
			localExtra: map[string]any{
				"codex_fingerprint_mode": "off",
			},
			remoteExtra: map[string]any{
				"codex_fingerprint_mode": "off",
				"codex_fingerprint_seed": crsRemoteSeed,
			},
			expectedMode: "off",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			crsID := "crs-update-local-seed-" + uuid.NewString()
			account := createCRSLocalSeedAccount(t, repo, scenario.platform, crsID, scenario.localExtra)

			result := syncCRSOpenAILocalSeed(t, repo, crsID, scenario.remoteExtra)

			require.Equal(t, 1, result.Updated)
			require.Zero(t, result.Created)
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, service.PlatformOpenAI, stored.Platform)
			require.Equal(t, service.AccountTypeOAuth, stored.Type)
			require.EqualValues(t, scenario.expectedMode, stored.GetCodexFingerprintMode())
			if scenario.expectedSeed != "" {
				require.Equal(t, scenario.expectedSeed, stored.Extra["codex_fingerprint_seed"])
			} else if scenario.expectGeneratedSeed {
				requireCRSGeneratedLocalSeed(t, stored)
			} else {
				require.NotContains(t, stored.Extra, "codex_fingerprint_seed")
			}
		})
	}
}

type crsLocalSeedChangedBeforeLockedUpdate struct {
	*accountRepository
	preReadSeed         any
	localSeedAtWrite    any
	localSeedWriteError error
}

func (repo *crsLocalSeedChangedBeforeLockedUpdate) GetByCRSAccountID(ctx context.Context, crsID string) (*service.Account, error) {
	account, err := repo.accountRepository.GetByCRSAccountID(ctx, crsID)
	if account != nil {
		repo.preReadSeed = account.Extra["codex_fingerprint_seed"]
	}
	return account, err
}

func (repo *crsLocalSeedChangedBeforeLockedUpdate) UpdateWithAccountBillingSettings(ctx context.Context, account *service.Account, settings service.AccountBillingSettingsUpdate) error {
	if settings.CRSOpenAIUpdate == nil {
		return repo.accountRepository.UpdateWithAccountBillingSettings(ctx, account, settings)
	}
	independentContext := context.Background()
	current, err := repo.accountRepository.GetByID(independentContext, account.ID)
	if err != nil {
		repo.localSeedWriteError = err
		return err
	}
	extra := copyJSONMap(current.Extra)
	extra["codex_fingerprint_seed"] = crsConcurrentSeed
	// Install the fixture's local seed in a committed PG write after the CRS
	// service read, then let the production repository take its own row lock.
	changed, err := repo.client.Account.UpdateOneID(account.ID).SetExtra(extra).Save(independentContext)
	repo.localSeedWriteError = err
	if err != nil {
		return err
	}
	repo.localSeedAtWrite = changed.Extra["codex_fingerprint_seed"]
	return repo.accountRepository.UpdateWithAccountBillingSettings(ctx, account, settings)
}

func TestCRSOpenAIUpdateUsesSeedFromLockedCurrentRow(t *testing.T) {
	ctx := context.Background()
	realRepo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	crsID := "crs-current-local-seed-" + uuid.NewString()
	account := createCRSLocalSeedAccount(t, realRepo, service.PlatformOpenAI, crsID, map[string]any{
		"codex_fingerprint_mode": "device",
		"codex_fingerprint_seed": crsLocalSeed,
	})
	repo := &crsLocalSeedChangedBeforeLockedUpdate{accountRepository: realRepo}

	result := syncCRSOpenAILocalSeed(t, repo, crsID, map[string]any{
		"codex_fingerprint_mode": "device",
		"codex_fingerprint_seed": crsRemoteSeed,
	})

	require.Equal(t, 1, result.Updated)
	require.NoError(t, repo.localSeedWriteError)
	require.Equal(t, crsLocalSeed, repo.preReadSeed)
	require.Equal(t, crsConcurrentSeed, repo.localSeedAtWrite)
	stored, err := realRepo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.EqualValues(t, "device", stored.GetCodexFingerprintMode())
	require.Equal(t, crsConcurrentSeed, stored.Extra["codex_fingerprint_seed"])
}

func TestCRSOpenAIAPIKeyCannotCarryRemoteSeedIntoOAuthConversion(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	crsID := "crs-api-key-to-oauth-local-seed-" + uuid.NewString()
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.NameEQ(crsID)).Exec(ctx)
		require.NoError(t, err)
	})

	created := syncCRSLocalSeedExport(t, repo, map[string]any{
		"openaiResponsesAccounts": []map[string]any{
			{
				"id":          crsID,
				"name":        crsID,
				"kind":        "openai-responses",
				"isActive":    true,
				"schedulable": true,
				"credentials": map[string]any{
					"api_key": "synthetic-crs-api-key-before-oauth",
				},
				"extra": map[string]any{
					"codex_fingerprint_mode": "off",
					"codex_fingerprint_seed": crsRemoteSeed,
				},
			},
		},
	})

	require.Equal(t, 1, created.Created)
	require.Zero(t, created.Updated)
	apiKeyAccount, err := repo.GetByCRSAccountID(ctx, crsID)
	require.NoError(t, err)
	require.NotNil(t, apiKeyAccount)
	require.Equal(t, service.PlatformOpenAI, apiKeyAccount.Platform)
	require.Equal(t, service.AccountTypeAPIKey, apiKeyAccount.Type)
	t.Run("API key excludes the remote seed", func(t *testing.T) {
		require.NotContains(t, apiKeyAccount.Extra, "codex_fingerprint_seed")
	})

	updated := syncCRSOpenAILocalSeed(t, repo, crsID, map[string]any{
		"codex_fingerprint_mode": "device",
	})

	require.Equal(t, 1, updated.Updated)
	require.Zero(t, updated.Created)
	oauthAccount, err := repo.GetByCRSAccountID(ctx, crsID)
	require.NoError(t, err)
	require.NotNil(t, oauthAccount)
	require.Equal(t, apiKeyAccount.ID, oauthAccount.ID)
	require.Equal(t, service.PlatformOpenAI, oauthAccount.Platform)
	require.Equal(t, service.AccountTypeOAuth, oauthAccount.Type)
	require.EqualValues(t, "device", oauthAccount.GetCodexFingerprintMode())
	requireCRSGeneratedLocalSeed(t, oauthAccount)
}

type crsLocalSeedPauseAfterRead struct {
	*accountRepository
	snapshotRead chan<- *service.Account
	resume       <-chan struct{}
}

func (repo *crsLocalSeedPauseAfterRead) GetByCRSAccountID(ctx context.Context, crsID string) (*service.Account, error) {
	snapshot, err := repo.accountRepository.GetByCRSAccountID(ctx, crsID)
	if err != nil || snapshot == nil {
		return snapshot, err
	}
	select {
	case repo.snapshotRead <- snapshot:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-repo.resume:
		return snapshot, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestCRSDelayedAPIKeySyncPreservesLocalSeedCreatedAfterItsRead(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	crsID := "crs-delayed-api-key-local-seed-" + uuid.NewString()
	t.Cleanup(func() {
		stored, err := repo.GetByCRSAccountID(ctx, crsID)
		require.NoError(t, err)
		if stored != nil {
			_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(stored.ID)).Exec(ctx)
			require.NoError(t, err)
		}
	})
	created := syncCRSLocalSeedExport(t, repo, map[string]any{
		"openaiResponsesAccounts": []map[string]any{
			{
				"id":          crsID,
				"name":        crsID,
				"kind":        "openai-responses",
				"isActive":    true,
				"schedulable": true,
				"credentials": map[string]any{
					"api_key": "synthetic-initial-api-key-without-seed",
				},
				"extra": map[string]any{
					"codex_fingerprint_mode": "off",
				},
			},
		},
	})
	require.Equal(t, 1, created.Created)
	initial, err := repo.GetByCRSAccountID(ctx, crsID)
	require.NoError(t, err)
	require.NotNil(t, initial)
	require.Equal(t, service.AccountTypeAPIKey, initial.Type)
	require.NotContains(t, initial.Extra, "codex_fingerprint_seed")
	snapshotRead := make(chan *service.Account, 1)
	resume := make(chan struct{})
	pausedRepo := &crsLocalSeedPauseAfterRead{
		accountRepository: repo,
		snapshotRead:      snapshotRead,
		resume:            resume,
	}
	const delayedName = "CRS delayed API key update keeps current seed"
	delayedService, delayedInput := newCRSLocalSeedSync(t, pausedRepo, map[string]any{
		"openaiResponsesAccounts": []map[string]any{
			{
				"id":          crsID,
				"name":        delayedName,
				"kind":        "openai-responses",
				"isActive":    true,
				"schedulable": true,
				"credentials": map[string]any{
					"api_key": "synthetic-delayed-api-key-without-seed",
				},
				"extra": map[string]any{
					"codex_fingerprint_mode": "off",
					"delayed_sync_note":      "must be applied",
				},
			},
		},
	})
	const synchronizationTimeout = 5 * time.Second
	delayedContext, cancelDelayed := context.WithTimeout(ctx, synchronizationTimeout)
	delayedDone := make(chan struct{})
	var delayedResult *service.SyncFromCRSResult
	var delayedError error
	go func() {
		delayedResult, delayedError = delayedService.SyncFromCRS(delayedContext, delayedInput)
		close(delayedDone)
	}()
	t.Cleanup(func() {
		cancelDelayed()
		select {
		case <-delayedDone:
		case <-time.After(synchronizationTimeout):
			t.Error("the paused CRS sync did not stop after its context was canceled")
		}
	})
	select {
	case snapshot := <-snapshotRead:
		require.Equal(t, initial.ID, snapshot.ID)
		require.Equal(t, service.AccountTypeAPIKey, snapshot.Type)
		require.NotContains(t, snapshot.Extra, "codex_fingerprint_seed")
	case <-delayedContext.Done():
		t.Fatal("the delayed CRS sync did not reach its database read within five seconds")
	}

	generated := syncCRSOpenAILocalSeed(t, repo, crsID, map[string]any{
		"codex_fingerprint_mode": "device",
	})
	require.Equal(t, 1, generated.Updated)
	withLocalSeed, err := repo.GetByID(ctx, initial.ID)
	require.NoError(t, err)
	require.Equal(t, service.AccountTypeOAuth, withLocalSeed.Type)
	requireCRSGeneratedLocalSeed(t, withLocalSeed)
	localSeed := withLocalSeed.Extra["codex_fingerprint_seed"]
	close(resume)
	select {
	case <-delayedDone:
	case <-delayedContext.Done():
		t.Fatal("the delayed CRS sync did not finish after its database read was released")
	}
	require.NoError(t, delayedError)
	require.NotNil(t, delayedResult)
	require.Equal(t, 1, delayedResult.Updated)
	require.Zero(t, delayedResult.Failed, "%+v", delayedResult.Items)
	afterDelayedSync, err := repo.GetByID(ctx, initial.ID)
	require.NoError(t, err)
	require.Equal(t, service.AccountTypeAPIKey, afterDelayedSync.Type)
	require.Equal(t, delayedName, afterDelayedSync.Name)
	require.Equal(t, "synthetic-delayed-api-key-without-seed", afterDelayedSync.GetCredential("api_key"))
	require.Equal(t, "must be applied", afterDelayedSync.Extra["delayed_sync_note"])
	require.Equal(t, localSeed, afterDelayedSync.Extra["codex_fingerprint_seed"])

	reenabled := syncCRSOpenAILocalSeed(t, repo, crsID, map[string]any{
		"codex_fingerprint_mode": "device",
	})
	require.Equal(t, 1, reenabled.Updated)
	afterReenable, err := repo.GetByID(ctx, initial.ID)
	require.NoError(t, err)
	require.Equal(t, service.AccountTypeOAuth, afterReenable.Type)
	require.EqualValues(t, "device", afterReenable.GetCodexFingerprintMode())
	require.Equal(t, localSeed, afterReenable.Extra["codex_fingerprint_seed"])
}
