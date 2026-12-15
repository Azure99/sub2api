//go:build integration

package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// This probe uses committed rows in the disposable integration database. The
// refresh and the later admin edit therefore execute in independent transactions.
func TestAdminAccountNotesPreserveCommittedRefreshAndCooldown(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := &service.Account{
		Name: "admin-review-notes-refresh", Platform: service.PlatformOpenAI,
		Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"access_token": "synthetic-old-access", "refresh_token": "synthetic-old-refresh",
			"chatgpt_account_id": "synthetic-workspace", "chatgpt_user_id": "synthetic-user",
			"_token_version": int64(1),
		},
	}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
		require.NoError(t, err)
	})

	staleEdit, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	refreshedCredentials := map[string]any{
		"access_token": "synthetic-new-access", "refresh_token": "synthetic-new-refresh",
		"chatgpt_account_id": "synthetic-workspace", "chatgpt_user_id": "synthetic-user",
		"_token_version": int64(2),
	}
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, refreshedCredentials))
	cooldown := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	require.NoError(t, repo.SetRateLimited(ctx, account.ID, cooldown))
	require.NoError(t, repo.SetError(ctx, account.ID, "synthetic-new-authentication-error"))

	notes := "admin changed only notes"
	staleEdit.Notes = &notes
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, staleEdit, service.AccountBillingSettingsUpdate{
		SetNotes: true, AdminInput: &service.UpdateAccountInput{Notes: &notes},
	}))

	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, notes, *stored.Notes)
	require.Equal(t, "synthetic-new-access", stored.GetCredential("access_token"))
	require.Equal(t, "synthetic-new-refresh", stored.GetCredential("refresh_token"))
	require.Equal(t, int64(2), stored.GetCredentialAsInt64("_token_version"))
	require.Equal(t, service.StatusError, stored.Status)
	require.Equal(t, "synthetic-new-authentication-error", stored.ErrorMessage)
	require.NotNil(t, stored.RateLimitResetAt)
	require.Equal(t, cooldown, *stored.RateLimitResetAt)
}

type adminReauthorizationAfterSave struct {
	service.AdminService
	afterSave func(context.Context, int64) error
}

func (s *adminReauthorizationAfterSave) UpdateAccount(ctx context.Context, id int64, input *service.UpdateAccountInput) (*service.Account, error) {
	account, err := s.AdminService.UpdateAccount(ctx, id, input)
	if err != nil {
		return nil, err
	}
	if err := s.afterSave(ctx, id); err != nil {
		return nil, err
	}
	return account, nil
}

func newAdminAccountWriteTestService(repo service.AdminAccountRepository, client *dbent.Client) service.AdminService {
	return newAdminAccountWriteTestServiceWithBilling(repo, client, nil)
}

func newAdminAccountWriteTestServiceWithBilling(repo service.AdminAccountRepository, client *dbent.Client, billing *service.BillingService) service.AdminService {
	return service.NewAdminService(
		nil, // config
		nil, // users
		nil, // groups
		repo,
		nil, // proxies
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
		nil, // privacy HTTP client
		nil, // runtime blocker (covered by service runtime regression)
		nil, // affiliates
		nil, // composite routes
		nil, // composite resolver
		nil, // channel cache
		billing,
		nil, // platform quota
	)
}

func TestAdminAccountReauthorizationDoesNotClearNewResultAfterSave(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	for _, resultKind := range []string{"authentication error", "rate limit"} {
		t.Run(resultKind, func(t *testing.T) {
			account := &service.Account{
				Name: "admin-reauthorization-new-result", Platform: service.PlatformOpenAI,
				Type: service.AccountTypeOAuth, Status: service.StatusError, Schedulable: true,
				Credentials: map[string]any{"access_token": "old-access", "refresh_token": "old-refresh"},
			}
			require.NoError(t, repo.Create(ctx, account))
			t.Cleanup(func() {
				_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
				require.NoError(t, err)
			})
			cooldown := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
			adminService := &adminReauthorizationAfterSave{
				AdminService: newAdminAccountWriteTestService(repo, client),
				afterSave: func(ctx context.Context, id int64) error {
					stored, err := repo.GetByID(ctx, id)
					if err != nil {
						return err
					}
					require.Equal(t, "new-access", stored.GetCredential("access_token"))
					require.Equal(t, service.StatusActive, stored.Status, "reauthorization clears its previous error atomically")
					if resultKind == "authentication error" {
						return repo.SetError(ctx, id, "new source failed")
					}
					return repo.SetRateLimited(ctx, id, cooldown)
				},
			}
			handler := adminhandler.NewAccountHandler(adminService, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.POST("/accounts/:id/apply-oauth-credentials", handler.ApplyOAuthCredentials)
			request := httptest.NewRequest(http.MethodPost, "/accounts/"+itoa(int(account.ID))+"/apply-oauth-credentials",
				strings.NewReader(`{"type":"oauth","credentials":{"access_token":"new-access"}}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			stored, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if resultKind == "authentication error" {
				require.Equal(t, service.StatusError, stored.Status)
				require.Equal(t, "new source failed", stored.ErrorMessage)
			} else {
				require.NotNil(t, stored.RateLimitResetAt)
				require.Equal(t, cooldown, *stored.RateLimitResetAt)
			}
		})
	}
}

func TestAdminAccountOwnerChangeInvalidatesAuthenticationFacts(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := &service.Account{
		Name:        "admin-review-owner-facts",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "synthetic-first-owner-access",
			"refresh_token":      "synthetic-first-owner-refresh",
			"chatgpt_account_id": "synthetic-first-workspace",
			"chatgpt_user_id":    "synthetic-first-user",
		},
		Extra: map[string]any{
			"privacy_mode":                service.PrivacyModeTrainingOff,
			"codex_credits_snapshot":      map[string]any{"balance": "2.50"},
			"codex_reset_credit_snapshot": map[string]any{"available_count": 1},
			"codex_referral_snapshot":     map[string]any{"program_id": "synthetic-program"},
			"auto_reset_credit_enabled":   true,
			"base_rpm":                    40,
		},
	}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
		require.NoError(t, err)
	})

	account.Credentials = map[string]any{
		"access_token":       "synthetic-second-owner-access",
		"chatgpt_account_id": "synthetic-second-workspace",
		"chatgpt_user_id":    "synthetic-second-user",
	}
	require.NoError(t, repo.Update(ctx, account))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.NotContains(t, stored.Extra, "privacy_mode")
	require.Contains(t, stored.Extra, "codex_credits_snapshot", "authorization changes retain row quota observations")
	require.Contains(t, stored.Extra, "codex_reset_credit_snapshot")
	require.NotContains(t, stored.Extra, "codex_referral_snapshot")
	require.Equal(t, true, stored.Extra["auto_reset_credit_enabled"])
	require.EqualValues(t, 40, stored.Extra["base_rpm"])
}

func TestAdminAccountReauthorizationStoresOneOwnerAndRetainsConfiguration(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := &service.Account{
		Name:        "admin-reauthorization-owner",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusError,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "old-access",
			"refresh_token":      "old-refresh",
			"id_token":           "old-id",
			"chatgpt_account_id": "old-workspace",
			"chatgpt_user_id":    "old-user",
			"model_mapping":      map[string]any{"gpt-6.3-astra": "gpt-6.3-astra"},
		},
		Extra: map[string]any{
			"privacy_mode":              service.PrivacyModeTrainingOff,
			"email":                     "old@example.invalid",
			"name":                      "old profile",
			"email_address":             "old@example.invalid",
			"workspace_id":              "old-workspace",
			"org_id":                    "old-organization",
			"codex_primary_reset_at":    "2099-01-01T00:00:00Z",
			"codex_credits_snapshot":    map[string]any{"balance": "20"},
			"auto_reset_credit_enabled": true,
			"base_rpm":                  40,
		},
	}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	cooldown := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	require.NoError(t, repo.SetRateLimited(ctx, account.ID, cooldown))
	require.NoError(t, repo.SetTempUnschedulable(ctx, account.ID, cooldown, "old failure"))
	oldAuthorization, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	input := &service.UpdateAccountInput{
		Type:                  service.AccountTypeOAuth,
		CredentialsUpdateMode: service.AccountCredentialsOAuthReauthorization,
		Credentials:           map[string]any{"access_token": "new-access"},
	}
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, account, service.AccountBillingSettingsUpdate{AdminInput: input}))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "new-access", stored.GetCredential("access_token"))
	for _, key := range []string{"refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		require.NotContains(t, stored.Credentials, key)
	}
	require.Contains(t, stored.Credentials, "model_mapping")
	require.Equal(t, service.StatusActive, stored.Status)
	require.Empty(t, stored.ErrorMessage)
	require.Nil(t, stored.RateLimitResetAt)
	require.Nil(t, stored.TempUnschedulableUntil)
	for _, key := range []string{"privacy_mode", "email", "name", "email_address", "workspace_id", "org_id"} {
		require.NotContains(t, stored.Extra, key)
	}
	require.Equal(t, "2099-01-01T00:00:00Z", stored.Extra["codex_primary_reset_at"])
	require.Contains(t, stored.Extra, "codex_credits_snapshot", "reauthorization preserves accepted row quota observations")
	require.False(t, stored.IsPrivacySet())
	require.Equal(t, true, stored.Extra["auto_reset_credit_enabled"])
	require.EqualValues(t, 40, stored.Extra["base_rpm"])
	lateResult, err := repo.UpdateOpenAIResultUsage(ctx,
		&service.OpenAIResultSource{Selected: oldAuthorization, Credential: oldAuthorization},
		map[string]any{"privacy_mode": service.PrivacyModeTrainingOff})
	require.NoError(t, err)
	require.False(t, lateResult.Matched, "old-owner results cannot recreate privacy after replacement")

	// The same locked write can register a fresh result belonging to its new authorization.
	input.Credentials = map[string]any{
		"access_token":       "third-access",
		"chatgpt_account_id": "new-workspace",
		"chatgpt_user_id":    "new-user",
	}
	input.OAuthExtra = map[string]any{
		"privacy_mode": service.PrivacyModeTrainingOff,
		"email":        "new@example.invalid",
	}
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, stored, service.AccountBillingSettingsUpdate{AdminInput: input}))
	stored, err = repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.True(t, stored.IsPrivacySet())
	require.Equal(t, "new@example.invalid", stored.Extra["email"])
}

func TestAdminAccountBulkAndCredentialWritersInvalidateUnknownReplacement(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := &service.Account{
		Name:        "admin-owner-shared-writers",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "old-access",
			"refresh_token":      "old-refresh",
			"chatgpt_account_id": "workspace",
			"chatgpt_user_id":    "user",
		},
		Extra: map[string]any{
			"privacy_mode": service.PrivacyModeTrainingOff,
			"base_rpm":     40,
		},
	}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	rotated := copyJSONMap(account.Credentials)
	rotated["access_token"] = "rotated-access"
	rotated["refresh_token"] = "rotated-refresh"
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, rotated))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.True(t, stored.IsPrivacySet(), "confirmed same-owner rotation retains privacy")
	_, err = repo.BulkUpdate(ctx, []int64{account.ID}, service.AccountBulkUpdate{Credentials: map[string]any{"access_token": "unconfirmed-replacement"}})
	require.ErrorContains(t, err, "OPENAI_PARTIAL_CREDENTIAL_OWNER_UNCONFIRMED")
	stored, err = repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.True(t, stored.IsPrivacySet(), "rejected replacement leaves privacy untouched")
	require.Equal(t, "rotated-access", stored.GetCredential("access_token"))
	require.Equal(t, "workspace", stored.GetCredential("chatgpt_account_id"))
	require.EqualValues(t, 40, stored.Extra["base_rpm"])
}

func TestAdminAccountShadowProxyPropagationRetainsCurrentRuntime(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	cache := &schedulerCacheRecorder{}
	repo := newAccountRepositoryWithSQL(client, integrationDB, cache)
	proxy, err := client.Proxy.Create().
		SetName("admin-shadow-proxy").
		SetProtocol("http").
		SetHost("127.0.0.1").
		SetPort(18080).
		Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, client.Proxy.DeleteOneID(proxy.ID).Exec(ctx))
	})
	parent := &service.Account{
		Name:        "admin-shadow-proxy-parent",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"access_token": "synthetic-access"},
	}
	require.NoError(t, repo.Create(ctx, parent))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(parent.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	shadow := &service.Account{
		Name:            "admin-shadow-proxy-child",
		Platform:        service.PlatformOpenAI,
		Type:            service.AccountTypeOAuth,
		Status:          service.StatusActive,
		Schedulable:     true,
		ParentAccountID: &parent.ID,
		QuotaDimension:  service.QuotaDimensionSpark,
		ProxyID:         &proxy.ID,
		Credentials:     map[string]any{},
	}
	require.NoError(t, repo.Create(ctx, shadow))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	parent.ProxyID = &proxy.ID
	require.NoError(t, repo.Update(ctx, parent))
	staleShadow, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	cooldown := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	require.NoError(t, repo.SetError(ctx, shadow.ID, "new shadow error"))
	require.NoError(t, repo.SetRateLimited(ctx, shadow.ID, cooldown))
	parent.ProxyID = nil
	require.NoError(t, repo.Update(ctx, parent))
	freshShadow, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, freshShadow, service.AccountBillingSettingsUpdate{
		ShadowProxyUpdate: &service.AccountShadowProxyUpdate{ParentAccountID: parent.ID},
	}))
	// P1's delayed propagation runs after P2's parent save and propagation.
	// The command must use the actual current parent proxy, not staleShadow.ProxyID.
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, staleShadow, service.AccountBillingSettingsUpdate{
		ShadowProxyUpdate: &service.AccountShadowProxyUpdate{ParentAccountID: parent.ID},
	}))
	stored, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Nil(t, stored.ProxyID, "an explicit propagation command can clear the inherited proxy")
	require.Equal(t, service.StatusError, stored.Status)
	require.Equal(t, "new shadow error", stored.ErrorMessage)
	require.Equal(t, cooldown, *stored.RateLimitResetAt)
	require.Empty(t, stored.Credentials)
	require.Nil(t, cache.accounts[shadow.ID].ProxyID, "the existing immediate scheduler sync still runs")
	require.Equal(t, service.StatusError, cache.accounts[shadow.ID].Status)
}

func TestAdminAccountCRSRawAuthorizationUsesLockedCurrentRefresh(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	account := &service.Account{
		Name: "admin-crs-raw-authorization", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"access_token": "initial-access", "refresh_token": "initial-refresh", "id_token": "initial-id",
			"chatgpt_account_id": "workspace", "chatgpt_user_id": "user",
			"model_mapping": map[string]any{"gpt-6.3-astra": "gpt-6.3-astra"},
		},
		Extra: map[string]any{"privacy_mode": service.PrivacyModeTrainingOff, "email": "old@example.invalid"},
	}
	require.NoError(t, repo.Create(ctx, account))
	t.Cleanup(func() {
		_, err := client.Account.Delete().Where(dbaccount.IDEQ(account.ID)).Exec(ctx)
		require.NoError(t, err)
	})
	prepared, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	rawUpdate := &service.CRSOpenAIAccountUpdate{
		Credentials: map[string]any{"access_token": "synced-access", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"},
		Extra:       map[string]any{"email": "fresh@example.invalid"},
	}
	refreshed := copyJSONMap(account.Credentials)
	refreshed["access_token"] = "refreshed-access"
	refreshed["refresh_token"] = "latest-refresh"
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, refreshed))
	cooldown := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	require.NoError(t, repo.SetRateLimited(ctx, account.ID, cooldown))
	const synchronizedRateMultiplier = 0.75
	_, err = client.Account.UpdateOneID(account.ID).
		SetNotes("saved while CRS was preparing").SetRateMultiplier(synchronizedRateMultiplier).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, prepared, service.AccountBillingSettingsUpdate{CRSOpenAIUpdate: rawUpdate}))
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "synced-access", stored.GetCredential("access_token"))
	require.Equal(t, "latest-refresh", stored.GetCredential("refresh_token"))
	require.Equal(t, cooldown, *stored.RateLimitResetAt)
	require.Equal(t, "saved while CRS was preparing", *stored.Notes)
	require.Equal(t, synchronizedRateMultiplier, *stored.RateMultiplier)
	require.Equal(t, "fresh@example.invalid", stored.Extra["email"])
	require.True(t, stored.IsPrivacySet())
	require.Contains(t, stored.Credentials, "model_mapping")
	oldSource := &service.OpenAIResultSource{Selected: stored, Credential: stored}
	rawUpdate = &service.CRSOpenAIAccountUpdate{
		Credentials: map[string]any{"access_token": "unconfirmed-replacement"},
		Extra: map[string]any{
			"email": "replacement@example.invalid", "privacy_mode": service.PrivacyModeTrainingOff,
			"codex_referral_snapshot": map[string]any{"program_id": "this-sync-program"},
		},
	}
	replacementPrepared := *stored
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, &replacementPrepared, service.AccountBillingSettingsUpdate{CRSOpenAIUpdate: rawUpdate}))
	stored, err = repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, "replacement@example.invalid", stored.Extra["email"])
	require.True(t, stored.IsPrivacySet(), "this sync's explicit privacy value retains the existing CRS input contract")
	require.Equal(t, map[string]any{"program_id": "this-sync-program"}, stored.Extra["codex_referral_snapshot"])
	for _, key := range []string{"refresh_token", "id_token", "chatgpt_account_id", "chatgpt_user_id"} {
		require.NotContains(t, stored.Credentials, key)
	}
	lateResult, err := repo.UpdateOpenAIResultUsage(ctx, oldSource, map[string]any{"privacy_mode": service.PrivacyModeTrainingOff})
	require.NoError(t, err)
	require.False(t, lateResult.Matched)
}
