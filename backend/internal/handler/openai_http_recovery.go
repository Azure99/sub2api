package handler

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// openAIHTTPRecoveryHasDeviceSource uses the credential captured by this attempt;
// a selected device shadow can still have an excluded AgentIdentity parent.
func openAIHTTPRecoveryHasDeviceSource(source *service.OpenAIResultSource) bool {
	if source == nil || source.Credential == nil {
		return false
	}
	if !service.IsOpenAIDeviceHTTPRecoveryAccount(source.Selected) {
		return false
	}
	return !source.Credential.IsOpenAIAgentIdentity()
}

func openAIHTTPRecoveryStreamHasOnlyHeartbeats(c *gin.Context, failure *service.UpstreamFailoverError) bool {
	if failure == nil || !openAIHTTPRecoveryHasDeviceSource(failure.ResultSource) {
		return false
	}
	if c == nil || c.Writer == nil {
		return false
	}
	return c.Writer.Written() && service.OpenAICompactKeepaliveAdjustedWrittenSize(c) < 0
}

type openAIHTTPRecoveryCounts struct {
	RequestTimeout     int
	Capacity           int
	CapacityPhaseEnded bool
}

type openAIHTTPRecovery struct {
	Attempt         service.OpenAIHTTPAttempt
	Counts          map[int64]openAIHTTPRecoveryCounts
	TargetAccountID int64
	Failure         *service.UpstreamFailoverError
}

// These references are the existing endpoint loop state, not a second budget.
type openAIHTTPRecoveryLoopState struct {
	FailedAccountIDs      map[int64]struct{}
	LastFailure           **service.UpstreamFailoverError
	SwitchCount           *int
	MaxSwitches           int
	OAuth429FailoverState *service.OpenAIOAuth429FailoverState
}

func (r *openAIHTTPRecovery) acquireAccountSlot(
	attemptCtx context.Context,
	h *OpenAIGatewayHandler,
	c *gin.Context,
	selection *service.AccountSelectionResult,
	request service.OpenAIAccountScheduleRequest,
	reqStream bool,
	streamStarted *bool,
	reqLog *zap.Logger,
	writeError openAISlotErrorWriter,
) (func(), openAISlotAcquireResult, error) {
	mode := openAISlotAdmissionOfficial
	if r.TargetAccountID > 0 {
		mode = openAISlotAdmissionHTTPRecovery
	}
	release, result := h.acquireOpenAIAccountSlot(c, request.GroupID, request.SessionHash, selection, reqStream, streamStarted, reqLog, writeError, mode)
	if r.TargetAccountID == 0 || result != openAISlotAcquireOK {
		return release, result, nil
	}
	ctx := r.context(service.ContextWithSelectionProfitGate(attemptCtx, selection))
	latest, err := h.gatewayService.RecheckOpenAIHTTPRecoveryAccountFromDB(ctx, selection.Account, request)
	if err != nil {
		release()
		return nil, openAISlotAcquireFailed, err
	}
	if latest == nil {
		release()
		return nil, openAISlotAcquireRecoveryUnavailable, nil
	}
	selection.Account = latest
	return release, openAISlotAcquireOK, nil
}

// finishTargetAndAdvanceFailover clears the phase and advances the existing loop only
// when the latest semantic error permits another account.
func (r *openAIHTTPRecovery) finishTargetAndAdvanceFailover(h *OpenAIGatewayHandler, failover openAIHTTPRecoveryLoopState) openAIHTTPRecoveryAction {
	accountID := r.TargetAccountID
	r.TargetAccountID = 0
	if r.Failure.DeviceHTTPRequestTimeout || *failover.SwitchCount >= failover.MaxSwitches {
		return openAIHTTPRecoveryStop
	}
	if h.gatewayService.ShouldStopOpenAIHTTPRecoveryFailover(nil, r.Failure, *failover.SwitchCount+1, failover.OAuth429FailoverState) {
		return openAIHTTPRecoveryStop
	}
	failover.FailedAccountIDs[accountID] = struct{}{}
	*failover.LastFailure = r.Failure
	*failover.SwitchCount = *failover.SwitchCount + 1
	h.gatewayService.RecordOpenAIAccountSwitch()
	return openAIHTTPRecoveryFailover
}

type openAIHTTPRecoveryAction int

const (
	openAIHTTPRecoveryOfficial openAIHTTPRecoveryAction = iota
	openAIHTTPRecoveryRetry
	openAIHTTPRecoveryStop
	openAIHTTPRecoveryFailover
)

func (r *openAIHTTPRecovery) context(ctx context.Context) context.Context {
	var expectedSource *service.OpenAIResultSource
	if r.TargetAccountID > 0 && r.Failure != nil {
		expectedSource = r.Failure.ResultSource
	}
	return service.WithOpenAIHTTPAttempt(ctx, &r.Attempt, expectedSource)
}

// finishTargetAfterSourceValidationError runs before account failure reporting.
// A source replacement follows the last real upstream error; a database read
// failure is reported as infrastructure failure without consuming another retry.
func (r *openAIHTTPRecovery) finishTargetAfterSourceValidationError(h *OpenAIGatewayHandler, err error, failover openAIHTTPRecoveryLoopState) (openAIHTTPRecoveryAction, error) {
	if r.TargetAccountID == 0 || err == nil {
		return openAIHTTPRecoveryOfficial, nil
	}
	var readFailure *service.OpenAIHTTPRecoveryReadError
	if errors.As(err, &readFailure) {
		return openAIHTTPRecoveryStop, readFailure
	}
	if !service.IsOpenAIHTTPRecoverySourceChanged(err) {
		return openAIHTTPRecoveryOfficial, nil
	}
	return r.finishTargetAndAdvanceFailover(h, failover), nil
}

// planAndConsumeRetry allocates an extra attempt from the row and error budget.
// Only the latest error determines whether a target may be abandoned.
func (r *openAIHTTPRecovery) planAndConsumeRetry(account *service.Account, failure *service.UpstreamFailoverError) (openAIHTTPRecoveryAction, time.Duration) {
	r.TargetAccountID = 0
	if !service.IsOpenAIDeviceHTTPRecoveryAccount(account) {
		return openAIHTTPRecoveryOfficial, 0
	}
	capacity := failure.DeviceHTTPCapacity
	if !capacity && !failure.DeviceHTTPRequestTimeout {
		return openAIHTTPRecoveryOfficial, 0
	}
	r.Failure = failure
	if !failure.RetryableOnSameAccount {
		if !capacity {
			return openAIHTTPRecoveryStop, 0
		}
		return openAIHTTPRecoveryFailover, 0
	}
	if r.Counts == nil {
		r.Counts = make(map[int64]openAIHTTPRecoveryCounts)
	}
	counts := r.Counts[account.ID]
	var delay time.Duration
	if !capacity {
		if counts.RequestTimeout >= 1 {
			return openAIHTTPRecoveryStop, 0
		}
		counts.RequestTimeout++
		delay = 500 * time.Millisecond
	} else if account.ID == r.Attempt.FirstAccountID {
		intervals := [...]time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
		if counts.Capacity >= len(intervals) {
			return openAIHTTPRecoveryFailover, 0
		}
		delay = intervals[counts.Capacity]
		counts.Capacity++
		if failure.UpstreamRetryAfter > delay {
			delay = failure.UpstreamRetryAfter
		}
	} else {
		intervals := [...]time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
		if counts.Capacity >= len(intervals) {
			return openAIHTTPRecoveryFailover, 0
		}
		delay = intervals[counts.Capacity]
		counts.Capacity++
		if failure.UpstreamRetryAfter > 0 {
			delay = failure.UpstreamRetryAfter
			if delay > 8*time.Second {
				delay = 8 * time.Second
			}
		}
	}
	r.Counts[account.ID] = counts
	r.TargetAccountID = account.ID
	return openAIHTTPRecoveryRetry, delay
}

// genericLoopState refers to the generic endpoint's existing failover state.
// Messages may create another state after its normal fallback-group transition;
// the request's HTTP attempt and row counters remain on openAIHTTPRecovery.
func genericOpenAIHTTPRecoveryLoopState(state *FailoverState) openAIHTTPRecoveryLoopState {
	return openAIHTTPRecoveryLoopState{
		FailedAccountIDs: state.FailedAccountIDs,
		LastFailure:      &state.LastFailoverErr,
		SwitchCount:      &state.SwitchCount,
		MaxSwitches:      state.MaxSwitches,
	}
}

func (r *openAIHTTPRecovery) finishGenericTargetAndAdvanceFailover(h *GatewayHandler, state *FailoverState) openAIHTTPRecoveryAction {
	accountID := r.TargetAccountID
	action := r.finishTargetAndAdvanceFailover(h.openAIHandler, genericOpenAIHTTPRecoveryLoopState(state))
	if action == openAIHTTPRecoveryFailover {
		r.recordGenericCapacityExitAndCacheBilling(state, accountID)
	}
	return action
}

// consumeGenericForwardFailure shares the device budgets with the dedicated
// endpoints. Other platforms and ordinary OpenAI failures still use FailoverState.
func (r *openAIHTTPRecovery) consumeGenericForwardFailure(
	ctx context.Context,
	h *GatewayHandler,
	state *FailoverState,
	account *service.Account,
	forwardErr error,
) (openAIHTTPRecoveryAction, error) {
	if err := ctx.Err(); err != nil {
		return openAIHTTPRecoveryStop, err
	}
	action, validationErr := r.finishTargetAfterSourceValidationError(h.openAIHandler, forwardErr, genericOpenAIHTTPRecoveryLoopState(state))
	if validationErr != nil {
		return action, validationErr
	}
	if action != openAIHTTPRecoveryOfficial {
		if action == openAIHTTPRecoveryFailover {
			r.recordGenericCapacityExitAndCacheBilling(state, account.ID)
		}
		return action, nil
	}
	var failure *service.UpstreamFailoverError
	if !errors.As(forwardErr, &failure) {
		return openAIHTTPRecoveryOfficial, nil
	}
	action, delay := r.planAndConsumeRetry(account, failure)
	if action == openAIHTTPRecoveryOfficial {
		return action, nil
	}
	state.LastFailoverErr = failure
	if needForceCacheBilling(state.hasBoundSession, failure, action == openAIHTTPRecoveryRetry) {
		state.ForceCacheBilling = true
	}
	if action == openAIHTTPRecoveryRetry {
		if !sleepWithContext(ctx, delay) {
			return openAIHTTPRecoveryStop, ctx.Err()
		}
		return action, nil
	}
	if action == openAIHTTPRecoveryStop {
		return action, nil
	}
	r.TargetAccountID = account.ID
	return r.finishGenericTargetAndAdvanceFailover(h, state), nil
}

func (r *openAIHTTPRecovery) recordGenericCapacityExitAndCacheBilling(state *FailoverState, accountID int64) {
	if r.Failure.DeviceHTTPCapacity {
		if r.Counts == nil {
			r.Counts = make(map[int64]openAIHTTPRecoveryCounts)
		}
		counts := r.Counts[accountID]
		counts.CapacityPhaseEnded = true
		r.Counts[accountID] = counts
	}
	const sameAccountRetry = false
	if needForceCacheBilling(state.hasBoundSession, r.Failure, sameAccountRetry) {
		state.ForceCacheBilling = true
	}
}

// handleGenericSelectionExhausted preserves ordinary platform backoff while
// keeping device rows whose capacity phase already ended out of this request.
func (r *openAIHTTPRecovery) handleGenericSelectionExhausted(ctx context.Context, state *FailoverState) FailoverAction {
	hasEndedCapacity := false
	hasOrdinaryBackoffCandidate := false
	for accountID := range state.FailedAccountIDs {
		if r.Counts[accountID].CapacityPhaseEnded {
			hasEndedCapacity = true
			continue
		}
		if _, vetoed := state.profitVetoedAccountIDs[accountID]; !vetoed {
			hasOrdinaryBackoffCandidate = true
		}
	}
	if hasEndedCapacity && !hasOrdinaryBackoffCandidate {
		return FailoverExhausted
	}
	action := state.HandleSelectionExhausted(ctx)
	if action == FailoverContinue {
		for accountID, counts := range r.Counts {
			if counts.CapacityPhaseEnded {
				state.FailedAccountIDs[accountID] = struct{}{}
			}
		}
	}
	return action
}
