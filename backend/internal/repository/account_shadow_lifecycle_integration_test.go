//go:build integration

package repository

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"

	"entgo.io/ent/dialect"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	dbproxy "github.com/Wei-Shaw/sub2api/ent/proxy"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type pausedShadowCreateRepository struct {
	*accountRepository
	creationReady  chan struct{}
	resumeCreation chan struct{}
}

func (r *pausedShadowCreateRepository) Create(ctx context.Context, account *service.Account) error {
	if account.IsCredentialShadow() {
		close(r.creationReady)
		select {
		case <-r.resumeCreation:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.accountRepository.Create(ctx, account)
}

type shadowCreationResult struct {
	account *service.Account
	err     error
}

func waitForAccountWriteToBlockOrComplete(t *testing.T, completed <-chan error) (bool, error) {
	t.Helper()
	var finished bool
	var writeErr error
	require.Eventually(t, func() bool {
		select {
		case writeErr = <-completed:
			finished = true
			return true
		default:
		}
		var blocked bool
		err := integrationDB.QueryRow(`SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			AND query ILIKE '%accounts%'
		)`).Scan(&blocked)
		require.NoError(t, err)
		return blocked
	}, 5*time.Second, 10*time.Millisecond)
	return finished, writeErr
}

func createShadowLifecycleProxy(t *testing.T, name string) *service.Proxy {
	t.Helper()
	client := testEntClient(t)
	proxy := &service.Proxy{
		Name:     name,
		Protocol: "http",
		Host:     "127.0.0.1",
		Port:     8080,
		Status:   service.StatusActive,
	}
	require.NoError(t, newProxyRepositoryWithSQL(client, integrationDB).Create(context.Background(), proxy))
	t.Cleanup(func() {
		_, err := client.Proxy.Delete().Where(dbproxy.IDEQ(proxy.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	return proxy
}

func newShadowLifecycleClient(t *testing.T, isolation string) *dbent.Client {
	t.Helper()
	dsn, err := url.Parse(integrationDSN)
	require.NoError(t, err)
	parameters := dsn.Query()
	parameters.Set("default_transaction_isolation", isolation)
	dsn.RawQuery = parameters.Encode()
	database, err := sql.Open("postgres", dsn.String())
	require.NoError(t, err)
	var actualIsolation string
	require.NoError(t, database.QueryRow("SHOW default_transaction_isolation").Scan(&actualIsolation))
	require.Equal(t, isolation, actualIsolation)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, database)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return client
}

func TestSparkShadowCreationSerializesParentProxyTypeAndDelete(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		t.Run("default-isolation="+isolation, func(t *testing.T) {
			for _, mutation := range []string{"proxy", "type", "delete"} {
				t.Run(mutation, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					client := newShadowLifecycleClient(t, isolation)
					repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
					oldProxy := createShadowLifecycleProxy(t, "spark-parent-old")
					newProxy := createShadowLifecycleProxy(t, "spark-parent-new")
					parent := createPartialCredentialAccount(t, repo, "device")
					parent.ProxyID = &oldProxy.ID
					require.NoError(t, repo.Update(ctx, parent))
					paused := &pausedShadowCreateRepository{
						accountRepository: repo,
						creationReady:     make(chan struct{}),
						resumeCreation:    make(chan struct{}),
					}
					creator := newAdminAccountWriteTestService(paused, client)
					admin := newAdminAccountWriteTestService(repo, client)
					created := make(chan shadowCreationResult, 1)
					go func() {
						shadow, err := creator.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
						created <- shadowCreationResult{account: shadow, err: err}
					}()
					select {
					case <-paused.creationReady:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					modified := make(chan error, 1)
					go func() {
						var err error
						switch mutation {
						case "proxy":
							_, err = admin.UpdateAccount(ctx, parent.ID, &service.UpdateAccountInput{ProxyID: &newProxy.ID})
						case "type":
							_, err = admin.UpdateAccount(ctx, parent.ID, &service.UpdateAccountInput{Type: service.AccountTypeAPIKey})
						case "delete":
							err = admin.DeleteAccount(ctx, parent.ID)
						}
						modified <- err
					}()
					finished, modifyErr := waitForAccountWriteToBlockOrComplete(t, modified)
					close(paused.resumeCreation)
					creation := <-created
					require.NoError(t, creation.err)
					t.Cleanup(func() {
						_, err := client.Account.Delete().Where(dbaccount.IDEQ(creation.account.ID)).Exec(context.Background())
						require.NoError(t, err)
					})
					if !finished {
						modifyErr = <-modified
					}
					switch mutation {
					case "proxy":
						require.NoError(t, modifyErr)
						storedParent, err := repo.GetByID(ctx, parent.ID)
						require.NoError(t, err)
						storedShadow, err := repo.GetByID(ctx, creation.account.ID)
						require.NoError(t, err)
						require.Equal(t, storedParent.ProxyID, storedShadow.ProxyID)
					case "type":
						require.ErrorContains(t, modifyErr, "SPARK_SHADOW_PARENT_IMMUTABLE_TYPE")
						storedParent, err := repo.GetByID(ctx, parent.ID)
						require.NoError(t, err)
						require.True(t, storedParent.IsOpenAIOAuth())
					case "delete":
						require.NoError(t, modifyErr)
						_, err := repo.GetByID(ctx, creation.account.ID)
						require.ErrorIs(t, err, service.ErrAccountNotFound)
					}
				})
			}
		})
	}
}

func TestSparkShadowCreationIsIncludedInWaitingProxyExpiry(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		t.Run("default-isolation="+isolation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			client := newShadowLifecycleClient(t, isolation)
			repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
			proxy := createShadowLifecycleProxy(t, "spark-expiring-parent")
			expired := time.Now().UTC().Add(-time.Hour)
			proxy.ExpiresAt = &expired
			proxy.FallbackMode = service.FallbackModeDirect
			proxyRepo := newProxyRepositoryWithSQL(client, integrationDB)
			require.NoError(t, proxyRepo.Update(ctx, proxy))
			parent := createPartialCredentialAccount(t, repo, "device")
			parent.ProxyID = &proxy.ID
			require.NoError(t, repo.Update(ctx, parent))
			tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			require.NoError(t, err)
			defer tx.Rollback()
			txctx := dbent.NewTxContext(ctx, tx)
			_, err = tx.Client().Account.Query().Where(dbaccount.IDEQ(parent.ID)).
				ForUpdate(entsql.WithLockClause("FOR NO KEY UPDATE")).Only(txctx)
			require.NoError(t, err)
			shadow, err := newAdminAccountWriteTestService(repo, client).CreateShadow(txctx, parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
				require.NoError(t, err)
			})
			completed := make(chan error, 1)
			go func() {
				_, err := proxyRepo.sweepOneExpiredProxy(ctx, *proxy, time.Now().UTC(), nil, true)
				completed <- err
			}()
			finished, sweepErr := waitForAccountWriteToBlockOrComplete(t, completed)
			require.False(t, finished, "expiry must wait for the held parent row")
			require.NoError(t, tx.Commit())
			if !finished {
				sweepErr = <-completed
			}
			require.NoError(t, sweepErr)
			storedParent, err := repo.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			storedShadow, err := repo.GetByID(ctx, shadow.ID)
			require.NoError(t, err)
			require.Nil(t, storedParent.ProxyID)
			require.Equal(t, storedParent.ProxyID, storedShadow.ProxyID)
		})
	}
}

func TestSparkParentRejectsEveryCRSTargetWithLiveShadow(t *testing.T) {
	targets := []struct {
		platform string
		kind     string
	}{
		{platform: service.PlatformAnthropic, kind: service.AccountTypeOAuth},
		{platform: service.PlatformAnthropic, kind: service.AccountTypeSetupToken},
		{platform: service.PlatformAnthropic, kind: service.AccountTypeAPIKey},
		{platform: service.PlatformOpenAI, kind: service.AccountTypeAPIKey},
		{platform: service.PlatformGemini, kind: service.AccountTypeOAuth},
		{platform: service.PlatformGemini, kind: service.AccountTypeAPIKey},
	}
	for _, target := range targets {
		t.Run(target.platform+"/"+target.kind, func(t *testing.T) {
			ctx := context.Background()
			client := testEntClient(t)
			repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
			parent := createPartialCredentialAccount(t, repo, "device")
			shadow, err := newAdminAccountWriteTestService(repo, client).CreateShadow(ctx, parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(ctx)
				require.NoError(t, err)
			})
			parent.Platform = target.platform
			parent.Type = target.kind
			require.ErrorContains(t, repo.Update(ctx, parent), "SPARK_SHADOW_PARENT_IMMUTABLE_TYPE")
			stored, err := repo.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			require.True(t, stored.IsOpenAIOAuth())
		})
	}
}

func TestSparkShadowOuterTransactionRollsBackRowsAndOutbox(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	parent := createPartialCredentialAccount(t, repo, "device")
	cache := &schedulerCacheRecorder{}
	repo.schedulerCache = cache
	admin := newAdminAccountWriteTestService(repo, client)
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	txctx := dbent.NewTxContext(ctx, tx)
	shadow, err := admin.CreateShadow(txctx, parent.ID, service.ShadowOptions{})
	require.NoError(t, err)
	var pendingEvents int
	require.NoError(t, scanSingleRow(txctx, tx.Client(), `SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1`, []any{shadow.ID}, &pendingEvents))
	require.Positive(t, pendingEvents)
	require.NoError(t, admin.DeleteAccount(txctx, parent.ID))
	require.Empty(t, cache.setAccounts)
	require.Empty(t, cache.deleteIDs)
	require.NoError(t, tx.Rollback())
	_, err = repo.GetByID(ctx, shadow.ID)
	require.ErrorIs(t, err, service.ErrAccountNotFound)
	var committedEvents int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1`, shadow.ID).Scan(&committedEvents))
	require.Zero(t, committedEvents)
	_, err = repo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Empty(t, cache.setAccounts)
	require.Empty(t, cache.deleteIDs)
	committedShadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
	require.NoError(t, err)
	require.Contains(t, cache.accounts, committedShadow.ID)
	require.NoError(t, admin.DeleteAccount(ctx, parent.ID))
	require.Contains(t, cache.deleteIDs, parent.ID)
	require.Contains(t, cache.deleteIDs, committedShadow.ID)
}

func TestSparkShadowGroupBindingFailureRollsBackCreation(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	parent := createPartialCredentialAccount(t, repo, "device")
	var missingGroupID int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) + 1 FROM groups`).Scan(&missingGroupID))
	_, err := newAdminAccountWriteTestService(repo, client).CreateShadow(ctx, parent.ID, service.ShadowOptions{GroupIDs: []int64{missingGroupID}})
	require.ErrorContains(t, err, "bind groups for spark shadow")
	shadows, err := repo.ListShadowsByParent(ctx, parent.ID)
	require.NoError(t, err)
	require.Empty(t, shadows)
}

func TestSparkParentDeletePreservesRepeatedConcurrentAndOrphanCleanup(t *testing.T) {
	for _, scenario := range []string{"repeated", "concurrent", "orphan"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			client := testEntClient(t)
			repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
			parent := createPartialCredentialAccount(t, repo, "device")
			admin := newAdminAccountWriteTestService(repo, client)
			shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(ctx)
				require.NoError(t, err)
			})
			handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.DELETE("/accounts/:id", handler.Delete)
			remove := func() *httptest.ResponseRecorder {
				response := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodDelete, "/accounts/"+strconv.FormatInt(parent.ID, 10), nil)
				router.ServeHTTP(response, request)
				return response
			}
			switch scenario {
			case "repeated":
				first := remove()
				second := remove()
				require.Equal(t, http.StatusOK, first.Code, first.Body.String())
				require.Equal(t, http.StatusOK, second.Code, second.Body.String())
			case "concurrent":
				responses := make(chan *httptest.ResponseRecorder, 2)
				for range 2 {
					go func() { responses <- remove() }()
				}
				for range 2 {
					response := <-responses
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				}
			case "orphan":
				require.NoError(t, repo.Delete(ctx, parent.ID))
				response := remove()
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			}
			_, err = repo.GetByID(ctx, shadow.ID)
			require.ErrorIs(t, err, service.ErrAccountNotFound)
		})
	}
}

func TestSparkRelationshipWritesCheckCallerOwnedTransactionIsolation(t *testing.T) {
	for _, operation := range []string{"create", "update", "delete", "proxy expiry"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			client := newShadowLifecycleClient(t, "repeatable read")
			repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
			parent := createPartialCredentialAccount(t, repo, "device")
			proxy := createShadowLifecycleProxy(t, "outer-transaction-expiry")
			expired := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
			proxy.ExpiresAt = &expired
			proxy.FallbackMode = service.FallbackModeDirect
			require.NoError(t, newProxyRepositoryWithSQL(client, integrationDB).Update(ctx, proxy))
			tx, err := client.Tx(ctx)
			require.NoError(t, err)
			defer tx.Rollback()
			txctx := dbent.NewTxContext(ctx, tx)
			admin := newAdminAccountWriteTestService(repo, client)
			var writeErr error
			switch operation {
			case "create":
				_, writeErr = admin.CreateShadow(txctx, parent.ID, service.ShadowOptions{})
			case "update":
				parent.Type = service.AccountTypeAPIKey
				writeErr = repo.Update(txctx, parent)
			case "delete":
				writeErr = admin.DeleteAccount(txctx, parent.ID)
			case "proxy expiry":
				_, writeErr = newProxyRepositoryWithSQL(tx.Client(), tx).sweepOneExpiredProxy(txctx, *proxy, time.Now().UTC(), nil, true)
			}
			require.ErrorContains(t, writeErr, "require READ COMMITTED")
			require.NoError(t, tx.Rollback())
			stored, err := repo.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			require.True(t, stored.IsOpenAIOAuth())
			shadows, err := repo.ListShadowsByParent(ctx, parent.ID)
			require.NoError(t, err)
			require.Empty(t, shadows)
		})
	}
}

func TestSparkConcurrentCreationReturnsExistingShadowConflict(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		t.Run("default-isolation="+isolation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			client := newShadowLifecycleClient(t, isolation)
			repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
			parent := createPartialCredentialAccount(t, repo, "device")
			paused := &pausedShadowCreateRepository{
				accountRepository: repo,
				creationReady:     make(chan struct{}),
				resumeCreation:    make(chan struct{}),
			}
			created := make(chan shadowCreationResult, 1)
			go func() {
				shadow, err := newAdminAccountWriteTestService(paused, client).CreateShadow(ctx, parent.ID, service.ShadowOptions{})
				created <- shadowCreationResult{account: shadow, err: err}
			}()
			select {
			case <-paused.creationReady:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			duplicate := make(chan error, 1)
			go func() {
				_, err := newAdminAccountWriteTestService(repo, client).CreateShadow(ctx, parent.ID, service.ShadowOptions{})
				duplicate <- err
			}()
			finished, duplicateErr := waitForAccountWriteToBlockOrComplete(t, duplicate)
			close(paused.resumeCreation)
			creation := <-created
			require.NoError(t, creation.err)
			t.Cleanup(func() { require.NoError(t, repo.Delete(context.Background(), creation.account.ID)) })
			if !finished {
				duplicateErr = <-duplicate
			}
			require.ErrorContains(t, duplicateErr, "SPARK_SHADOW_ALREADY_EXISTS")
		})
	}
}

func TestBoundAccountTransactionKeepsCacheAndCommitWithItsOwner(t *testing.T) {
	cases := []struct {
		name              string
		isolation         sql.IsolationLevel
		commitTransaction bool
		rejectIsolation   bool
	}{
		{
			name:      "read committed rollback",
			isolation: sql.LevelReadCommitted,
		},
		{
			name:              "read committed commit",
			isolation:         sql.LevelReadCommitted,
			commitTransaction: true,
		},
		{
			name:            "repeatable read rejection",
			isolation:       sql.LevelRepeatableRead,
			rejectIsolation: true,
		},
	}
	for _, scenario := range cases {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			client := testEntClient(t)
			baseRepo := newAccountRepositoryWithSQL(client, integrationDB, nil)
			parent := createPartialCredentialAccount(t, baseRepo, "device")
			_, err := integrationDB.ExecContext(ctx, `DELETE FROM scheduler_outbox WHERE account_id=$1`, parent.ID)
			require.NoError(t, err)
			tx, err := client.BeginTx(ctx, &sql.TxOptions{Isolation: scenario.isolation})
			require.NoError(t, err)
			defer tx.Rollback()
			cache := &schedulerCacheRecorder{}
			boundRepo := newAccountRepositoryWithSQL(tx.Client(), tx, cache)
			parent.Type = service.AccountTypeAPIKey
			err = boundRepo.Update(ctx, parent)
			if scenario.rejectIsolation {
				require.ErrorContains(t, err, "require READ COMMITTED")
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, cache.setAccounts)
			require.Empty(t, cache.deleteIDs)
			if scenario.commitTransaction {
				require.NoError(t, tx.Commit())
			} else {
				require.NoError(t, tx.Rollback())
			}
			require.Empty(t, cache.setAccounts)
			stored, err := baseRepo.GetByID(ctx, parent.ID)
			require.NoError(t, err)
			var events int
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1`, parent.ID).Scan(&events))
			if scenario.commitTransaction {
				require.Equal(t, service.AccountTypeAPIKey, stored.Type)
				require.Positive(t, events)
			} else {
				require.True(t, stored.IsOpenAIOAuth())
				require.Zero(t, events)
			}
		})
	}
}
