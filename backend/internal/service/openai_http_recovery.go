package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// OpenAIHTTPAttempt records the first local row handed to a business transport.
// Synchronous refresh and auxiliary requests may inherit this context value.
// The repository HTTP and PAT whoami senders do not record business dispatches.
type OpenAIHTTPAttempt struct {
	FirstAccountID int64
}

type openAIHTTPAttemptContextKey struct{}

type openAIHTTPAttemptContext struct {
	attempt        *OpenAIHTTPAttempt
	expectedSource *OpenAIResultSource
}

// WithOpenAIHTTPAttempt retains the previous real failure's source only while
// recovering that row. A normal selection supplies no expected source.
func WithOpenAIHTTPAttempt(ctx context.Context, attempt *OpenAIHTTPAttempt, expectedSource *OpenAIResultSource) context.Context {
	return context.WithValue(ctx, openAIHTTPAttemptContextKey{}, openAIHTTPAttemptContext{
		attempt:        attempt,
		expectedSource: expectedSource,
	})
}

func recordOpenAIHTTPTransportAttempt(request *http.Request, account *Account) {
	recovery, ok := request.Context().Value(openAIHTTPAttemptContextKey{}).(openAIHTTPAttemptContext)
	if !ok || recovery.attempt == nil || recovery.attempt.FirstAccountID != 0 {
		return
	}
	recovery.attempt.FirstAccountID = account.ID
}

// IsOpenAIDeviceHTTPRecoveryAccount describes the selected local row. The actual
// credential is checked separately so an AgentIdentity parent stays excluded.
func IsOpenAIDeviceHTTPRecoveryAccount(account *Account) bool {
	if account == nil || !account.IsOpenAIOAuth() {
		return false
	}
	if account.GetCodexFingerprintMode() != codexFingerprintDevice {
		return false
	}
	return !account.IsOpenAIAgentIdentity() && !account.IsOpenAIPassthroughEnabled()
}

func openAIHTTPRecoveryEnabled(ctx context.Context, source *OpenAIResultSource, account *Account) bool {
	if ctx == nil {
		return false
	}
	if !IsOpenAIDeviceHTTPRecoveryAccount(account) {
		return false
	}
	recovery, ok := ctx.Value(openAIHTTPAttemptContextKey{}).(openAIHTTPAttemptContext)
	if !ok || recovery.attempt == nil {
		return false
	}
	credential := account
	if source != nil {
		credential = source.Credential
	} else if captured := openAIAttemptCredentials(ctx, account); captured != nil {
		credential = captured
	}
	return !credential.IsOpenAIAgentIdentity()
}

func openAIHTTPRecoveryExpectedSource(ctx context.Context) *OpenAIResultSource {
	recovery, _ := ctx.Value(openAIHTTPAttemptContextKey{}).(openAIHTTPAttemptContext)
	return recovery.expectedSource
}

// IsOpenAIHTTPRecoverySourceChanged exposes the existing state-change cause to
// handlers before schedule failure reporting or allocation of another retry.
func IsOpenAIHTTPRecoverySourceChanged(err error) bool {
	return errors.Is(err, errOpenAIDeviceRefreshStateChanged)
}

// OpenAIHTTPRecoveryReadError retains a recovery checkpoint's infrastructure
// failure without attributing it to the upstream account or retry budget.
type OpenAIHTTPRecoveryReadError struct {
	cause error
}

func (failure *OpenAIHTTPRecoveryReadError) Error() string {
	return failure.cause.Error()
}

func (failure *OpenAIHTTPRecoveryReadError) Unwrap() error {
	return failure.cause
}

func wrapOpenAIHTTPRecoveryReadError(ctx context.Context, err error) error {
	if openAIHTTPRecoveryExpectedSource(ctx) == nil {
		return err
	}
	if errors.Is(err, ErrAccountNotFound) {
		return errOpenAIDeviceRefreshStateChanged
	}
	return &OpenAIHTTPRecoveryReadError{cause: err}
}

func validateOpenAIHTTPRecoverySelectedAccount(ctx context.Context, account *Account) error {
	expected := openAIHTTPRecoveryExpectedSource(ctx)
	if expected == nil {
		return nil
	}
	if !IsOpenAIDeviceHTTPRecoveryAccount(account) {
		return errOpenAIDeviceRefreshStateChanged
	}
	credential := expected.Credential
	if !account.IsShadow() {
		credential = account
	}
	return validateOpenAIHTTPRecoveryParsedCredentials(ctx, account, credential)
}

func validateOpenAIHTTPRecoveryParsedCredentials(ctx context.Context, selected, credential *Account) error {
	expected := openAIHTTPRecoveryExpectedSource(ctx)
	if expected == nil {
		return nil
	}
	if credential.IsOpenAIAgentIdentity() {
		return errOpenAIDeviceRefreshStateChanged
	}
	if !MatchOpenAIResultSource(expected, selected, credential, OpenAIResultMatchOwnerFact) {
		return errOpenAIDeviceRefreshStateChanged
	}
	return nil
}

// SelectOpenAIHTTPRecoveryAccount admits the exact row through the existing
// session path and WaitPlan without rescoring or changing persistent sticky state.
func (s *OpenAIGatewayService) SelectOpenAIHTTPRecoveryAccount(ctx context.Context, req OpenAIAccountScheduleRequest) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	decision := OpenAIAccountScheduleDecision{Layer: openAIAccountScheduleLayerSessionSticky}
	if s.accountRepo == nil {
		return nil, decision, errors.New("HTTP recovery account repository is unavailable")
	}
	ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	ctx = s.withOpenAIGroupPrivacyRequirement(ctx, req.GroupID)
	ctx = s.withOpenAIProfitControlGate(ctx, req.GroupID)
	ctx = withOpenAIHTTPRecoveryExplicitImageSize(ctx)
	mapping := s.readOpenAIHTTPRecoveryChannelMapping(ctx, req)
	req.HTTPRecoveryModel = req.HTTPRecoveryModel.WithChannelMapping(mapping)
	platformRestricted, _ := s.ReadOpenAIHTTPRecoveryChannelRestrictionForMapping(ctx, nil, req, mapping)
	if platformRestricted {
		return nil, decision, ErrNoAvailableAccounts
	}
	req.Platform = PlatformOpenAI
	req.PreserveStickyBinding = true
	req.DisableStickyEscape = true
	req.HTTPRecovery = true
	req.RequiredTransport = OpenAIUpstreamTransportHTTPSSE
	req.RequirePrivacySet = s.openAIGroupRequiresPrivacySet(ctx, req.GroupID)
	scheduler := &defaultOpenAIAccountScheduler{service: s}
	selection, _, err := scheduler.selectBySessionHash(ctx, req)
	if err != nil {
		return nil, decision, err
	}
	if selection == nil || selection.Account == nil {
		return nil, decision, ErrNoAvailableAccounts
	}
	decision.SelectedAccountID = selection.Account.ID
	return selection, decision, nil
}

// RecheckOpenAIHTTPRecoveryAccountFromDB reads the selected row and shadow parent
// after admission. Ordinary queued requests retain their existing snapshot use.
func (s *OpenAIGatewayService) RecheckOpenAIHTTPRecoveryAccountFromDB(ctx context.Context, account *Account, req OpenAIAccountScheduleRequest) (*Account, error) {
	ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	ctx = s.withOpenAIGroupPrivacyRequirement(ctx, req.GroupID)
	ctx = withOpenAIHTTPRecoveryExplicitImageSize(ctx)
	mapping := s.readOpenAIHTTPRecoveryChannelMapping(ctx, req)
	req.HTTPRecoveryModel = req.HTTPRecoveryModel.WithChannelMapping(mapping)
	platformRestricted, _ := s.ReadOpenAIHTTPRecoveryChannelRestrictionForMapping(ctx, nil, req, mapping)
	if platformRestricted {
		return nil, nil
	}
	latest, err := s.recheckSelectedOpenAIAccountFromDBBeforeProfitWithError(
		ctx,
		account,
		req.GroupID,
		PlatformOpenAI,
		req.RequestedModel,
		req.RequireCompact,
		req.RequiredCapability,
		openAIAccountRecheckHTTPRecovery,
	)
	if err != nil || latest == nil {
		return nil, err
	}
	if !IsOpenAIDeviceHTTPRecoveryAccount(latest) {
		return nil, nil
	}
	if mapping.BillingModelSource == BillingModelSourceUpstream {
		_, accountRestricted := s.ReadOpenAIHTTPRecoveryChannelRestrictionForMapping(ctx, latest, req, mapping)
		if accountRestricted {
			return nil, nil
		}
	}
	if vetoed, _ := openAIProfitControlVetoReason(ctx, latest); vetoed {
		return nil, nil
	}
	return latest, nil
}

func withOpenAIHTTPRecoveryExplicitImageSize(ctx context.Context) context.Context {
	size, routed := openAIImageSizeRoutingFromContext(ctx)
	if !routed {
		return ctx
	}
	tier, explicit := ClassifyImageBillingTier(size)
	if !explicit {
		return ctx
	}
	return context.WithValue(ctx, openAIImageSizePassCtxKey{}, &openAIImageSizePass{tier: tier})
}

// readAndValidateOpenAIHTTPRecoverySource compares the provider's actual source and
// then reads both current rows at the recovery checkpoint. Ordinary attempts
// keep their existing cache and read-failure behavior.
func (s *OpenAIGatewayService) readAndValidateOpenAIHTTPRecoverySource(ctx context.Context, actual *OpenAIResultSource) error {
	expected := openAIHTTPRecoveryExpectedSource(ctx)
	if expected == nil {
		return nil
	}
	if actual == nil {
		return errOpenAIDeviceRefreshStateChanged
	}
	if err := validateOpenAIHTTPRecoveryParsedCredentials(ctx, actual.Selected, actual.Credential); err != nil {
		return err
	}
	selected, err := s.accountRepo.GetByID(ctx, actual.Selected.ID)
	if errors.Is(err, ErrAccountNotFound) {
		return errOpenAIDeviceRefreshStateChanged
	}
	if err != nil {
		return wrapOpenAIHTTPRecoveryReadError(ctx, fmt.Errorf("read HTTP recovery selected account: %w", err))
	}
	if selected == nil {
		return errOpenAIDeviceRefreshStateChanged
	}
	if err := validateOpenAIHTTPRecoverySelectedAccount(ctx, selected); err != nil {
		return err
	}
	credential := selected
	if actual.Credential.ID != selected.ID {
		credential, err = s.accountRepo.GetByID(ctx, actual.Credential.ID)
		if errors.Is(err, ErrAccountNotFound) {
			return errOpenAIDeviceRefreshStateChanged
		}
		if err != nil {
			return wrapOpenAIHTTPRecoveryReadError(ctx, fmt.Errorf("read HTTP recovery credential account: %w", err))
		}
		if credential == nil {
			return errOpenAIDeviceRefreshStateChanged
		}
	}
	return validateOpenAIHTTPRecoveryParsedCredentials(ctx, selected, credential)
}

func deviceHTTPCapacity(status int, headers http.Header, body []byte, message string) bool {
	if message == "" {
		message = extractUpstreamErrorMessage(body)
	}
	if isOpenAIContextWindowError(message, body) {
		return false
	}
	if isOpenAIHTTPUpstreamAccessStateError(status, message, body) {
		return false
	}
	if openAIStreamErrorDescriptionIsPolicyRejection(openAIStreamErrorDescription(body, message)) {
		return false
	}
	if status == http.StatusTooManyRequests {
		disposition, _ := classifyOpenAIOAuth429(headers, body)
		if disposition != openAIOAuth429Transient {
			return false
		}
	}
	if isOpenAIRequestScopedCapacityShed(message, body) {
		return true
	}
	for _, candidate := range []string{
		message,
		gjson.GetBytes(body, "error.message").String(),
		gjson.GetBytes(body, "response.error.message").String(),
	} {
		lower := strings.ToLower(candidate)
		if strings.Contains(lower, "selected model is at capacity") || strings.Contains(lower, "model is overloaded") {
			return true
		}
	}
	return false
}

func (s *OpenAIGatewayService) openAIStreamTerminalShouldFailoverForSource(ctx context.Context, source *OpenAIResultSource, account *Account, terminalType string, headers http.Header, payload []byte, message string) bool {
	shouldFailover := openAIStreamFailedEventShouldFailover(payload, message)
	if terminalType == "error" {
		shouldFailover = openAIStreamErrorEventShouldFailover(payload, message)
	}
	if shouldFailover {
		return true
	}
	if !openAIHTTPRecoveryEnabled(ctx, source, account) {
		return false
	}
	if hit, _, _ := detectOpenAICyberPolicy(payload); hit {
		return false
	}
	statusCode := openAIStreamFailureStatus(payload, message)
	if statusCode == http.StatusForbidden && !openAIStream403AccountFailure(payload, message) {
		return false
	}
	return deviceHTTPCapacity(statusCode, headers, payload, message)
}
