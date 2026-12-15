package service

import "strings"

func isOpenAIRequestRejectionCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_prompt", "misalignment_policy_violation", "content_policy_violation",
		"cyber_policy", "bio_policy", "inference_hook_denied",
		"invalid_access_program", "unsupported_access_program", "budget_reached", "access_program_not_enabled":
		return true
	default:
		return false
	}
}
