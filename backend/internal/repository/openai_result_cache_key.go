package repository

import "fmt"

func openAIResultCacheKey(prefix string, accountID int64, scope string) string {
	key := fmt.Sprintf("%s%d", prefix, accountID)
	if scope != "" {
		key += ":source:" + scope
	}
	return key
}
