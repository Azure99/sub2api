//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const (
	crsCachePrimaryAccessToken     = "crs-primary-access"
	crsCachePrimaryRefreshToken    = "crs-primary-refresh"
	crsCacheRefreshedAccessToken   = "crs-refreshed-access"
	crsCacheRefreshedRefreshToken  = "crs-refreshed-refresh"
	crsCacheConcurrentAccessToken  = "concurrent-before-crs-access"
	crsCacheReplacementAccessToken = "replacement-after-crs-access"
)

type crsOpenAIRefreshCacheFixture struct {
	repo               *accountRepository
	account            *service.Account
	cache              service.GeminiTokenCache
	cacheKey           string
	initialCacheExpiry int64
	upstream           *openAIRefreshReviewHTTPUpstream
	input              service.SyncFromCRSInput
	cfg                *config.Config
}

func createCRSOpenAIRefreshCacheFixture(t *testing.T) *crsOpenAIRefreshCacheFixture {
	t.Helper()
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshReviewAccount(t, repo, "off")
	const crsAccountID = "openai-crs-cache-source"
	require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{
		"crs_account_id": crsAccountID,
	}))
	account, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	cache := NewGeminiTokenCache(integrationRedis)
	cacheKey := service.OpenAITokenCacheKey(account)
	require.NoError(t, cache.SetAccessToken(ctx, cacheKey, account.GetCredential("access_token"), time.Hour))
	t.Cleanup(func() {
		require.NoError(t, cache.DeleteAccessToken(context.Background(), cacheKey))
	})
	initialCacheExpiry, err := integrationRedis.Do(ctx, "PEXPIRETIME", oauthTokenKeyPrefix+cacheKey).Int64()
	require.NoError(t, err)
	primaryCredentials := copyJSONMap(account.Credentials)
	primaryCredentials["access_token"] = crsCachePrimaryAccessToken
	primaryCredentials["refresh_token"] = crsCachePrimaryRefreshToken
	exportJSON, err := json.Marshal(map[string]any{
		"success": true,
		"data": map[string]any{
			"openaiOAuthAccounts": []map[string]any{
				{
					"id":          crsAccountID,
					"name":        "CRS cache primary update",
					"kind":        "openai-oauth",
					"isActive":    true,
					"schedulable": true,
					"credentials": primaryCredentials,
					"extra": map[string]any{
						"codex_fingerprint_mode": "off",
					},
				},
			},
		},
	})
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /web/auth/login", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"success":true,"token":"synthetic-crs-login"}`))
	})
	mux.HandleFunc("GET /admin/sync/export-accounts", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(exportJSON)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, account)
	refreshJSON, err := json.Marshal(openai.TokenResponse{
		AccessToken:  crsCacheRefreshedAccessToken,
		RefreshToken: crsCacheRefreshedRefreshToken,
		IDToken:      account.GetCredential("id_token"),
		TokenType:    "Bearer",
		ExpiresIn:    int64(time.Hour / time.Second),
	})
	require.NoError(t, err)
	upstream.responseJSON = string(refreshJSON)
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	return &crsOpenAIRefreshCacheFixture{
		repo:               repo,
		account:            account,
		cache:              cache,
		cacheKey:           cacheKey,
		initialCacheExpiry: initialCacheExpiry,
		upstream:           upstream,
		input: service.SyncFromCRSInput{
			BaseURL:  server.URL,
			Username: "synthetic-crs-user",
			Password: "synthetic-crs-password",
		},
		cfg: cfg,
	}
}

func newCRSOpenAIRefreshCacheService(t *testing.T, fixture *crsOpenAIRefreshCacheFixture, writer service.AdminAccountRepository) *service.CRSSyncService {
	t.Helper()
	factory := NewOpenAIPrivacyClientFactory(fixture.upstream)
	api := service.NewOAuthRefreshAPI(writer, fixture.cache)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	return service.NewCRSSyncService(writer, nil, nil, oauth, nil, fixture.cfg)
}

func requireCRSOpenAIInitialCache(t *testing.T, fixture *crsOpenAIRefreshCacheFixture) {
	t.Helper()
	ctx := context.Background()
	cached, err := fixture.cache.GetAccessToken(ctx, fixture.cacheKey)
	require.NoError(t, err)
	require.Equal(t, fixture.account.GetCredential("access_token"), cached)
	expiry, err := integrationRedis.Do(ctx, "PEXPIRETIME", oauthTokenKeyPrefix+fixture.cacheKey).Int64()
	require.NoError(t, err)
	require.Equal(t, fixture.initialCacheExpiry, expiry)
}

func countCRSOpenAIRefreshOutboxEvents(t *testing.T, accountID int64) int {
	t.Helper()
	var count int
	err := integrationDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1 AND event_type = $2`,
		accountID, service.SchedulerOutboxEventAccountChanged).Scan(&count)
	require.NoError(t, err)
	return count
}

type crsOpenAIConcurrentCredentialsBeforePrimary struct {
	*accountRepository
	cache                service.GeminiTokenCache
	preReadAccessToken   string
	currentBeforePrimary *service.Account
	concurrentWriteError error
}

func (repo *crsOpenAIConcurrentCredentialsBeforePrimary) GetByCRSAccountID(ctx context.Context, crsID string) (*service.Account, error) {
	account, err := repo.accountRepository.GetByCRSAccountID(ctx, crsID)
	if account != nil {
		repo.preReadAccessToken = account.GetCredential("access_token")
	}
	return account, err
}

func (repo *crsOpenAIConcurrentCredentialsBeforePrimary) UpdateWithAccountBillingSettings(ctx context.Context, account *service.Account, settings service.AccountBillingSettingsUpdate) error {
	if settings.CRSOpenAIUpdate == nil {
		return repo.accountRepository.UpdateWithAccountBillingSettings(ctx, account, settings)
	}
	independentContext := context.Background()
	current, err := repo.accountRepository.GetByID(independentContext, account.ID)
	if err != nil {
		repo.concurrentWriteError = err
		return err
	}
	credentials := copyJSONMap(current.Credentials)
	credentials["access_token"] = crsCacheConcurrentAccessToken
	repo.concurrentWriteError = repo.accountRepository.UpdateCredentials(independentContext, account.ID, credentials)
	if repo.concurrentWriteError != nil {
		return repo.concurrentWriteError
	}
	repo.currentBeforePrimary, repo.concurrentWriteError = repo.accountRepository.GetByID(independentContext, account.ID)
	if repo.concurrentWriteError != nil {
		return repo.concurrentWriteError
	}
	repo.concurrentWriteError = repo.cache.SetAccessToken(independentContext, service.OpenAITokenCacheKey(current), crsCacheConcurrentAccessToken, time.Hour)
	if repo.concurrentWriteError != nil {
		return repo.concurrentWriteError
	}
	return repo.accountRepository.UpdateWithAccountBillingSettings(ctx, account, settings)
}

func TestCRSOpenAIRefreshClearsLockedCurrentAndPrimaryTokensAfterEachWrite(t *testing.T) {
	ctx := context.Background()
	fixture := createCRSOpenAIRefreshCacheFixture(t)
	writer := &crsOpenAIConcurrentCredentialsBeforePrimary{
		accountRepository: fixture.repo,
		cache:             fixture.cache,
	}
	var cachedAtRefreshRequest string
	var cacheReadError error
	var primaryAtRefreshRequest *service.Account
	var checkpointError error
	fixture.upstream.beforeTokenResponse = func() error {
		cachedAtRefreshRequest, cacheReadError = fixture.cache.GetAccessToken(ctx, fixture.cacheKey)
		if cacheReadError != nil && !errors.Is(cacheReadError, redis.Nil) {
			checkpointError = cacheReadError
			return checkpointError
		}
		primaryAtRefreshRequest, checkpointError = fixture.repo.GetByID(ctx, fixture.account.ID)
		if checkpointError != nil {
			return checkpointError
		}
		checkpointError = fixture.cache.SetAccessToken(ctx, fixture.cacheKey, primaryAtRefreshRequest.GetCredential("access_token"), time.Hour)
		return checkpointError
	}
	crs := newCRSOpenAIRefreshCacheService(t, fixture, writer)

	result, syncError := crs.SyncFromCRS(ctx, fixture.input)

	require.NoError(t, syncError)
	require.Equal(t, 1, result.Updated)
	require.Zero(t, result.Failed)
	require.NoError(t, writer.concurrentWriteError)
	require.Equal(t, fixture.account.GetCredential("access_token"), writer.preReadAccessToken)
	require.NotNil(t, writer.currentBeforePrimary)
	require.Equal(t, crsCacheConcurrentAccessToken, writer.currentBeforePrimary.GetCredential("access_token"))
	require.NoError(t, checkpointError)
	require.NotNil(t, primaryAtRefreshRequest)
	require.Equal(t, crsCachePrimaryAccessToken, primaryAtRefreshRequest.GetCredential("access_token"))
	require.ErrorIs(t, cacheReadError, redis.Nil, "the primary update must clear the token from its locked current row")
	require.Empty(t, cachedAtRefreshRequest)
	require.Equal(t, 1, fixture.upstream.refreshCalls)
	require.Equal(t, crsCachePrimaryRefreshToken, fixture.upstream.requestedRefreshToken)
	stored, err := fixture.repo.GetByID(ctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, crsCacheRefreshedAccessToken, stored.GetCredential("access_token"))
	require.Equal(t, crsCacheRefreshedRefreshToken, stored.GetCredential("refresh_token"))
	cached, err := fixture.cache.GetAccessToken(ctx, fixture.cacheKey)
	require.ErrorIs(t, err, redis.Nil, "the optional refresh must clear the primary token it actually replaced")
	require.Empty(t, cached)
	require.Empty(t, fixture.upstream.unexpectedRequests)
}

func TestCRSOpenAIRefreshCommitCleanupPreservesLaterAuthorizationAndSkipsOldAuxiliaryRequests(t *testing.T) {
	ctx := context.Background()
	fixture := createCRSOpenAIRefreshCacheFixture(t)
	crs := newCRSOpenAIRefreshCacheService(t, fixture, fixture.repo)
	tx, err := fixture.repo.client.Tx(ctx)
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback()
	}()
	txctx := dbent.NewTxContext(ctx, tx)

	result, syncError := crs.SyncFromCRS(txctx, fixture.input)

	require.NoError(t, syncError)
	require.Equal(t, 1, result.Updated)
	require.Zero(t, result.Failed)
	require.Equal(t, 1, fixture.upstream.refreshCalls)
	require.Empty(t, fixture.upstream.auxRequests)
	requireCRSOpenAIInitialCache(t, fixture)
	inside, err := fixture.repo.GetByID(txctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, crsCacheRefreshedAccessToken, inside.GetCredential("access_token"))
	admin := newAdminAccountWriteTestService(fixture.repo, fixture.repo.client)
	var committedBeforeReplacement *service.Account
	var replacement *service.Account
	var replacementCacheExpiry int64
	var replacementError error
	// Ent wraps later hooks nearer the driver. Register last so another real
	// authorization commits after the driver but before existing cleanup hooks.
	tx.OnCommit(func(next dbent.Committer) dbent.Committer {
		return dbent.CommitFunc(func(commitContext context.Context, transaction *dbent.Tx) error {
			if err := next.Commit(commitContext, transaction); err != nil {
				return err
			}
			independentContext := context.Background()
			committedBeforeReplacement, replacementError = fixture.repo.GetByID(independentContext, fixture.account.ID)
			if replacementError != nil {
				return replacementError
			}
			credentials := copyJSONMap(committedBeforeReplacement.Credentials)
			credentials["access_token"] = crsCacheReplacementAccessToken
			credentials["refresh_token"] = "replacement-after-crs-refresh"
			credentials["expires_at"] = time.Now().UTC().Truncate(time.Second).Add(time.Hour).Format(time.RFC3339)
			replacement, replacementError = admin.UpdateAccount(independentContext, fixture.account.ID, &service.UpdateAccountInput{
				Type:                  service.AccountTypeOAuth,
				CredentialsUpdateMode: service.AccountCredentialsOAuthReauthorization,
				Credentials:           credentials,
			})
			if replacementError != nil {
				return replacementError
			}
			replacementError = fixture.cache.SetAccessToken(independentContext, fixture.cacheKey, crsCacheReplacementAccessToken, 2*time.Hour)
			if replacementError != nil {
				return replacementError
			}
			replacementCacheExpiry, replacementError = integrationRedis.Do(independentContext, "PEXPIRETIME", oauthTokenKeyPrefix+fixture.cacheKey).Int64()
			return replacementError
		})
	})

	require.NoError(t, tx.Commit())

	require.NoError(t, replacementError)
	require.NotNil(t, committedBeforeReplacement)
	require.Equal(t, crsCacheRefreshedAccessToken, committedBeforeReplacement.GetCredential("access_token"))
	require.NotNil(t, replacement)
	stored, err := fixture.repo.GetByID(ctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, replacement.Credentials, stored.Credentials)
	require.Equal(t, replacement.Extra, stored.Extra)
	cached, err := fixture.cache.GetAccessToken(ctx, fixture.cacheKey)
	require.NoError(t, err)
	require.Equal(t, crsCacheReplacementAccessToken, cached)
	expiry, err := integrationRedis.Do(ctx, "PEXPIRETIME", oauthTokenKeyPrefix+fixture.cacheKey).Int64()
	require.NoError(t, err)
	require.Equal(t, replacementCacheExpiry, expiry)
	require.Empty(t, fixture.upstream.auxRequests, "the superseded optional-refresh token must not start auxiliary requests")
	require.Empty(t, fixture.upstream.unexpectedRequests)
}

func TestCRSOpenAIPrimaryOutboxFailureKeepsCommittedAccountAndCache(t *testing.T) {
	ctx := context.Background()
	fixture := createCRSOpenAIRefreshCacheFixture(t)
	crs := newCRSOpenAIRefreshCacheService(t, fixture, fixture.repo)
	initialEvents := countCRSOpenAIRefreshOutboxEvents(t, fixture.account.ID)
	tx, err := fixture.repo.client.Tx(ctx)
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback()
	}()
	txctx := dbent.NewTxContext(ctx, tx)
	_, err = tx.Client().ExecContext(txctx, `ALTER TABLE scheduler_outbox ADD CONSTRAINT crs_cache_outbox_failure CHECK (false) NOT VALID`)
	require.NoError(t, err)

	result, syncError := crs.SyncFromCRS(txctx, fixture.input)

	require.NoError(t, syncError)
	require.Zero(t, result.Updated)
	require.Equal(t, 1, result.Failed)
	require.Len(t, result.Items, 1)
	for _, item := range result.Items {
		require.Contains(t, item.Error, "crs_cache_outbox_failure")
	}
	require.NoError(t, tx.Rollback())
	stored, err := fixture.repo.GetByID(ctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, fixture.account.Name, stored.Name)
	require.Equal(t, fixture.account.Credentials, stored.Credentials)
	require.Equal(t, fixture.account.Extra, stored.Extra)
	require.Equal(t, initialEvents, countCRSOpenAIRefreshOutboxEvents(t, fixture.account.ID))
	requireCRSOpenAIInitialCache(t, fixture)
	require.Zero(t, fixture.upstream.refreshCalls)
	require.Empty(t, fixture.upstream.auxRequests)
	require.Empty(t, fixture.upstream.unexpectedRequests)
}

func TestCRSOpenAIRefreshDeferredCommitFailureKeepsCommittedAccountAndCache(t *testing.T) {
	ctx := context.Background()
	fixture := createCRSOpenAIRefreshCacheFixture(t)
	crs := newCRSOpenAIRefreshCacheService(t, fixture, fixture.repo)
	initialEvents := countCRSOpenAIRefreshOutboxEvents(t, fixture.account.ID)
	tx, err := fixture.repo.client.Tx(ctx)
	require.NoError(t, err)
	defer func() {
		_ = tx.Rollback()
	}()
	txctx := dbent.NewTxContext(ctx, tx)
	_, err = tx.Client().ExecContext(txctx, `CREATE TEMP TABLE crs_cache_commit_failure (marker INTEGER UNIQUE DEFERRABLE INITIALLY DEFERRED) ON COMMIT DROP`)
	require.NoError(t, err)
	_, err = tx.Client().ExecContext(txctx, `INSERT INTO crs_cache_commit_failure (marker) VALUES (1), (1)`)
	require.NoError(t, err)

	result, syncError := crs.SyncFromCRS(txctx, fixture.input)

	require.NoError(t, syncError)
	require.Equal(t, 1, result.Updated)
	require.Zero(t, result.Failed)
	require.Equal(t, 1, fixture.upstream.refreshCalls)
	inside, err := fixture.repo.GetByID(txctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, crsCacheRefreshedAccessToken, inside.GetCredential("access_token"))
	require.Empty(t, fixture.upstream.auxRequests)
	requireCRSOpenAIInitialCache(t, fixture)

	commitError := tx.Commit()

	require.Error(t, commitError)
	var postgresError *pq.Error
	require.ErrorAs(t, commitError, &postgresError)
	require.Equal(t, pq.ErrorCode("23505"), postgresError.Code)
	stored, err := fixture.repo.GetByID(ctx, fixture.account.ID)
	require.NoError(t, err)
	require.Equal(t, fixture.account.Name, stored.Name)
	require.Equal(t, fixture.account.Credentials, stored.Credentials)
	require.Equal(t, fixture.account.Extra, stored.Extra)
	require.Equal(t, initialEvents, countCRSOpenAIRefreshOutboxEvents(t, fixture.account.ID))
	requireCRSOpenAIInitialCache(t, fixture)
	require.Empty(t, fixture.upstream.auxRequests)
	require.Empty(t, fixture.upstream.unexpectedRequests)
}
