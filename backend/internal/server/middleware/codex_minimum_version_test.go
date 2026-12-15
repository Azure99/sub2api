//go:build unit

package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codexMinimumSettingsRepository struct {
	fakeSettingRepo
	minimumError error
}

func (repository *codexMinimumSettingsRepository) GetValue(ctx context.Context, key string) (string, error) {
	if key == service.SettingKeyMinCodexVersion && repository.minimumError != nil {
		return "", repository.minimumError
	}
	return repository.fakeSettingRepo.GetValue(ctx, key)
}

func codexMinimumRouter(settings *service.SettingService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(ContextKeyAPIKey), &service.APIKey{
			Group: &service.Group{Platform: service.PlatformOpenAI},
		})
	})
	router.Use(CodexMinimumVersion(settings))
	router.POST("/v1/responses", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	return router
}

func requestCodexMinimumVersion(router *gin.Engine, version string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "codex_cli_rs/"+version)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestCodexMinimumReadFailureAndRecovery(t *testing.T) {
	for _, minimum := range []string{"", "0.176.0", "0.177.4", "0.178.0"} {
		t.Run("configured "+minimum, func(t *testing.T) {
			repository := &codexMinimumSettingsRepository{
				fakeSettingRepo: fakeSettingRepo{
					values: map[string]string{service.SettingKeyMinCodexVersion: minimum},
				},
				minimumError: errors.New("synthetic settings database failure"),
			}
			router := codexMinimumRouter(service.NewSettingService(repository, &config.Config{}))
			require.Equal(t, http.StatusBadRequest, requestCodexMinimumVersion(router, "0.177.0").Code)
			require.Equal(t, http.StatusBadRequest, requestCodexMinimumVersion(router, "0.177.4-alpha.1").Code)
			require.Equal(t, http.StatusOK, requestCodexMinimumVersion(router, "0.177.4").Code)
			require.Equal(t, http.StatusOK, requestCodexMinimumVersion(router, "0.178.0").Code)
			repository.minimumError = nil
			for _, version := range []string{"0.176.0", "0.177.4", "0.178.0"} {
				status := http.StatusOK
				if minimum != "" && service.CompareVersions(version, minimum) < 0 {
					status = http.StatusBadRequest
				}
				require.Equal(t, status, requestCodexMinimumVersion(router, version).Code)
			}
		})
	}
}

func TestCodexMinimumSuccessfulEmptyAndMissingDisableTheGate(t *testing.T) {
	for _, values := range []map[string]string{
		{},
		{service.SettingKeyMinCodexVersion: ""},
	} {
		settings := service.NewSettingService(&codexMinimumSettingsRepository{
			fakeSettingRepo: fakeSettingRepo{values: values},
		}, &config.Config{})
		router := codexMinimumRouter(settings)
		require.Equal(t, http.StatusOK, requestCodexMinimumVersion(router, "0.100.0").Code)
	}
}

type codexMinimumConcurrentUpdateRepository struct {
	fakeSettingRepo
	mu             sync.Mutex
	blocked        atomic.Bool
	minimumRead    chan struct{}
	releaseOldLoad chan struct{}
}

func (repository *codexMinimumConcurrentUpdateRepository) GetValue(_ context.Context, key string) (string, error) {
	repository.mu.Lock()
	value, found := repository.values[key]
	repository.mu.Unlock()
	if key == service.SettingKeyMinCodexVersion && repository.blocked.CompareAndSwap(false, true) {
		close(repository.minimumRead)
		<-repository.releaseOldLoad
	}
	if !found {
		return "", service.ErrSettingNotFound
	}
	return value, nil
}

func (repository *codexMinimumConcurrentUpdateRepository) SetMultiple(_ context.Context, values map[string]string) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	for key, value := range values {
		repository.values[key] = value
	}
	return nil
}

func TestCodexMinimumUpdateRejectsStaleCachePublication(t *testing.T) {
	for _, order := range []string{"old loader completes first", "new loader publishes first"} {
		t.Run(order, func(t *testing.T) {
			repository := &codexMinimumConcurrentUpdateRepository{
				fakeSettingRepo: fakeSettingRepo{
					values: map[string]string{service.SettingKeyMinCodexVersion: "0.176.0"},
				},
				minimumRead:    make(chan struct{}),
				releaseOldLoad: make(chan struct{}),
			}
			settings := service.NewSettingService(repository, &config.Config{})
			oldMinimum := make(chan string, 1)
			go func() {
				oldMinimum <- settings.GetCodexMinimumVersion(context.Background())
			}()
			<-repository.minimumRead
			require.NoError(t, settings.UpdateSettings(context.Background(), &service.SystemSettings{
				MinCodexVersion: "0.177.4",
			}))
			if order == "new loader publishes first" {
				require.Equal(t, "0.177.4", settings.GetCodexMinimumVersion(context.Background()))
			}
			close(repository.releaseOldLoad)
			require.Equal(t, "0.176.0", <-oldMinimum)
			require.Equal(t, http.StatusBadRequest, requestCodexMinimumVersion(codexMinimumRouter(settings), "0.176.0").Code)
		})
	}
}
