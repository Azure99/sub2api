package service

import (
	"context"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

type codexModelsNativeResidencyKey struct{}

// WithCodexModelsNativeResidency carries only the native client's received residency values into catalog request preparation.
func WithCodexModelsNativeResidency(ctx context.Context, headers http.Header) context.Context {
	if !openai.IsCodexOfficialClientByHeaders(headers.Get("User-Agent"), headers.Get("originator")) {
		return ctx
	}
	values := headers.Values("x-openai-internal-codex-residency")
	if len(values) == 0 {
		return ctx
	}
	return context.WithValue(ctx, codexModelsNativeResidencyKey{}, append([]string(nil), values...))
}

func codexModelsNativeResidencyValues(ctx context.Context, account *Account) []string {
	if account == nil || !account.IsOpenAIOAuth() {
		return nil
	}
	if account.GetCodexFingerprintMode() != codexFingerprintDevice || account.IsOpenAIPassthroughEnabled() {
		return nil
	}
	values, _ := ctx.Value(codexModelsNativeResidencyKey{}).([]string)
	return values
}
