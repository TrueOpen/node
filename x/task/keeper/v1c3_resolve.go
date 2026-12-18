package keeper

import (
	"context"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: deadlines, the two-thirds aggregation, the reference
// arbitration and the verification fees of a panel.

// v1JudgeSnapshot freezes the judge configuration of a model (M1).
func (k Keeper) v1JudgeSnapshot(ctx context.Context, modelID []byte) (types.V1JudgeSnapshotV1, error) {
	hub, ok := k.v1Hub()
	if !ok {
		return types.V1JudgeSnapshotV1{}, fmt.Errorf("the Hub keeper does not support the V1 audit")
	}
	config, found, err := hub.GetModelAuditConfig(ctx, modelID)
	if err != nil {
		return types.V1JudgeSnapshotV1{}, err
	}
	return types.V1JudgeSnapshotOf(config, found), nil
}

// v1PanelJudgeConfig derives the judge of a task: the judge configuration
// frozen on its panel when the task was sampled (M1) and the frozen
// profile's metric specification.
func (k Keeper) v1PanelJudgeConfig(ctx context.Context, panel types.V1PanelAssignmentState) (types.V1JudgeConfig, error) {
	if panel.Judge == nil {
		return types.V1JudgeConfig{}, errorsmod.Wrap(types.ErrInvariantBroken, "V1 panel without a frozen judge configuration")
	}
	core, err := k.TaskCore.Get(ctx, types.NewTaskKey(panel.TaskId))
	if err != nil {
		return types.V1JudgeConfig{}, err
	}
	profile, found := k.hubKeeper.GetProfileState(sdk.UnwrapSDKContext(ctx), core.ModelId, core.ProfileVersion)
	if !found {
		return types.V1JudgeConfig{}, fmt.Errorf("frozen profile is unavailable")
	}
	snapshot := profile.ExecutionSnapshot
	cfg := types.V1JudgeConfigFromSnapshot(*panel.Judge, snapshot.VerificationProfile.Metrics, snapshot.VerificationThresholds)
	// I8: the frozen profile's judgment function selects the logprob judgment.
	cfg.AnomalyBudget = shared.IsAnomalyBudgetJudgment(snapshot.VerificationProfile.JudgmentFunctionVersion)
	return cfg, nil
}

func v1SampleOf(vote types.V1PanelVoteState) types.V1Sample {
	return types.V1Sample{
		MetricSummary: vote.MetricSummary, PrimaryMetrics: vote.PrimaryMetricsFp_1E6,
		IsolatedPositionBreach: vote.IsolatedPositionBreach, BillingCheckVerdict: vote.BillingCheckVerdict,
		VerifiedBillingUnits: vote.VerifiedBillingUnits, IsReference: vote.IsReference,
	}
}

// v1PanelDue handles a panel whose next deadline has come.
func (k Keeper) v1PanelDue(ctx context.Context, taskKey types.TaskKey, dueHeight, height uint64) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return k.V1C3.PanelDue.Remove(ctx, types.NewDeadlineIndexKey(dueHeight, taskKey))
	}
	if err != nil {
		return err
	}
	if panel.NextDueHeight != dueHeight {
		// A stale index entry.
		return k.V1C3.PanelDue.Remove(ctx, types.NewDeadlineIndexKey(dueHeight, taskKey))
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	if v1StepSeedPending(panel) {
		// Waiting for the step seed: no window runs yet (CHAINFIX1 round 2).
		return k.v1PanelSeedDue(ctx, panel, taskKey, params, height)
	}
	oldDue := panel.NextDueHeight
	// Verifier-side outage pause (C1): the window moves by the pause, or the
	// task closes without fault once the pause outruns the allowance.
	due, outcome, err := k.V1ExtendVerifierSideWindow(ctx, taskKey, panel.NextDueHeight)
	if err != nil {
		return err
	}
	switch outcome {
	case V1WindowExtended:
		shift := due - panel.NextDueHeight
		if err := k.v1ShiftPanelDeadlines(ctx, &panel, shift); err != nil {
			return err
		}
		return k.v1SavePanel(ctx, panel, oldDue)
	case V1WindowUnverifiedTimeout:
		return k.v1PanelConcludeUnverified(ctx, panel, false)
	}
	switch panel.Stage {
	case types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE:
		return k.v1PanelConcludeUnverified(ctx, panel, true)
	case types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING:
	default:
		panel.NextDueHeight = 0
		return k.v1SavePanel(ctx, panel, oldDue)
	}
	if !panel.EarlyRevealOpen {
		votes, err := k.v1PanelVotes(ctx, panel.TaskId)
		if err != nil {
			return err
		}
		for _, vote := range votes {
			if v1IsOccupant(panel, vote) && len(vote.CommitHash) == 0 && vote.CommitDeadlineHeight <= height {
				if err := k.v1MissSeat(ctx, &panel, vote, params, height); err != nil {
					return err
				}
			}
		}
		if panel.BackupCommitDeadlineHeight == 0 || height < panel.BackupCommitDeadlineHeight {
			// The primary commit deadline: wake substitutes for the seats
			// vacated now. Past the substitute deadline nobody is woken.
			if err := k.v1ActivateBackups(ctx, &panel, params, height); err != nil {
				return err
			}
		}
		if panel.BackupCommitDeadlineHeight > height {
			// A substitute (woken now, or earlier by a false material
			// report) is still inside its commit window.
			panel.NextDueHeight = panel.BackupCommitDeadlineHeight
			return k.v1SavePanel(ctx, panel, oldDue)
		}
		if err := k.v1OpenReveals(ctx, &panel, height); err != nil {
			return err
		}
		if err := k.v1SavePanel(ctx, panel, oldDue); err != nil {
			return err
		}
		return k.v1PanelMaybeResolve(ctx, taskKey, height, false)
	}
	return k.v1PanelMaybeResolve(ctx, taskKey, height, true)
}

// v1ShiftPanelDeadlines moves every open deadline of a panel by shift.
func (k Keeper) v1ShiftPanelDeadlines(ctx context.Context, panel *types.V1PanelAssignmentState, shift uint64) error {
	for _, deadline := range []*uint64{&panel.PrimaryCommitDeadlineHeight, &panel.BackupCommitDeadlineHeight,
		&panel.VerifyDeadlineHeight, &panel.ReferenceArbDeadlineHeight, &panel.NextDueHeight} {
		if *deadline == 0 {
			continue
		}
		next, overflow := checkedHeightAdd(*deadline, shift)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "extended panel deadline overflows")
		}
		*deadline = next
	}
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	for _, vote := range votes {
		if vote.CommitDeadlineHeight == 0 || len(vote.CommitHash) != 0 || vote.Missed {
			continue
		}
		next, overflow := checkedHeightAdd(vote.CommitDeadlineHeight, shift)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "extended commit deadline overflows")
		}
		vote.CommitDeadlineHeight = next
		if err := k.v1SetVote(ctx, vote); err != nil {
			return err
		}
	}
	return nil
}

// v1PanelMaybeResolve aggregates the panel once every committed seat has
// revealed, or at the verify deadline (final): a committed seat that did not
// reveal is then judged by R3-01 / R4-1.
func (k Keeper) v1PanelMaybeResolve(ctx context.Context, taskKey types.TaskKey, height uint64, final bool) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING || !panel.EarlyRevealOpen {
		return nil
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	var revealed, unrevealed []types.V1PanelVoteState
	for _, vote := range votes {
		switch {
		case vote.Revealed:
			revealed = append(revealed, vote)
		case len(vote.CommitHash) != 0 && !vote.Missed:
			unrevealed = append(unrevealed, vote)
		}
	}
	if !final && len(unrevealed) > 0 {
		return nil
	}
	// I4 item 4: the reveal that completes the panel (or the verify deadline)
	// concludes the audit: aggregation, faults, the reference hand-off or the
	// settlement and the seat fees. That work is bounded (at most 5 vote rows,
	// 6 fees, ledgers trimmed to 64) and runs under an infinite gas meter, so
	// the closing reveal does not pay for the whole panel and no reveal has to
	// reserve gas for a close its simulation cannot see. Everything above (the
	// reveal itself and the decision to close) stays metered.
	return v1RunUnmetered(ctx, func(ctx context.Context) error {
		return k.v1PanelResolve(ctx, panel, params, revealed, unrevealed, height)
	})
}

// v1PanelResolve is the closing half of v1PanelMaybeResolve: every committed
// seat revealed (or the deadline passed, final).
func (k Keeper) v1PanelResolve(ctx context.Context, panel types.V1PanelAssignmentState, params types.TaskParamsV1,
	revealed, unrevealed []types.V1PanelVoteState, height uint64,
) error {
	cfg, err := k.v1PanelJudgeConfig(ctx, panel)
	if err != nil {
		return err
	}
	samples := make([]types.V1Sample, len(revealed))
	verdicts := make([]types.V1SampleVerdictV1, len(revealed))
	for i, vote := range revealed {
		samples[i], verdicts[i] = v1SampleOf(vote), vote.SampleVerdict
	}
	agg := cfg.AggregateV1Panel(samples, verdicts, panel.IsReferenceMajority)
	excused, err := k.v1PanelExcused(ctx, panel)
	if err != nil {
		return err
	}
	// H4: a commit that never had a block to reveal in is no fault.
	noRevealWindow := panel.RevealOpenHeight >= panel.VerifyDeadlineHeight
	// R3-01 (a)-(d) with R4-1: an unrevealed commit is escalated only when
	// the other reveals deviate or their billing checks disagree; too few
	// reveals alone, or a tier split alone, is a miss.
	for _, vote := range unrevealed {
		vote.Missed = true
		if err := k.v1ReleaseSeat(ctx, &vote); err != nil {
			return err
		}
		if err := k.v1SetVote(ctx, vote); err != nil {
			return err
		}
		if excused || vote.IsReference || noRevealWindow {
			continue
		}
		if err := k.v1FaultUnrevealed(ctx, vote.Verifier, panel.TaskId, agg.Disagree, params, height); err != nil {
			return err
		}
	}
	if !agg.Conclude {
		oldDue := panel.NextDueHeight
		if err := k.v1PanelToReference(ctx, &panel, agg.ReferReason, params, height); err != nil {
			return err
		}
		return k.v1SavePanel(ctx, panel, oldDue)
	}
	wrong := make(map[int]bool, len(agg.WrongVoters))
	for _, index := range agg.WrongVoters {
		wrong[index] = true
		if revealed[index].IsReference {
			continue
		}
		if err := k.v1FaultWrongVote(ctx, revealed[index].Verifier, panel.TaskId, revealed[index].CommitHeight, params, height); err != nil {
			return err
		}
	}
	var paid []types.V1PanelVoteState
	for index, vote := range revealed {
		if !wrong[index] {
			paid = append(paid, vote)
		}
	}
	// H1: the units the agreeing reveals measured (the reference reveals' on
	// a reference-majority panel); a reveal off by more than the tolerance
	// sent the task to the reference group or was a wrong vote.
	return k.v1PanelConclude(ctx, panel, types.V1ConclusionOf(agg.Verdict), paid, "", agg.Units)
}

// v1PanelConcludeUnverified closes a task as UNVERIFIED_TIMEOUT: the
// reference group did not arbitrate in time (fromReference), or the outage
// outran the extension allowance. Nobody is judged a wrong voter; every
// revealed seat is paid (§14).
func (k Keeper) v1PanelConcludeUnverified(ctx context.Context, panel types.V1PanelAssignmentState, fromReference bool) error {
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	var paid []types.V1PanelVoteState
	for _, vote := range votes {
		if vote.Revealed {
			paid = append(paid, vote)
		}
	}
	if fromReference {
		if err := k.v1BacklogReferenceTimeout(ctx, panel.ModelId, panel.RequiredEnvClassId); err != nil {
			return err
		}
	}
	return k.v1PanelConclude(ctx, panel, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, paid, "", 0)
}

// v1PanelConclude pays the seats and, when referenceOperator is set, the
// reference arbitration, and applies the conclusion through C1. The panel
// is released by the conclusion hook (OnAuditClosed).
func (k Keeper) v1PanelConclude(ctx context.Context, panel types.V1PanelAssignmentState, conclusion types.AuditConclusionV1,
	paid []types.V1PanelVoteState, referenceOperator string, units uint64,
) error {
	slot, reference, err := k.v1PanelFees(ctx, panel)
	if err != nil {
		return err
	}
	var fees []V1VerifierFee
	for _, vote := range paid {
		fee, err := k.v1VerifierFee(ctx, vote.Verifier, slot)
		if err != nil {
			return err
		}
		fees = append(fees, fee)
	}
	if referenceOperator != "" {
		fee, err := k.v1VerifierFee(ctx, referenceOperator, reference)
		if err != nil {
			return err
		}
		fees = append(fees, fee)
	}
	if err := emitTypedEvent(ctx, &types.EventV1PanelConcluded{
		TaskId: v1CloneBytes(panel.TaskId), Conclusion: conclusion, ByReference: referenceOperator != "", ReferenceOperator: referenceOperator,
	}); err != nil {
		return err
	}
	return k.ApplyV1AuditConclusion(ctx, panel.TaskId, V1AuditOutcome{Conclusion: conclusion, VerifiedUnits: units, Fees: fees})
}

// v1VerifierFee is one seat or arbitration fee, paid to the operator's
// revenue recipient when it set one.
func (k Keeper) v1VerifierFee(ctx context.Context, operator string, gross uint64) (V1VerifierFee, error) {
	beneficiary := operator
	if hub, err := k.v1C3Hub(); err == nil {
		bond, exists, err := hub.V1VerifierBond(ctx, operator)
		if err != nil {
			return V1VerifierFee{}, err
		}
		if exists && bond.RevenueRecipientAddress != "" {
			beneficiary = bond.RevenueRecipientAddress
		}
	}
	return V1VerifierFee{Verifier: operator, Beneficiary: beneficiary, Gross: gross}, nil
}

// v1PanelFees computes the gross seat fee S_slot and the reference
// arbitration fee V_ref of a task (C1 §3.4):
//
//	W      = the Worker's gross for the receipt's units at the task's price
//	S_slot = floor(floor(W * eff_panel_verify_ratio_bps / 10000) / 3)
//	V_ref  = floor(3 * S_slot * reference_arb_fee_bps_of_panel / 10000)
//
// eff_panel_verify_ratio_bps is the model's panel_verify_ratio_bps, or
// floor(verify_ratio_bps * 10000 / tier3_audit_rate_bps) when it is 0, at
// most ModelAuditPanelVerifyRatioMaxBps (50,000) either way (L2).
func (k Keeper) v1PanelFees(ctx context.Context, panel types.V1PanelAssignmentState) (slot, reference uint64, err error) {
	taskKey := types.NewTaskKey(panel.TaskId)
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return 0, 0, err
	}
	infer, err := k.ReadInferReceipt(ctx, taskKey)
	if err != nil {
		return 0, 0, err
	}
	budget, err := k.TaskBudget.Get(ctx, taskKey)
	if err != nil {
		return 0, 0, err
	}
	gross, err := v1ReceiptGross(infer.GeneratedTokenCount, budget)
	if err != nil {
		return 0, 0, err
	}
	ratio := uint64(0)
	if hub, ok := k.v1Hub(); ok {
		if config, found, err := hub.GetModelAuditConfig(ctx, panel.ModelId); err != nil {
			return 0, 0, err
		} else if found {
			ratio = uint64(config.PanelVerifyRatioBps)
		}
	}
	var panelFee uint64
	if ratio == 0 && params.Verification.Tier3AuditRateBps != 0 && budget.FeeRuleVersion == types.TaskFeeRuleVersionV4 {
		// Fee rule 4: every task pays its verify share (a part of its compute
		// share) into the pool, so an audited task's panel is worth that share
		// scaled by the audit rate, within the same cap.
		share, err := types.TaskVerifyShareOfGross(budget, gross)
		if err != nil {
			return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
		}
		scaled, ok := mulDivFloorRound(share, uint64(types.BasisPointsMaximum), uint64(params.Verification.Tier3AuditRateBps))
		capped, okCap := mulDivFloorRound(gross, uint64(hubtypes.ModelAuditPanelVerifyRatioMaxBps), uint64(types.BasisPointsMaximum))
		if !ok || !okCap {
			return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "panel fee overflows")
		}
		panelFee = min(scaled, capped)
	} else {
		if ratio == 0 && params.Verification.Tier3AuditRateBps != 0 {
			ratio = uint64(budget.VerifyRatioBpsSnapshot) * uint64(types.BasisPointsMaximum) / uint64(params.Verification.Tier3AuditRateBps)
		}
		ratio = min(ratio, uint64(hubtypes.ModelAuditPanelVerifyRatioMaxBps))
		var ok bool
		panelFee, ok = mulDivFloorRound(gross, ratio, uint64(types.BasisPointsMaximum))
		if !ok {
			return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "panel fee overflows")
		}
	}
	slot = panelFee / types.V1PanelPrimarySeats
	reference, ok := mulDivFloorRound(slot*types.V1PanelPrimarySeats, uint64(params.Verification.ReferenceArbFeeBpsOfPanel), uint64(types.BasisPointsMaximum))
	if !ok {
		return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "reference fee overflows")
	}
	return slot, reference, nil
}

// v1RunUnmetered runs fn under an infinite gas meter (I4 item 4). sdk.Context
// is a value: only the context handed to fn carries the infinite meter, the
// caller's context and meter are unchanged, so gas the caller consumes before
// and after fn is charged as usual and nothing fn consumes reaches the
// transaction's meter. The multistore, event manager and every other field
// are shared, so fn's writes and events are the caller's. Every node runs the
// same fn on the same state, so the gas the transaction reports is the same
// everywhere (deterministic). Only bounded work may run here.
func v1RunUnmetered(ctx context.Context, fn func(context.Context) error) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	return fn(sdk.WrapSDKContext(sdkCtx.WithGasMeter(storetypes.NewInfiniteGasMeter())))
}
