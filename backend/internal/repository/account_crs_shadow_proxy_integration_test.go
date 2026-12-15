//go:build integration

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type crsShadowProxyFailureRepository struct {
	service.AdminAccountRepository
	shadowID               int64
	shadowPropagationCalls int
}

func (r *crsShadowProxyFailureRepository) UpdateWithAccountBillingSettings(ctx context.Context, account *service.Account, update service.AccountBillingSettingsUpdate) error {
	if account.ID == r.shadowID && update.ShadowProxyUpdate != nil {
		r.shadowPropagationCalls++
		return errors.New("injected shadow proxy save failure")
	}
	return r.AdminAccountRepository.UpdateWithAccountBillingSettings(ctx, account, update)
}

func TestCRSSyncReportsSavedParentWhenShadowProxyPropagationFails(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	proxyRepo := newProxyRepositoryWithSQL(repo.client, integrationDB)
	original := createShadowLifecycleProxy(t, "crs-shadow-proxy-original")
	replacement := createShadowLifecycleProxy(t, "crs-shadow-proxy-replacement")
	_, err := integrationDB.ExecContext(ctx, `UPDATE proxies SET host = $1 WHERE id = $2`, "crs-replacement.invalid", replacement.ID)
	require.NoError(t, err)
	replacement.Host = "crs-replacement.invalid"
	crsID := "crs-shadow-proxy-" + uuid.NewString()
	parent := createCRSLocalSeedAccount(t, repo, service.PlatformOpenAI, crsID, map[string]any{
		"codex_fingerprint_mode": "device",
	})
	admin := newAdminAccountWriteTestService(repo, repo.client)
	parent, err = admin.UpdateAccount(ctx, parent.ID, &service.UpdateAccountInput{ProxyID: &original.ID})
	require.NoError(t, err)
	shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	failingRepo := &crsShadowProxyFailureRepository{AdminAccountRepository: repo, shadowID: shadow.ID}
	_, input := newCRSLocalSeedSync(t, failingRepo, map[string]any{
		"openaiOAuthAccounts": []map[string]any{
			{
				"id":          crsID,
				"name":        "saved-parent-before-shadow-error",
				"kind":        "openai-oauth",
				"isActive":    true,
				"schedulable": true,
				"credentials": parent.Credentials,
				"proxy": map[string]any{
					"protocol": replacement.Protocol,
					"host":     replacement.Host,
					"port":     replacement.Port,
				},
			},
		},
	})
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	crs := service.NewCRSSyncService(failingRepo, proxyRepo, nil, nil, nil, cfg)
	handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, nil, nil, crs, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/accounts/sync/crs", handler.SyncFromCRS)
	var body bytes.Buffer
	require.NoError(t, json.NewEncoder(&body).Encode(map[string]any{
		"base_url":     input.BaseURL,
		"username":     input.Username,
		"password":     input.Password,
		"sync_proxies": true,
	}))
	request := httptest.NewRequest(http.MethodPost, "/accounts/sync/crs", &body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	router.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var envelope struct {
		Data service.SyncFromCRSResult `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
	require.Equal(t, 1, failingRepo.shadowPropagationCalls)
	storedParent, err := repo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Equal(t, &replacement.ID, storedParent.ProxyID)
	require.Equal(t, "saved-parent-before-shadow-error", storedParent.Name)
	storedShadow, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Equal(t, &original.ID, storedShadow.ProxyID)
	require.Equal(t, 1, envelope.Data.Failed)
	require.Zero(t, envelope.Data.Updated)
	require.Len(t, envelope.Data.Items, 1)
	require.Equal(t, "failed", envelope.Data.Items[0].Action)
	require.Contains(t, envelope.Data.Items[0].Error, "parent account saved")
	require.Contains(t, envelope.Data.Items[0].Error, "spark shadow proxy sync failed")
	require.Contains(t, envelope.Data.Items[0].Error, "injected shadow proxy save failure")
}
