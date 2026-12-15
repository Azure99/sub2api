package repository

import (
	"context"
	"reflect"
	"time"

	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// ApplyOpenAIDeviceSchedulingThreshold treats the candidate only as a row and
// parent binding. Persisted quota and credentials are read together under lock.
// A changed binding keeps this call's conservative filter without adding a pause.
func (r *accountRepository) ApplyOpenAIDeviceSchedulingThreshold(ctx context.Context, accountID int64, parentID *int64, thresholds map[string]int) (source *service.OpenAIResultSource, blocked bool, err error) {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return nil, true, err
	}
	defer rollbackOpenAIResultWrite(tx, &err)
	credentialID := accountID
	if parentID != nil {
		credentialID = *parentID
	}
	rows, err := tx.Client().Account.Query().Where(dbaccount.IDIn(accountID, credentialID)).
		Order(dbaccount.ByID()).ForUpdate().All(ctx)
	if err != nil {
		return nil, true, err
	}
	var selected, credential *service.Account
	for _, row := range rows {
		current := accountEntityToService(row)
		if row.ID == accountID {
			selected = current
		}
		if row.ID == credentialID {
			credential = current
		}
	}
	if selected == nil || credential == nil || !reflect.DeepEqual(selected.ParentAccountID, parentID) {
		return nil, true, nil
	}
	if !selected.IsOpenAIOAuth() || selected.GetCodexFingerprintMode() != "device" ||
		!credential.IsOpenAIOAuth() || credential.GetCodexFingerprintMode() != "device" || credential.IsShadow() || credential.IsOpenAIAgentIdentity() {
		return nil, true, nil
	}
	if !selected.IsActive() || !selected.Schedulable {
		return nil, false, nil
	}
	now := time.Now().UTC()
	decision := service.EvaluateAccountSchedulingThreshold(selected, thresholds, now)
	if !decision.ShouldPause || decision.Until == nil || !decision.Until.After(now) {
		return nil, false, nil
	}
	reason := service.BuildDetailedAccountSchedulingThresholdReason(service.AccountSchedulingThresholdReasonInput{
		Platform:         decision.Platform,
		Window:           decision.Window,
		Scope:            decision.Scope,
		ThresholdPercent: decision.ThresholdPercent,
		UsedPercent:      decision.UsedPercent,
		Until:            *decision.Until,
		Now:              now,
	})
	if service.AccountHasSameSchedulingThresholdPause(selected, *decision.Until, reason) {
		return nil, true, nil
	}
	if !selected.IsSchedulable() {
		return nil, false, nil
	}
	changed, err := setOpenAIResultPenaltyCooldown(ctx, tx, accountID, *decision.Until, reason)
	if err != nil {
		return nil, true, err
	}
	if _, err = r.commitOpenAIResultWrite(ctx, tx, accountID, changed); err != nil {
		return nil, true, err
	}
	selected.TempUnschedulableUntil = decision.Until
	selected.TempUnschedulableReason = reason
	return &service.OpenAIResultSource{
		Selected:   selected,
		Credential: credential,
	}, true, nil
}
