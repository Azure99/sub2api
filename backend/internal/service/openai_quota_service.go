package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
)

// ErrSparkShadowResetNotSupported is returned when ResetCredit is called on a
// spark shadow account. Shadow accounts do not hold credentials of their own;
// the caller must reset the parent account directly. It is a structured
// infraerrors value so the handler maps it to 409 Conflict (not a bare 500);
// errors.Is still matches it by identity since ResetCredit returns this var.
var ErrSparkShadowResetNotSupported = infraerrors.New(http.StatusConflict, "SPARK_SHADOW_RESET_NOT_SUPPORTED", "spark shadow account does not support credit reset; reset the parent account")

// Endpoints used by the OpenAI/ChatGPT/Codex quota query and reset feature.
const (
	chatGPTUsageURL             = "https://chatgpt.com/backend-api/wham/usage"
	chatGPTRateLimitCreditsURL  = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	chatGPTRateLimitResetURL    = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
	openaiQuotaUpstreamTimeout  = 20 * time.Second
	openaiQuotaCodexBeta        = "codex-1"
	openaiQuotaCodexOriginator  = "Codex Desktop"
	openaiQuotaCodexLanguageTag = "zh-CN"
	openaiQuotaSecFetchSite     = "none"
	openaiQuotaSecFetchMode     = "no-cors"
	openaiQuotaSecFetchDest     = "empty"
	openaiQuotaResetCreditsKey  = "codex_reset_credit_snapshot"
	openaiQuotaCreditsKey       = "codex_credits_snapshot"
)

// OpenAIRateLimitWindow describes a single rate-limit window returned by
// /wham/usage. The upstream returns an explicit `null` window when the slot
// is unused, so consumers should treat a nil pointer as "no data".
type OpenAIRateLimitWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

// OpenAIRateLimit is a rate-limit envelope (primary + optional secondary window).
type OpenAIRateLimit struct {
	Allowed         bool                   `json:"allowed"`
	LimitReached    bool                   `json:"limit_reached"`
	PrimaryWindow   *OpenAIRateLimitWindow `json:"primary_window,omitempty"`
	SecondaryWindow *OpenAIRateLimitWindow `json:"secondary_window,omitempty"`
}

// OpenAIAdditionalRateLimit describes a per-feature rate limit (e.g. Codex Spark).
type OpenAIAdditionalRateLimit struct {
	LimitName      string           `json:"limit_name"`
	MeteredFeature string           `json:"metered_feature"`
	RateLimit      *OpenAIRateLimit `json:"rate_limit,omitempty"`
}

// OpenAIRateLimitResetCreditDetail is the sanitized metadata surfaced for one
// available reset credit. Do not add upstream ids or tokens here.
type OpenAIRateLimitResetCreditDetail struct {
	ExpiresAt string `json:"expires_at,omitempty"`
}

// OpenAIRateLimitResetCredits captures the "available_count" surfaced for the
// rate_limit_reset_credit grant type, which the reset action consumes.
type OpenAIRateLimitResetCredits struct {
	AvailableCount int                                `json:"available_count"`
	Credits        []OpenAIRateLimitResetCreditDetail `json:"credits,omitempty"`
	resultSource   *OpenAIResultSource
}

// OpenAICredits is the spendable Codex credit balance from /wham/usage.
// It is separate from reset credits. Upstream represents the balance as a
// nullable decimal string; keep that representation to preserve precision.
// Source: Codex 41ece455b7fa, codex-backend-openapi-models/src/models/credit_status_details.rs.
type OpenAICredits struct {
	HasCredits bool    `json:"has_credits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance"`
}

type openAICreditsSnapshot struct {
	Credits   *OpenAICredits `json:"credits"`
	FetchedAt int64          `json:"fetched_at"`
}

// OpenAIQuotaUsage is the typed projection of /wham/usage we expose to the UI.
// Fields not relevant to the quota card are intentionally omitted to keep the
// surface narrow; full upstream payload preservation is unnecessary.
type OpenAIQuotaUsage struct {
	UserID                string                       `json:"user_id,omitempty"`
	AccountID             string                       `json:"account_id,omitempty"`
	Email                 string                       `json:"email,omitempty"`
	PlanType              string                       `json:"plan_type,omitempty"`
	RateLimit             *OpenAIRateLimit             `json:"rate_limit,omitempty"`
	AdditionalRateLimits  []OpenAIAdditionalRateLimit  `json:"additional_rate_limits,omitempty"`
	RateLimitResetCredits *OpenAIRateLimitResetCredits `json:"rate_limit_reset_credits,omitempty"`
	Credits               *OpenAICredits               `json:"credits,omitempty"`
	FetchedAt             int64                        `json:"fetched_at"`
	observedAt            time.Time
	autoResetCandidates   []openAIAutoResetCreditCandidate
	resultSource          *OpenAIResultSource
}

// OpenAIQuotaResetCredit captures the redeemed credit metadata returned by the
// reset endpoint.
type OpenAIQuotaResetCredit struct {
	ID              string `json:"id,omitempty"`
	ResetType       string `json:"reset_type,omitempty"`
	Status          string `json:"status,omitempty"`
	GrantedAt       string `json:"granted_at,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	RedeemStartedAt string `json:"redeem_started_at,omitempty"`
	RedeemedAt      string `json:"redeemed_at,omitempty"`
}

// OpenAIQuotaResetResult is the typed projection of /wham/rate-limit-reset-credits/consume.
// The inner Credit also carries `redeemed_at` (RFC3339 string); we deliberately do
// NOT add a top-level redeemed_at to avoid ambiguity with the nested field.
type OpenAIQuotaResetResult struct {
	Code         string                  `json:"code"`
	Credit       *OpenAIQuotaResetCredit `json:"credit,omitempty"`
	WindowsReset int                     `json:"windows_reset"`
	resultSource *OpenAIResultSource
}

// OpenAIQuotaService queries and consumes ChatGPT/Codex rate-limit reset credits
// for OpenAI OAuth accounts. It reuses the privacy client factory so all calls
// flow through the impersonated HTTP client (Cloudflare-friendly TLS fingerprint).
type OpenAIQuotaService struct {
	accountRepo          AccountRepository
	proxyRepo            ProxyRepository
	tokenProvider        *OpenAITokenProvider
	privacyClientFactory PrivacyClientFactory
	referralClient       OpenAIReferralClient
	agentIdentityTaskMu  sync.Mutex
	agentIdentityWS      agentIdentityWSConnectionInvalidator
}

// NewOpenAIQuotaService constructs a quota service. token provider is required —
// it ensures we always invoke upstream with a valid (refreshed-if-needed)
// access_token, sharing the same refresh/locking machinery used by the gateway.
func NewOpenAIQuotaService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	tokenProvider *OpenAITokenProvider,
	privacyClientFactory PrivacyClientFactory,
	referralClient OpenAIReferralClient,
) *OpenAIQuotaService {
	return &OpenAIQuotaService{
		accountRepo:          accountRepo,
		proxyRepo:            proxyRepo,
		tokenProvider:        tokenProvider,
		privacyClientFactory: privacyClientFactory,
		referralClient:       referralClient,
	}
}

// QueryUsage fetches the latest rate-limit/usage snapshot for the given OpenAI
// OAuth account. Returns infraerrors so the handler layer can map them to
// stable error codes / HTTP statuses.
func (s *OpenAIQuotaService) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsage(ctx, accountID, "")
}

// QueryUsageForAutoReset keeps post-consumption queries on the consumed AT.
func (s *OpenAIQuotaService) QueryUsageForAutoReset(ctx context.Context, accountID int64, expectedScope string) (*OpenAIQuotaUsage, error) {
	if expectedScope == "" {
		return nil, openAIAutoResetSourceUnavailable()
	}
	return s.queryUsage(ctx, accountID, expectedScope)
}

func (s *OpenAIQuotaService) queryUsage(ctx context.Context, accountID int64, expectedScope string) (*OpenAIQuotaUsage, error) {
	ctx = WithOpenAIHTTPAccount(ctx, accountID)
	prepared, err := s.loadOpenAIQuotaCallWithToken(ctx, accountID, expectedScope)
	if err != nil {
		return nil, err
	}

	failure := &OpenAIQuotaUsage{resultSource: prepared.Source}
	var payload OpenAIQuotaUsage
	client, err := s.privacyClientFactory(prepared.ProxyURL)
	if err != nil {
		return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	agentIdentity := OpenAIStrictResultSource(prepared.Source) == nil && s.isAgentIdentityAccount(ctx, accountID)
	var mainResultSource *OpenAIResultSource

	for recovered := false; ; {
		quotaHeaders, expectedTaskID, actualSource, headerErr := s.buildCodexQuotaHeaders(callCtx, accountID, prepared.AccessToken, prepared.WorkspaceID, prepared.FedRAMP, openAIQuotaHeaderOptions{
			Source:        prepared.Source,
			ReadOnly:      true,
			ExpectedScope: expectedScope,
		})
		mainResultSource = actualSource
		failure.resultSource = actualSource
		if headerErr != nil {
			return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)
		}
		resp, err := client.R().
			SetContext(callCtx).
			SetHeaders(quotaHeaders).
			SetSuccessResult(&payload).
			Get(chatGPTUsageURL)
		if err != nil {
			return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_REQUEST_FAILED", "upstream request failed: %v", err)
		}
		if !resp.IsSuccessState() {
			if agentIdentity && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, []byte(resp.String())) {
				recovered = true
				if err := s.recoverAgentIdentityTask(ctx, accountID, expectedTaskID); err != nil {
					return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
				}
				continue
			}
			status := resp.StatusCode
			if isOpenAIAutoResetContext(ctx) {
				slog.Warn("openai_quota_query_failed", "account_id", accountID, "status", status, "source", "auto_reset")
				return failure, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_UPSTREAM_ERROR", "upstream returned %d", status)
			}
			body := truncate(s.redactQuotaErrorBody(ctx, accountID, resp.String()), 240)
			slog.Warn("openai_quota_query_failed", "account_id", accountID, "status", status, "body", body)
			return failure, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_UPSTREAM_ERROR", "upstream returned %d: %s", status, body)
		}
		break
	}

	payload.observedAt = time.Now()
	payload.FetchedAt = payload.observedAt.Unix()
	details, detailSource, detailErr := s.queryResetCreditDetails(callCtx, client, prepared.Source, prepared.AccessToken, prepared.WorkspaceID, prepared.FedRAMP, accountID, expectedScope)
	if detailErr != nil {
		return failure, detailErr
	}
	if details != nil {
		payload.autoResetCandidates = details.AutoResetCandidates
		hasDetailCount := details.AvailableCount != nil
		if payload.RateLimitResetCredits == nil {
			payload.RateLimitResetCredits = &OpenAIRateLimitResetCredits{}
		}
		payload.RateLimitResetCredits.resultSource = detailSource
		if details.CreditListPresent {
			payload.RateLimitResetCredits.Credits = details.Credits
		}
		switch {
		case hasDetailCount:
			payload.RateLimitResetCredits.AvailableCount = *details.AvailableCount
		case details.CreditListPresent:
			payload.RateLimitResetCredits.AvailableCount = details.AvailableCreditCount
		}
	}
	payload.resultSource = mainResultSource
	if details == nil && payload.RateLimitResetCredits != nil {
		payload.RateLimitResetCredits.resultSource = mainResultSource
	}
	return &payload, nil
}

// CacheResetCreditsSnapshot persists a complete reset-credit snapshot after an
// explicit UI refresh. The snapshot is written to the account that was queried
// (for a spark shadow that is the shadow row, even though the credits belong to
// its parent) because it is a per-row display cache: each row caches exactly
// what its own card renders, and shadows cannot consume credits anyway.
//
// Missing expiration details leave the old cache intact:
// a snapshot claiming N>0 available credits without their expiration timestamps
// cannot be aged out by readers, so it would keep showing (and offering to
// consume) credits that already expired. Callers must treat this rejection as a
// partial success — the upstream read itself is still valid.
func (s *OpenAIQuotaService) CacheResetCreditsSnapshot(ctx context.Context, accountID int64, credits *OpenAIRateLimitResetCredits) error {
	return s.cacheResetCreditsSnapshot(ctx, accountID, credits, nil)
}

// CacheCreditsSnapshot stores the queried row's display snapshot independently
// of reset-credit expiration details. A successful read with absent credits
// replaces the previous balance with unknown, never with a fabricated zero.
func (s *OpenAIQuotaService) CacheCreditsSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.read"), true); err != nil {
		return err
	}
	if usage == nil {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_EMPTY_USAGE", "openai quota query returned an empty result")
	}
	if err := persistOpenAIQuotaResultExtra(ctx, s.accountRepo, usage.resultSource, accountID, map[string]any{
		openaiQuotaCreditsKey: openAICreditsSnapshot{Credits: usage.Credits, FetchedAt: usage.FetchedAt},
	}); err != nil {
		return infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_CACHE_WRITE_FAILED", "failed to cache Codex credits").WithCause(err)
	}
	return nil
}

// CachePostResetSnapshot persists the credits and usage windows observed after a reset.
func (s *OpenAIQuotaService) CachePostResetSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.reset"), true); err != nil {
		return err
	}
	if usage == nil {
		return s.cacheResetCreditsSnapshot(ctx, accountID, nil, nil)
	}
	updates := buildOpenAIAutoResetUsageUpdates(usage, time.Now())
	if updates == nil {
		updates = make(map[string]any)
	}
	updates[openaiQuotaCreditsKey] = openAICreditsSnapshot{Credits: usage.Credits, FetchedAt: usage.FetchedAt}
	return s.cacheResetCreditsSnapshot(
		ctx,
		accountID,
		usage.RateLimitResetCredits,
		updates,
	)
}

func (s *OpenAIQuotaService) cacheResetCreditsSnapshot(ctx context.Context, accountID int64, credits *OpenAIRateLimitResetCredits, updates map[string]any) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.read"), true); err != nil {
		return err
	}
	if credits == nil || (credits.AvailableCount > 0 && len(credits.Credits) == 0) {
		return infraerrors.New(
			http.StatusBadGateway,
			"OPENAI_QUOTA_RESET_CREDITS_REFRESH_FAILED",
			"failed to refresh reset-credit expiration details; cached data was preserved",
		)
	}
	if updates == nil {
		updates = make(map[string]any, 1)
	}
	updates[openaiQuotaResetCreditsKey] = credits
	if err := persistOpenAIQuotaResultExtra(ctx, s.accountRepo, credits.resultSource, accountID, updates); err != nil {
		return infraerrors.New(
			http.StatusInternalServerError,
			"OPENAI_QUOTA_CACHE_WRITE_FAILED",
			"failed to cache reset-credit details",
		).WithCause(err)
	}
	return nil
}

func (s *OpenAIQuotaService) queryResetCreditDetails(ctx context.Context, client *req.Client, source *OpenAIResultSource, accessToken, chatGPTAccountID string, fedRAMP bool, accountID int64, expectedScope string) (*openAIRateLimitResetCreditDetails, *OpenAIResultSource, error) {
	quotaHeaders, _, actualSource, headerErr := s.buildCodexQuotaHeaders(ctx, accountID, accessToken, chatGPTAccountID, fedRAMP, openAIQuotaHeaderOptions{
		Source:        source,
		ReadOnly:      true,
		ExpectedScope: expectedScope,
	})
	if headerErr != nil {
		if expectedScope != "" {
			return nil, actualSource, headerErr
		}
		slog.Warn("openai_quota_reset_credit_details_auth_failed", "account_id", accountID, "error", headerErr)
		return nil, actualSource, nil
	}
	resp, err := client.R().
		SetContext(ctx).
		SetHeaders(quotaHeaders).
		Get(chatGPTRateLimitCreditsURL)
	if err != nil {
		slog.Warn("openai_quota_reset_credit_details_failed", "account_id", accountID, "error", err)
		return nil, actualSource, nil
	}
	if !resp.IsSuccessState() {
		slog.Warn("openai_quota_reset_credit_details_failed", "account_id", accountID, "status", resp.StatusCode)
		return nil, actualSource, nil
	}

	details, err := parseOpenAIRateLimitResetCreditDetails(resp.Bytes())
	if err != nil {
		slog.Warn("openai_quota_reset_credit_details_parse_failed", "account_id", accountID, "error", err)
		if details.AvailableCount == nil {
			return nil, actualSource, nil
		}
	}
	if details.AvailableCount == nil && !details.CreditListPresent {
		return nil, actualSource, nil
	}
	return &details, actualSource, nil
}

// ResetCredit consumes one rate_limit_reset_credit for the given OpenAI account.
// It targets the credit that expires first when the credit details name it,
// and otherwise lets upstream choose. The redeem_request_id is auto-generated
// (uuid-like) — upstream uses it for idempotency. Returns the consumed credit
// metadata so the UI can refresh.
func (s *OpenAIQuotaService) ResetCredit(ctx context.Context, accountID int64) (*OpenAIQuotaResetResult, error) {
	redeemRequestID, err := generateRedeemRequestID()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_QUOTA_REDEEM_ID_FAILED", "failed to generate redeem id: %v", err)
	}
	return s.resetCredit(ctx, accountID, "", redeemRequestID, openAIQuotaResetOptions{})
}

// ResetCreditTargeted 使用固定卡 ID 与兑换 ID执行自动消费。调用方必须在重试时
// 复用同一组参数；本方法不会回退到不带 credit_id 的旧消费方式。
func (s *OpenAIQuotaService) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemRequestID string, expectedSource *OpenAIResultSource) (*OpenAIQuotaResetResult, error) {
	creditID = strings.TrimSpace(creditID)
	redeemRequestID = strings.TrimSpace(redeemRequestID)
	if creditID == "" || redeemRequestID == "" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_TARGETED_RESET_INVALID", "credit_id and redeem_request_id are required")
	}
	return s.resetCredit(ctx, accountID, creditID, redeemRequestID, openAIQuotaResetOptions{
		Targeted:       true,
		ExpectedSource: expectedSource,
	})
}

type openAIQuotaResetOptions struct {
	Targeted       bool
	ExpectedSource *OpenAIResultSource
}

func openAIResultUsesDeviceCredentialAfterLegacySelection(source *OpenAIResultSource) bool {
	if source == nil || source.Selected.ID != source.Credential.ID {
		return false
	}
	if source.Selected.GetCodexFingerprintMode() == codexFingerprintDevice {
		return false
	}
	credential := source.Credential
	if !credential.IsOpenAIOAuth() || credential.IsOpenAIAgentIdentity() {
		return false
	}
	return credential.GetCodexFingerprintMode() == codexFingerprintDevice
}

func openAIQuotaEligibilitySourcesMatch(expected, prepared *OpenAIResultSource) bool {
	if openAIResultUsesDeviceCredentialAfterLegacySelection(expected) {
		return false
	}
	if openAIResultUsesDeviceCredentialAfterLegacySelection(prepared) {
		return false
	}
	expected = OpenAIStrictResultSource(expected)
	prepared = OpenAIStrictResultSource(prepared)
	if expected == nil || prepared == nil {
		return expected == nil && prepared == nil
	}
	return MatchOpenAIResultSource(expected, prepared.Selected, prepared.Credential, OpenAIResultMatchOwnerFact)
}

func (s *OpenAIQuotaService) resetCredit(ctx context.Context, accountID int64, creditID, redeemRequestID string, options openAIQuotaResetOptions) (*OpenAIQuotaResetResult, error) {
	ctx = WithOpenAIHTTPAccount(ctx, accountID)
	ctx = WithScopedAdminAccountOperation(ctx, "openai.quota.reset")
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, "openai.quota.reset", false); err != nil {
		return nil, err
	}
	// Shadow guard: resetting credits via a shadow account would silently
	// operate on the parent's quota; that is surprising and unwanted. Callers
	// must reset the parent account directly.
	//
	// Fail-closed: if the account cannot be loaded (transient DB error), we
	// must NOT fall through to loadOpenAIQuotaCallWithToken. That function resolves a
	// shadow to its parent and would perform a parent-level reset — exactly
	// what this guard must prevent. Return the load error instead.
	if s.accountRepo != nil {
		acc, loadErr := s.accountRepo.GetByID(ctx, accountID)
		if loadErr != nil {
			return nil, infraerrors.Newf(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found: %v", loadErr)
		}
		if acc.IsShadow() {
			return nil, ErrSparkShadowResetNotSupported
		}
	}

	prepared, err := s.loadOpenAIQuotaCallWithToken(ctx, accountID, "")
	if err != nil {
		return nil, err
	}

	if options.Targeted && !openAIQuotaEligibilitySourcesMatch(options.ExpectedSource, prepared.Source) {
		return nil, infraerrors.Conflict("OPENAI_AUTO_RESET_QUERY_SOURCE_CHANGED", "the quota query no longer matches the prepared account source")
	}

	failure := &OpenAIQuotaResetResult{resultSource: prepared.Source}
	client, err := s.privacyClientFactory(prepared.ProxyURL)
	if err != nil {
		return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	agentIdentity := OpenAIStrictResultSource(prepared.Source) == nil && s.isAgentIdentityAccount(ctx, accountID)
	if !options.Targeted {
		// A manual reset spends the credit that expires first, like the automatic reset.
		details, _, _ := s.queryResetCreditDetails(callCtx, client, prepared.Source, prepared.AccessToken, prepared.WorkspaceID, prepared.FedRAMP, accountID, "")
		creditID = earliestOpenAIResetCreditID(details)
	}

	payload := OpenAIQuotaResetResult{resultSource: prepared.Source}
	for recovered := false; ; {
		headers, expectedTaskID, actualSource, headerErr := s.buildCodexQuotaHeaders(callCtx, accountID, prepared.AccessToken, prepared.WorkspaceID, prepared.FedRAMP, openAIQuotaHeaderOptions{
			Source: prepared.Source,
		})
		failure.resultSource = actualSource
		payload.resultSource = actualSource
		if headerErr != nil {
			return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)
		}
		headers["content-type"] = "application/json"
		body := map[string]string{"redeem_request_id": redeemRequestID}
		if creditID != "" {
			body["credit_id"] = creditID
		}
		resp, err := client.R().
			SetContext(callCtx).
			SetHeaders(headers).
			SetBody(body).
			SetSuccessResult(&payload).
			Post(chatGPTRateLimitResetURL)
		if err != nil {
			return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_RESET_REQUEST_FAILED", "upstream request failed: %v", err)
		}
		if !resp.IsSuccessState() {
			if agentIdentity && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, []byte(resp.String())) {
				recovered = true
				if err := s.recoverAgentIdentityTask(ctx, accountID, expectedTaskID); err != nil {
					return failure, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
				}
				continue
			}
			status := resp.StatusCode
			if options.Targeted {
				slog.Warn("openai_quota_targeted_reset_failed", "account_id", accountID, "status", status)
				return failure, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_RESET_UPSTREAM_ERROR", "upstream returned %d", status)
			}
			body := truncate(s.redactQuotaErrorBody(callCtx, accountID, resp.String()), 240)
			slog.Warn("openai_quota_reset_failed", "account_id", accountID, "status", status, "body", body)
			return failure, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_RESET_UPSTREAM_ERROR", "upstream returned %d: %s", status, body)
		}
		break
	}

	slog.Info("openai_quota_reset_success",
		"account_id", accountID,
		"code", payload.Code,
		"windows_reset", payload.WindowsReset,
	)
	return &payload, nil
}

type openAIQuotaPreparedCall struct {
	AccessToken string
	WorkspaceID string
	ProxyURL    string
	FedRAMP     bool
	Source      *OpenAIResultSource
	Credential  *Account
}

// loadOpenAIQuotaCallWithToken reads the selected account, resolves the actual
// credential parent, gets its token and captures the selected transport route.
func (s *OpenAIQuotaService) loadOpenAIQuotaCallWithToken(ctx context.Context, accountID int64, expectedScope string) (*openAIQuotaPreparedCall, error) {
	if s == nil || s.accountRepo == nil || s.privacyClientFactory == nil {
		return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota service is not configured")
	}

	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found: %v", err)
	}
	if account == nil {
		return nil, infraerrors.New(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found")
	}
	if err := checkOpenAIAutoResetSource(expectedScope, openAIAuxResultSource(account, account)); err != nil {
		return nil, err
	}
	if err := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), true); err != nil {
		return nil, err
	}
	if account.Platform != PlatformOpenAI {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_INVALID_PLATFORM", "account is not an OpenAI account")
	}
	if account.Type != AccountTypeOAuth {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_INVALID_TYPE", "account is not an OAuth account")
	}

	selectedAccount := account
	// Credentials belong to the parent while device transport and cookies keep
	// the selected local row. Other modes retain the parent's egress.
	if account.IsShadow() {
		resolved, rerr := resolveCredentialAccount(ctx, s.accountRepo, account)
		if rerr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_SHADOW_RESOLVE_FAILED", "failed to resolve shadow account: %v", rerr)
		}
		account = resolved
		if selectedAccount.GetCodexFingerprintMode() == codexFingerprintDevice {
			ctx = withOpenAIAttemptCredentials(ctx, selectedAccount, account)
		}
		if err := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), false); err != nil {
			return nil, err
		}
	}

	var accessToken string
	resultCredential := account
	chatGPTAccountID := openAIQuotaWorkspaceID(account)
	if chatGPTAccountID == "" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_MISSING_ACCOUNT_ID", "chatgpt_account_id is missing; please re-authorize this account")
	}

	if !account.IsOpenAIAgentIdentity() {
		if s.tokenProvider == nil {
			return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota token provider is not configured")
		}
		if selectedAccount.GetCodexFingerprintMode() == codexFingerprintDevice {
			accessToken, resultCredential, err = s.tokenProvider.GetAccessTokenWithSource(ctx, account)
			if err == nil {
				account = resultCredential
				chatGPTAccountID = openAIQuotaWorkspaceID(resultCredential)
				if chatGPTAccountID == "" {
					return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_MISSING_ACCOUNT_ID", "chatgpt_account_id is missing; please re-authorize this account")
				}
			}
		} else {
			accessToken, resultCredential, err = s.tokenProvider.getAccessToken(ctx, account, openAITokenSourceLegacy)
		}
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_TOKEN_UNAVAILABLE", "failed to acquire access token: %v", err)
		}
		if strings.TrimSpace(accessToken) == "" {
			return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_TOKEN_UNAVAILABLE", "access token is empty")
		}
	}
	if err := checkOpenAIAutoResetSource(expectedScope, openAIAuxResultSource(selectedAccount, account)); err != nil {
		return nil, err
	}
	source := openAIResultSourceForAttempt(selectedAccount, resultCredential)
	if source != nil && !account.IsOpenAIAgentIdentity() {
		source.SentBearer = accessToken
	}
	fedRAMP := account.IsChatGPTAccountFedRAMP()

	proxyAccount := account
	if selectedAccount.GetCodexFingerprintMode() == codexFingerprintDevice {
		proxyAccount = selectedAccount
	}
	proxyURL, err := resolveOpenAIAccountProxy(ctx, proxyAccount, s.proxyRepo)
	if err != nil {
		return nil, err
	}
	return &openAIQuotaPreparedCall{
		AccessToken: accessToken,
		WorkspaceID: chatGPTAccountID,
		ProxyURL:    proxyURL,
		FedRAMP:     fedRAMP,
		Source:      source,
		Credential:  account,
	}, nil
}

func (s *OpenAIQuotaService) recoverAgentIdentityTask(ctx context.Context, accountID int64, expectedTaskID string) error {
	if s == nil || s.accountRepo == nil {
		return fmt.Errorf("account repository is unavailable")
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return fmt.Errorf("account is unavailable")
	}
	if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), true); scopeErr != nil {
		return scopeErr
	}
	if account.IsShadow() {
		account, err = resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil || account == nil {
			return fmt.Errorf("credential account is unavailable")
		}
	}
	if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), false); scopeErr != nil {
		return scopeErr
	}
	if !account.IsOpenAIAgentIdentity() {
		return nil
	}
	return ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, account, expectedTaskID)
}

func (s *OpenAIQuotaService) isAgentIdentityAccount(ctx context.Context, accountID int64) bool {
	if s == nil || s.accountRepo == nil {
		return false
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return false
	}
	if account.IsShadow() {
		account, err = resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil || account == nil {
			return false
		}
	}
	return account.IsOpenAIAgentIdentity()
}

type openAIQuotaHeaderOptions struct {
	Source        *OpenAIResultSource
	ReadOnly      bool
	ExpectedScope string
}

func (s *OpenAIQuotaService) buildCodexQuotaHeaders(ctx context.Context, accountID int64, accessToken, chatGPTAccountID string, fedRAMP bool, options openAIQuotaHeaderOptions) (map[string]string, string, *OpenAIResultSource, error) {
	headers := buildCodexCommonHeaders(accessToken, chatGPTAccountID, fedRAMP)
	var account *Account
	var err error
	if s != nil && s.accountRepo != nil {
		account, err = s.accountRepo.GetByID(ctx, accountID)
	}
	selectedAccount := account
	strictSource := OpenAIStrictResultSource(options.Source)
	identityAccount := account
	if strictSource != nil {
		identityAccount = strictSource.Selected
	}
	if identityAccount != nil && identityAccount.IsOpenAIOAuthLike() && identityAccount.GetCodexFingerprintMode() == codexFingerprintDevice {
		identity := resolveCodexOutboundIdentity("")
		headers["user-agent"] = identity.userAgent
		headers["originator"] = identity.originator
		headers["accept-encoding"] = "zstd,gzip"
		if options.ReadOnly {
			for _, name := range []string{"openai-beta", "oai-language", "originator", "sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest", "priority"} {
				delete(headers, name)
			}
			headers["accept"] = "*/*"
		}
	}
	if s == nil || s.accountRepo == nil {
		if adminaccess.RestrictedFromContext(ctx) != nil {
			return nil, "", options.Source, infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
		}
		return headers, "", options.Source, nil
	}
	if options.ExpectedScope != "" {
		if err != nil {
			return nil, "", options.Source, err
		}
		if err := checkOpenAIAutoResetSource(options.ExpectedScope, openAIAuxResultSource(account, account)); err != nil {
			return nil, "", options.Source, err
		}
	}
	if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), true); scopeErr != nil {
		return nil, "", options.Source, scopeErr
	}
	if err != nil || account == nil {
		if adminaccess.RestrictedFromContext(ctx) != nil {
			return nil, "", options.Source, infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
		}
		if strings.TrimSpace(accessToken) == "" {
			return nil, "", options.Source, fmt.Errorf("agent identity account credentials are unavailable")
		}
		return headers, "", options.Source, nil
	}
	if account.IsShadow() {
		if resolved, resolveErr := resolveCredentialAccount(ctx, s.accountRepo, account); resolveErr == nil && resolved != nil {
			account = resolved
			if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), false); scopeErr != nil {
				return nil, "", options.Source, scopeErr
			}
		} else if adminaccess.RestrictedFromContext(ctx) != nil {
			return nil, "", options.Source, infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
		} else if strings.TrimSpace(accessToken) == "" {
			return nil, "", options.Source, fmt.Errorf("agent identity shadow credentials are unavailable")
		}
	}
	if strictSource != nil {
		account = strictSource.Credential
	}
	if !account.IsOpenAIAgentIdentity() {
		return headers, "", options.Source, nil
	}
	if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, account, ""); err != nil {
		return nil, "", options.Source, err
	}
	key, err := agentIdentityKeyFromAccount(account)
	if err != nil {
		return nil, "", options.Source, err
	}
	assertion, err := buildAgentAssertion(key, time.Now())
	if err != nil {
		return nil, "", options.Source, err
	}
	headers["authorization"] = assertion
	if options.Source != nil {
		selectedAccount = options.Source.Selected
	}
	return headers, key.taskID, openAIResultSourceForAttempt(selectedAccount, account), nil
}

func (s *OpenAIQuotaService) redactQuotaErrorBody(ctx context.Context, accountID int64, body string) string {
	if s == nil || s.accountRepo == nil {
		return body
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return body
	}
	return string(redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, account, []byte(body)))
}

// buildCodexCommonHeaders sets the request headers expected by the chatgpt.com
// backend so calls succeed past Cloudflare/WASM checks.
func buildCodexCommonHeaders(accessToken, chatGPTAccountID string, fedRAMP bool) map[string]string {
	headers := map[string]string{
		"authorization":      "Bearer " + accessToken,
		"chatgpt-account-id": chatGPTAccountID,
		"openai-beta":        openaiQuotaCodexBeta,
		"oai-language":       openaiQuotaCodexLanguageTag,
		"originator":         openaiQuotaCodexOriginator,
		"accept":             "application/json",
		"sec-fetch-site":     openaiQuotaSecFetchSite,
		"sec-fetch-mode":     openaiQuotaSecFetchMode,
		"sec-fetch-dest":     openaiQuotaSecFetchDest,
		"priority":           "u=4, i",
	}
	if fedRAMP {
		headers["x-openai-fedramp"] = "true"
	}
	return headers
}

// generateRedeemRequestID produces a UUID-v4-shaped string without pulling in a
// new dependency. ChatGPT uses this as an idempotency key for the consume call.
func generateRedeemRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	// Set version (4) and variant (RFC 4122) bits.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexStr := hex.EncodeToString(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", hexStr[0:8], hexStr[8:12], hexStr[12:16], hexStr[16:20], hexStr[20:]), nil
}

// buildCodexSparkWindowExtraUpdates extracts Codex Spark usage windows from the
// /wham/usage response body's additional_rate_limits, matching the entry with
// MeteredFeature == "codex_bengalfox". It produces plain codex_* keys (NOT the
// Method-Z "codex_spark_" prefix) so that a spark shadow account's extra map
// is populated with the same key names used by the scheduling / frontend layers.
// Returns nil when no codex_bengalfox entry is present or when the RateLimit
// yields no window data.
func buildCodexSparkWindowExtraUpdates(usage *OpenAIQuotaUsage, now time.Time) map[string]any {
	now = openAIQuotaObservationTime(usage, now)
	if usage == nil {
		return nil
	}
	var spark *OpenAIRateLimit
	for i := range usage.AdditionalRateLimits {
		a := usage.AdditionalRateLimits[i]
		if a.MeteredFeature == "codex_bengalfox" {
			spark = a.RateLimit
			break
		}
	}
	if spark == nil {
		return nil
	}

	// Reuse OpenAICodexUsageSnapshot / Normalize to map primary/secondary windows
	// to canonical 5h/7d buckets (same logic as probeOpenAICodexSnapshot).
	snap := &OpenAICodexUsageSnapshot{}
	if w := spark.PrimaryWindow; w != nil {
		p := w.UsedPercent
		snap.PrimaryUsedPercent = &p
		ra := int(w.ResetAfterSeconds)
		snap.PrimaryResetAfterSeconds = &ra
		wm := int(w.LimitWindowSeconds / 60)
		snap.PrimaryWindowMinutes = &wm
	}
	if w := spark.SecondaryWindow; w != nil {
		p := w.UsedPercent
		snap.SecondaryUsedPercent = &p
		ra := int(w.ResetAfterSeconds)
		snap.SecondaryResetAfterSeconds = &ra
		wm := int(w.LimitWindowSeconds / 60)
		snap.SecondaryWindowMinutes = &wm
	}

	normalized := snap.Normalize()
	if normalized == nil {
		return nil
	}

	updates := make(map[string]any)
	if normalized.Used5hPercent != nil {
		updates["codex_5h_used_percent"] = *normalized.Used5hPercent
	}
	if normalized.Reset5hSeconds != nil {
		updates["codex_5h_reset_after_seconds"] = *normalized.Reset5hSeconds
	}
	if normalized.Window5hMinutes != nil {
		updates["codex_5h_window_minutes"] = *normalized.Window5hMinutes
	}
	if normalized.Used7dPercent != nil {
		updates["codex_7d_used_percent"] = *normalized.Used7dPercent
	}
	if normalized.Reset7dSeconds != nil {
		updates["codex_7d_reset_after_seconds"] = *normalized.Reset7dSeconds
	}
	if normalized.Window7dMinutes != nil {
		updates["codex_7d_window_minutes"] = *normalized.Window7dMinutes
	}
	if r := codexResetAtRFC3339(now, normalized.Reset5hSeconds); r != nil {
		updates["codex_5h_reset_at"] = *r
	}
	if r := codexResetAtRFC3339(now, normalized.Reset7dSeconds); r != nil {
		updates["codex_7d_reset_at"] = *r
	}
	if len(updates) == 0 {
		return nil
	}
	updates["codex_usage_updated_at"] = now.UTC().Format(time.RFC3339Nano)
	return updates
}

// mapUpstreamStatus collapses upstream HTTP statuses into a stable set we
// surface from the admin handler. 4xx upstream errors are surfaced as 502
// (BadGateway) so callers can distinguish "your input is bad" (400) from
// "upstream said no" (502); 401/403 are bubbled directly to hint at re-auth.
func mapUpstreamStatus(status int) int {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return status
	case status == http.StatusTooManyRequests:
		return http.StatusTooManyRequests
	case status >= 400 && status < 500:
		return http.StatusBadGateway
	case status >= 500:
		return http.StatusBadGateway
	default:
		return http.StatusBadGateway
	}
}
