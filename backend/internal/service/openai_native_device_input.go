package service

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
)

// PreserveOpenAINativeDeviceInput scopes native Responses additions to the
// actual selected OAuth account, independently of ForceCodexCLI.
func PreserveOpenAINativeDeviceInput(c *gin.Context, account *Account) bool {
	if !isOpenAINativeDeviceClient(c, account) || account.IsOpenAIPassthroughEnabled() {
		return false
	}
	switch strings.TrimRight(c.Request.URL.Path, "/") {
	case "/v1/responses", "/openai/v1/responses", "/responses", "/backend-api/codex/responses":
		return true
	default:
		return false
	}
}

func isOpenAINativeDeviceClient(c *gin.Context, account *Account) bool {
	return c != nil && account != nil && account.IsOpenAIOAuth() &&
		account.GetCodexFingerprintMode() == codexFingerprintDevice &&
		openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator"))
}
