package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestSetOpenAIResult401MatchesOnlyAfterCommit(t *testing.T) {
	writeErr := errors.New("401 state write failed")
	for _, diagnosis := range []struct {
		name  string
		value service.OpenAI401Diagnosis
	}{
		{name: "permanent", value: service.OpenAI401Diagnosis{PermanentReason: "revoked"}},
		{name: "recoverable", value: service.OpenAI401Diagnosis{CooldownReason: "expired", Until: time.Now().Add(time.Minute)}},
	} {
		for _, failure := range []string{"update", "rows affected", "commit", "none"} {
			t.Run(diagnosis.name+"/"+failure, func(t *testing.T) {
				database, mock, err := sqlmock.New()
				require.NoError(t, err)
				t.Cleanup(func() {
					mock.ExpectClose()
					require.NoError(t, database.Close())
				})
				client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, database)))
				repository := &accountRepository{client: client, sql: database}
				account := &service.Account{
					ID:       931,
					Platform: service.PlatformOpenAI,
					Type:     service.AccountTypeOAuth,
					Credentials: map[string]any{
						"access_token":  "current-access-token",
						"refresh_token": "current-refresh-token",
					},
				}
				source := &service.OpenAIResultSource{Selected: account, Credential: account}
				mock.ExpectBegin()
				mock.ExpectQuery(`SELECT .* FROM "accounts" .* FOR UPDATE`).
					WillReturnRows(sqlmock.NewRows([]string{"id", "platform", "type", "credentials"}).
						AddRow(account.ID, account.Platform, account.Type, []byte(`{"access_token":"current-access-token","refresh_token":"current-refresh-token"}`)))
				update := mock.ExpectExec("UPDATE accounts SET")
				switch failure {
				case "update":
					update.WillReturnError(writeErr)
					mock.ExpectRollback()
				case "rows affected":
					update.WillReturnResult(sqlmock.NewErrorResult(writeErr))
					mock.ExpectRollback()
				case "commit":
					update.WillReturnResult(sqlmock.NewResult(0, 1))
					mock.ExpectCommit().WillReturnError(writeErr)
				case "none":
					// A cooldown that is already longer needs no row update, but its
					// matching transaction must still commit before effects publish.
					update.WillReturnResult(sqlmock.NewResult(0, 0))
					mock.ExpectCommit()
				}

				effect, err := repository.SetOpenAIResult401(context.Background(), source, diagnosis.value)

				if failure == "none" {
					require.NoError(t, err)
					require.True(t, effect.Matched)
				} else {
					require.ErrorIs(t, err, writeErr)
					require.False(t, effect.Matched)
				}
				require.Equal(t, diagnosis.value.Resolve(account).Permanent, effect.Permanent)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}
