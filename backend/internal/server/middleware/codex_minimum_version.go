package middleware

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"golang.org/x/mod/semver"
)

// CodexMinimumVersion is independent of each account's optional client-family gate.
func CodexMinimumVersion(settings *service.SettingService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if settings == nil {
			return
		}
		key, ok := GetAPIKeyFromContext(c)
		if !ok || key.Group == nil {
			return
		}
		switch key.Group.Platform {
		case service.PlatformOpenAI, service.PlatformComposite:
		default:
			return
		}

		userAgent := c.GetHeader("User-Agent")
		officialUserAgent := openai.IsCodexOfficialClientRequestStrict(userAgent)
		officialOriginator := openai.IsCodexOfficialClientOriginator(c.GetHeader("Originator"))
		if !officialUserAgent && !officialOriginator {
			return
		}
		minimum := settings.GetCodexMinimumVersion(c.Request.Context())
		if minimum == "" {
			return
		}
		version := openai.CodexUserAgentVersion(userAgent)
		core, _, _ := strings.Cut(version, "-")
		core, _, _ = strings.Cut(core, "+")
		valid := strings.Count(core, ".") == 2 && semver.IsValid("v"+version)
		comparison := service.CompareVersions(core, minimum)
		prereleaseAtMinimum := comparison == 0 && semver.Prerelease("v"+version) != ""
		if valid && comparison >= 0 && !prereleaseAtMinimum {
			return
		}
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": gin.H{
				"type":    "invalid_request_error",
				"message": fmt.Sprintf("Codex version %q does not meet minimum required version %s", version, minimum),
			},
		})
	}
}
