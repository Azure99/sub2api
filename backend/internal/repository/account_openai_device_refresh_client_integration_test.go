//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIDeviceRefreshRejectsClientChangedDuringTokenRequest(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshReviewAccount(t, repo, "device")
	admin := newAdminAccountWriteTestService(repo, repo.client)
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, account)
	var committedEdit *service.Account
	var eventsAfterEdit int
	upstream.beforeTokenResponse = func() error {
		credentials := copyJSONMap(account.Credentials)
		credentials["client_id"] = "replacement-device-client"
		var err error
		committedEdit, err = admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
			CredentialsUpdateMode: service.AccountCredentialsAdminEdit,
			Credentials:           credentials,
		})
		if err == nil {
			eventsAfterEdit = countCRSOpenAIRefreshOutboxEvents(t, account.ID)
		}
		return err
	}
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	provider := service.ProvideOpenAITokenProvider(repo, nil, oauth, api)

	token, source, refreshError := provider.GetAccessTokenWithSource(ctx, account)

	require.NotNil(t, committedEdit, "the real client edit must commit before the token response")
	require.Equal(t, service.OpenAIRefreshClientID(account), upstream.requestedClientID)
	require.Equal(t, account.GetOpenAIRefreshToken(), upstream.requestedRefreshToken)
	require.Equal(t, 1, upstream.refreshCalls)
	require.Error(t, refreshError, "client A cannot adopt a response after the row moved to client B")
	require.Empty(t, token)
	require.Nil(t, source)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, committedEdit.Credentials, stored.Credentials)
	require.Equal(t, committedEdit.Extra, stored.Extra)
	require.Equal(t, committedEdit.Status, stored.Status)
	require.Equal(t, committedEdit.Schedulable, stored.Schedulable)
	require.Equal(t, eventsAfterEdit, countCRSOpenAIRefreshOutboxEvents(t, account.ID))
	require.Empty(t, upstream.auxRequests)
	require.Empty(t, upstream.unexpectedRequests)
}

func TestOpenAIDeviceRefreshSQLRejectsChangedClientForEveryEffect(t *testing.T) {
	for _, scenario := range []struct {
		name                string
		withoutRefreshToken bool
		write               func(context.Context, *accountRepository, *service.Account) (bool, error)
	}{
		{
			name: "successful rotation",
			write: func(ctx context.Context, repo *accountRepository, source *service.Account) (bool, error) {
				credentials := copyJSONMap(source.Credentials)
				credentials["access_token"] = "late-device-access"
				credentials["refresh_token"] = "late-device-refresh"
				return repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, source.ID, source.Credentials, source.ProxyID, credentials, nil)
			},
		},
		{
			name: "metadata",
			write: func(ctx context.Context, repo *accountRepository, source *service.Account) (bool, error) {
				return repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, source.ID, source.Credentials, source.ProxyID,
					map[string]any{"plan_type": "late-device-plan"},
					map[string]any{"privacy_mode": "late-device-privacy"})
			},
		},
		{
			name: "refresh error",
			write: func(ctx context.Context, repo *accountRepository, source *service.Account) (bool, error) {
				return repo.SetOpenAIDeviceRefreshErrorIfUnchanged(ctx, source, "late device invalid_grant")
			},
		},
		{
			name: "install cooldown",
			write: func(ctx context.Context, repo *accountRepository, source *service.Account) (bool, error) {
				return repo.SetOpenAIDeviceRefreshCooldownIfUnchanged(ctx, source, time.Now().Add(2*time.Hour), "late device cooldown")
			},
		},
		{
			name: "clear cooldown",
			write: func(ctx context.Context, repo *accountRepository, source *service.Account) (bool, error) {
				return repo.ClearOpenAIDeviceRefreshCooldownIfUnchanged(ctx, source)
			},
		},
		{
			name:                "missing refresh token",
			withoutRefreshToken: true,
			write: func(ctx context.Context, repo *accountRepository, source *service.Account) (bool, error) {
				return repo.SetOpenAIMissingRefreshTokenErrorIfUnchanged(ctx, source, "late missing refresh token")
			},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createOpenAIRefreshReviewAccount(t, repo, "device")
			if scenario.withoutRefreshToken {
				credentials := copyJSONMap(account.Credentials)
				credentials["refresh_token"] = ""
				credentials["expires_at"] = "2000-01-01T00:00:00Z"
				require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
			}
			until := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
			require.NoError(t, repo.SetTempUnschedulable(ctx, account.ID, until, "current cooldown"))
			source, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			credentials := copyJSONMap(source.Credentials)
			credentials["client_id"] = "replacement-device-client"
			admin := newAdminAccountWriteTestService(repo, repo.client)
			committedEdit, err := admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
				CredentialsUpdateMode: service.AccountCredentialsAdminEdit,
				Credentials:           credentials,
			})
			require.NoError(t, err)
			beforeEvents := countCRSOpenAIRefreshOutboxEvents(t, account.ID)

			matched, writeError := scenario.write(ctx, repo, source)

			require.NoError(t, writeError)
			require.False(t, matched, "a result from the previous client must not write")
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, committedEdit.Credentials, stored.Credentials)
			require.Equal(t, committedEdit.Extra, stored.Extra)
			require.Equal(t, committedEdit.Status, stored.Status)
			require.Equal(t, committedEdit.ErrorMessage, stored.ErrorMessage)
			require.Equal(t, committedEdit.Schedulable, stored.Schedulable)
			require.Equal(t, committedEdit.TempUnschedulableUntil, stored.TempUnschedulableUntil)
			require.Equal(t, committedEdit.TempUnschedulableReason, stored.TempUnschedulableReason)
			require.Equal(t, beforeEvents, countCRSOpenAIRefreshOutboxEvents(t, account.ID))
		})
	}
}

func TestOpenAIDeviceRefreshAcceptsEquivalentClients(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		previousClient any
		currentClient  any
	}{
		{
			name:          "omitted and explicit default",
			currentClient: openai.ClientID,
		},
		{
			name:           "blank and default",
			previousClient: "\u2003\t",
			currentClient:  openai.ClientID,
		},
		{
			name:           "trimmed custom client",
			previousClient: "\u2003synthetic-client\t",
			currentClient:  "synthetic-client",
		},
		{
			name:           "historical numeric client",
			previousClient: float64(101),
			currentClient:  "101",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
			account := createOpenAIRefreshReviewAccount(t, repo, "device")
			credentials := copyJSONMap(account.Credentials)
			if scenario.previousClient == nil {
				delete(credentials, "client_id")
			} else {
				credentials["client_id"] = scenario.previousClient
			}
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
			source, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			credentials["client_id"] = scenario.currentClient
			require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
			rotated := copyJSONMap(source.Credentials)
			rotated["access_token"] = "equivalent-client-access"
			rotated["refresh_token"] = "equivalent-client-refresh"

			matched, err := repo.UpdateOpenAIDeviceRefreshIfUnchanged(ctx, source.ID, source.Credentials, source.ProxyID, rotated, nil)

			require.NoError(t, err)
			require.True(t, matched)
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "equivalent-client-access", stored.GetOpenAIAccessToken())
			require.Equal(t, "equivalent-client-refresh", stored.GetOpenAIRefreshToken())
			require.Equal(t, service.OpenAIRefreshClientID(source), service.OpenAIRefreshClientID(stored))
		})
	}
}

func TestOpenAIDeviceRefreshRejectsClientChangedAfterSuccessfulCAS(t *testing.T) {
	ctx := context.Background()
	realRepo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshReviewAccount(t, realRepo, "device")
	repo := &openAIRefreshReviewDeviceRotationAfterCAS{
		accountRepository: realRepo,
		clientIDAfterCAS:  "replacement-device-client",
	}
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, account)
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	provider := service.ProvideOpenAITokenProvider(repo, nil, oauth, api)

	token, source, refreshError := provider.GetAccessTokenWithSource(ctx, account)

	require.NoError(t, repo.rotationError)
	require.NotNil(t, repo.rotation)
	require.Error(t, refreshError)
	require.Empty(t, token)
	require.Nil(t, source)
	require.Empty(t, upstream.auxRequests)
	stored, err := realRepo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, repo.rotation.Credentials, stored.Credentials)
}

func TestOpenAIDeviceRefreshDiscardsMetadataAfterClientChange(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	account := createOpenAIRefreshReviewAccount(t, repo, "device")
	admin := newAdminAccountWriteTestService(repo, repo.client)
	upstream := newOpenAIRefreshReviewHTTPUpstream(t, account)
	var committedEdit *service.Account
	var eventsAfterEdit int
	upstream.beforeAuxResponse = func(path string) error {
		if path != "/backend-api/settings/account_user_setting" {
			return nil
		}
		current, err := repo.GetByID(ctx, account.ID)
		if err != nil {
			return err
		}
		credentials := copyJSONMap(current.Credentials)
		credentials["client_id"] = "replacement-device-client"
		committedEdit, err = admin.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
			CredentialsUpdateMode: service.AccountCredentialsAdminEdit,
			Credentials:           credentials,
		})
		if err == nil {
			eventsAfterEdit = countCRSOpenAIRefreshOutboxEvents(t, account.ID)
		}
		return err
	}
	factory := NewOpenAIPrivacyClientFactory(upstream)
	api := service.NewOAuthRefreshAPI(repo, nil)
	oauth := service.ProvideOpenAIOAuthService(nil, NewOpenAIOAuthClient(factory), factory, api)
	t.Cleanup(oauth.Stop)
	provider := service.ProvideOpenAITokenProvider(repo, nil, oauth, api)

	token, source, refreshError := provider.GetAccessTokenWithSource(ctx, account)

	require.NotNil(t, committedEdit, "privacy must reach the synthetic upstream before the client edit")
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, committedEdit.Credentials, stored.Credentials)
	require.Equal(t, committedEdit.Extra, stored.Extra)
	require.Equal(t, eventsAfterEdit, countCRSOpenAIRefreshOutboxEvents(t, account.ID))
	require.Empty(t, upstream.unexpectedRequests)
	require.Error(t, refreshError)
	require.Empty(t, token)
	require.Nil(t, source)
}
