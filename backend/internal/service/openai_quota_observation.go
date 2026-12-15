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

// FilterOpenAIQuotaObservationUpdates orders quota windows and credit balances
// by their own observation times while allowing unrelated metadata to be saved.
// The repository must compare against the row while holding its write lock.
func FilterOpenAIQuotaObservationUpdates(current, updates map[string]any) map[string]any {
	observedAt, validObservation := codexUsageObservationTime(updates)
	currentAt, validCurrent := codexUsageObservationTime(current)
	discardWindow := validObservation && validCurrent && !observedAt.After(currentAt)
	creditsAt, validCredits := codexCreditsFetchedAt(updates)
	currentCreditsAt, validCurrentCredits := codexCreditsFetchedAt(current)
	// Balance timestamps have second precision. Equal seconds retain the
	// existing overwrite behavior.
	discardCredits := validCredits && validCurrentCredits && creditsAt < currentCreditsAt
	if !discardWindow && !discardCredits {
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
			if discardWindow {
				continue
			}
		case openaiQuotaCreditsKey:
			if discardCredits {
				continue
			}
		}
		filtered[key] = value
	}
	return filtered
}

func codexCreditsFetchedAt(extra map[string]any) (float64, bool) {
	switch snapshot := extra[openaiQuotaCreditsKey].(type) {
	case openAICreditsSnapshot:
		return float64(snapshot.FetchedAt), snapshot.FetchedAt > 0
	case map[string]any:
		fetchedAt, valid := resolveAccountExtraNumber(snapshot, "fetched_at")
		return fetchedAt, valid && fetchedAt > 0
	default:
		return 0, false
	}
}

func codexUsageObservationTime(extra map[string]any) (time.Time, bool) {
	raw, ok := extra["codex_usage_updated_at"].(string)
	if !ok {
		return time.Time{}, false
	}
	observedAt, err := time.Parse(time.RFC3339Nano, raw)
	return observedAt, err == nil
}

func openAIQuotaObservationTime(usage *OpenAIQuotaUsage, fallback time.Time) time.Time {
	if usage == nil {
		return fallback
	}
	if !usage.observedAt.IsZero() {
		return usage.observedAt
	}
	if usage.FetchedAt > 0 {
		return time.Unix(usage.FetchedAt, 0)
	}
	return fallback
}

func openAIQuotaObservationSuperseded(usage *OpenAIQuotaUsage, account *Account) bool {
	currentAt, validCurrent := codexUsageObservationTime(account.Extra)
	observedAt := openAIQuotaObservationTime(usage, time.Time{})
	if !validCurrent || observedAt.IsZero() {
		return false
	}
	if !currentAt.Equal(observedAt) {
		return currentAt.After(observedAt)
	}
	// Equal timestamps retain the committed window. A conflicting query must
	// not consume a reset credit using the window that the write rejected.
	updates := buildOpenAIAutoResetUsageUpdates(usage, observedAt)
	for key, value := range updates {
		if key == "codex_usage_updated_at" {
			continue
		}
		if expected, isTimestamp := value.(string); isTimestamp {
			current, isString := account.Extra[key].(string)
			if !isString {
				return true
			}
			expectedReset, expectedErr := time.Parse(time.RFC3339Nano, expected)
			currentReset, currentErr := time.Parse(time.RFC3339Nano, current)
			if expectedErr != nil || currentErr != nil || !expectedReset.Equal(currentReset) {
				return true
			}
			continue
		}
		expected, validExpected := resolveAccountExtraNumber(updates, key)
		current, validValue := resolveAccountExtraNumber(account.Extra, key)
		if !validExpected || !validValue || expected != current {
			return true
		}
	}
	return false
}
