//go:build unit

package service

import "time"

func openAITokenSourceAccount() *Account {
	return &Account{
		ID:       931,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra: map[string]any{
			codexFingerprintModeExtraKey: "device",
		},
		Credentials: map[string]any{
			"access_token":       "owner-access-token",
			"refresh_token":      "owner-refresh-token",
			"chatgpt_account_id": "workspace",
			"chatgpt_user_id":    "user",
			"expires_at":         time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
}
