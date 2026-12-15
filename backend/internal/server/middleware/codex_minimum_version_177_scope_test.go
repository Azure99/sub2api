//go:build unit

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexMinimum177UserAgentBoundaryStopsLaterHandlers(t *testing.T) {
	const officialOriginator = "codex_cli_rs"
	const minimumVersion = "0.177.4"
	const unrelatedVersionHeader = "9.0.0"
	scenarios := []struct {
		name       string
		userAgent  string
		originator string
		version    string
		wantStatus int
	}{
		{
			name:       "recognized originator has no user agent version",
			originator: officialOriginator,
			version:    unrelatedVersionHeader,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "recognized user agent has an empty version",
			userAgent:  "codex_cli_rs/",
			originator: officialOriginator,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "malformed user agent version ignores independent Version header",
			userAgent:  "codex_cli_rs/not-a-version",
			version:    unrelatedVersionHeader,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "truncated user agent version ignores independent Version header",
			userAgent:  "codex_cli_rs/0.177",
			version:    unrelatedVersionHeader,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "older user agent version ignores independent Version header",
			userAgent:  "codex_cli_rs/0.177.0",
			version:    unrelatedVersionHeader,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "minimum prerelease precedes minimum stable",
			userAgent:  "codex_cli_rs/0.177.4-alpha.1",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "minimum stable reaches later handlers",
			userAgent:  "codex_cli_rs/0.177.4",
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "higher prerelease reaches later handlers",
			userAgent:  "codex_cli_rs/0.178.0-alpha.1",
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "ordinary nonofficial client remains outside this gate",
			userAgent:  "curl/8.7.1",
			wantStatus: http.StatusNoContent,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			settings := service.NewSettingService(&codexMinimumSettingsRepository{
				fakeSettingRepo: fakeSettingRepo{
					values: map[string]string{service.SettingKeyMinCodexVersion: minimumVersion},
				},
			}, &config.Config{})
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(ContextKeyAPIKey), &service.APIKey{
					Group: &service.Group{Platform: service.PlatformOpenAI},
				})
			})
			router.Use(CodexMinimumVersion(settings))
			laterMiddlewareCalls := 0
			router.Use(func(c *gin.Context) {
				laterMiddlewareCalls++
				c.Next()
			})
			businessHandlerCalls := 0
			router.POST("/v1/responses", func(c *gin.Context) {
				businessHandlerCalls++
				c.Status(http.StatusNoContent)
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			request.Header.Set("User-Agent", scenario.userAgent)
			request.Header.Set("Originator", scenario.originator)
			request.Header.Set("Version", scenario.version)
			response := httptest.NewRecorder()

			router.ServeHTTP(response, request)

			require.Equal(t, scenario.wantStatus, response.Code, response.Body.String())
			if scenario.wantStatus == http.StatusBadRequest {
				require.Zero(t, laterMiddlewareCalls)
				require.Zero(t, businessHandlerCalls)
				require.Contains(t, response.Body.String(), minimumVersion)
				return
			}
			require.Equal(t, 1, laterMiddlewareCalls)
			require.Equal(t, 1, businessHandlerCalls)
		})
	}
}
