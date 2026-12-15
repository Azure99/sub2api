package service

import (
	"context"
	"net/http"
	"time"
)

type openAIResponseHeadersObservedAtKey struct{}

func withOpenAIResponseHeadersObservedAt(ctx context.Context, observedAt time.Time) context.Context {
	return context.WithValue(ctx, openAIResponseHeadersObservedAtKey{}, observedAt)
}

func openAIResponseHeadersObservedAt(ctx context.Context) time.Time {
	if observedAt, ok := ctx.Value(openAIResponseHeadersObservedAtKey{}).(time.Time); ok {
		return observedAt
	}
	return time.Now()
}

func parseCodexRateLimitHeadersForResponse(ctx context.Context, headers http.Header) *OpenAICodexUsageSnapshot {
	return parseCodexRateLimitHeadersAt(headers, openAIResponseHeadersObservedAt(ctx))
}

// FilterOpenAIQuotaObservationUpdates keeps a row's newer quota observation
// while allowing unrelated metadata from the same response to be saved.
// The repository must compare against the row while holding its write lock.
func FilterOpenAIQuotaObservationUpdates(current, updates map[string]any) map[string]any {
	observedAt, validObservation := codexUsageObservationTime(updates)
	currentAt, validCurrent := codexUsageObservationTime(current)
	if !validObservation || !validCurrent || observedAt.After(currentAt) {
		return updates
	}

	filtered := make(map[string]any, len(updates))
	for key, value := range updates {
		switch key {
		case "codex_usage_updated_at",
			"codex_primary_used_percent", "codex_primary_reset_after_seconds", "codex_primary_window_minutes",
			"codex_secondary_used_percent", "codex_secondary_reset_after_seconds", "codex_secondary_window_minutes",
			"codex_primary_over_secondary_percent",
			"codex_5h_used_percent", "codex_5h_reset_after_seconds", "codex_5h_window_minutes", "codex_5h_reset_at",
			"codex_7d_used_percent", "codex_7d_reset_after_seconds", "codex_7d_window_minutes", "codex_7d_reset_at":
			continue
		default:
			filtered[key] = value
		}
	}
	return filtered
}

func codexUsageObservationTime(extra map[string]any) (time.Time, bool) {
	raw, ok := extra["codex_usage_updated_at"].(string)
	if !ok {
		return time.Time{}, false
	}
	observedAt, err := time.Parse(time.RFC3339Nano, raw)
	return observedAt, err == nil
}
