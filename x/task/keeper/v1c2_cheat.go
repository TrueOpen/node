package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 §3.2 and §6.6: pending cheat effects.
//
// A confirmed cheat (and an undelivered audit material) stops the Worker's
// dispatch in the block it happens, through the fourth pause reason. Its bond
// slash, the forfeiture or claw-back of the trigger period's batch and a
// tombstone wait as a PendingCheatEffectState until
//
//	execute_at_height = max(publication_end_height of the trigger batch,
//	                        confirmation height + batch_publication_window_blocks)
//
// Inside that window the brake of the model (cheats only) and the cheat review
// authority or x/gov (MsgResolvePendingCheatEffect) can withdraw or freeze it.
// While any effect is pending the trigger batch is not paid and the Worker
// cannot withdraw its bond.

const v1PenaltySourceDomain = "TRUEOPEN_V1_PENALTY_SOURCE_V1"

// v1PenaltySourceID is the replay identity of one penalty step of an effect.
func v1PenaltySourceID(chainID string, effectID uint64, step byte) []byte {
	h := sha256.New()
	h.Write([]byte(v1PenaltySourceDomain))
	h.Write([]byte(chainID))
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], effectID)
	h.Write(buf[:])
	h.Write([]byte{step})
	return h.Sum(nil)
}

// v1ProfileIsZKDeterministic reports a Profile whose evidence makes a cheat
// deterministic: it would be charged 100% and a tombstone on the first
// offence. No such Profile can be registered yet (the wire has no
// EVIDENCE_KIND_WORKER_ZK_PROOF), so every V1 Profile follows the transition
// ladder.
func v1ProfileIsZKDeterministic() bool { return false }

// v1ConfirmCheat confirms a cheat of the Worker (§3.2): the transition ladder
// step, the stop and the slash are fixed now and executed after the
// publication window. triggerTask may be nil (a probe batch); a trigger task
// confirmed twice confirms once.
func (k Keeper) v1ConfirmCheat(ctx context.Context, params types.TaskParamsV1, worker string, modelID []byte, period uint64, triggerTask types.TaskKey, height uint64) error {
	workerKey, err := k.v1WorkerKey(worker)
	if err != nil {
		return err
	}
	if len(triggerTask) == types.Hash32Len {
		if has, err := k.V1C2.PendingByTrigger.Has(ctx, triggerTask); err != nil || has {
			return err
		}
	}
	v := params.Verification
	history, err := k.V1C2.CheatHistory.Get(ctx, workerKey)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	history.Worker = worker
	kept := history.Entries[:0:0]
	for _, entry := range history.Entries {
		if v.CheatRollingWindowBlocks != 0 && height-min(height, entry.Height) >= v.CheatRollingWindowBlocks {
			continue
		}
		kept = append(kept, entry)
	}
	tier := uint32(len(kept)) + 1
	zk := v1ProfileIsZKDeterministic()
	effect := types.PendingCheatEffectState{
		Worker: worker, ModelId: append([]byte(nil), modelID...), TriggerPeriod: period, ConfirmedHeight: height,
		IsZkDeterministic: zk, EffectKind: types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT,
	}
	switch {
	case zk || tier >= 3:
		effect.SlashBps, effect.Tombstone, effect.Tier = v.TransitionCheatSlashTier3Bps, true, min(tier, 3)
	case tier == 2:
		effect.SlashBps, effect.JailBlocks, effect.Tier = v.TransitionCheatSlashTier2Bps, v.TransitionCheatJailTier2Blocks, 2
	default:
		effect.SlashBps, effect.JailBlocks, effect.Tier = v.TransitionCheatSlashTier1Bps, v.TransitionCheatJailTier1Blocks, 1
	}
	if len(triggerTask) == types.Hash32Len {
		effect.TriggerTaskId = append([]byte(nil), triggerTask...)
	}
	if period, on := k.anchorBrakePeriod(ctx, params, height); on {
		effect.BrakePeriod = period
	}
	id, err := k.v1CreatePendingEffect(ctx, params, workerKey, &effect, height)
	if err != nil {
		return err
	}
	if len(kept) >= types.V1HitEntriesMax {
		kept = kept[1:]
	}
	history.Entries = append(kept, types.CheatHistoryEntryV1{EffectId: id, Height: height, Tier: effect.Tier})
	if err := k.V1C2.CheatHistory.Set(ctx, workerKey, history); err != nil {
		return err
	}
	if err := k.v1ScheduleFaultLedgerPrune(ctx, workerKey, height, v.CheatRollingWindowBlocks); err != nil {
		return err
	}
	// The escalation ends with the confirmation.
	if escalation, active, err := k.v1Escalation(ctx, workerKey); err != nil {
		return err
	} else if active {
		if err := k.v1ClearEscalation(ctx, workerKey); err != nil {
			return err
		}
		if err := emitTypedEvent(ctx, &types.EventMinerEscalationClosed{
			Worker: worker, EscalationId: escalation.EscalationId, CheatConfirmed: true, ResolvedOrders: escalation.ResolvedOrders,
		}); err != nil {
			return err
		}
	}
	// The model's brake counts the confirmed cheats.
	return k.v1BrakeNote(ctx, params, modelID, height, false, true)
}

// v1RecordMaterialExpired books an undelivered audit material (§3.4 情形
// 4/5, §6.6): counted now in the 30-day ledger, the slash, batch forfeiture
// and tombstone pending until the publication window ends.
func (k Keeper) v1RecordMaterialExpired(ctx context.Context, params types.TaskParamsV1, meta types.TaskAuditMetaState, modelID []byte, height uint64) error {
	workerKey, err := k.v1WorkerKey(meta.Worker)
	if err != nil {
		return err
	}
	taskKey := types.NewTaskKey(meta.TaskId)
	if has, err := k.V1C2.PendingByTrigger.Has(ctx, taskKey); err != nil || has {
		return err
	}
	v := params.Verification
	ledger, err := k.V1C2.LateLedger.Get(ctx, workerKey)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	ledger.Worker = meta.Worker
	kept := ledger.Unsubmitted[:0:0]
	for _, entry := range ledger.Unsubmitted {
		if v.LateUnsubmittedWindowBlocks != 0 && height-min(height, entry.Height) >= v.LateUnsubmittedWindowBlocks {
			continue
		}
		kept = append(kept, entry)
	}
	count := uint32(len(kept)) + 1
	effect := types.PendingCheatEffectState{
		Worker: meta.Worker, ModelId: append([]byte(nil), modelID...), TriggerPeriod: meta.DispatchPeriod,
		TriggerTaskId: append([]byte(nil), meta.TaskId...), ConfirmedHeight: height,
		EffectKind: types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_MATERIAL_EXPIRED, Tier: count,
	}
	if count >= 2 {
		effect.SlashBps, effect.Tombstone = types.BasisPointsMaximum, true
	} else {
		effect.SlashBps, effect.JailBlocks = v.LateUnsubmittedSlashTier1Bps, v.TransitionCheatJailTier1Blocks
	}
	id, err := k.v1CreatePendingEffect(ctx, params, workerKey, &effect, height)
	if err != nil {
		return err
	}
	if len(kept) >= types.V1LateLedgerEntriesMax {
		kept = kept[1:]
	}
	ledger.Unsubmitted = append(kept, types.V1UnsubmittedEntryV1{EffectId: id, Height: height, TaskId: append([]byte(nil), meta.TaskId...)})
	if err := k.V1C2.LateLedger.Set(ctx, workerKey, ledger); err != nil {
		return err
	}
	return k.v1ScheduleFaultLedgerPrune(ctx, workerKey, height, v.LateUnsubmittedWindowBlocks)
}

// v1CreatePendingEffect stores the effect, holds its trigger batch, indexes it
// and pauses the Worker now.
func (k Keeper) v1CreatePendingEffect(ctx context.Context, params types.TaskParamsV1, workerKey types.AddrKey, effect *types.PendingCheatEffectState, height uint64) (uint64, error) {
	id, err := k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextPendingCheatSeq })
	if err != nil {
		return 0, err
	}
	effect.EffectId = id
	if effect.UnpaidRoutingFee.AtomicUnits == "" {
		effect.UnpaidRoutingFee = shared.NewAmount(0)
	}
	effect.UnpaidGasReimbursements = shared.NewAmount(0)
	if len(effect.TriggerTaskId) == types.Hash32Len {
		fee, payee, err := k.v1UnpaidRoutingFee(ctx, types.NewTaskKey(effect.TriggerTaskId))
		if err != nil {
			return 0, err
		}
		effect.UnpaidRoutingFee, effect.RoutingFeePayee = shared.NewAmount(fee), payee
	}
	execute, overflow := checkedHeightAdd(height, params.Verification.BatchPublicationWindowBlocks)
	if overflow {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "pending effect height overflows")
	}
	batchKey := collections.Join(workerKey, effect.TriggerPeriod)
	batch, err := k.WorkerBatch.Get(ctx, batchKey)
	if err != nil && !errIsNotFound(err) {
		return 0, err
	}
	if err == nil {
		publicationEnd := batch.PublicationEndHeight
		if publicationEnd == 0 && batch.CloseHeight != 0 && !workerBatchEnded(batch.Status) {
			if publicationEnd, overflow = checkedHeightAdd(batch.CloseHeight, params.Verification.BatchPublicationWindowBlocks); overflow {
				return 0, errorsmod.Wrap(types.ErrInvariantBroken, "publication end overflows")
			}
		}
		execute = max(execute, publicationEnd)
		if !workerBatchEnded(batch.Status) {
			if batch.PendingCheatHoldCount < ^uint32(0) {
				batch.PendingCheatHoldCount++
			}
			effect.BatchHoldApplied = true
			if err := k.unscheduleWorkerBatch(ctx, batchKey, batch); err != nil {
				return 0, err
			}
			if batch.Status == batchQueued {
				// A queued batch waits again until the effect is resolved.
				batch.Status, batch.QueuedHeight = batchClosing, 0
			}
			if err := k.WriteWorkerBatch(ctx, batchKey, batch); err != nil {
				return 0, err
			}
		}
	}
	effect.ExecuteAtHeight = execute
	if effect.EffectKind == types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT && k.anchorBrakeEngaged(ctx, params, effect.ModelId, height) {
		effect.BrakeWithheld = true
	}
	if err := k.V1C2.PendingEffect.Set(ctx, id, *effect); err != nil {
		return 0, err
	}
	if err := k.V1C2.PendingEffectDue.Set(ctx, collections.Join(execute, id)); err != nil {
		return 0, err
	}
	if err := k.V1C2.WorkerPendingIdx.Set(ctx, collections.Join(workerKey, id)); err != nil {
		return 0, err
	}
	if len(effect.TriggerTaskId) == types.Hash32Len {
		if err := k.V1C2.PendingByTrigger.Set(ctx, types.NewTaskKey(effect.TriggerTaskId), id); err != nil {
			return 0, err
		}
	}
	if effect.EffectKind == types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT {
		if err := k.V1C2.PendingByBrake.Set(ctx, collections.Join3(types.Hash32Key(effect.ModelId), effect.BrakePeriod, id)); err != nil {
			return 0, err
		}
	}
	if err := k.v1RefreshPendingCheatPause(ctx, effect.Worker, workerKey, height); err != nil {
		return 0, err
	}
	return id, emitTypedEvent(ctx, &types.EventPendingCheatConfirmed{
		EffectId: id, Worker: effect.Worker, EffectKind: effect.EffectKind, TriggerPeriod: effect.TriggerPeriod,
		TriggerTaskId: append([]byte(nil), effect.TriggerTaskId...), Tier: effect.Tier, SlashBps: effect.SlashBps,
		ExecuteAtHeight: execute, BrakeWithheld: effect.BrakeWithheld,
		ConvictionEvidenceSha256: append([]byte(nil), effect.ConvictionEvidenceSha256...),
	})
}

// v1UnpaidRoutingFee is the routing fee the refund of a task left unpaid: what
// its settlement would have paid the routing fee payee on the receipt's
// quantity, capped by the maximum reserved for it.
func (k Keeper) v1UnpaidRoutingFee(ctx context.Context, taskKey types.TaskKey) (uint64, string, error) {
	budget, err := k.TaskBudget.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	if budget.RoutingFeePayee == "" || budget.RoutingFeeBpsSnapshot == 0 {
		return 0, "", nil
	}
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	// Only a refunded task leaves its routing fee unpaid.
	switch meta.Conclusion {
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED:
	default:
		return 0, "", nil
	}
	gross, err := shared.ParseAmount(meta.ReceiptGrossAmount)
	if err != nil {
		return 0, "", err
	}
	fee, ok := mulDivFloorRound(gross, uint64(budget.RoutingFeeBpsSnapshot), uint64(types.BasisPointsMaximum))
	if !ok {
		return 0, "", errorsmod.Wrap(types.ErrInvariantBroken, "routing fee overflows")
	}
	if maximum, err := shared.ParseAmount(budget.RoutingFeeMax); err == nil {
		fee = min(fee, maximum)
	}
	return fee, budget.RoutingFeePayee, nil
}

// v1RefreshPendingCheatPause keeps the fourth pause reason set exactly while
// the Worker has a pending effect or a V1 stop that has not run out.
func (k Keeper) v1RefreshPendingCheatPause(ctx context.Context, worker string, workerKey types.AddrKey, height uint64) error {
	iter, err := k.V1C2.WorkerPendingIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, uint64](workerKey))
	if err != nil {
		return err
	}
	pending := iter.Valid()
	if err := iter.Close(); err != nil {
		return err
	}
	if !pending {
		until, err := k.V1C2.Jail.Get(ctx, workerKey)
		if err != nil && !errIsNotFound(err) {
			return err
		}
		pending = err == nil && until > height
	}
	reasons, changed, err := k.hubKeeper.SetWorkerDispatchPause(ctx, worker, hubtypes.WorkerPauseReasonPendingCheat, pending)
	if err != nil || !changed {
		return err
	}
	if pending {
		return emitTypedEvent(ctx, &types.EventWorkerDispatchPaused{OperatorAddress: worker, PauseReasons: reasons})
	}
	return emitTypedEvent(ctx, &types.EventWorkerDispatchResumed{OperatorAddress: worker, PauseReasons: reasons})
}

// v1RemovePendingEffect deletes an effect and its indexes and lets go of its
// trigger batch.
func (k Keeper) v1RemovePendingEffect(ctx context.Context, effect types.PendingCheatEffectState, height uint64) error {
	workerKey, err := k.v1WorkerKey(effect.Worker)
	if err != nil {
		return err
	}
	if err := k.V1C2.PendingEffect.Remove(ctx, effect.EffectId); err != nil {
		return err
	}
	if err := k.V1C2.PendingEffectDue.Remove(ctx, collections.Join(effect.ExecuteAtHeight, effect.EffectId)); err != nil {
		return err
	}
	if err := k.V1C2.WorkerPendingIdx.Remove(ctx, collections.Join(workerKey, effect.EffectId)); err != nil {
		return err
	}
	if effect.EffectKind == types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT {
		if err := k.V1C2.PendingByBrake.Remove(ctx, collections.Join3(types.Hash32Key(effect.ModelId), effect.BrakePeriod, effect.EffectId)); err != nil {
			return err
		}
	}
	if len(effect.TriggerTaskId) == types.Hash32Len {
		if id, err := k.V1C2.PendingByTrigger.Get(ctx, types.NewTaskKey(effect.TriggerTaskId)); err == nil && id == effect.EffectId {
			if err := k.V1C2.PendingByTrigger.Remove(ctx, types.NewTaskKey(effect.TriggerTaskId)); err != nil {
				return err
			}
		}
	}
	if !effect.BatchHoldApplied {
		return nil
	}
	return k.v1ReleaseBatchHold(ctx, collections.Join(workerKey, effect.TriggerPeriod), height)
}

// v1ReleaseBatchHold lowers the batch's hold count; a CLOSING batch with
// nothing else to wait for goes to the payment queue.
func (k Keeper) v1ReleaseBatchHold(ctx context.Context, key collections.Pair[types.AddrKey, uint64], height uint64) error {
	batch, err := k.WorkerBatch.Get(ctx, key)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if batch.PendingCheatHoldCount > 0 {
		batch.PendingCheatHoldCount--
	}
	if batch.Status == batchClosing && workerBatchPayable(batch) {
		batch.Status, batch.QueuedHeight = batchQueued, height
		if err := k.WorkerBatchQueue.Set(ctx, collections.Join3(height, key.K1(), batch.Period)); err != nil {
			return err
		}
		if err := emitTypedEvent(ctx, &types.EventWorkerBatchQueued{
			OperatorAddress: batch.OperatorAddress, Period: batch.Period, WorkerDue: batch.WorkerDue,
		}); err != nil {
			return err
		}
	}
	return k.WriteWorkerBatch(ctx, key, batch)
}

// v1EffectFrozen reports an effect whose automatic execution is withheld:
// by the model's brake (tripped, and not released with the apply decision)
// or by a manual hold.
func (k Keeper) v1EffectFrozen(ctx context.Context, effect types.PendingCheatEffectState) (bool, error) {
	if effect.ManualHold {
		return true, nil
	}
	if effect.EffectKind != types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT {
		return false, nil
	}
	if !effect.BrakeReleased {
		row, found, err := k.readAnchorBrake(ctx, effect.ModelId, effect.BrakePeriod)
		if err != nil {
			return false, err
		}
		if found && row.Tripped {
			return !row.Released || !row.Applied, nil
		}
	}
	return effect.BrakeWithheld, nil
}

// v1ProcessPendingEffects is the EndBlock step that executes the effects that
// fell due. A frozen effect leaves the due index and waits, in its store, for
// the decision that unfreezes or withdraws it.
func (k Keeper) v1ProcessPendingEffects(ctx context.Context, height uint64, limit int) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, uint64]], error) {
		return k.V1C2.PendingEffectDue.Iterate(c, nil)
	}, func(key collections.Pair[uint64, uint64]) uint64 { return key.K1() },
		func(key collections.Pair[uint64, uint64]) collections.Pair[uint64, uint64] { return key }, height, limit)
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		if err := k.v1DueEffect(cache, key, height); err != nil {
			sdkCtx.Logger().Error("V1 pending effect failed", "effect_id", key.K2(), "error", err.Error())
			// The effect stays in its store, marked failed and frozen; its due
			// entry is dropped so the queue never stands still on it, and an
			// event tells governance to APPLY or CANCEL it (code audit round 1,
			// 问题 6).
			fallback, writeFallback := sdkCtx.CacheContext()
			if k.v1MarkEffectFailed(sdk.WrapSDKContext(fallback), key, height) == nil {
				writeFallback()
			}
			continue
		}
		write()
	}
	return nil
}

// v1MarkEffectFailed drops the due entry of an effect whose execution failed,
// marks it and emits EventPendingCheatExecutionFailed.
func (k Keeper) v1MarkEffectFailed(ctx context.Context, key collections.Pair[uint64, uint64], height uint64) error {
	if err := k.V1C2.PendingEffectDue.Remove(ctx, key); err != nil {
		return err
	}
	effect, err := k.V1C2.PendingEffect.Get(ctx, key.K2())
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	effect.ExecutionFailed = true
	if err := k.V1C2.PendingEffect.Set(ctx, effect.EffectId, effect); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventPendingCheatExecutionFailed{EffectId: effect.EffectId, Worker: effect.Worker, Height: height})
}

func (k Keeper) v1DueEffect(ctx context.Context, key collections.Pair[uint64, uint64], height uint64) error {
	if err := k.V1C2.PendingEffectDue.Remove(ctx, key); err != nil {
		return err
	}
	effect, err := k.V1C2.PendingEffect.Get(ctx, key.K2())
	if errIsNotFound(err) {
		return nil
	}
	if err != nil || effect.ExecuteAtHeight != key.K1() {
		return err
	}
	frozen, err := k.v1EffectFrozen(ctx, effect)
	if err != nil || frozen {
		return err
	}
	return k.v1ExecuteEffect(ctx, effect, height)
}

// v1ExecuteEffect runs the two-step waterfall of §3.2 and the stop:
//
//	D0 = active bond + bond still unbonding, read first;
//	1. the trigger batch: an unpaid one is forfeited into the security fund,
//	   a paid one is taken back from the bond into it;
//	2. floor(D0 * slash_bps / 10000) is slashed and paid out: the unpaid
//	   routing fee of the trigger task, the audit pool's unreimbursed subsidy
//	   of the period, the rest to the security fund;
//	3. tombstone, or the stop to confirmed_height + jail_blocks.
func (k Keeper) v1ExecuteEffect(ctx context.Context, effect types.PendingCheatEffectState, height uint64) error {
	hub, ok := k.v1C2Hub()
	if !ok {
		return errorsmod.Wrap(types.ErrInvariantBroken, "the Hub keeper does not support V1 penalties")
	}
	workerKey, err := k.v1WorkerKey(effect.Worker)
	if err != nil {
		return err
	}
	base, err := hub.V1BondSlashBase(ctx, effect.Worker)
	if err != nil {
		return err
	}
	target, ok := mulDivFloorRound(base, uint64(effect.SlashBps), uint64(types.BasisPointsMaximum))
	if !ok {
		return errorsmod.Wrap(types.ErrInvariantBroken, "V1 slash overflows")
	}
	chainID := sdkChainID(ctx)
	triggerTask := effect.TriggerTaskId
	if len(triggerTask) != types.Hash32Len {
		triggerTask = v1PenaltySourceID(chainID, effect.EffectId, 0)
	}
	// Step 1: the trigger batch.
	forfeited, clawed, err := k.v1ForfeitTriggerBatch(ctx, hub, effect, workerKey, triggerTask, height)
	if err != nil {
		return err
	}
	// Step 2: the proportional slash.
	result := hubtypes.V1WorkerPenaltyResult{}
	subsidyKey := collections.Join(workerKey, effect.TriggerPeriod)
	subsidy, err := k.V1C2.AuditSubsidy.Get(ctx, subsidyKey)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	outstanding := uint64(0)
	if err == nil {
		paid, _ := shared.ParseAmount(subsidy.PoolSubsidyPaid)
		reimbursed, _ := shared.ParseAmount(subsidy.PoolSubsidyReimbursed)
		if paid > reimbursed {
			outstanding = paid - reimbursed
		}
	}
	if target > 0 {
		routing, _ := shared.ParseAmount(effect.UnpaidRoutingFee)
		var payouts []hubtypes.V1PenaltyPayout
		if routing > 0 && effect.RoutingFeePayee != "" {
			payouts = append(payouts, hubtypes.V1PenaltyPayout{Beneficiary: effect.RoutingFeePayee, Amount: routing})
		}
		if outstanding > 0 {
			payouts = append(payouts, hubtypes.V1PenaltyPayout{ToAuditPool: true, Amount: outstanding})
		}
		result, err = k.v1ApplyPenalty(ctx, hub, hubtypes.V1WorkerPenaltyRequest{
			OperatorAddress: effect.Worker, TaskID: triggerTask, SourceID: v1PenaltySourceID(chainID, effect.EffectId, 2),
			Requested: target, Height: height, Destination: hubtypes.SlashDestination_SLASH_DESTINATION_V1_CHEAT_WATERFALL,
			Payouts: payouts,
		})
		if err != nil {
			return err
		}
		if result.ToAuditPool > 0 {
			if err := k.v1PoolCredit(ctx, result.ToAuditPool); err != nil {
				return err
			}
			reimbursed, _ := shared.ParseAmount(subsidy.PoolSubsidyReimbursed)
			subsidy.PoolSubsidyReimbursed = shared.NewAmount(reimbursed + result.ToAuditPool)
			if err := k.V1C2.AuditSubsidy.Set(ctx, subsidyKey, subsidy); err != nil {
				return err
			}
		}
	}
	// Step 3: tombstone or the remaining stop.
	jailUntil := uint64(0)
	if effect.Tombstone {
		if err := hub.SetV1Tombstone(ctx, effect.Worker, height); err != nil {
			return err
		}
	} else if effect.JailBlocks > 0 {
		var overflow bool
		jailUntil, overflow = checkedHeightAdd(effect.ConfirmedHeight, effect.JailBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "V1 stop overflows")
		}
		if jailUntil > height {
			if err := k.v1ExtendJail(ctx, workerKey, jailUntil); err != nil {
				return err
			}
		}
	}
	if err := k.v1RemovePendingEffect(ctx, effect, height); err != nil {
		return err
	}
	if err := k.v1RefreshPendingCheatPause(ctx, effect.Worker, workerKey, height); err != nil {
		return err
	}
	routingPaid := uint64(0)
	if len(result.PayoutsPaid) > 0 && effect.RoutingFeePayee != "" {
		if routing, _ := shared.ParseAmount(effect.UnpaidRoutingFee); routing > 0 {
			routingPaid = result.PayoutsPaid[0]
		}
	}
	return emitTypedEvent(ctx, &types.EventPendingCheatExecuted{
		EffectId: effect.EffectId, Worker: effect.Worker, SlashBase: shared.NewAmount(base),
		SlashRequested: shared.NewAmount(target), SlashApplied: shared.NewAmount(result.Applied),
		BatchForfeited: shared.NewAmount(forfeited), BatchClawedBack: shared.NewAmount(clawed),
		PaidToRoutingAndGas: shared.NewAmount(routingPaid), PaidToAuditPool: shared.NewAmount(result.ToAuditPool),
		PaidToSecurityFund: shared.NewAmount(result.ToSecurityFund), Tombstoned: effect.Tombstone, JailUntilHeight: jailUntil,
	})
}

// v1ForfeitTriggerBatch is step 1 of the waterfall.
func (k Keeper) v1ForfeitTriggerBatch(ctx context.Context, hub V1ConsequenceHubKeeper, effect types.PendingCheatEffectState,
	workerKey types.AddrKey, triggerTask []byte, height uint64,
) (forfeited, clawed uint64, err error) {
	key := collections.Join(workerKey, effect.TriggerPeriod)
	batch, err := k.WorkerBatch.Get(ctx, key)
	if errIsNotFound(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	status := batchForfeitedCheat
	if effect.EffectKind == types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_MATERIAL_EXPIRED {
		status = batchForfeitedTimeout
	}
	switch {
	case workerBatchForfeited(batch.Status):
		return 0, 0, nil
	case batch.Status == batchSettled:
		paid, err := shared.ParseAmount(types.V1Amount(batch.PaidAmount))
		if err != nil {
			return 0, 0, err
		}
		already, err := shared.ParseAmount(types.V1Amount(batch.ClawbackAmount))
		if err != nil {
			return 0, 0, err
		}
		if paid <= already {
			return 0, 0, nil
		}
		result, err := k.v1ApplyPenalty(ctx, hub, hubtypes.V1WorkerPenaltyRequest{
			OperatorAddress: effect.Worker, TaskID: triggerTask, SourceID: v1PenaltySourceID(sdkChainID(ctx), effect.EffectId, 1),
			Requested: paid - already, Height: height, Destination: hubtypes.SlashDestination_SLASH_DESTINATION_SECURITY_FUND,
		})
		if err != nil {
			return 0, 0, err
		}
		clawback := shared.NewAmount(already + result.Applied)
		batch.ClawbackAmount = &clawback
		if err := k.WriteWorkerBatch(ctx, key, batch); err != nil {
			return 0, 0, err
		}
		return 0, result.Applied, nil
	default:
		due, err := shared.ParseAmount(batch.WorkerDue)
		if err != nil {
			return 0, 0, err
		}
		prior, err := shared.ParseAmount(batch.ForfeitedAmount)
		if err != nil {
			return 0, 0, err
		}
		if err := k.unscheduleWorkerBatch(ctx, key, batch); err != nil {
			return 0, 0, err
		}
		if batch.PublicationEndHeight != 0 {
			if err := k.V1C2.BatchPubDue.Remove(ctx, collections.Join3(batch.PublicationEndHeight, workerKey, batch.Period)); err != nil {
				return 0, 0, err
			}
		}
		if due != 0 {
			if err := k.moveHeldBatchFunds(ctx, hubtypes.SecurityFundModuleName, due); err != nil {
				return 0, 0, err
			}
			if err := hub.CreditSecurityFund(ctx, due); err != nil {
				return 0, 0, err
			}
		}
		batch.Status = status
		batch.WorkerDue = shared.NewAmount(0)
		batch.ForfeitedAmount = shared.NewAmount(prior + due)
		if len(batch.ForfeitingTaskId) == 0 {
			batch.ForfeitingTaskId = append([]byte(nil), triggerTask...)
		}
		if err := emitTypedEvent(ctx, &types.EventWorkerBatchForfeited{
			OperatorAddress: batch.OperatorAddress, Period: batch.Period, Status: status,
			ForfeitingTaskId: append([]byte(nil), batch.ForfeitingTaskId...),
		}); err != nil {
			return 0, 0, err
		}
		if err := k.v1ScheduleBatchPrune(ctx, key, height); err != nil {
			return 0, 0, err
		}
		if err := k.WriteWorkerBatch(ctx, key, batch); err != nil {
			return 0, 0, err
		}
		return due, 0, nil
	}
}

// v1ExtendJail records a V1 stop that outlasts its pending effect.
func (k Keeper) v1ExtendJail(ctx context.Context, workerKey types.AddrKey, until uint64) error {
	current, err := k.V1C2.Jail.Get(ctx, workerKey)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if err == nil {
		if current >= until {
			return nil
		}
		if err := k.V1C2.JailDue.Remove(ctx, collections.Join(current, workerKey)); err != nil {
			return err
		}
	}
	if err := k.V1C2.Jail.Set(ctx, workerKey, until); err != nil {
		return err
	}
	return k.V1C2.JailDue.Set(ctx, collections.Join(until, workerKey))
}

// v1ProcessJailEnds lifts the stops that ran out.
func (k Keeper) v1ProcessJailEnds(ctx context.Context, height uint64, limit int) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, types.AddrKey]], error) {
		return k.V1C2.JailDue.Iterate(c, nil)
	}, func(key collections.Pair[uint64, types.AddrKey]) uint64 { return key.K1() },
		func(key collections.Pair[uint64, types.AddrKey]) collections.Pair[uint64, types.AddrKey] {
			return collections.Join(key.K1(), types.AddrKey(v1CloneBytes(key.K2())))
		}, height, limit)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := k.V1C2.JailDue.Remove(ctx, key); err != nil {
			return err
		}
		until, err := k.V1C2.Jail.Get(ctx, key.K2())
		if err != nil || until != key.K1() {
			continue
		}
		if err := k.V1C2.Jail.Remove(ctx, key.K2()); err != nil {
			return err
		}
		worker, err := k.sessionAddressFromStore("worker", key.K2())
		if err != nil {
			continue
		}
		if err := k.v1RefreshPendingCheatPause(ctx, worker, key.K2(), height); err != nil {
			return err
		}
		if err := emitTypedEvent(ctx, &types.EventV1WorkerJailEnded{Worker: worker, Height: height}); err != nil {
			return err
		}
	}
	return nil
}

// v1CancelEffect withdraws an effect: no slash, no forfeiture; the ladder
// count it added is rolled back and the pause it held is lifted.
func (k Keeper) v1CancelEffect(ctx context.Context, effect types.PendingCheatEffectState, height uint64) error {
	workerKey, err := k.v1WorkerKey(effect.Worker)
	if err != nil {
		return err
	}
	switch effect.EffectKind {
	case types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT:
		history, err := k.V1C2.CheatHistory.Get(ctx, workerKey)
		if err == nil {
			kept := history.Entries[:0:0]
			for _, entry := range history.Entries {
				if entry.EffectId != effect.EffectId {
					kept = append(kept, entry)
				}
			}
			history.Entries = kept
			if err := k.V1C2.CheatHistory.Set(ctx, workerKey, history); err != nil {
				return err
			}
		} else if !errIsNotFound(err) {
			return err
		}
	case types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_MATERIAL_EXPIRED:
		ledger, err := k.V1C2.LateLedger.Get(ctx, workerKey)
		if err == nil {
			kept := ledger.Unsubmitted[:0:0]
			for _, entry := range ledger.Unsubmitted {
				if entry.EffectId != effect.EffectId {
					kept = append(kept, entry)
				}
			}
			ledger.Unsubmitted = kept
			if err := k.V1C2.LateLedger.Set(ctx, workerKey, ledger); err != nil {
				return err
			}
		} else if !errIsNotFound(err) {
			return err
		}
	}
	if err := k.v1RemovePendingEffect(ctx, effect, height); err != nil {
		return err
	}
	return k.v1RefreshPendingCheatPause(ctx, effect.Worker, workerKey, height)
}

// ResolvePendingCheatEffect acts on pending effects (§2.1 第 4 条): x/gov may
// CANCEL, HOLD or APPLY; the cheat review authority may CANCEL or HOLD only.
func (m msgServer) ResolvePendingCheatEffect(ctx context.Context, req *types.MsgResolvePendingCheatEffect) (*types.MsgResolvePendingCheatEffectResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "resolve request is required")
	}
	if len(req.EffectIds) == 0 || len(req.EffectIds) > types.V1MaxPendingCheatEffectsPerTx || len(req.Reason) > types.V1CheatReviewReasonMaxBytes {
		return nil, errorsmod.Wrap(types.ErrInvalidPendingCheatAct, "effect_ids must hold 1..64 ids and reason at most 512 bytes")
	}
	authority, err := m.k.addressCodec.StringToBytes(req.Authority)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "authority is not an address")
	}
	governance := bytes.Equal(authority, m.k.authority)
	if !governance {
		params, err := m.k.Params.Get(ctx)
		if err != nil {
			return nil, err
		}
		review := params.Verification.CheatReviewAuthority
		if review == "" || review != req.Authority {
			return nil, status.Error(codes.PermissionDenied, "signer is neither x/gov nor the cheat review authority")
		}
	}
	switch req.Action {
	case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_CANCEL,
		types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_HOLD:
	case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY:
		if !governance {
			return nil, status.Error(codes.PermissionDenied, "only x/gov may apply a pending cheat effect")
		}
	default:
		return nil, errorsmod.Wrap(types.ErrInvalidPendingCheatAct, "action is not registered")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[uint64]bool{}
	resolved := uint32(0)
	for _, id := range req.EffectIds {
		if seen[id] {
			return nil, errorsmod.Wrap(types.ErrInvalidPendingCheatAct, "effect_ids repeat an id")
		}
		seen[id] = true
		effect, err := m.k.V1C2.PendingEffect.Get(ctx, id)
		if errIsNotFound(err) {
			return nil, errorsmod.Wrapf(types.ErrInvalidPendingCheatAct, "effect %d is not pending", id)
		}
		if err != nil {
			return nil, err
		}
		switch req.Action {
		case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_CANCEL:
			err = m.k.v1CancelEffect(ctx, effect, height)
		case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_HOLD:
			if effect.ManualHold {
				continue
			}
			effect.ManualHold = true
			err = m.k.V1C2.PendingEffect.Set(ctx, id, effect)
		case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY:
			effect.ManualHold, effect.BrakeWithheld = false, false
			err = m.k.v1ExecuteEffect(ctx, effect, height)
		}
		if err != nil {
			return nil, err
		}
		resolved++
		if err := emitTypedEvent(ctx, &types.EventPendingCheatResolved{
			EffectId: id, Worker: effect.Worker, Action: req.Action, Authority: req.Authority, Reason: req.Reason,
		}); err != nil {
			return nil, err
		}
	}
	return &types.MsgResolvePendingCheatEffectResponse{Resolved: resolved}, nil
}

// v1ResolveBrakeEffects applies the brake's release to the V1 effects of the
// model and period: discarded, they are withdrawn; applied, they are
// unfrozen and executed once due. At most limit effects per call.
func (k Keeper) v1ResolveBrakeEffects(ctx context.Context, modelID []byte, period uint64, apply bool, height uint64, limit int) (uint32, error) {
	iter, err := k.V1C2.PendingByBrake.Iterate(ctx, collections.NewSuperPrefixedTripleRange[types.Hash32Key, uint64, uint64](types.Hash32Key(modelID), period))
	if err != nil {
		return 0, err
	}
	// Read at most limit keys (code audit round 1, 问题 7).
	var keys []collections.Triple[types.Hash32Key, uint64, uint64]
	for ; iter.Valid() && len(keys) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			iter.Close()
			return 0, err
		}
		keys = append(keys, collections.Join3(types.Hash32Key(v1CloneBytes(key.K1())), key.K2(), key.K3()))
	}
	if err := iter.Close(); err != nil {
		return 0, err
	}
	for _, key := range keys {
		effect, err := k.V1C2.PendingEffect.Get(ctx, key.K3())
		if errIsNotFound(err) {
			if err := k.V1C2.PendingByBrake.Remove(ctx, key); err != nil {
				return 0, err
			}
			continue
		}
		if err != nil {
			return 0, err
		}
		if !apply {
			if err := k.v1CancelEffect(ctx, effect, height); err != nil {
				return 0, err
			}
			continue
		}
		if err := k.V1C2.PendingByBrake.Remove(ctx, key); err != nil {
			return 0, err
		}
		effect.BrakeWithheld, effect.BrakeReleased = false, true
		if effect.ManualHold || effect.ExecuteAtHeight > height {
			if err := k.V1C2.PendingEffect.Set(ctx, effect.EffectId, effect); err != nil {
				return 0, err
			}
			continue
		}
		if err := k.v1ExecuteEffect(ctx, effect, height); err != nil {
			return 0, err
		}
	}
	return uint32(len(keys)), nil
}

// v1BrakeNote counts a V1 audit with a verdict (audited) or a confirmed cheat
// (cheat) in the model's brake for the period of height, and trips the brake
// by the existing rule.
func (k Keeper) v1BrakeNote(ctx context.Context, params types.TaskParamsV1, modelID []byte, height uint64, audited, cheat bool) error {
	period, on := k.anchorBrakePeriod(ctx, params, height)
	if !on || (!audited && !cheat) {
		return nil
	}
	row, _, err := k.readAnchorBrake(ctx, modelID, period)
	if err != nil {
		return err
	}
	if audited && row.Audited < ^uint32(0) {
		row.Audited++
	}
	if cheat && row.Cases < ^uint32(0) {
		row.Cases++
	}
	row.RateBps = anchorBrakeRateBps(row.Cases, max(row.Audited, row.Cases))
	if cheat && !row.Tripped && row.Cases >= params.Verification.AnchorBrakeMinCases {
		baseline, hasBaseline, err := k.anchorBrakeBaseline(ctx, modelID, period, params.Verification.AnchorBrakeBaselinePeriods)
		if err != nil {
			return err
		}
		if anchorBrakeTrips(row.Cases, row.RateBps, baseline, hasBaseline, params.Verification.AnchorBrakeMinCases, params.Verification.AnchorBrakeMultipleX1000) {
			row.Tripped, row.TrippedHeight, row.BaselineBps = true, height, baseline
			if err := emitTypedEvent(ctx, &types.EventAnchorBrakeTripped{ModelId: bytes.Clone(modelID), Period: period, Cases: row.Cases, RateBps: row.RateBps, BaselineBps: baseline}); err != nil {
				return err
			}
		}
	}
	return k.AnchorBrake.Set(ctx, collections.Join(types.Hash32Key(modelID), period), row)
}

// v1PoolCredit books an amount the Hub moved into the audit pool account on
// the pool ledger.
func (k Keeper) v1PoolCredit(ctx context.Context, amount uint64) error {
	if amount == 0 {
		return nil
	}
	ledger, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil {
		return err
	}
	next, overflow := checkedAddUint64(balance, amount)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "audit pool balance overflows")
	}
	return k.v1SetPoolLedger(ctx, ledger, next, arrears)
}

// v1ApplyPenalty runs one V1 penalty slash in the Hub and schedules the
// removal of its summary.
func (k Keeper) v1ApplyPenalty(ctx context.Context, hub V1ConsequenceHubKeeper, req hubtypes.V1WorkerPenaltyRequest) (hubtypes.V1WorkerPenaltyResult, error) {
	result, err := hub.ApplyV1WorkerPenalty(ctx, req)
	if err != nil || result.Replayed {
		return result, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return result, err
	}
	return result, k.v1SchedulePenaltySummaryPrune(ctx, req.SourceID, req.Height, params)
}
