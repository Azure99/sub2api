package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func (upstream *codexModelsPinnedHTTPUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return upstream.Do(request, proxyURL, accountID, concurrency)
}

func TestStandardPinnedModelRoutesCheckActualParentAndKeepSchedulerFallback(t *testing.T) {
	for _, path := range []string{"/v1/models", "/v1/models/special-model"} {
		for _, scenario := range []struct {
			name              string
			parentStatus      string
			schedulerFallback bool
			wantAccountID     int64
		}{
			{
				name:         "inactive pinned parent",
				parentStatus: service.StatusError,
			},
			{
				name:          "active pinned parent",
				parentStatus:  service.StatusActive,
				wantAccountID: 2,
			},
			{
				name:              "inactive pinned parent uses scheduler fallback",
				parentStatus:      service.StatusError,
				schedulerFallback: true,
				wantAccountID:     3,
			},
		} {
			t.Run(path+"/"+scenario.name, func(t *testing.T) {
				parentID := int64(1)
				parent := service.Account{
					ID:          parentID,
					Platform:    service.PlatformOpenAI,
					Type:        service.AccountTypeOAuth,
					Status:      scenario.parentStatus,
					Schedulable: true,
					Credentials: map[string]any{
						"access_token":       "models-parent-token",
						"chatgpt_account_id": "models-parent-workspace",
					},
				}
				shadow := service.Account{
					ID:              2,
					Platform:        service.PlatformOpenAI,
					Type:            service.AccountTypeOAuth,
					Status:          service.StatusActive,
					Schedulable:     true,
					Concurrency:     1,
					ParentAccountID: &parentID,
					QuotaDimension:  "spark",
					Extra: map[string]any{
						"codex_fingerprint_mode": "device",
					},
				}
				upstream := &codexModelsPinnedHTTPUpstream{
					bodies: map[int64]string{
						shadow.ID: `{"models":[{"slug":"special-model","display_name":"Parent model"}]}`,
						3:         `{"data":[{"id":"special-model","owned_by":"scheduler"}]}`,
					},
				}
				accounts := []service.Account{parent, shadow}
				if scenario.schedulerFallback {
					const fallbackSchedulable = true
					const fallbackRateLimited = false
					accounts = append(accounts, newPinnedCodexAccount(
						3,
						service.StatusActive,
						fallbackSchedulable,
						fallbackRateLimited,
					))
				}
				codex := newPinnedCodexTestHandler(accounts, upstream, 3)
				handler := &GatewayHandler{
					openAIGatewayService: codex.gatewayService,
					maxAccountSwitches:   3,
				}
				group := &service.Group{
					ID:       73,
					Platform: service.PlatformOpenAI,
					CodexModelsManifestConfig: service.GroupCodexModelsManifestConfig{
						Enabled:             true,
						AccountIDs:          []int64{shadow.ID},
						FallbackToScheduler: scenario.schedulerFallback,
					},
				}
				router := gin.New()
				router.Use(func(requestContext *gin.Context) {
					requestContext.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
						GroupID: &group.ID,
						Group:   group,
					})
				})
				router.GET("/v1/models", handler.Models)
				router.GET("/v1/models/:model", handler.Models)
				recorder := httptest.NewRecorder()

				router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))

				if scenario.wantAccountID == 0 {
					require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
					require.Empty(t, upstream.accountIDs(), "an inactive pinned parent cannot supply either standard route")
					return
				}
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, []int64{scenario.wantAccountID}, upstream.accountIDs())
				require.Contains(t, recorder.Body.String(), `"id":"special-model"`)
				if path == "/v1/models/special-model" {
					require.NotContains(t, recorder.Body.String(), `"data":`)
				} else {
					require.Contains(t, recorder.Body.String(), `"object":"list"`)
				}
			})
		}
	}
}
