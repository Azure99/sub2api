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

type failedPrivacyAdminService struct {
	*stubAdminService
	account *service.Account
	reads   int
}

func (s *failedPrivacyAdminService) GetAccount(context.Context, int64) (*service.Account, error) {
	s.reads++
	if s.reads > 1 {
		return nil, errors.New("account reload unavailable")
	}
	return s.account, nil
}

func (s *failedPrivacyAdminService) ForceOpenAIPrivacy(context.Context, *service.Account) string {
	return service.PrivacyModeFailed
}

func TestSetPrivacyPreservesFailedResultWhenAccountReloadFails(t *testing.T) {
	admin := &failedPrivacyAdminService{
		stubAdminService: newStubAdminService(),
		account: &service.Account{ID: 931, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
			Extra: map[string]any{"codex_fingerprint_mode": "device"}},
	}
	handler := &AccountHandler{adminService: admin}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/931/set-privacy", nil)
	c.Params = gin.Params{{Key: "id", Value: "931"}}

	handler.SetPrivacy(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	var body struct {
		Data struct {
			Extra map[string]any `json:"extra"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.Equal(t, service.PrivacyModeFailed, body.Data.Extra["privacy_mode"], "the fallback account view must not report privacy completion for an unapplied result")
}
