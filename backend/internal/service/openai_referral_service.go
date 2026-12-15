package service

import (
	"context"
	"net/http"
	"net/mail"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	openAIReferralSnapshotKey = "codex_referral_snapshot"
	openAIReferralConsumer    = "codex_referral_consumer"
	openAIReferralWorkspace   = "codex_referral_workspace"
)

type OpenAIReferralGrant struct {
	GrantType string  `json:"grant_type"`
	Recipient string  `json:"recipient"`
	Amount    float64 `json:"amount"`
}

type OpenAIReferralEligibility struct {
	ShouldShow                   bool                  `json:"should_show"`
	RemainingSendCapacity        *int                  `json:"remaining_send_capacity"`
	RemainingRewardCapacity      *int                  `json:"remaining_reward_capacity"`
	RequiresExplicitConfirmation *bool                 `json:"requires_explicit_confirmation"`
	OfferID                      string                `json:"offer_id,omitempty"`
	Title                        string                `json:"title,omitempty"`
	Description                  string                `json:"description,omitempty"`
	Rules                        []string              `json:"rules,omitempty"`
	Grants                       []OpenAIReferralGrant `json:"grants,omitempty"`
	ProgramID                    string                `json:"program_id"`
	AvailableInvites             *int                  `json:"available_invites"`
	FetchedAt                    int64                 `json:"fetched_at"`
	resultSource                 *OpenAIResultSource
	invalidateSnapshot           bool
}

func (e *OpenAIReferralEligibility) RestrictedDTO() *OpenAIReferralEligibility {
	return &OpenAIReferralEligibility{
		ShouldShow:                   e.ShouldShow,
		RemainingSendCapacity:        e.RemainingSendCapacity,
		RemainingRewardCapacity:      e.RemainingRewardCapacity,
		RequiresExplicitConfirmation: e.RequiresExplicitConfirmation,
		OfferID:                      e.OfferID,
		ProgramID:                    e.ProgramID,
		AvailableInvites:             e.AvailableInvites,
		FetchedAt:                    e.FetchedAt,
		resultSource:                 e.resultSource,
		invalidateSnapshot:           e.invalidateSnapshot,
	}
}

// referralCapacity follows the desktop's send/reward capacity constraints.
// The desktop additionally caps one batch at five; this API sends one email.
func referralCapacity(e *OpenAIReferralEligibility) *int {
	if !e.ShouldShow {
		zero := 0
		return &zero
	}
	if e.RemainingSendCapacity == nil {
		return nil
	}
	count := max(0, *e.RemainingSendCapacity)
	if len(e.Grants) > 0 || (e.OfferID != "" && e.OfferID != "none") {
		if e.RemainingRewardCapacity == nil {
			return nil
		}
		count = min(count, max(0, *e.RemainingRewardCapacity))
	}
	return &count
}

func (s *OpenAIQuotaService) referralAccount(ctx context.Context, id int64, sending bool) (*Account, error) {
	if s == nil || s.accountRepo == nil {
		return nil, infraerrors.New(http.StatusServiceUnavailable, "OPENAI_REFERRAL_NOT_CONFIGURED", "referral service is unavailable")
	}
	a, err := s.accountRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrAccountNotFound
	}
	action := scopedAccountOperation(ctx, "openai.referrals.read")
	if sending {
		action = "openai.referrals.invite"
	}
	if err := scopedAccountAccess(ctx, s.accountRepo, a, action, !sending); err != nil {
		return nil, err
	}
	if a.Platform != PlatformOpenAI || a.Type != AccountTypeOAuth {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_REFERRAL_INVALID_ACCOUNT", "referrals require an OpenAI OAuth account")
	}
	if a.IsShadow() {
		if sending {
			return nil, infraerrors.New(http.StatusConflict, "OPENAI_REFERRAL_SHADOW_ACCOUNT", "send invitations from the parent account")
		}
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, a)
		if err != nil {
			return nil, err
		}
		if err := scopedAccountAccess(ctx, s.accountRepo, resolved, action, false); err != nil {
			return nil, err
		}
		return resolved, nil
	}
	return a, nil
}

func referralProgram(a *Account) string {
	if strings.EqualFold(a.GetCredential("account_type"), "workspace") {
		return openAIReferralWorkspace
	}
	switch strings.ToLower(strings.TrimSpace(a.GetCredential("plan_type"))) {
	case "team", "business", "self_serve_business_prolite", "self_serve_business_usage_based", "free_workspace", "enterprise", "enterprise_cbp_usage_based", "enterprise_cbp_automation", "edu", "education":
		return openAIReferralWorkspace
	default:
		return openAIReferralConsumer
	}
}

func (s *OpenAIQuotaService) referralCall(ctx context.Context, id int64) (OpenAIReferralCall, *OpenAIResultSource, error) {
	if s.referralClient == nil {
		return OpenAIReferralCall{}, nil, infraerrors.New(http.StatusServiceUnavailable, "OPENAI_REFERRAL_NOT_CONFIGURED", "referral service is unavailable")
	}
	prepared, err := s.loadOpenAIQuotaCallWithToken(ctx, id, "")
	if err != nil {
		return OpenAIReferralCall{}, nil, err
	}
	headers, _, err := s.buildCodexQuotaHeaders(ctx, id, prepared.AccessToken, prepared.WorkspaceID, prepared.FedRAMP, openAIQuotaHeaderOptions{Source: prepared.Source})
	if err != nil {
		return OpenAIReferralCall{}, nil, infraerrors.New(http.StatusBadGateway, "OPENAI_REFERRAL_AUTH_ERROR", "failed to authenticate referral request")
	}
	return OpenAIReferralCall{
		LocalAccountID: id,
		ProxyURL:       prepared.ProxyURL,
		Headers:        headers,
		ProgramID:      referralProgram(prepared.Credential),
	}, prepared.Source, nil
}

func (s *OpenAIQuotaService) QueryReferralEligibility(ctx context.Context, id int64) (*OpenAIReferralEligibility, error) {
	ctx = WithScopedAdminAccountOperation(ctx, scopedAccountOperation(ctx, "openai.referrals.read"))
	if _, err := s.referralAccount(ctx, id, false); err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	call, source, err := s.referralCall(callCtx, id)
	if err != nil {
		return nil, err
	}
	result, err := s.referralClient.QueryEligibility(callCtx, call)
	if err != nil {
		// Keep the attempted source so a failed refresh invalidates only its own snapshot.
		return &OpenAIReferralEligibility{
			resultSource:       source,
			invalidateSnapshot: true,
		}, err
	}
	result.resultSource = source
	result.ProgramID = call.ProgramID
	result.AvailableInvites = referralCapacity(result)
	result.FetchedAt = time.Now().Unix()
	return result, nil
}

func (s *OpenAIQuotaService) CacheReferralSnapshot(ctx context.Context, id int64, eligibility *OpenAIReferralEligibility) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, id, scopedAccountOperation(ctx, "openai.referrals.read"), true); err != nil {
		return err
	}
	if eligibility == nil {
		return infraerrors.Conflict("OPENAI_REFERRAL_RESULT_SOURCE_UNAVAILABLE", "the referral query did not produce a source for cache invalidation")
	}
	var snapshot any = eligibility
	if eligibility.invalidateSnapshot {
		snapshot = nil
	}
	return persistOpenAIQuotaResultExtra(ctx, s.accountRepo, eligibility.resultSource, id, map[string]any{openAIReferralSnapshotKey: snapshot})
}

type OpenAIReferralSendRequest struct {
	Email     string `json:"email"`
	ProgramID string `json:"program_id"`
	Confirmed bool   `json:"confirmed"`
}

type OpenAIReferralSendResult struct {
	Email        string `json:"email"`
	Sent         bool   `json:"sent"`
	resultSource *OpenAIResultSource
}

// SnapshotInvalidation retains the completed send's source when a follow-up query cannot begin.
func (r *OpenAIReferralSendResult) SnapshotInvalidation() *OpenAIReferralEligibility {
	return &OpenAIReferralEligibility{
		resultSource:       r.resultSource,
		invalidateSnapshot: true,
	}
}

func (s *OpenAIQuotaService) SendReferralInvite(ctx context.Context, id int64, input OpenAIReferralSendRequest) (*OpenAIReferralSendResult, error) {
	ctx = WithScopedAdminAccountOperation(ctx, "openai.referrals.invite")
	email := strings.TrimSpace(input.Email)
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 || strings.ContainsAny(email, "\r\n") {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_REFERRAL_INVALID_EMAIL", "enter one valid email address")
	}
	account, err := s.referralAccount(ctx, id, true)
	if err != nil {
		return nil, err
	}
	if input.ProgramID != referralProgram(account) {
		return nil, infraerrors.New(http.StatusConflict, "OPENAI_REFERRAL_PROGRAM_CHANGED", "refresh invitation eligibility before sending")
	}
	// Recheck the server's current eligibility rather than trusting a UI cache.
	eligibility, err := s.QueryReferralEligibility(ctx, id)
	if err != nil {
		return nil, err
	}
	if eligibility.ProgramID != input.ProgramID {
		return nil, infraerrors.New(http.StatusConflict, "OPENAI_REFERRAL_PROGRAM_CHANGED", "refresh invitation eligibility before sending")
	}
	if !eligibility.ShouldShow || eligibility.AvailableInvites == nil || *eligibility.AvailableInvites <= 0 {
		return nil, infraerrors.New(http.StatusConflict, "OPENAI_REFERRAL_UNAVAILABLE", "no invitations are currently available")
	}
	if (eligibility.RequiresExplicitConfirmation == nil || *eligibility.RequiresExplicitConfirmation) && !input.Confirmed {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_REFERRAL_CONFIRMATION_REQUIRED", "confirm the recipient's consent before sending")
	}
	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	call, source, err := s.referralCall(callCtx, id)
	if err != nil {
		return nil, err
	}
	eligibilitySource := eligibility.resultSource
	if eligibilitySource != nil || source != nil {
		if eligibilitySource == nil || source == nil {
			return nil, infraerrors.Conflict("OPENAI_REFERRAL_SOURCE_CHANGED", "refresh invitation eligibility before sending from changed account credentials")
		}
		if !MatchOpenAIResultSource(eligibilitySource, source.Selected, source.Credential, OpenAIResultMatchOwnerFact) {
			return nil, infraerrors.Conflict("OPENAI_REFERRAL_SOURCE_CHANGED", "refresh invitation eligibility before sending from changed account credentials")
		}
	}
	if call.ProgramID != input.ProgramID {
		return nil, infraerrors.New(http.StatusConflict, "OPENAI_REFERRAL_PROGRAM_CHANGED", "refresh invitation eligibility before sending")
	}
	if err := s.referralClient.SendInvite(callCtx, call, email); err != nil {
		return nil, err
	}
	return &OpenAIReferralSendResult{
		Email:        email,
		Sent:         true,
		resultSource: source,
	}, nil
}
