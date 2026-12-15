package service

import (
	"context"
	"time"
)

func (s *RateLimitService) setOpenAIResultModelRateLimit(ctx context.Context, source *OpenAIResultSource, account *Account, model string, resetAt time.Time, reason string) error {
	if source == nil {
		return s.accountRepo.SetModelRateLimit(ctx, account.ID, model, resetAt, reason)
	}
	_, err := mustOpenAIResultRepository(s.accountRepo).SetOpenAIResultModelRateLimit(ctx, source, model, resetAt, reason)
	return err
}
