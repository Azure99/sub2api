//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type blockedCyberSessionCache struct{ service.GatewayCache }

func (*blockedCyberSessionCache) SetCyberSessionBlocked(context.Context, service.CyberSessionBlock, time.Duration) error {
	return nil
}
func (*blockedCyberSessionCache) CyberSessionTranscriptLengths(context.Context, int64, string) ([]int, error) {
	return nil, nil
}
func (*blockedCyberSessionCache) FindCyberSessionBlocked(_ context.Context, keys []string) (string, error) {
	return keys[0], nil
}

func TestResponsesCyberSessionBlockAfterQueueHeartbeatKeepsCodeAndOneTerminal(t *testing.T) {
	settings := service.NewSettingService(&contentModerationHandlerSettingRepo{values: map[string]string{
		service.SettingKeyCyberSessionBlockEnabled: "true", service.SettingKeyCyberSessionBlockTTLSeconds: "60",
	}}, nil)
	gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, &blockedCyberSessionCache{}, &config.Config{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, settings, nil)
	h := &OpenAIGatewayHandler{gatewayService: gateway}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Header("Content-Type", "text/event-stream")
	n, err := c.Writer.WriteString(string(SSEPingFormatComment))
	require.NoError(t, err)
	recordGatewayStreamHeartbeat(c, n)
	c.Writer.Flush()
	body := []byte(`{"model":"gpt-6-sol","stream":true,"prompt_cache_key":"blocked-session","input":[]}`)
	require.True(t, h.rejectIfCyberSessionBlocked(c, &service.APIKey{ID: 7, UserID: 9}, body, "gpt-6-sol", cyberBlockFormatResponses))
	require.True(t, service.IsResponseCommitted(c))
	h.ensureForwardErrorResponse(c, true)
	require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed\n"))
	require.Contains(t, rec.Body.String(), `"code":"session_blocked_by_cyber_policy"`)
	require.Contains(t, rec.Body.String(), cyberSessionBlockedClientMsg)
}
