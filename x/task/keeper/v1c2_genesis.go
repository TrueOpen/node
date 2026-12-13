package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 genesis: the primary rows are exported and imported; every
// index (deadlines, Worker lists, the trigger map, the brake lists, the
// publication dues) is rebuilt from them.

func (k Keeper) exportV1C2Genesis(ctx context.Context, genesis *types.GenesisState) error {
	out := types.V1ConsequenceGenesisState{}
	empty := true
	if has, err := k.V1C2.Seq.Has(ctx); err != nil {
		return err
	} else if has {
		empty = false
	}
	seq, err := k.v1Seq(ctx)
	if err != nil {
		return err
	}
	out.Seq = seq
	collect := func(n int) {
		if n > 0 {
			empty = false
		}
	}
	if err := k.V1C2.MaterialLock.Walk(ctx, nil, func(_ types.TaskKey, v types.MaterialLockState) (bool, error) {
		out.MaterialLocks = append(out.MaterialLocks, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MaterialLocks))
	if err := k.V1C2.PendingEffect.Walk(ctx, nil, func(_ uint64, v types.PendingCheatEffectState) (bool, error) {
		out.PendingCheatEffects = append(out.PendingCheatEffects, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.PendingCheatEffects))
	if err := k.V1C2.Escalation.Walk(ctx, nil, func(_ types.AddrKey, v types.MinerEscalationState) (bool, error) {
		out.MinerEscalations = append(out.MinerEscalations, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerEscalations))
	if err := k.V1C2.SporadicHits.Walk(ctx, nil, func(_ types.AddrKey, v types.MinerSporadicHitState) (bool, error) {
		out.MinerSporadicHits = append(out.MinerSporadicHits, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerSporadicHits))
	if err := k.V1C2.CheatHistory.Walk(ctx, nil, func(_ types.AddrKey, v types.MinerCheatHistoryState) (bool, error) {
		out.MinerCheatHistories = append(out.MinerCheatHistories, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerCheatHistories))
	if err := k.V1C2.LateLedger.Walk(ctx, nil, func(_ types.AddrKey, v types.WorkerV1LateLedgerState) (bool, error) {
		out.WorkerV1LateLedgers = append(out.WorkerV1LateLedgers, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.WorkerV1LateLedgers))
	if err := k.V1C2.GrayWindow.Walk(ctx, nil, func(_ collections.Pair[types.AddrKey, types.Hash32Key], v types.MinerModelGrayWindowState) (bool, error) {
		out.MinerModelGrayWindows = append(out.MinerModelGrayWindows, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerModelGrayWindows))
	if err := k.V1C2.GrayReview.Walk(ctx, nil, func(_ collections.Pair[types.AddrKey, types.Hash32Key], v types.MinerGrayReviewState) (bool, error) {
		out.MinerGrayReviews = append(out.MinerGrayReviews, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerGrayReviews))
	if err := k.V1C2.GrayWatch.Walk(ctx, nil, func(_ collections.Pair[types.AddrKey, types.Hash32Key], v types.MinerGrayWatchState) (bool, error) {
		out.MinerGrayWatches = append(out.MinerGrayWatches, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerGrayWatches))
	if err := k.V1C2.ProbeRoot.Walk(ctx, nil, func(_ uint64, v types.ProbeBatchRootState) (bool, error) {
		out.ProbeBatchRoots = append(out.ProbeBatchRoots, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.ProbeBatchRoots))
	if err := k.V1C2.ProbeUsedSalt.Walk(ctx, nil, func(key collections.Pair[uint64, types.Hash32Key], task []byte) (bool, error) {
		out.ProbeUsedSalts = append(out.ProbeUsedSalts, types.ProbeUsedSaltState{
			RootId: key.K1(), Salt: append([]byte(nil), key.K2()...), TaskId: append([]byte(nil), task...),
		})
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.ProbeUsedSalts))
	if err := k.V1C2.AuditSubsidy.Walk(ctx, nil, func(_ collections.Pair[types.AddrKey, uint64], v types.WorkerPeriodAuditSubsidyState) (bool, error) {
		out.WorkerPeriodAuditSubsidies = append(out.WorkerPeriodAuditSubsidies, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.WorkerPeriodAuditSubsidies))
	if err := k.V1C2.Jail.Walk(ctx, nil, func(worker types.AddrKey, until uint64) (bool, error) {
		address, err := k.v1Address(worker)
		if err != nil {
			return true, err
		}
		out.MinerV1Jails = append(out.MinerV1Jails, types.MinerV1JailState{Worker: address, JailUntilHeight: until})
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerV1Jails))
	if err := k.V1C2.DisputeCounts.Walk(ctx, nil, func(_ collections.Pair[types.AddrKey, uint64], v types.V1MaterialDisputeCountState) (bool, error) {
		out.MaterialDisputeCounts = append(out.MaterialDisputeCounts, v)
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MaterialDisputeCounts))
	if err := k.V1C2.PenaltyPruneDue.Walk(ctx, nil, func(key types.DeadlineIndexKey) (bool, error) {
		out.PenaltySummaryPrunes = append(out.PenaltySummaryPrunes, types.V1PenaltySummaryPruneState{DueHeight: key.K1(), SourceId: v1CloneBytes(key.K2())})
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.PenaltySummaryPrunes))
	if err := k.V1C2.DeadlineRetry.Walk(ctx, nil, func(key collections.Pair[uint32, []byte], failures uint32) (bool, error) {
		out.DeadlineRetries = append(out.DeadlineRetries, types.V1DeadlineRetryState{Kind: key.K1(), ItemKey: v1CloneBytes(key.K2()), Failures: failures})
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.DeadlineRetries))
	if err := k.V1C2.BatchPruneDue.Walk(ctx, nil, func(key collections.Triple[uint64, types.AddrKey, uint64]) (bool, error) {
		address, err := k.v1Address(key.K2())
		if err != nil {
			return true, err
		}
		out.BatchPrunes = append(out.BatchPrunes, types.V1BatchPruneState{DueHeight: key.K1(), Worker: address, Period: key.K3()})
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.BatchPrunes))
	if err := k.V1C2.Gate.Walk(ctx, nil, func(worker types.AddrKey, until uint64) (bool, error) {
		address, err := k.v1Address(worker)
		if err != nil {
			return true, err
		}
		out.MinerV1Gates = append(out.MinerV1Gates, types.MinerV1GateState{Worker: address, GateUntilHeight: until})
		return false, nil
	}); err != nil {
		return err
	}
	collect(len(out.MinerV1Gates))
	if !empty {
		genesis.V1Consequences = &out
	}
	return nil
}

func (k Keeper) initV1C2Genesis(ctx context.Context, genesis types.GenesisState) error {
	// The open-audit lists are derived from the audit records.
	for _, meta := range genesis.TaskAuditMetas {
		if meta.Worker == "" || !v1AuditIsOpen(meta) {
			continue
		}
		if err := k.v1NoteOpenAudit(ctx, meta.Worker, types.NewTaskKey(meta.TaskId)); err != nil {
			return err
		}
	}
	in := genesis.V1Consequences
	if in == nil {
		return nil
	}
	if err := types.ValidateV1C2Genesis(*in); err != nil {
		return err
	}
	if err := k.V1C2.Seq.Set(ctx, in.Seq); err != nil {
		return err
	}
	worker := func(address string) (types.AddrKey, error) { return k.v1WorkerKey(address) }
	for _, lock := range in.MaterialLocks {
		taskKey := types.NewTaskKey(lock.TaskId)
		if err := k.V1C2.MaterialLock.Set(ctx, taskKey, lock); err != nil {
			return err
		}
		if lock.DueHeight != 0 {
			if err := k.V1C2.MaterialDue.Set(ctx, types.NewDeadlineIndexKey(lock.DueHeight, taskKey)); err != nil {
				return err
			}
		}
		if lock.Phase == types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE {
			key, err := worker(lock.Worker)
			if err != nil {
				return err
			}
			if err := k.V1C2.WorkerLateIdx.Set(ctx, collections.Join(key, types.Hash32Key(taskKey))); err != nil {
				return err
			}
		}
		if lock.Phase != types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_CLOSED {
			meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
			if err != nil {
				return fmt.Errorf("material lock of a task without a V1 audit record")
			}
			params, err := k.ParamsForTask(ctx, taskKey)
			if err != nil {
				return err
			}
			if cap := params.Verification.MaxAuditLifecycleBlocks; cap != 0 && meta.DrawHeight != 0 {
				if end, overflow := checkedHeightAdd(meta.DrawHeight, cap); !overflow {
					if err := k.V1C2.LifecycleCapDue.Set(ctx, types.NewDeadlineIndexKey(end, taskKey)); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, effect := range in.PendingCheatEffects {
		key, err := worker(effect.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.PendingEffect.Set(ctx, effect.EffectId, effect); err != nil {
			return err
		}
		if !effect.ExecutionFailed {
			// An effect whose execution failed waits for governance, also
			// after an import (code audit round 1, 问题 8).
			if err := k.V1C2.PendingEffectDue.Set(ctx, collections.Join(effect.ExecuteAtHeight, effect.EffectId)); err != nil {
				return err
			}
		}
		if err := k.V1C2.WorkerPendingIdx.Set(ctx, collections.Join(key, effect.EffectId)); err != nil {
			return err
		}
		if len(effect.TriggerTaskId) == types.Hash32Len {
			if err := k.V1C2.PendingByTrigger.Set(ctx, types.NewTaskKey(effect.TriggerTaskId), effect.EffectId); err != nil {
				return err
			}
		}
		if effect.EffectKind == types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT && !effect.BrakeReleased {
			if err := k.V1C2.PendingByBrake.Set(ctx, collections.Join3(types.Hash32Key(effect.ModelId), effect.BrakePeriod, effect.EffectId)); err != nil {
				return err
			}
		}
	}
	for _, escalation := range in.MinerEscalations {
		key, err := worker(escalation.Worker)
		if err != nil {
			return err
		}
		if err := k.v1SetEscalation(ctx, key, escalation); err != nil {
			return err
		}
	}
	for _, hits := range in.MinerSporadicHits {
		key, err := worker(hits.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.SporadicHits.Set(ctx, key, hits); err != nil {
			return err
		}
		for _, hit := range hits.Hits {
			if err := k.v1ScheduleFaultLedgerPrune(ctx, key, hit.Height, genesis.Params.Verification.CheatRollingWindowBlocks); err != nil {
				return err
			}
		}
	}
	for _, history := range in.MinerCheatHistories {
		key, err := worker(history.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.CheatHistory.Set(ctx, key, history); err != nil {
			return err
		}
		for _, entry := range history.Entries {
			if err := k.v1ScheduleFaultLedgerPrune(ctx, key, entry.Height, genesis.Params.Verification.CheatRollingWindowBlocks); err != nil {
				return err
			}
		}
	}
	for _, ledger := range in.WorkerV1LateLedgers {
		key, err := worker(ledger.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.LateLedger.Set(ctx, key, ledger); err != nil {
			return err
		}
		for _, entry := range ledger.LatePeriods {
			if err := k.v1ScheduleFaultLedgerPrune(ctx, key, entry.Height, genesis.Params.Verification.AnchorTimeoutRollingWindowBlocks); err != nil {
				return err
			}
		}
		for _, entry := range ledger.Unsubmitted {
			if err := k.v1ScheduleFaultLedgerPrune(ctx, key, entry.Height, genesis.Params.Verification.LateUnsubmittedWindowBlocks); err != nil {
				return err
			}
		}
	}
	for _, window := range in.MinerModelGrayWindows {
		key, err := worker(window.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.GrayWindow.Set(ctx, v1ModelPair(key, window.ModelId), window); err != nil {
			return err
		}
	}
	for _, review := range in.MinerGrayReviews {
		key, err := worker(review.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.GrayReview.Set(ctx, v1ModelPair(key, review.ModelId), review); err != nil {
			return err
		}
		if !review.UnbondGateReleased {
			if err := k.V1C2.GrayReviewDue.Set(ctx, collections.Join3(review.DeadlineHeight, key, types.Hash32Key(review.ModelId))); err != nil {
				return err
			}
		}
	}
	for _, watch := range in.MinerGrayWatches {
		key, err := worker(watch.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.GrayWatch.Set(ctx, v1ModelPair(key, watch.ModelId), watch); err != nil {
			return err
		}
		if err := k.V1C2.GrayWatchDue.Set(ctx, collections.Join3(watch.WatchUntilHeight, key, types.Hash32Key(watch.ModelId))); err != nil {
			return err
		}
	}
	for _, root := range in.ProbeBatchRoots {
		if err := k.V1C2.ProbeRoot.Set(ctx, root.RootId, root); err != nil {
			return err
		}
		prune, overflow := root.PruneHeight, false
		if prune == 0 {
			prune, overflow = v1ProbeRootPruneHeight(root.ValidUntilHeight, genesis.Params)
		}
		if overflow {
			return fmt.Errorf("probe root prune height overflows")
		}
		if err := k.V1C2.ProbeRootPruneDue.Set(ctx, collections.Join(prune, root.RootId)); err != nil {
			return err
		}
	}
	for _, salt := range in.ProbeUsedSalts {
		if err := k.V1C2.ProbeUsedSalt.Set(ctx, collections.Join(salt.RootId, types.Hash32Key(salt.Salt)), append([]byte(nil), salt.TaskId...)); err != nil {
			return err
		}
	}
	for _, subsidy := range in.WorkerPeriodAuditSubsidies {
		key, err := worker(subsidy.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.AuditSubsidy.Set(ctx, collections.Join(key, subsidy.Period), subsidy); err != nil {
			return err
		}
	}
	for _, jail := range in.MinerV1Jails {
		key, err := worker(jail.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.Jail.Set(ctx, key, jail.JailUntilHeight); err != nil {
			return err
		}
		if err := k.V1C2.JailDue.Set(ctx, collections.Join(jail.JailUntilHeight, key)); err != nil {
			return err
		}
	}
	for _, counts := range in.MaterialDisputeCounts {
		key, err := worker(counts.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.DisputeCounts.Set(ctx, collections.Join(key, counts.Period), counts); err != nil {
			return err
		}
	}
	for _, prune := range in.PenaltySummaryPrunes {
		if err := k.V1C2.PenaltyPruneDue.Set(ctx, collections.Join(prune.DueHeight, types.Hash32Key(prune.SourceId))); err != nil {
			return err
		}
	}
	for _, retry := range in.DeadlineRetries {
		if err := k.V1C2.DeadlineRetry.Set(ctx, collections.Join(retry.Kind, v1CloneBytes(retry.ItemKey)), retry.Failures); err != nil {
			return err
		}
	}
	for _, prune := range in.BatchPrunes {
		key, err := worker(prune.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.BatchPruneDue.Set(ctx, collections.Join3(prune.DueHeight, key, prune.Period)); err != nil {
			return err
		}
	}
	for _, gate := range in.MinerV1Gates {
		key, err := worker(gate.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C2.Gate.Set(ctx, key, gate.GateUntilHeight); err != nil {
			return err
		}
		if err := k.V1C2.GateDue.Set(ctx, collections.Join(gate.GateUntilHeight, key)); err != nil {
			return err
		}
	}
	// Publication dues and the batch hold counts follow from the batches and
	// the pending effects.
	holds := map[string]uint32{}
	for _, effect := range in.PendingCheatEffects {
		if effect.BatchHoldApplied {
			key, _ := worker(effect.Worker)
			holds[string(key)+"/"+fmt.Sprint(effect.TriggerPeriod)]++
		}
	}
	for _, batch := range genesis.WorkerBatches {
		key, err := worker(batch.OperatorAddress)
		if err != nil {
			return err
		}
		if batch.PendingCheatHoldCount != holds[string(key)+"/"+fmt.Sprint(batch.Period)] {
			return fmt.Errorf("worker batch pending_cheat_hold_count does not match its pending effects")
		}
		if batch.Status == batchPublishing {
			if err := k.V1C2.BatchPubDue.Set(ctx, collections.Join3(batch.PublicationEndHeight, key, batch.Period)); err != nil {
				return err
			}
		}
	}
	return nil
}
