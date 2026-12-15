//go:build integration

package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func revertShadowFixtureThroughHandler(t *testing.T, admin service.AdminService, id int64) *httptest.ResponseRecorder {
	t.Helper()
	handler := adminhandler.NewAccountHandler(admin, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/accounts/:id/revert-proxy-fallback", handler.RevertProxyFallback)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/accounts/"+strconv.FormatInt(id, 10)+"/revert-proxy-fallback", nil)
	router.ServeHTTP(response, request)
	return response
}

func TestSparkShadowRevertRequiresParentAndKeepsLaterAutomaticFallback(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	proxyRepo := newProxyRepositoryWithSQL(repo.client, integrationDB)
	original := createShadowLifecycleProxy(t, "shadow-revert-original")
	backup := createShadowLifecycleProxy(t, "shadow-revert-backup")
	now := time.Now().UTC().Truncate(time.Second)
	_, err := integrationDB.ExecContext(ctx, `UPDATE proxies SET fallback_mode = $1, backup_proxy_id = $2, expires_at = $3 WHERE id = $4`,
		service.FallbackModeProxy, backup.ID, now.Add(-time.Minute), original.ID)
	require.NoError(t, err)
	parent := createPartialCredentialAccount(t, repo, "device")
	admin := newAdminAccountWriteTestService(repo, repo.client)
	parent, err = admin.UpdateAccount(ctx, parent.ID, &service.UpdateAccountInput{ProxyID: &original.ID})
	require.NoError(t, err)
	shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	changed, err := proxyRepo.SweepExpiredProxies(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 2, changed)
	for _, id := range []int64{parent.ID, shadow.ID} {
		stored, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &backup.ID, stored.ProxyID)
		require.Equal(t, &original.ID, stored.ProxyFallbackOriginID)
	}

	response := revertShadowFixtureThroughHandler(t, admin, shadow.ID)

	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "SPARK_SHADOW_PROXY_MANAGED_BY_PARENT")
	require.Contains(t, response.Body.String(), "parent")
	unchangedShadow, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Equal(t, &backup.ID, unchangedShadow.ProxyID)
	require.Equal(t, &original.ID, unchangedShadow.ProxyFallbackOriginID)

	response = revertShadowFixtureThroughHandler(t, admin, parent.ID)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	for _, id := range []int64{parent.ID, shadow.ID} {
		stored, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &original.ID, stored.ProxyID)
		require.Nil(t, stored.ProxyFallbackOriginID, "the parent's revert clears the child's stale fallback display as well")
	}
	response = revertShadowFixtureThroughHandler(t, admin, parent.ID)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), "ACCOUNT_NOT_IN_FALLBACK")

	// The proxy was renewed after manual restoration, then expires again.
	_, err = integrationDB.ExecContext(ctx, `UPDATE proxies SET status = $1, expires_at = $2 WHERE id = $3`,
		service.StatusActive, now.Add(time.Hour), original.ID)
	require.NoError(t, err)
	changed, err = proxyRepo.SweepExpiredProxies(ctx, now.Add(2*time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, changed)
	for _, id := range []int64{parent.ID, shadow.ID} {
		stored, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &backup.ID, stored.ProxyID)
		require.Equal(t, &original.ID, stored.ProxyFallbackOriginID, "a subsequent automatic fallback records the new cycle's original proxy")
	}
}

func TestSparkShadowCreatedDuringFallbackKeepsFirstOriginAcrossLaterFallback(t *testing.T) {
	ctx := context.Background()
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	proxyRepo := newProxyRepositoryWithSQL(repo.client, integrationDB)
	original := createShadowLifecycleProxy(t, "shadow-created-in-fallback-original")
	middle := createShadowLifecycleProxy(t, "shadow-created-in-fallback-middle")
	last := createShadowLifecycleProxy(t, "shadow-created-in-fallback-last")
	now := time.Now().UTC().Truncate(time.Second)
	_, err := integrationDB.ExecContext(ctx, `UPDATE proxies SET fallback_mode = $1, backup_proxy_id = $2, expires_at = $3 WHERE id = $4`,
		service.FallbackModeProxy, middle.ID, now.Add(-time.Minute), original.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `UPDATE proxies SET fallback_mode = $1, backup_proxy_id = $2, expires_at = $3 WHERE id = $4`,
		service.FallbackModeProxy, last.ID, now.Add(time.Hour), middle.ID)
	require.NoError(t, err)
	parent := createPartialCredentialAccount(t, repo, "device")
	admin := newAdminAccountWriteTestService(repo, repo.client)
	parent, err = admin.UpdateAccount(ctx, parent.ID, &service.UpdateAccountInput{ProxyID: &original.ID})
	require.NoError(t, err)
	changed, err := proxyRepo.SweepExpiredProxies(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, changed)

	shadow, err := admin.CreateShadow(ctx, parent.ID, service.ShadowOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := repo.client.Account.Delete().Where(dbaccount.IDEQ(shadow.ID)).Exec(context.Background())
		require.NoError(t, err)
	})
	require.Equal(t, &middle.ID, shadow.ProxyID)
	require.Equal(t, &original.ID, shadow.ProxyFallbackOriginID)
	for _, id := range []int64{parent.ID, shadow.ID} {
		stored, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &middle.ID, stored.ProxyID)
		require.Equal(t, &original.ID, stored.ProxyFallbackOriginID)
	}

	changed, err = proxyRepo.SweepExpiredProxies(ctx, now.Add(2*time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, changed)
	for _, id := range []int64{parent.ID, shadow.ID} {
		stored, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &last.ID, stored.ProxyID)
		require.Equal(t, &original.ID, stored.ProxyFallbackOriginID)
	}

	response := revertShadowFixtureThroughHandler(t, admin, parent.ID)

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	for _, id := range []int64{parent.ID, shadow.ID} {
		stored, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, &original.ID, stored.ProxyID)
		require.Nil(t, stored.ProxyFallbackOriginID)
	}
}
