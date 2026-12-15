//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func scopedAccountCommitContext() context.Context {
	return adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{
		Policy: adminaccess.Policy{Rules: []adminaccess.Rule{{
			Permissions: []string{
				"accounts.create", "accounts.credentials", "accounts.update", "accounts.schedule",
				"accounts.network", "accounts.delete", "accounts.recover", "accounts.refresh", "accounts.status",
			},
			IncludeUngrouped: true,
			AccountTypes:     []string{service.AccountTypeAPIKey, service.AccountTypeOAuth},
			Platforms:        []string{service.PlatformOpenAI},
		}}},
	})
}

func TestScopedAccountCommitPublishesEachFinalSnapshotOnce(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		t.Run("default-isolation="+isolation, func(t *testing.T) {
			ctx := scopedAccountCommitContext()
			client := newShadowLifecycleClient(t, isolation)
			cache := &schedulerCacheRecorder{}
			repo := newAccountRepositoryWithSQL(client, integrationDB, cache)
			admin := newAdminAccountWriteTestService(repo, client)
			scoped, supportsScopedWrites := admin.(service.ScopedAdminAccounts)
			require.True(t, supportsScopedWrites)
			fields := map[string]json.RawMessage{
				"name":        json.RawMessage(`"scoped-commit"`),
				"platform":    json.RawMessage(`"openai"`),
				"type":        json.RawMessage(`"apikey"`),
				"credentials": json.RawMessage(`{"api_key":"synthetic-scoped-key"}`),
				"group_ids":   json.RawMessage(`[]`),
			}
			created, err := scoped.ScopedAdminWrite(ctx, 0, "", fields, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, repo.Delete(context.Background(), created.ID)) })
			require.Len(t, cache.setAccounts, 1)
			require.Equal(t, "scoped-commit", cache.accounts[created.ID].Name)
			cache.setAccounts = nil
			_, err = scoped.ScopedAdminWrite(ctx, created.ID, "", map[string]json.RawMessage{
				"name": json.RawMessage(`"scoped-commit-updated"`),
			}, nil)
			require.NoError(t, err)
			require.Len(t, cache.setAccounts, 1)
			require.Equal(t, "scoped-commit-updated", cache.accounts[created.ID].Name)
			cache.setAccounts = nil
			_, err = scoped.ScopedAdminWrite(ctx, created.ID, "", map[string]json.RawMessage{
				"schedulable": json.RawMessage(`false`),
			}, nil)
			require.NoError(t, err)
			require.Len(t, cache.setAccounts, 1)
			require.False(t, cache.accounts[created.ID].Schedulable)
			cache.setAccounts = nil
			_, err = scoped.ScopedAdminWrite(ctx, created.ID, "", map[string]json.RawMessage{
				"schedulable": json.RawMessage(`true`),
			}, nil)
			require.NoError(t, err)
			require.Len(t, cache.setAccounts, 1)
			require.True(t, cache.accounts[created.ID].Schedulable)
			require.NoError(t, repo.SetError(context.Background(), created.ID, "synthetic recoverable error"))
			cache.setAccounts = nil
			_, err = scoped.ScopedAdminWrite(ctx, created.ID, "accounts.recover", nil, nil)
			require.NoError(t, err)
			require.Len(t, cache.setAccounts, 1)
			require.Equal(t, service.StatusActive, cache.accounts[created.ID].Status)
			cache.deleteIDs = nil
			_, err = scoped.ScopedAdminWrite(ctx, created.ID, "accounts.delete", nil, nil)
			require.NoError(t, err)
			require.Equal(t, []int64{created.ID}, cache.deleteIDs)
			require.NotContains(t, cache.accounts, created.ID)
			_, err = scoped.ScopedAdminWrite(ctx, created.ID, "accounts.delete", nil, nil)
			require.Equal(t, 404, infraerrors.Code(err))
			require.Equal(t, []int64{created.ID}, cache.deleteIDs)
		})
	}
}

func TestScopedRefreshKeepsFinalSnapshotPublicationAndShadowRestrictions(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		t.Run("default-isolation="+isolation, func(t *testing.T) {
			ctx := scopedAccountCommitContext()
			client := newShadowLifecycleClient(t, isolation)
			cache := &schedulerCacheRecorder{}
			repo := newAccountRepositoryWithSQL(client, integrationDB, cache)
			parent := createPartialCredentialAccount(t, repo, "device")
			admin := newAdminAccountWriteTestService(repo, client)
			scoped, supportsScopedWrites := admin.(service.ScopedAdminAccounts)
			require.True(t, supportsScopedWrites)
			cache.setAccounts = nil
			_, err := scoped.ScopedAdminWrite(ctx, parent.ID, "accounts.refresh", nil, func(txctx context.Context, current *service.Account) (*service.Account, error) {
				credentials := copyJSONMap(current.Credentials)
				credentials["access_token"] = "synthetic-scoped-refreshed-access"
				if err := repo.UpdateCredentials(txctx, current.ID, credentials); err != nil {
					return nil, err
				}
				return repo.GetByID(txctx, current.ID)
			})
			require.NoError(t, err)
			require.Len(t, cache.setAccounts, 1)
			require.Equal(t, "synthetic-scoped-refreshed-access", cache.accounts[parent.ID].GetCredential("access_token"))
			shadow, err := admin.CreateShadow(context.Background(), parent.ID, service.ShadowOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, repo.Delete(context.Background(), shadow.ID)) })
			for _, id := range []int64{parent.ID, shadow.ID} {
				cache.setAccounts = nil
				_, err := scoped.ScopedAdminWrite(ctx, id, "", map[string]json.RawMessage{
					"name": json.RawMessage(`"must remain rejected"`),
				}, nil)
				require.Equal(t, 403, infraerrors.Code(err))
				require.Empty(t, cache.setAccounts)
			}
		})
	}
}
