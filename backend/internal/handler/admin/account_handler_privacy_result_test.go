//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type privacyResultAdminService struct {
	service.AdminService
	account          *service.Account
	forceResult      string
	reloadError      error
	accountReads     int
	openAIForceCalls int
	antigravityCalls int
}

func (admin *privacyResultAdminService) GetAccount(context.Context, int64) (*service.Account, error) {
	admin.accountReads++
	if admin.accountReads > 1 && admin.reloadError != nil {
		return nil, admin.reloadError
	}
	return admin.account, nil
}

func (admin *privacyResultAdminService) ForceOpenAIPrivacy(context.Context, *service.Account) string {
	admin.openAIForceCalls++
	return admin.forceResult
}

func (admin *privacyResultAdminService) ForceAntigravityPrivacy(context.Context, *service.Account) string {
	admin.antigravityCalls++
	return admin.forceResult
}

func TestSetPrivacyReportsCurrentOpenAIFailure(t *testing.T) {
	tests := []struct {
		Name            string
		Platform        string
		ForceResult     string
		StoredMode      string
		ReloadError     error
		ExpectedStatus  int
		ExpectedMessage string
		ExpectedMode    string
		ExpectedReads   int
	}{
		{
			Name:            "failed operation must not return old successful marker",
			Platform:        service.PlatformOpenAI,
			ForceResult:     service.PrivacyModeFailed,
			StoredMode:      service.PrivacyModeTrainingOff,
			ExpectedStatus:  http.StatusInternalServerError,
			ExpectedMessage: "Failed to set privacy",
			ExpectedReads:   1,
		},
		{
			Name:           "normal force success",
			Platform:       service.PlatformOpenAI,
			ForceResult:    service.PrivacyModeTrainingOff,
			StoredMode:     service.PrivacyModeTrainingOff,
			ExpectedStatus: http.StatusOK,
			ExpectedMode:   service.PrivacyModeTrainingOff,
			ExpectedReads:  2,
		},
		{
			Name:           "Cloudflare feedback keeps its existing marker",
			Platform:       service.PlatformOpenAI,
			ForceResult:    service.PrivacyModeCFBlocked,
			StoredMode:     service.PrivacyModeCFBlocked,
			ExpectedStatus: http.StatusOK,
			ExpectedMode:   service.PrivacyModeCFBlocked,
			ExpectedReads:  2,
		},
		{
			Name:            "missing token keeps bad request",
			Platform:        service.PlatformOpenAI,
			StoredMode:      service.PrivacyModeTrainingOff,
			ExpectedStatus:  http.StatusBadRequest,
			ExpectedMessage: "Cannot set privacy: missing access_token",
			ExpectedReads:   1,
		},
		{
			Name:           "Antigravity failure keeps its existing response",
			Platform:       service.PlatformAntigravity,
			ForceResult:    service.AntigravityPrivacyFailed,
			StoredMode:     service.AntigravityPrivacyFailed,
			ExpectedStatus: http.StatusOK,
			ExpectedMode:   service.AntigravityPrivacyFailed,
			ExpectedReads:  2,
		},
		{
			Name:           "successful Force keeps in-memory fallback on reload error",
			Platform:       service.PlatformOpenAI,
			ForceResult:    service.PrivacyModeTrainingOff,
			StoredMode:     service.PrivacyModeCFBlocked,
			ReloadError:    errors.New("synthetic account reload unavailable"),
			ExpectedStatus: http.StatusOK,
			ExpectedMode:   service.PrivacyModeTrainingOff,
			ExpectedReads:  2,
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			admin := &privacyResultAdminService{
				account: &service.Account{
					ID:       701,
					Platform: test.Platform,
					Type:     service.AccountTypeOAuth,
					Extra: map[string]any{
						"privacy_mode": test.StoredMode,
					},
				},
				forceResult: test.ForceResult,
				reloadError: test.ReloadError,
			}
			handler := &AccountHandler{adminService: admin}
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.POST("/accounts/:id/set-privacy", handler.SetPrivacy)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/accounts/701/set-privacy", nil))
			require.Equal(t, test.ExpectedStatus, recorder.Code)
			var body struct {
				Message string `json:"message"`
				Data    *struct {
					Extra map[string]any `json:"extra"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			require.Equal(t, test.ExpectedReads, admin.accountReads)
			if test.ExpectedMessage != "" {
				require.Equal(t, test.ExpectedMessage, body.Message)
				require.Nil(t, body.Data)
			} else {
				require.NotNil(t, body.Data)
				require.Equal(t, test.ExpectedMode, body.Data.Extra["privacy_mode"])
			}
			if test.Platform == service.PlatformOpenAI {
				require.Equal(t, 1, admin.openAIForceCalls)
				require.Zero(t, admin.antigravityCalls)
			} else {
				require.Zero(t, admin.openAIForceCalls)
				require.Equal(t, 1, admin.antigravityCalls)
			}
		})
	}
}
