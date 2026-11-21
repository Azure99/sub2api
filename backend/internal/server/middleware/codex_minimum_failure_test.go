//go:build unit

package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type minimumVersionSettingsRepo struct {
	fakeSettingRepo
	failedKey    string
	minimumReads int
}

func (r *minimumVersionSettingsRepo) GetValue(ctx context.Context, key string) (string, error) {
	if key == service.SettingKeyMinCodexVersion {
		r.minimumReads++
	}
	if key == r.failedKey {
		return "", errors.New("synthetic settings database failure")
	}
	return r.fakeSettingRepo.GetValue(ctx, key)
}

func minimumVersionRouter(repo *minimumVersionSettingsRepo) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ContextKeyAPIKey), &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI}})
	})
	router.Use(CodexMinimumVersion(service.NewSettingService(repo, &config.Config{})))
	router.POST("/v1/responses", func(c *gin.Context) { c.Status(http.StatusOK) })
	return router
}

func requestMinimumVersion(router *gin.Engine, version string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "codex_cli_rs/"+version)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestCodexMinimumReadFailureAndImmediateRecovery(t *testing.T) {
	for _, minimum := range []string{"", "0.169.0", "0.170.0", "0.171.0"} {
		t.Run("configured "+minimum, func(t *testing.T) {
			repo := &minimumVersionSettingsRepo{fakeSettingRepo: fakeSettingRepo{values: map[string]string{
				service.SettingKeyMinCodexVersion: minimum,
			}}, failedKey: service.SettingKeyMinCodexVersion}
			router := minimumVersionRouter(repo)
			for i, version := range []string{"0.169.0", "0.170.0", "0.171.0"} {
				response := requestMinimumVersion(router, version)
				require.Equal(t, []int{http.StatusBadRequest, http.StatusOK, http.StatusOK}[i], response.Code)
				require.NotContains(t, response.Body.String(), "synthetic settings database failure")

			}
			require.Equal(t, 3, repo.minimumReads)
			repo.failedKey = ""
			for _, version := range []string{"0.169.0", "0.170.0", "0.171.0"} {
				want := http.StatusOK
				if minimum != "" && service.CompareVersions(version, minimum) < 0 {
					want = http.StatusBadRequest
				}
				require.Equal(t, want, requestMinimumVersion(router, version).Code, "the first recovered read must honor the configured minimum")
			}
			require.Equal(t, 4, repo.minimumReads, "failed policy is not cached; recovered policy uses the existing success cache")
		})
	}
}

func TestCodexMinimumReadFailureKeepsValidSuccessCache(t *testing.T) {
	repo := &minimumVersionSettingsRepo{fakeSettingRepo: fakeSettingRepo{values: map[string]string{
		service.SettingKeyMinCodexVersion: "0.171.0",
	}}}
	router := minimumVersionRouter(repo)
	require.Equal(t, http.StatusBadRequest, requestMinimumVersion(router, "0.170.0").Code)
	repo.failedKey = service.SettingKeyMinCodexVersion
	require.Equal(t, http.StatusBadRequest, requestMinimumVersion(router, "0.170.0").Code)
	require.Equal(t, http.StatusOK, requestMinimumVersion(router, "0.171.0").Code)
	require.Equal(t, 1, repo.minimumReads)
}

func TestCodexMinimumEmptyMissingAndOtherSettingFailures(t *testing.T) {
	for _, test := range []struct {
		name      string
		values    map[string]string
		failedKey string
	}{
		{name: "explicit empty", values: map[string]string{service.SettingKeyMinCodexVersion: ""}},
		{name: "missing", values: map[string]string{}},
		{name: "maximum", failedKey: service.SettingKeyMaxCodexVersion},
		{name: "app server", failedKey: service.SettingKeyCodexCLIOnlyAllowAppServerClients},
		{name: "fingerprint", failedKey: service.SettingKeyCodexCLIOnlyEngineFingerprintSignals},
		{name: "whitelist", failedKey: service.SettingKeyCodexCLIOnlyWhitelist},
		{name: "blacklist", failedKey: service.SettingKeyCodexCLIOnlyBlacklist},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.values == nil {
				test.values = map[string]string{service.SettingKeyMinCodexVersion: "0.170.0"}
			}
			repo := &minimumVersionSettingsRepo{fakeSettingRepo: fakeSettingRepo{values: test.values}, failedKey: test.failedKey}
			router := minimumVersionRouter(repo)
			wantLow := http.StatusOK
			if test.values[service.SettingKeyMinCodexVersion] != "" {
				wantLow = http.StatusBadRequest
			}
			require.Equal(t, wantLow, requestMinimumVersion(router, "0.169.0").Code)
			require.Equal(t, http.StatusOK, requestMinimumVersion(router, "0.170.0").Code)
			require.Equal(t, 1, repo.minimumReads)
		})
	}
}

func TestCodexPolicyRetainsOtherFieldsWhenMinimumReadFails(t *testing.T) {
	repo := &minimumVersionSettingsRepo{fakeSettingRepo: fakeSettingRepo{values: map[string]string{
		service.SettingKeyMaxCodexVersion: "0.200.0", service.SettingKeyCodexCLIOnlyAllowAppServerClients: "true",
	}}, failedKey: service.SettingKeyMinCodexVersion}
	settings := service.NewSettingService(repo, &config.Config{})
	for i := 0; i < 2; i++ {
		policy := settings.GetCodexRestrictionPolicy(context.Background())
		require.Empty(t, policy.MinCodexVersion)
		require.Equal(t, "0.200.0", policy.MaxCodexVersion)
		require.True(t, policy.AllowAppServerClients)
		require.NotEmpty(t, policy.EngineFingerprintSignals)
	}
	require.Equal(t, 2, repo.minimumReads)
}
