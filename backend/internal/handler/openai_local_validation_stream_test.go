package handler

import (
	"context"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalValidationAfterHeartbeatHasOneTerminalFailure(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.170.0")
	c.Request.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "true")
	c.Header("Content-Type", "text/event-stream")
	n, _ := c.Writer.WriteString(": ping\n\n")
	recordGatewayStreamHeartbeat(c, n)
	c.Writer.Flush()
	before := service.OpenAICompactKeepaliveAdjustedWrittenSize(c)
	account := &service.Account{ID: 31, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Extra: map[string]any{"codex_fingerprint_mode": "device"}}
	_, err := (&service.OpenAIGatewayService{}).Forward(context.Background(), c, account, []byte(`{"model":"gpt-6-sol","stream":true,"parallel_tool_calls":"bad","input":[{"type":"compaction_trigger"}]}`))
	if err == nil {
		t.Fatal("expected Lite rejection")
	}
	if !openAIForwardErrorAlreadyCommunicated(c, before, err) {
		(&OpenAIGatewayHandler{}).ensureForwardErrorResponse(c, true)
	}
	body := recorder.Body.String()
	if got := strings.Count(body, "event: response.failed\n"); got != 1 {
		t.Fatalf("wanted one terminal failure, got %d", got)
	}
	if strings.Contains(body, "Upstream request failed") {
		t.Fatal("generic fallback replaced local diagnostic")
	}
}
