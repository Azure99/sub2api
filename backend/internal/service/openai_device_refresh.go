package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"strings"
)

func confirmedOpenAIRefreshUser(account *Account) string {
	user := strings.TrimSpace(account.GetCredential("chatgpt_user_id"))
	if user == "" {
		if old, err := openai.DecodeIDToken(account.GetCredential("id_token")); err == nil {
			user = strings.TrimSpace(old.GetUserInfo().ChatGPTUserID)
		}
	}
	return user
}
