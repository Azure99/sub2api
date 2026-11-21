//go:build unit

package middleware

import (
	"context"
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

type codexMinimumUpdateRepo struct {
	fakeSettingRepo
	mu             sync.Mutex
	blocked        atomic.Bool
	minimumRead    chan struct{}
	releaseOldLoad chan struct{}
}

func (r *codexMinimumUpdateRepo) GetValue(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	value, found := r.values[key]
	r.mu.Unlock()
	if key == service.SettingKeyMinCodexVersion && r.blocked.CompareAndSwap(false, true) {
		close(r.minimumRead)
		<-r.releaseOldLoad
	}
	if !found {
		return "", service.ErrSettingNotFound
	}
	return value, nil
}

func (r *codexMinimumUpdateRepo) SetMultiple(_ context.Context, values map[string]string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, value := range values {
		r.values[key] = value
	}
	return nil
}

func TestCodexMinimumSuccessfulUpdatePreventsStaleCachePublication(t *testing.T) {
	for _, publishNewBeforeOld := range []bool{false, true} {
		name := "old load returns before a new load"
		if publishNewBeforeOld {
			name = "new load publishes before old load"
		}
		t.Run(name, func(t *testing.T) {
			repo := &codexMinimumUpdateRepo{
				fakeSettingRepo: fakeSettingRepo{values: map[string]string{
					service.SettingKeyMinCodexVersion: "0.169.0",
				}},
				minimumRead: make(chan struct{}), releaseOldLoad: make(chan struct{}),
			}
			settings := service.NewSettingService(repo, &config.Config{})
			firstMinimum := make(chan string, 1)
			go func() { firstMinimum <- settings.GetCodexMinimumVersion(context.Background()) }()
			<-repo.minimumRead
			require.NoError(t, settings.UpdateSettings(context.Background(), &service.SystemSettings{MinCodexVersion: "0.170.0"}))
			stored, err := repo.GetValue(context.Background(), service.SettingKeyMinCodexVersion)
			require.NoError(t, err)
			require.Equal(t, "0.170.0", stored, "the successful settings write must already be durable")
			if publishNewBeforeOld {
				require.Equal(t, "0.170.0", settings.GetCodexMinimumVersion(context.Background()), "a load started after UpdateSettings returns must use the new value")
			}
			close(repo.releaseOldLoad)
			require.Equal(t, "0.169.0", <-firstMinimum, "the request that read before the update may retain its snapshot")

			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(ContextKeyAPIKey), &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI}})
			})
			router.Use(CodexMinimumVersion(settings))
			router.POST("/v1/responses", func(c *gin.Context) { c.Status(http.StatusOK) })
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			request.Header.Set("User-Agent", "codex_cli_rs/0.169.0")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusBadRequest, response.Code, "a later request must honor the successfully raised minimum")

		})
	}
}
