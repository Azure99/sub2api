package service

import "time"

func quotaSourceTestAccount() *Account {
	return &Account{
		ID:       701,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"access_token":       "synthetic-quota-source-at",
			"refresh_token":      "synthetic-quota-source-rt",
			"chatgpt_account_id": "synthetic-quota-workspace",
			"chatgpt_user_id":    "synthetic-quota-owner",
			"expires_at":         time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
		Extra: map[string]any{
			"codex_fingerprint_mode": "device",
		},
	}
}
