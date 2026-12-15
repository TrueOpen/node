package keeper

import (
	"bytes"
	"context"

	"cosmossdk.io/collections"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: applying an audit conclusion.
//
// A V1 task runs through the settlement pipeline every other task uses. Its
// round 1 has no Verifier, like an anchor-only round, and is closed by the
// conclusion instead of by a Verifier cluster:
//
//	UNSELECTED_PASS, PASS, UNVERIFIED_TIMEOUT        -> round PASS: the Worker is paid
//	GRAY, HARD_REJECT, WORKER_MATERIAL_EXPIRED       -> round NO_CONSENSUS: the user is refunded
//
// The settlement then moves the task's funds once, in the block of the
// conclusion. What a conclusion means for the Worker beyond this one task
// (gray window, escalation, bond penalties, batch forfeiture) is C2's and is
// reached through V1AuditHooks.OnAuditConcluded.

// isV1DrawAssignment recognizes the round-1 assignment of a V1 task.
func isV1DrawAssignment(assignment types.VerifierAssignmentState) bool {
	return isAnchorOnlyAssignment(assignment) && bytes.Equal(assignment.VerifierLegalSetHash, types.V1DrawRoundMarker)
}

// v1RoundResult is what the closed round 1 of a V1 task contributes to
// settlement: exactly what the conclusion wrote into it.
func v1RoundResult(closed types.VerificationRoundState) (roundCloseResult, error) {
	verdict, failure := closed.GetVerdict(), closed.GetFailureClass()
	zero := make([]byte, types.Hash32Len)
	valid := (verdict == types.TaskVerdict_TASK_VERDICT_PASS && failure == types.TaskFailureClass_TASK_FAILURE_CLASS_NONE) ||
		(verdict == types.TaskVerdict_TASK_VERDICT_NO_CONSENSUS && failure == types.TaskFailureClass_TASK_FAILURE_CLASS_INSUFFICIENT_VERIFIER)
	if !valid || !bytes.Equal(closed.GetResultReceiptRefsHash(), zero) || !bytes.Equal(closed.GetConsensusClusterHash(), zero) {
		return roundCloseResult{}, errorsmod.Wrap(types.ErrInvariantBroken, "closed V1 round does not reproduce its frozen commitments")
	}
	return roundCloseResult{
		Verdict: verdict, FailureClass: failure, GeneratedTokenCount: closed.GeneratedTokenCount,
		ResultReceiptRefsHash: zero, ConsensusClusterHash: append([]byte(nil), zero...),
		RoundFactsHash: append([]byte(nil), closed.GetRoundFactsHash()...),
	}, nil
}

// V1AuditOutcome is a conclusion with what the settlement needs from the
// audit: the quantity the Verifiers confirmed (PASS of a billing-pending task
// only) and the verification fees the audit pool owes.
type V1AuditOutcome struct {
	Conclusion    types.AuditConclusionV1
	VerifiedUnits uint64
	Fees          []V1VerifierFee
}

// ApplyV1AuditConclusion is the entry point of C2 and C3: it applies the
// conclusion of a sampled task. C1 itself applies UNSELECTED_PASS at the draw.
func (k Keeper) ApplyV1AuditConclusion(ctx context.Context, taskID []byte, outcome V1AuditOutcome) error {
	if len(taskID) != types.Hash32Len || outcome.Conclusion == types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS {
		return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "conclusion of a sampled task is required")
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	if err := k.v1ApplyConclusion(sdk.WrapSDKContext(cacheCtx), types.NewTaskKey(taskID), outcome); err != nil {
		return err
	}
	write()
	return nil
}

func (k Keeper) v1ApplyConclusion(ctx context.Context, taskKey types.TaskKey, outcome V1AuditOutcome) error {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "task has no V1 audit record")
	}
	if meta.DrawHeight == 0 || meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED {
		return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "task is not drawn or already has a conclusion")
	}
	infer, err := k.ReadInferReceipt(ctx, taskKey)
	if err != nil {
		return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "task has no receipt")
	}
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return err
	}
	budget, err := k.TaskBudget.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	// Verification fees pay the network fee at the rate the task froze.
	feeMaintenanceBps := budget.MaintenanceRateBpsSnapshot
	billingPending := meta.TriggerKind == types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING
	units, pay, hold := infer.GeneratedTokenCount, false, false
	switch outcome.Conclusion {
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS:
		if meta.Sampled || len(outcome.Fees) != 0 {
			return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "a sampled task cannot be settled as unselected")
		}
		pay = true
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS:
		pay = true
		if billingPending {
			// Billed at the quantity the audit confirmed, never above the receipt.
			units = min(units, outcome.VerifiedUnits)
			pay = units > 0
		}
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT:
		pay = true
		if billingPending {
			if meta.HasBuilderAttestation {
				// Nobody verified the quantity: the smaller of the two claims is billed.
				units = min(units, meta.AttestedBillingUnits)
				pay = units > 0
			} else {
				// No Task Builder figure at all: nothing trustworthy to bill.
				hold = true
			}
		}
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED:
	default:
		return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "conclusion is not registered")
	}
	if outcome.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS && !meta.Sampled {
		return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "task was not sampled")
	}
	meta.Conclusion = outcome.Conclusion
	if !v1ConclusionPaysWorker(outcome.Conclusion) {
		// C4: the Worker's material self-rescue gas is paid by the user only
		// when the Worker is paid; otherwise it goes back to the user.
		if err := k.v1ReverseSelfRescueGas(ctx, taskKey); err != nil {
			return err
		}
	}
	if hold {
		expire, overflow := checkedHeightAdd(height, params.Verification.BillingAttestMaxHoldBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "billing hold expiry overflows")
		}
		meta.SettlementHeldForBilling, meta.HoldExpireHeight = true, expire
		if err := k.V1.BillingHoldDue.Set(ctx, types.NewDeadlineIndexKey(expire, taskKey)); err != nil {
			return err
		}
		if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
			return err
		}
		// The Verifiers that revealed before the timeout are paid now; the
		// task's own funds stay in escrow until the hold is released.
		if err := k.v1PoolPayFees(ctx, taskKey, core.SessionId, outcome.Fees, feeMaintenanceBps, height); err != nil {
			return err
		}
		return k.v1RecordAuditSubsidy(ctx, meta, outcome.Fees, 0)
	}
	if err := k.v1SettleConcluded(ctx, taskKey, &meta, pay, units, height); err != nil {
		return err
	}
	if err := k.v1PoolPayFees(ctx, taskKey, core.SessionId, outcome.Fees, feeMaintenanceBps, height); err != nil {
		return err
	}
	// C2: what the pool paid for this audit beyond the user's verify share is
	// the period's subsidy, which a later cheat slash pays back.
	verifyIn := uint64(0)
	if pay && units > 0 {
		payable, err := v1PayableUnits(core.TaskType, budget, infer.GeneratedTokenCount, units)
		if err != nil {
			return err
		}
		gross, err := v1ReceiptGross(payable, budget)
		if err != nil {
			return err
		}
		share, ok := mulDivFloorRound(gross, uint64(budget.VerifyRatioBpsSnapshot), uint64(types.BasisPointsMaximum))
		if !ok {
			return errorsmod.Wrap(types.ErrInvariantBroken, "verify share overflows")
		}
		verifyIn = share
	}
	return k.v1RecordAuditSubsidy(ctx, meta, outcome.Fees, verifyIn)
}

// v1RecordAuditSubsidy adds max(0, fees paid - verify share in) to the
// Worker's subsidy of the task's period (C2 §3.1, WorkerPeriodAuditSubsidyState).
func (k Keeper) v1RecordAuditSubsidy(ctx context.Context, meta types.TaskAuditMetaState, fees []V1VerifierFee, verifyIn uint64) error {
	paid := uint64(0)
	for _, fee := range fees {
		paid = v1SaturatingAdd(paid, fee.Gross)
	}
	if paid <= verifyIn || meta.Worker == "" {
		return nil
	}
	worker, err := k.v1WorkerKey(meta.Worker)
	if err != nil {
		return err
	}
	key := collections.Join(worker, meta.DispatchPeriod)
	subsidy, err := k.V1C2.AuditSubsidy.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if errIsNotFound(err) {
		subsidy = types.WorkerPeriodAuditSubsidyState{
			Worker: meta.Worker, Period: meta.DispatchPeriod, PoolSubsidyPaid: shared.NewAmount(0), PoolSubsidyReimbursed: shared.NewAmount(0),
		}
	}
	before, err := shared.ParseAmount(subsidy.PoolSubsidyPaid)
	if err != nil {
		return err
	}
	subsidy.PoolSubsidyPaid = shared.NewAmount(v1SaturatingAdd(before, paid-verifyIn))
	return k.V1C2.AuditSubsidy.Set(ctx, key, subsidy)
}

// v1SettleConcluded closes round 1 on the conclusion, settles the task in
// this block, finishes the audit record and hands the conclusion to the hooks.
func (k Keeper) v1SettleConcluded(ctx context.Context, taskKey types.TaskKey, meta *types.TaskAuditMetaState, pay bool, units, height uint64) error {
	if err := k.v1SettleTask(ctx, taskKey, meta, pay, units, height); err != nil {
		return err
	}
	if err := emitTypedEvent(ctx, &types.EventTaskAuditConcluded{
		TaskId: append([]byte(nil), taskKey...), Worker: meta.Worker, Conclusion: meta.Conclusion, SettledUnits: meta.SettledUnits,
	}); err != nil {
		return err
	}
	return k.v1Hooks().OnAuditConcluded(ctx, *meta)
}

// v1SettleTask closes round 1, settles the task in this block and writes the
// audit record. With pay false the user is refunded in full and the Worker is
// paid nothing, without a fault.
//
// units is the task's billing quantity (milliseconds for a speech task); the
// round and the settlement carry the payable units v1CloseRoundOne derives
// from it, and SettledUnits keeps the billing quantity.
func (k Keeper) v1SettleTask(ctx context.Context, taskKey types.TaskKey, meta *types.TaskAuditMetaState, pay bool, units, height uint64) error {
	payable, err := k.v1CloseRoundOne(ctx, taskKey, *meta, pay, units, height)
	if err != nil {
		return err
	}
	inputs, err := k.loadSettlementInputs(ctx, taskKey, height)
	if err != nil {
		return err
	}
	if _, err := k.executeLoadedTaskSettlement(ctx, inputs, height); err != nil {
		return err
	}
	// The settlement deadline the round close scheduled has nothing left to do.
	if summary, err := k.TaskRoundSummary.Get(ctx, taskKey); err == nil {
		if params, err := k.ParamsForTask(ctx, taskKey); err == nil {
			if deadline, err := k.effectiveSettlementDeadline(ctx, taskKey, summary, params); err == nil {
				if err := k.SettlementDeadlineIndex.Remove(ctx, types.NewDeadlineIndexKey(deadline, taskKey)); err != nil {
					return err
				}
			}
		}
	}
	meta.ConclusionHeight = height
	meta.SettlementHeldForBilling = false
	if pay {
		meta.SettledUnits = units
		if err := k.v1BackfillRevenue(ctx, meta, inputs.Budget, payable); err != nil {
			return err
		}
	}
	return k.V1.AuditMeta.Set(ctx, taskKey, *meta)
}

// v1BackfillRevenue enters the verified revenue of a billing-pending task in
// the period's tree once the task is paid. A receipt that was entered as
// verified is never taken back out: the tree only grows.
func (k Keeper) v1BackfillRevenue(ctx context.Context, meta *types.TaskAuditMetaState, budget types.TaskBudgetState, units uint64) error {
	already, err := shared.ParseAmount(meta.FenwickRevenue)
	if err != nil || already != 0 || !meta.FenwickCounted {
		return err
	}
	priceBid, err := shared.ParseAmount(budget.PriceBid)
	if err != nil {
		return err
	}
	gross, ok := mulDivFloorRound(units, priceBid, 1_000_000)
	if !ok || gross == 0 {
		return nil
	}
	workerKey, err := k.sessionAddressToStore("worker_operator_address", meta.Worker)
	if err != nil {
		return err
	}
	if live, err := k.v1PeriodCountersLive(ctx, workerKey, meta.DispatchPeriod); err != nil || !live {
		return err
	}
	if err := k.v1FenwickAdd(ctx, workerKey, meta.DispatchPeriod, meta.DispatchSeq, 0, gross); err != nil {
		return err
	}
	meta.FenwickRevenue = shared.NewAmount(gross)
	return nil
}

// v1CloseRoundOne writes the round-1 skeleton of a V1 task and closes it on
// the conclusion. It mirrors finalizeAnchorOnlyRoundAtHeight: a round-1
// assignment that selects no Verifier, and a closed round with no challenge
// window. The assignment carries V1DrawRoundMarker so that settlement tells it
// from an anchor-only assignment.
func (k Keeper) v1CloseRoundOne(ctx context.Context, taskKey types.TaskKey, meta types.TaskAuditMetaState, pay bool, units, height uint64) (uint64, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 task state is unavailable")
	}
	// A speech task bills milliseconds but is priced in the order's work
	// units: the round carries the payable units (v1PayableUnits).
	payable := units
	if types.IsV1SpeechTaskType(core.TaskType) {
		infer, err := k.ReadInferReceipt(ctx, taskKey)
		if err != nil {
			return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 speech task has no receipt")
		}
		budget, err := k.TaskBudget.Get(ctx, taskKey)
		if err != nil {
			return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 speech task has no budget")
		}
		if payable, err = v1PayableUnits(core.TaskType, budget, infer.GeneratedTokenCount, units); err != nil {
			return 0, err
		}
	}
	if err := k.validateActiveVerifierStage(ctx, taskKey, core, types.VerifyRoundV1,
		types.VerificationStatus_VERIFICATION_STATUS_VERIFIER_SELECTION_PENDING); err != nil {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	assignmentKey := types.NewVerifyRoundKey(taskKey, types.VerifyRoundV1)
	window, err := k.VerifierCandidateWindow.Get(ctx, assignmentKey)
	if err != nil || !isAnchorOnlyWindow(window) {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 task has no receipt window")
	}
	workerAssignment, err := k.ReadTaskAssignment(ctx, taskKey)
	if err != nil {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 worker assignment is unavailable")
	}
	zero := make([]byte, types.Hash32Len)
	beacon := meta.DrawSeed
	if len(beacon) != types.Hash32Len {
		if meta.ForceClosedHeight == 0 {
			return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 task has no draw seed")
		}
		// A task closed in quarantine before its draw has no seed; the round
		// it is refunded through selects nobody.
		beacon = zero
	}
	commitDeadline, overflowCommit := checkedHeightAdd(height, 1)
	verifyDeadline, overflowVerify := checkedHeightAdd(height, 2)
	if overflowCommit || overflowVerify {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 round deadline overflows")
	}
	assignment := types.VerifierAssignmentState{
		TaskId: append([]byte(nil), core.TaskId...), VerifyRound: types.VerifyRoundV1, OpenVerifyHeight: height,
		VerifierCandidateWindowHash: append([]byte(nil), zero...),
		VerifierLegalSetHash:        append([]byte(nil), types.V1DrawRoundMarker...),
		SelectedVerifiersHash:       append([]byte(nil), zero...),
		SelectionRandomnessHeight:   min(window.SelectionRandomnessHeight, height),
		SelectionRandomnessBeacon:   append([]byte(nil), beacon...),
		CommitDeadlineHeight:        commitDeadline, VerifyDeadlineHeight: verifyDeadline,
	}
	if exists, err := k.VerifierAssignment.Has(ctx, assignmentKey); err != nil || exists {
		if err != nil {
			return 0, err
		}
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "verifier assignment already exists")
	}
	if err := k.WriteVerifierAssignment(ctx, assignmentKey, assignment); err != nil {
		return 0, err
	}
	verdict, failure := types.TaskVerdict_TASK_VERDICT_PASS, types.TaskFailureClass_TASK_FAILURE_CLASS_NONE
	if !pay {
		// Refund without a fault: nobody is paid for the task and the existing
		// fault machinery applies nothing. Penalties, if any, are C2's.
		verdict, failure = types.TaskVerdict_TASK_VERDICT_NO_CONSENSUS, types.TaskFailureClass_TASK_FAILURE_CLASS_INSUFFICIENT_VERIFIER
	}
	roundID, err := types.VerifyRoundID(sdkCtx.ChainID(), core.AcceptedTaskHash, types.VerifyRoundV1)
	if err != nil {
		return 0, err
	}
	round := types.VerificationRoundState{
		TaskId: append([]byte(nil), core.TaskId...), TaskHash: append([]byte(nil), core.AcceptedTaskHash...),
		VerifyRound: types.VerifyRoundV1, RoundId: roundID[:], RoundOpenHeight: height,
		RoundCloseDeadlineHeight: verifyDeadline, InferReceiptRef: append([]byte(nil), window.InferReceiptHash...),
		ProfileExecutionSnapshotHash: append([]byte(nil), workerAssignment.ProfileExecutionSnapshotHash...),
		GenerationParamsDigest:       append([]byte(nil), workerAssignment.GenerationParamsDigest...),
		GeneratedTokenCount:          payable,
		XClosedHeight:                &types.VerificationRoundState_ClosedHeight{ClosedHeight: height},
		XResultReceiptRefsHash:       &types.VerificationRoundState_ResultReceiptRefsHash{ResultReceiptRefsHash: append([]byte(nil), zero...)},
		XConsensusClusterHash:        &types.VerificationRoundState_ConsensusClusterHash{ConsensusClusterHash: append([]byte(nil), zero...)},
		XVerdict:                     &types.VerificationRoundState_Verdict{Verdict: verdict},
		XFailureClass:                &types.VerificationRoundState_FailureClass{FailureClass: failure},
	}
	factsHash, err := types.VerifyRoundFactsHash(sdkCtx.ChainID(), round)
	if err != nil {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	round.XRoundFactsHash = &types.VerificationRoundState_RoundFactsHash{RoundFactsHash: factsHash[:]}
	if exists, err := k.VerificationRound.Has(ctx, assignmentKey); err != nil || exists {
		if err != nil {
			return 0, err
		}
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "round 1 header already exists")
	}
	if err := k.WriteVerificationRound(ctx, assignmentKey, round); err != nil {
		return 0, err
	}
	advanceTaskPhase(&core, types.TaskPhase_TASK_PHASE_VERIFIER_ASSIGNED)
	core.UpdatedHeight = height
	if err := k.TaskCore.Set(ctx, taskKey, core); err != nil {
		return 0, err
	}
	selection, err := k.GetTaskBuilderSelection(ctx, taskKey)
	if err != nil {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "Task Builder selection is unavailable at the V1 round close")
	}
	if err := k.reserveBuilderStageResponsibilities(ctx, core, selection, serviceKeyResponsibilitySettleBuilder, height); err != nil {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if err := k.releaseBuilderStageResponsibilities(ctx, core, selection, serviceKeyResponsibilityOpenVerifyBuilder); err != nil {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if err := emitTypedEvent(ctx, &types.EventVerifierAssignmentFinalized{
		SessionId: append([]byte(nil), core.SessionId...), TaskId: append([]byte(nil), core.TaskId...),
		VerifyRound: types.VerifyRoundV1, SelectedVerifiersHash: append([]byte(nil), assignment.SelectedVerifiersHash...),
		VerifierLegalSetHash:      append([]byte(nil), assignment.VerifierLegalSetHash...),
		SelectionRandomnessHeight: assignment.SelectionRandomnessHeight,
		CommitDeadline:            assignment.CommitDeadlineHeight, VerifyDeadline: assignment.VerifyDeadlineHeight,
	}); err != nil {
		return 0, err
	}
	result, err := v1RoundResult(round)
	if err != nil {
		return 0, err
	}
	return payable, k.closeRoundOneSummary(ctx, taskKey, round, result, false)
}

// v1SettlementPoolShare splits the maintenance of a V1 settlement plan: the
// user's verify share (carried as unpaid_seat_total) and
// audit_pool_network_fee_share_bps of the Worker's network fee go to the audit
// pool, the rest to the Treasury.
func v1SettlementPoolShare(plan types.SettlementPlanV1, params types.TaskParamsV1) (verifyShare, networkShare uint64, err error) {
	if verifyShare, err = shared.ParseAmount(plan.UnpaidSeatTotal); err != nil {
		return 0, 0, err
	}
	workerMaintenance, err := shared.ParseAmount(plan.WorkerMaintenance)
	if err != nil {
		return 0, 0, err
	}
	networkShare, ok := mulDivFloorRound(workerMaintenance, uint64(params.Verification.AuditPoolNetworkFeeShareBps), uint64(types.BasisPointsMaximum))
	if !ok || networkShare > workerMaintenance {
		return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "audit pool network fee share is invalid")
	}
	maintenance, err := shared.ParseAmount(plan.MaintenanceFee)
	if err != nil {
		return 0, 0, err
	}
	if total, overflow := checkedAddUint64(verifyShare, networkShare); overflow || total > maintenance {
		return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "audit pool share exceeds the settlement maintenance")
	}
	return verifyShare, networkShare, nil
}

// v1ReleaseBillingHold settles a task whose settlement was held for a missing
// Task Builder billing check. With units > 0 the Worker is paid for them; with
// zero the user is refunded in full.
func (k Keeper) v1ReleaseBillingHold(ctx context.Context, taskKey types.TaskKey, meta *types.TaskAuditMetaState, units, height uint64) error {
	if !meta.SettlementHeldForBilling {
		return errorsmod.Wrap(types.ErrInvalidBillingCheck, "task settlement is not held")
	}
	if err := k.V1.BillingHoldDue.Remove(ctx, types.NewDeadlineIndexKey(meta.HoldExpireHeight, taskKey)); err != nil {
		return err
	}
	// A late check may release a hold whose expiry was quarantined.
	if err := k.v1LeaveTaskQueue(ctx, taskKey, meta, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD); err != nil {
		return err
	}
	return k.v1SettleConcluded(ctx, taskKey, meta, units > 0, units, height)
}

// v1TreasuryMaintenance is the part of a V1 plan's maintenance the Treasury
// keeps.
func (k Keeper) v1TreasuryMaintenance(ctx context.Context, inputs settlementInputs, plan types.SettlementPlanV1) (shared.Amount, error) {
	params, err := k.ParamsForTask(ctx, types.NewTaskKey(inputs.Core.TaskId))
	if err != nil {
		return shared.Amount{}, err
	}
	verifyShare, networkShare, err := v1SettlementPoolShare(plan, params)
	if err != nil {
		return shared.Amount{}, err
	}
	maintenance, err := shared.ParseAmount(plan.MaintenanceFee)
	if err != nil {
		return shared.Amount{}, err
	}
	return shared.NewAmount(maintenance - verifyShare - networkShare), nil
}

// v1FundAuditPool moves the audit pool's part of a V1 settlement out of the
// escrow and returns what is left for the Treasury.
func (k Keeper) v1FundAuditPool(ctx context.Context, inputs settlementInputs, plan types.SettlementPlanV1, maintenance uint64) (uint64, error) {
	params, err := k.ParamsForTask(ctx, types.NewTaskKey(inputs.Core.TaskId))
	if err != nil {
		return 0, err
	}
	verifyShare, networkShare, err := v1SettlementPoolShare(plan, params)
	if err != nil {
		return 0, err
	}
	if verifyShare+networkShare == 0 {
		return maintenance, nil
	}
	balance, err := k.v1PoolDepositFromEscrow(ctx, verifyShare+networkShare)
	if err != nil {
		return 0, err
	}
	if err := emitTypedEvent(ctx, &types.EventAuditPoolFunded{
		TaskId: append([]byte(nil), inputs.Core.TaskId...), VerifyShare: shared.NewAmount(verifyShare),
		NetworkFeeShare: shared.NewAmount(networkShare), PoolBalance: shared.NewAmount(balance),
	}); err != nil {
		return 0, err
	}
	return maintenance - verifyShare - networkShare, nil
}
