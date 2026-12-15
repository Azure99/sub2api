//go:build integration

package repository

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	dbgroup "github.com/Wei-Shaw/sub2api/ent/group"
	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	migrationTestSeed           = "7c055f22-a817-4f1f-8e71-b714d2cf37a1"
	migrationTestInstallationID = "0597c10f-b242-4a67-9363-e9f0fec2d328"
)

func newDeviceMigrationTestService(client *dbent.Client, accountWriter service.AdminAccountRepository, privacy service.PrivacyClientFactory) service.AdminService {
	return service.NewAdminService(
		nil, // configuration
		nil, // users
		NewAdminGroupRepository(client, integrationDB),
		accountWriter,
		NewProxyRepository(client, integrationDB),
		nil, // API keys
		nil, // redeem codes
		nil, // user group rates
		nil, // RPM cache
		nil, // billing cache
		nil, // proxy prober
		nil, // proxy latency cache
		nil, // auth cache invalidator
		client,
		nil, // settings
		nil, // default subscriptions
		nil, // user subscriptions
		privacy,
		nil, // runtime blocker
		nil, // affiliates
		nil, // composite routes
		nil, // composite resolver
		nil, // channel cache
		nil, // billing
		nil, // platform quota
	)
}

func deviceMigrationTestInput(name, seed string) *service.CreateAccountInput {
	return &service.CreateAccountInput{
		CreationMode:         service.AccountCreationDeviceIdentityMigration,
		Name:                 name,
		Platform:             service.PlatformOpenAI,
		Type:                 service.AccountTypeOAuth,
		SkipDefaultGroupBind: true,
		Concurrency:          1,
		Credentials: map[string]any{
			"access_token":  "exported-access",
			"refresh_token": "exported-latest-refresh",
			"expires_at":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"client_id":     "exported-client",
		},
		Extra: map[string]any{
			"codex_fingerprint_mode": "device",
			"codex_fingerprint_seed": seed,
		},
	}
}

func deviceMigrationDataAccount(input *service.CreateAccountInput) adminhandler.DataAccount {
	return adminhandler.DataAccount{
		Name:        input.Name,
		Platform:    input.Platform,
		Type:        input.Type,
		Credentials: input.Credentials,
		Extra:       input.Extra,
		Concurrency: input.Concurrency,
	}
}

func deviceMigrationRouter(admin service.AdminService) *gin.Engine {
	handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	router.POST("/accounts/data", handler.ImportData)
	router.GET("/accounts/data", handler.ExportData)
	router.POST("/accounts", handler.Create)
	return router
}

func importDeviceMigrationAccounts(t *testing.T, router *gin.Engine, payload adminhandler.DataImportRequest, key string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/accounts/data", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", key)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func cleanupDeviceMigrationAccounts(t *testing.T, repo *accountRepository, names ...string) {
	t.Helper()
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.NameIn(names...)).Exec(context.Background())
		require.NoError(t, err)
	})
}

func TestImportDeviceMigrationPreservesFirstCredentialsAndReportsPerRowConflicts(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	observations := make(chan migrationPrivacyObservation, 4)
	router := deviceMigrationRouter(newDeviceMigrationTestService(repo.client, repo, deviceMigrationPrivacyObserver(repo, observations)))
	suffix := uuid.NewString()
	first := deviceMigrationTestInput("migration-first-"+suffix, migrationTestSeed)
	first.Credentials["chatgpt_account_id"] = ""
	first.Credentials["chatgpt_user_id"] = ""
	first.Credentials["_token_version"] = int64(73)
	idToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "id-token-workspace",
			"chatgpt_user_id":    "id-token-user",
		},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	first.Credentials["id_token"] = idToken
	duplicate := deviceMigrationTestInput("migration-duplicate-"+suffix, migrationTestSeed)
	invalid := deviceMigrationTestInput("migration-invalid-"+suffix, uuid.NewString())
	invalid.Extra["codex_fingerprint_seed"] = "invalid-seed"
	incompatible := deviceMigrationTestInput("migration-incompatible-"+suffix, uuid.NewString())
	incompatible.Platform = service.PlatformAnthropic
	cleanupDeviceMigrationAccounts(t, repo, first.Name, duplicate.Name, invalid.Name, incompatible.Name)
	payload := adminhandler.DataImportRequest{
		PreserveDeviceIdentity: true,
		Data: adminhandler.DataPayload{Proxies: []adminhandler.DataProxy{}, Accounts: []adminhandler.DataAccount{
			deviceMigrationDataAccount(first),
			deviceMigrationDataAccount(duplicate),
			deviceMigrationDataAccount(invalid),
			deviceMigrationDataAccount(incompatible),
		}},
	}
	response := importDeviceMigrationAccounts(t, router, payload, "migration-batch-"+suffix)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var envelope struct {
		Data adminhandler.DataImportResult `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
	require.Equal(t, 1, envelope.Data.AccountCreated)
	require.Equal(t, 3, envelope.Data.AccountFailed)
	require.Len(t, envelope.Data.Errors, 3)
	var duplicateMessage string
	for _, failure := range envelope.Data.Errors {
		if failure.Name == duplicate.Name {
			duplicateMessage = failure.Message
		}
	}
	require.Contains(t, duplicateMessage, "already holds this device identity")
	storedRow, err := repo.client.Account.Query().Where(dbaccount.NameEQ(first.Name)).Only(ctx)
	require.NoError(t, err)
	stored, err := repo.GetByID(ctx, storedRow.ID)
	require.NoError(t, err)
	expectedCredentials, err := json.Marshal(first.Credentials)
	require.NoError(t, err)
	actualCredentials, err := json.Marshal(stored.Credentials)
	require.NoError(t, err)
	require.JSONEq(t, string(expectedCredentials), string(actualCredentials))
	require.Equal(t, migrationTestSeed, stored.Extra["codex_fingerprint_seed"])
	failedRows, err := repo.client.Account.Query().Where(dbaccount.NameIn(duplicate.Name, invalid.Name, incompatible.Name)).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, failedRows)
	select {
	case observation := <-observations:
		require.NoError(t, observation.err)
		require.Equal(t, stored.ID, observation.accountID)
		require.Equal(t, stored.Credentials, observation.stored.Credentials)
		require.Equal(t, migrationTestSeed, observation.stored.Extra["codex_fingerprint_seed"])
	case <-time.After(5 * time.Second):
		t.Fatal("no creation privacy request for the successful row")
	}
	select {
	case observation := <-observations:
		t.Fatalf("failed migration row sent a privacy request for account %d", observation.accountID)
	case <-time.After(100 * time.Millisecond):
	}

	exported := httptest.NewRecorder()
	router.ServeHTTP(exported, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/accounts/data?ids=%d&include_proxies=false", stored.ID), nil))
	require.Equal(t, http.StatusOK, exported.Code)
	var exportEnvelope struct {
		Data adminhandler.DataPayload `json:"data"`
	}
	require.NoError(t, json.Unmarshal(exported.Body.Bytes(), &exportEnvelope))
	require.Len(t, exportEnvelope.Data.Accounts, 1)
	require.Equal(t, stored.Credentials, exportEnvelope.Data.Accounts[0].Credentials)
	require.Equal(t, migrationTestSeed, exportEnvelope.Data.Accounts[0].Extra["codex_fingerprint_seed"])

	ordinary := deviceMigrationTestInput("ordinary-import-"+suffix, migrationTestSeed)
	cleanupDeviceMigrationAccounts(t, repo, ordinary.Name)
	response = importDeviceMigrationAccounts(t, router, adminhandler.DataImportRequest{
		Data: adminhandler.DataPayload{Proxies: []adminhandler.DataProxy{}, Accounts: []adminhandler.DataAccount{deviceMigrationDataAccount(ordinary)}},
	}, "ordinary-import-"+suffix)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	ordinaryRow, err := repo.client.Account.Query().Where(dbaccount.NameEQ(ordinary.Name)).Only(ctx)
	require.NoError(t, err)
	require.NotEqual(t, migrationTestSeed, ordinaryRow.Extra["codex_fingerprint_seed"])

	ordinary.Name = "ordinary-create-" + suffix
	cleanupDeviceMigrationAccounts(t, repo, ordinary.Name)
	body, err := json.Marshal(map[string]any{
		"name":                     ordinary.Name,
		"platform":                 ordinary.Platform,
		"type":                     ordinary.Type,
		"credentials":              ordinary.Credentials,
		"extra":                    ordinary.Extra,
		"preserve_device_identity": true,
		"creation_mode":            service.AccountCreationDeviceIdentityMigration,
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/accounts", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	ordinaryRow, err = repo.client.Account.Query().Where(dbaccount.NameEQ(ordinary.Name)).Only(ctx)
	require.NoError(t, err)
	require.NotEqual(t, migrationTestSeed, ordinaryRow.Extra["codex_fingerprint_seed"])
}

func TestDeviceMigrationChecksRetainedSeedsAndActualInstallationOverrides(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		platform    string
		accountType string
		mode        string
		sameSeed    bool
		override    string
		conflict    bool
	}{
		{
			name:     "inactive off retains canonical seed",
			mode:     "off",
			sameSeed: true,
			conflict: true,
		},
		{
			name:     "session retains canonical seed",
			mode:     "session",
			sameSeed: true,
			conflict: true,
		},
		{
			name:        "setup token retains seed",
			mode:        "device",
			accountType: service.AccountTypeSetupToken,
			sameSeed:    true,
			conflict:    true,
		},
		{
			name:     "full explicit same installation",
			mode:     "full",
			override: migrationTestInstallationID,
			conflict: true,
		},
		{
			name:     "session explicit same installation",
			mode:     "session",
			override: migrationTestInstallationID,
			conflict: true,
		},
		{
			name:     "off override is unused",
			mode:     "off",
			override: migrationTestInstallationID,
		},
		{
			name:     "device override is unused",
			mode:     "device",
			override: migrationTestInstallationID,
		},
		{
			name:     "other platform has no OpenAI identity",
			mode:     "device",
			platform: service.PlatformAnthropic,
			sameSeed: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			seed := uuid.NewString()
			if scenario.sameSeed {
				seed = "\u2003" + migrationTestSeed + "\n"
			}
			platform := scenario.platform
			if platform == "" {
				platform = service.PlatformOpenAI
			}
			accountType := scenario.accountType
			if accountType == "" {
				accountType = service.AccountTypeOAuth
			}
			suffix := uuid.NewString()
			existing := &service.Account{
				Name:     "existing-device-" + suffix,
				Platform: platform,
				Type:     accountType,
				Status:   "inactive",
				Extra: map[string]any{
					"codex_fingerprint_mode": scenario.mode,
					"codex_fingerprint_seed": seed,
					"openai_device_id":       scenario.override,
				},
			}
			require.NoError(t, repo.Create(ctx, existing))
			input := deviceMigrationTestInput("incoming-device-"+suffix, migrationTestSeed)
			cleanupDeviceMigrationAccounts(t, repo, existing.Name, input.Name)
			created, err := newDeviceMigrationTestService(repo.client, repo, nil).CreateAccount(ctx, input)
			if scenario.conflict {
				require.Equal(t, "ACCOUNT_DEVICE_IDENTITY_EXISTS", infraerrors.Reason(err))
				require.Nil(t, created)
				return
			}
			require.NoError(t, err)
			require.Equal(t, migrationTestSeed, created.Extra["codex_fingerprint_seed"])
		})
	}
}

type migrationPrivacyObservation struct {
	accountID     int64
	authorization string
	stored        *service.Account
	err           error
}

func deviceMigrationPrivacyObserver(repo *accountRepository, observations chan<- migrationPrivacyObservation) service.PrivacyClientFactory {
	return NewOpenAIPrivacyClientFactory(&accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
		id := service.OpenAIHTTPAccountID(request.Context())
		stored, err := repo.GetByID(context.Background(), id)
		observations <- migrationPrivacyObservation{
			accountID:     id,
			authorization: request.Header.Get("Authorization"),
			stored:        stored,
			err:           err,
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{}`)),
			Request:    request,
		}, nil
	}})
}

type migrationCreateObserver struct {
	*accountRepository
	inserted chan<- int64
}

func (observer *migrationCreateObserver) Create(ctx context.Context, account *service.Account) error {
	if err := observer.accountRepository.Create(ctx, account); err != nil {
		return err
	}
	observer.inserted <- account.ID
	return nil
}

func TestDeviceMigrationOwnTransactionRollsBackAfterGroupDisappears(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	observations := make(chan migrationPrivacyObservation, 1)
	inserted := make(chan int64, 1)
	accountWriter := &migrationCreateObserver{accountRepository: repo, inserted: inserted}
	admin := newDeviceMigrationTestService(repo.client, accountWriter, deviceMigrationPrivacyObserver(repo, observations))
	group, err := repo.client.Group.Create().SetName("migration-group-" + uuid.NewString()).SetPlatform(service.PlatformOpenAI).Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := repo.client.Group.Delete().Where(dbgroup.IDEQ(group.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	holder := testEntTx(t)
	_, err = holder.Client().ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "codex_device_migration:"+migrationTestInstallationID)
	require.NoError(t, err)
	var holderPID int
	rows, err := holder.Client().QueryContext(ctx, "SELECT pg_backend_pid()")
	require.NoError(t, err)
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&holderPID))
	require.NoError(t, rows.Close())
	input := deviceMigrationTestInput("migration-group-rollback-"+uuid.NewString(), migrationTestSeed)
	input.GroupIDs = []int64{group.ID}
	cleanupDeviceMigrationAccounts(t, repo, input.Name)
	requestContext, cancelRequest := context.WithCancel(ctx)
	finished := make(chan struct{})
	result := make(chan error, 1)
	t.Cleanup(func() {
		cancelRequest()
		_ = holder.Rollback()
		<-finished
	})
	go func() {
		defer close(finished)
		_, err := admin.CreateAccount(requestContext, input)
		result <- err
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", holderPID).Scan(&waiting)
		return err == nil && waiting > 0
	}, 5*time.Second, 10*time.Millisecond, "creation must finish its prechecks before the group disappears")
	_, err = repo.client.Group.Delete().Where(dbgroup.IDEQ(group.ID)).Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, holder.Commit())
	select {
	case err := <-result:
		require.ErrorIs(t, err, service.ErrGroupNotFound)
	case <-time.After(5 * time.Second):
		t.Fatal("creation did not finish after the group disappeared")
	}
	<-finished
	var accountID int64
	select {
	case accountID = <-inserted:
	case <-time.After(5 * time.Second):
		t.Fatal("the failure happened before the real account INSERT")
	}
	visible, err := repo.client.Account.Query().Where(dbaccount.IDEQ(accountID)).Exist(ctx)
	require.NoError(t, err)
	require.False(t, visible)
	var outboxEvents int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1", accountID).Scan(&outboxEvents))
	require.Zero(t, outboxEvents)
	select {
	case <-observations:
		t.Fatal("privacy started for a rolled-back migration")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDeviceMigrationRejectsCallerOwnedTransactionWithoutCommitting(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	observations := make(chan migrationPrivacyObservation, 1)
	admin := newDeviceMigrationTestService(repo.client, repo, deviceMigrationPrivacyObserver(repo, observations))
	tx := testEntTx(t)
	input := deviceMigrationTestInput("migration-outer-rejected-"+uuid.NewString(), uuid.NewString())
	cleanupDeviceMigrationAccounts(t, repo, input.Name)
	created, err := admin.CreateAccount(dbent.NewTxContext(ctx, tx), input)
	require.Nil(t, created)
	require.Equal(t, "ACCOUNT_DEVICE_MIGRATION_OUTER_TRANSACTION_UNSUPPORTED", infraerrors.Reason(err))
	require.NoError(t, tx.Commit(), "rejected migration must leave the caller transaction open")
	visible, err := repo.client.Account.Query().Where(dbaccount.NameEQ(input.Name)).Exist(ctx)
	require.NoError(t, err)
	require.False(t, visible)
	select {
	case <-observations:
		t.Fatal("privacy started for a rejected outer transaction")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDeviceMigrationConcurrentHTTPImportsCheckAfterIdentityLock(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		t.Run(isolation, func(t *testing.T) {
			ctx := context.Background()
			dsn, err := url.Parse(integrationDSN)
			require.NoError(t, err)
			parameters := dsn.Query()
			parameters.Set("default_transaction_isolation", isolation)
			dsn.RawQuery = parameters.Encode()
			database, err := sql.Open("postgres", dsn.String())
			require.NoError(t, err)
			client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, database)))
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			var actualIsolation string
			require.NoError(t, database.QueryRowContext(ctx, "SHOW default_transaction_isolation").Scan(&actualIsolation))
			require.Equal(t, isolation, actualIsolation)
			repo := newAccountRepositoryWithSQL(client, database, nil)
			router := deviceMigrationRouter(newDeviceMigrationTestService(repo.client, repo, nil))
			holder := testEntTx(t)
			_, err = holder.Client().ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "codex_device_migration:"+migrationTestInstallationID)
			require.NoError(t, err)
			var holderPID int
			rows, err := holder.Client().QueryContext(ctx, "SELECT pg_backend_pid()")
			require.NoError(t, err)
			require.True(t, rows.Next())
			require.NoError(t, rows.Scan(&holderPID))
			require.NoError(t, rows.Close())
			responses := make(chan *httptest.ResponseRecorder, 2)
			requestContext, cancelRequests := context.WithCancel(ctx)
			var workers sync.WaitGroup
			names := []string{"concurrent-device-first-" + uuid.NewString(), "concurrent-device-second-" + uuid.NewString()}
			cleanupDeviceMigrationAccounts(t, repo, names...)
			// This runs before the name cleanup, including when an assertion fails while
			// both requests are waiting. No worker may insert after cleanup has finished.
			t.Cleanup(func() {
				cancelRequests()
				_ = holder.Rollback()
				workers.Wait()
			})
			for _, name := range names {
				payload := adminhandler.DataImportRequest{
					PreserveDeviceIdentity: true,
					Data: adminhandler.DataPayload{Proxies: []adminhandler.DataProxy{}, Accounts: []adminhandler.DataAccount{
						deviceMigrationDataAccount(deviceMigrationTestInput(name, migrationTestSeed)),
					}},
				}
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				request := httptest.NewRequest(http.MethodPost, "/accounts/data", bytes.NewReader(body))
				request = request.WithContext(requestContext)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Idempotency-Key", name)
				workers.Add(1)
				go func() {
					defer workers.Done()
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, request)
					responses <- recorder
				}()
			}
			require.Eventually(t, func() bool {
				var waiting int
				err := integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", holderPID).Scan(&waiting)
				return err == nil && waiting >= 2
			}, 5*time.Second, 10*time.Millisecond, "both imports must wait for the identity lock")
			require.NoError(t, holder.Commit())
			created := 0
			failed := 0
			for range names {
				select {
				case response := <-responses:
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
					var envelope struct {
						Data adminhandler.DataImportResult `json:"data"`
					}
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
					if envelope.Data.AccountFailed > 0 {
						require.Len(t, envelope.Data.Errors, 1)
						require.Contains(t, envelope.Data.Errors[0].Message, "already holds this device identity")
					}
					created += envelope.Data.AccountCreated
					failed += envelope.Data.AccountFailed
				case <-time.After(5 * time.Second):
					t.Fatal("concurrent import did not finish")
				}
			}
			stored, err := repo.client.Account.Query().Where(dbaccount.NameIn(names...)).All(ctx)
			require.NoError(t, err)
			t.Logf("default isolation=%s; created=%d failed=%d stored=%d", actualIsolation, created, failed, len(stored))
			require.Equal(t, 1, created)
			require.Equal(t, 1, failed)
			require.Len(t, stored, 1)
			require.Equal(t, migrationTestSeed, stored[0].Extra["codex_fingerprint_seed"])
		})
	}
}

func TestDeviceMigrationFirstForwardAndRefreshRetainExportedInstallation(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	input := deviceMigrationTestInput("forward-refreshed-migration-"+uuid.NewString(), migrationTestSeed)
	cleanupDeviceMigrationAccounts(t, repo, input.Name)
	account, err := newDeviceMigrationTestService(repo.client, repo, nil).CreateAccount(ctx, input)
	require.NoError(t, err)
	var forwardHeaders []http.Header
	var refreshPayload map[string]string
	var refreshContentType string
	const completedPayload = `{
	  "type": "response.completed",
	  "response": {
	    "id": "resp_migrated",
	    "status": "completed",
	    "output": [],
	    "usage": {
	      "input_tokens": 1,
	      "output_tokens": 1
	    }
	  }
	}`
	var completedJSON bytes.Buffer
	require.NoError(t, json.Compact(&completedJSON, []byte(completedPayload)))
	completedSSE := "event: response.completed\ndata: " + completedJSON.String() + "\n\n"
	upstream := &accountHTTPTestUpstream{roundTrip: func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, "/oauth/token") {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(body, &refreshPayload); err != nil {
				return nil, err
			}
			refreshContentType = request.Header.Get("Content-Type")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{
				  "access_token": "rotated-access",
				  "refresh_token": "rotated-refresh",
				  "expires_in": 3600,
				  "token_type": "Bearer"
				}`)),
			}, nil
		}
		forwardHeaders = append(forwardHeaders, request.Header.Clone())
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(completedSSE)),
		}, nil
	}}
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(NewOpenAIPrivacyClientFactory(upstream)), nil, api)
	defer oauth.Stop()
	tokenProvider := service.ProvideOpenAITokenProvider(repo, nil, oauth, api)
	gateway := service.NewOpenAIGatewayService(
		repo,
		nil, // usage logs
		nil, // usage billing
		nil, // users
		nil, // subscriptions
		nil, // user group rates
		nil, // gateway cache
		&config.Config{},
		nil, // scheduler snapshots
		nil, // concurrency
		nil, // billing
		nil, // rate limits
		nil, // billing cache
		upstream,
		nil, // deferred work
		tokenProvider,
		nil, // Grok token provider
		nil, // pricing resolver
		nil, // channels
		nil, // balance notifications
		nil, // settings
		nil, // platform quota
	)
	forward := func(account *service.Account) {
		body := []byte(`{"model":"gpt-5.4","stream":false,"input":[{"role":"user","content":"synthetic migration test"}]}`)
		recorder := httptest.NewRecorder()
		requestContext, _ := gin.CreateTestContext(recorder)
		requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		requestContext.Request.Header.Set("User-Agent", "codex_vscode/0.177.4")
		requestContext.Request.Header.Set("session-id", "source-client-session")
		service.SetOpenAIClientTransport(requestContext, service.OpenAIClientTransportHTTP)
		_, err := gateway.Forward(ctx, requestContext, account, body)
		require.NoError(t, err)
	}
	forward(account)
	refreshed, err := oauth.RefreshDeviceAccount(ctx, account)
	require.NoError(t, err)
	require.Equal(t, "application/json", refreshContentType)
	require.Equal(t, "exported-latest-refresh", refreshPayload["refresh_token"])
	require.Equal(t, "exported-client", refreshPayload["client_id"])
	require.Equal(t, "rotated-access", refreshed.GetOpenAIAccessToken())
	require.Equal(t, "rotated-refresh", refreshed.GetOpenAIRefreshToken())
	require.Equal(t, migrationTestSeed, refreshed.Extra["codex_fingerprint_seed"])
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	forward(stored)
	require.Len(t, forwardHeaders, 2)
	for _, header := range forwardHeaders {
		require.Equal(t, migrationTestInstallationID, header.Get("x-codex-installation-id"))
		require.Equal(t, "source-client-session", header.Get("session-id"))
	}
	require.Equal(t, "Bearer exported-access", forwardHeaders[0].Get("Authorization"))
	require.Equal(t, "Bearer rotated-access", forwardHeaders[1].Get("Authorization"))
}
