package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 专用 recorder 接手 cyber mark 后，中间件才跳过自身落库。
func TestOpsErrorLoggerMiddlewareSkipsCyber(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	require.False(t, shouldSkipOpsErrorLogForCyber(c))
	service.MarkOpsCyberPolicy(c, service.CyberPolicyMark{Code: "cyber_policy", Message: "blocked", UpstreamStatus: http.StatusOK})

	require.NotNil(t, service.GetOpsCyberPolicy(c), "前置：mark 已设置")
	require.False(t, shouldSkipOpsErrorLogForCyber(c), "mark 本身不代表专用 recorder 已接手")

	handler := &OpenAIGatewayHandler{}
	handler.recordCyberPolicyIfMarked(c, nil, nil, nil, "gpt-5", errors.New("upstream forwarding failed"), nil, nil, service.ChannelUsageFields{}, "")
	require.True(t, shouldSkipOpsErrorLogForCyber(c), "专用 recorder 已接手，应跳过通用落库")
}
