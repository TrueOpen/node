package keeper

import (
	"bytes"
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 §3.1: what a conclusion means for the Worker beyond the one
// task, whose own funds C1 has already moved. Called from OnAuditConcluded,
// inside the transition that applied the conclusion.
//
//	PASS / UNSELECTED_PASS   gray window (random draws), escalation progress,
//	                         forced-pass credit of an open gray review/watch
//	GRAY                     gray window, escalation progress; never a fault
//	HARD_REJECT              opens an escalation, or (different session inside
//	                         it) confirms a cheat
//	WORKER_MATERIAL_EXPIRED  pending material penalty, escalation progress
//	UNVERIFIED_TIMEOUT       returns the escalation slot (or progresses DRAIN)
func (k Keeper) v1OnConclusion(ctx context.Context, meta types.TaskAuditMetaState) error {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	taskKey := types.NewTaskKey(meta.TaskId)
	if err := k.v1ForgetOpenAudit(ctx, meta.Worker, taskKey); err != nil {
		return err
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return err
	}
	if !v1TaskEnabled(params) {
		return nil
	}
	worker, err := k.v1WorkerKey(meta.Worker)
	if err != nil {
		return err
	}
	sessionID, modelID, err := k.v1TaskFacts(ctx, taskKey)
	if err != nil {
		return err
	}
	if meta.Sampled {
		if err := k.v1CloseMaterial(ctx, taskKey, meta, height); err != nil {
			return err
		}
	}
	escalation, escalationActive, err := k.v1Escalation(ctx, worker)
	if err != nil {
		return err
	}
	bound := escalationActive && meta.EscalationId != 0 && meta.EscalationId == escalation.EscalationId
	random := meta.Sampled && meta.TriggerKind == types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER
	forced := meta.Sampled && meta.TriggerKind != types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER

	switch meta.Conclusion {
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS:
		return nil
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS:
		if err := k.v1BrakeNote(ctx, params, modelID, height, true, false); err != nil {
			return err
		}
		if random {
			if err := k.v1GrayWindowNote(ctx, params, worker, meta.Worker, modelID, false, height); err != nil {
				return err
			}
		}
		if forced {
			if err := k.v1CreditForcedPass(ctx, worker, modelID); err != nil {
				return err
			}
		}
		if bound {
			return k.v1AdvanceEscalation(ctx, worker, escalation, params, height)
		}
		return nil
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY:
		if err := k.v1BrakeNote(ctx, params, modelID, height, true, false); err != nil {
			return err
		}
		if random {
			if err := k.v1GrayWindowNote(ctx, params, worker, meta.Worker, modelID, true, height); err != nil {
				return err
			}
		}
		if bound {
			return k.v1AdvanceEscalation(ctx, worker, escalation, params, height)
		}
		return nil
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT:
		if err := k.v1BrakeNote(ctx, params, modelID, height, true, false); err != nil {
			return err
		}
		if random {
			// A hard reject is a random result, but not a gray one.
			if err := k.v1GrayWindowNote(ctx, params, worker, meta.Worker, modelID, false, height); err != nil {
				return err
			}
		}
		return k.v1OnHardReject(ctx, params, worker, meta, sessionID, modelID, escalation, escalationActive, height)
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED:
		if err := k.v1RecordMaterialExpired(ctx, params, meta, modelID, height); err != nil {
			return err
		}
		if bound {
			// The escalation must not wait for a material that never comes.
			if escalation, escalationActive, err = k.v1Escalation(ctx, worker); err != nil || !escalationActive ||
				escalation.EscalationId != meta.EscalationId {
				return err
			}
			return k.v1AdvanceEscalation(ctx, worker, escalation, params, height)
		}
		return nil
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT:
		if bound && meta.TriggerKind == types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION {
			return k.v1EscalationUnverified(ctx, worker, escalation, params, height)
		}
		return nil
	default:
		return errorsmod.Wrap(types.ErrInvalidAuditConclusion, "conclusion is not registered")
	}
}

// ---- escalation (§3.1 第 3 条, §3.1 第 6 条) ---------------------------------

func (k Keeper) v1Escalation(ctx context.Context, worker types.AddrKey) (types.MinerEscalationState, bool, error) {
	escalation, err := k.V1C2.Escalation.Get(ctx, worker)
	if errIsNotFound(err) {
		return types.MinerEscalationState{}, false, nil
	}
	if err != nil {
		return escalation, false, err
	}
	return escalation, escalation.Active, nil
}

// v1ConsumeEscalationSlot is the C1 draw's question: is this order part of the
// Worker's escalation? It is while the escalation still draws (NATURAL or
// SUPPLEMENT) and has slots left, and the order was recorded after it began.
func (k Keeper) v1ConsumeEscalationSlot(ctx context.Context, meta types.TaskAuditMetaState) (uint64, bool, error) {
	if meta.Worker == "" {
		return 0, false, nil
	}
	worker, err := k.v1WorkerKey(meta.Worker)
	if err != nil {
		return 0, false, err
	}
	escalation, active, err := k.v1Escalation(ctx, worker)
	if err != nil || !active {
		return 0, false, err
	}
	if escalation.Phase == types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN ||
		escalation.DrawnOrders >= escalation.TargetOrders || meta.RecordHeight < escalation.StartedHeight {
		return 0, false, nil
	}
	escalation.DrawnOrders++
	return escalation.EscalationId, true, k.V1C2.Escalation.Set(ctx, worker, escalation)
}

// v1OnHardReject applies the three branches of §3.1 第 3 条, after the
// confirmed-cheat gate below.
func (k Keeper) v1OnHardReject(ctx context.Context, params types.TaskParamsV1, worker types.AddrKey, meta types.TaskAuditMetaState,
	sessionID, modelID []byte, escalation types.MinerEscalationState, active bool, height uint64,
) error {
	taskKey := types.NewTaskKey(meta.TaskId)
	// I3 item 3 (INTEG2 S3): an order dispatched before the Worker's last
	// confirmed cheat belongs to that cheat. Its hard reject is refunded (C1
	// already moved the task's funds) and nothing more: no new escalation, no
	// confirmation, no step on the 30-day ladder. The confirmation paused the
	// Worker's dispatch in its block (the winner check refuses a paused
	// Worker's record), so every record at or below that height predates it.
	// Orders dispatched after the confirmation follow the rules below.
	if confirmed, err := k.v1LastCheatConfirmedHeight(ctx, worker); err != nil {
		return err
	} else if confirmed != 0 && meta.RecordHeight <= confirmed {
		return nil
	}
	switch {
	case active && meta.RecordHeight < escalation.StartedHeight:
		// Branch A: dispatched before the first hit reached the chain; it is
		// part of that first hit.
		return nil
	case !active:
		// Branch B: open the escalation.
		incident, err := k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextIncidentSeq })
		if err != nil {
			return err
		}
		id, err := k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextEscalationSeq })
		if err != nil {
			return err
		}
		deadline, overflow := checkedHeightAdd(height, params.Verification.EscalationWindowBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "escalation deadline overflows")
		}
		if err := k.v1ClearEscalation(ctx, worker); err != nil {
			return err
		}
		escalation = types.MinerEscalationState{
			Worker: meta.Worker, Active: true, EscalationId: id, IncidentId: incident,
			Phase: types.EscalationPhaseV1_ESCALATION_PHASE_V1_NATURAL, OriginTaskId: append([]byte(nil), meta.TaskId...),
			OriginSessionId: append([]byte(nil), sessionID...), TriggerPeriod: meta.DispatchPeriod, StartedHeight: height,
			PhaseDeadlineHeight: deadline, TargetOrders: params.Verification.EscalationOrders, ModelId: append([]byte(nil), modelID...),
		}
		if err := k.v1SetEscalation(ctx, worker, escalation); err != nil {
			return err
		}
		return emitTypedEvent(ctx, &types.EventMinerEscalationOpened{
			Worker: meta.Worker, EscalationId: id, IncidentId: incident, TargetOrders: escalation.TargetOrders, PhaseDeadlineHeight: deadline,
		})
	case !bytes.Equal(sessionID, escalation.OriginSessionId):
		// Branch C, another session: a second, independent hard reject.
		return k.v1ConfirmCheat(ctx, params, meta.Worker, modelID, meta.DispatchPeriod, taskKey, height)
	default:
		// Branch C, the same session: no cheat, no progress. A slot it took
		// from this escalation is given back so the order can be replaced.
		returned := false
		if meta.TriggerKind == types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION && meta.EscalationId == escalation.EscalationId {
			if escalation.Phase == types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN {
				// DRAIN draws nothing new; the order is settled instead so the
				// drain can finish (deviation noted in IMPL_REPORT).
				if err := emitTypedEvent(ctx, &types.EventMinerEscalationSameSessionHardReject{
					Worker: meta.Worker, EscalationId: escalation.EscalationId, TaskId: append([]byte(nil), meta.TaskId...),
				}); err != nil {
					return err
				}
				return k.v1AdvanceEscalation(ctx, worker, escalation, params, height)
			}
			if escalation.DrawnOrders > 0 {
				escalation.DrawnOrders--
				returned = true
			}
			if err := k.V1C2.Escalation.Set(ctx, worker, escalation); err != nil {
				return err
			}
		}
		return emitTypedEvent(ctx, &types.EventMinerEscalationSameSessionHardReject{
			Worker: meta.Worker, EscalationId: escalation.EscalationId, TaskId: append([]byte(nil), meta.TaskId...), SlotReturned: returned,
		})
	}
}

// v1LastCheatConfirmedHeight is the height of the Worker's latest confirmed
// cheat still in its history (a withdrawn one is removed from it,
// v1CancelEffect); 0 when there is none.
func (k Keeper) v1LastCheatConfirmedHeight(ctx context.Context, worker types.AddrKey) (uint64, error) {
	history, err := k.V1C2.CheatHistory.Get(ctx, worker)
	if errIsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var last uint64
	for _, entry := range history.Entries {
		last = max(last, entry.Height)
	}
	return last, nil
}

func (k Keeper) v1SetEscalation(ctx context.Context, worker types.AddrKey, escalation types.MinerEscalationState) error {
	if err := k.V1C2.Escalation.Set(ctx, worker, escalation); err != nil {
		return err
	}
	if escalation.Active && escalation.Phase != types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN && escalation.PhaseDeadlineHeight != 0 {
		return k.V1C2.EscalationDue.Set(ctx, collections.Join(escalation.PhaseDeadlineHeight, worker))
	}
	return nil
}

// v1ClearEscalation removes the Worker's escalation and its deadline.
func (k Keeper) v1ClearEscalation(ctx context.Context, worker types.AddrKey) error {
	escalation, err := k.V1C2.Escalation.Get(ctx, worker)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if escalation.PhaseDeadlineHeight != 0 {
		if err := k.V1C2.EscalationDue.Remove(ctx, collections.Join(escalation.PhaseDeadlineHeight, worker)); err != nil {
			return err
		}
	}
	return k.V1C2.Escalation.Remove(ctx, worker)
}

// v1AdvanceEscalation counts one more resolved order of the escalation and
// closes it, with one sporadic hit, when every order is resolved.
func (k Keeper) v1AdvanceEscalation(ctx context.Context, worker types.AddrKey, escalation types.MinerEscalationState, params types.TaskParamsV1, height uint64) error {
	if escalation.ResolvedOrders < ^uint32(0) {
		escalation.ResolvedOrders++
	}
	if escalation.ResolvedOrders < escalation.TargetOrders {
		return k.V1C2.Escalation.Set(ctx, worker, escalation)
	}
	return k.v1CloseEscalationSafely(ctx, worker, escalation, params, height)
}

// v1CloseEscalationSafely ends an escalation that saw no second independent
// hard reject: it books one sporadic hit for the incident.
func (k Keeper) v1CloseEscalationSafely(ctx context.Context, worker types.AddrKey, escalation types.MinerEscalationState, params types.TaskParamsV1, height uint64) error {
	if err := k.v1ClearEscalation(ctx, worker); err != nil {
		return err
	}
	if err := emitTypedEvent(ctx, &types.EventMinerEscalationClosed{
		Worker: escalation.Worker, EscalationId: escalation.EscalationId, ResolvedOrders: escalation.ResolvedOrders,
	}); err != nil {
		return err
	}
	return k.v1RecordSporadicHit(ctx, params, escalation.Worker, escalation.IncidentId, escalation.OriginTaskId,
		escalation.TriggerPeriod, escalation.ModelId, height)
}

// v1EscalationDeadline moves an escalation past a phase deadline (§3.1 第 6
// 条): NATURAL -> SUPPLEMENT (orders missing) or DRAIN; SUPPLEMENT -> close or
// DRAIN with the target frozen at what was drawn.
func (k Keeper) v1EscalationDeadline(ctx context.Context, worker types.AddrKey, due, height uint64) error {
	escalation, active, err := k.v1Escalation(ctx, worker)
	if err != nil || !active || escalation.PhaseDeadlineHeight != due {
		return err
	}
	params, err := k.v1C2Params(ctx)
	if err != nil {
		return err
	}
	switch escalation.Phase {
	case types.EscalationPhaseV1_ESCALATION_PHASE_V1_NATURAL:
		if escalation.DrawnOrders < escalation.TargetOrders {
			deadline, overflow := checkedHeightAdd(height, params.Verification.EscalationSupplementBlocks)
			if overflow {
				return errorsmod.Wrap(types.ErrInvariantBroken, "escalation deadline overflows")
			}
			escalation.Phase, escalation.PhaseDeadlineHeight = types.EscalationPhaseV1_ESCALATION_PHASE_V1_SUPPLEMENT, deadline
			if err := k.v1SetEscalation(ctx, worker, escalation); err != nil {
				return err
			}
			return emitTypedEvent(ctx, &types.EventMinerEscalationProbeNeeded{
				Worker: escalation.Worker, EscalationId: escalation.EscalationId,
				MissingOrders: escalation.TargetOrders - escalation.DrawnOrders, PhaseDeadlineHeight: deadline,
			})
		}
		escalation.Phase, escalation.PhaseDeadlineHeight = types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN, 0
		return k.V1C2.Escalation.Set(ctx, worker, escalation)
	case types.EscalationPhaseV1_ESCALATION_PHASE_V1_SUPPLEMENT:
		escalation.TargetOrders = escalation.DrawnOrders
		if escalation.ResolvedOrders >= escalation.TargetOrders {
			return k.v1CloseEscalationSafely(ctx, worker, escalation, params, height)
		}
		escalation.Phase, escalation.PhaseDeadlineHeight = types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN, 0
		return k.V1C2.Escalation.Set(ctx, worker, escalation)
	}
	return nil
}

// ---- sporadic hits (§3.1 第 1、5 条) ----------------------------------------

// v1RecordSporadicHit books one sporadic hit for an incident, once per
// incident; reaching sporadic_hit_cheat_threshold distinct incidents inside
// cheat_rolling_window_blocks confirms a cheat. The hits that confirmed it are
// consumed.
func (k Keeper) v1RecordSporadicHit(ctx context.Context, params types.TaskParamsV1, worker string, incident uint64, originTask []byte,
	period uint64, modelID []byte, height uint64,
) error {
	key, err := k.v1WorkerKey(worker)
	if err != nil {
		return err
	}
	state, err := k.V1C2.SporadicHits.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	state.Worker = worker
	window := params.Verification.CheatRollingWindowBlocks
	kept := state.Hits[:0:0]
	for _, hit := range state.Hits {
		if hit.IncidentId == incident {
			// One hit per incident, also once it was consumed by a
			// confirmation (code audit round 1, 问题 4).
			return nil
		}
		if window != 0 && height-min(height, hit.Height) >= window {
			continue
		}
		kept = append(kept, hit)
	}
	if len(kept) >= types.V1HitEntriesMax {
		kept = kept[1:]
	}
	kept = append(kept, types.SporadicHitEntryV1{
		IncidentId: incident, OriginTaskId: append([]byte(nil), originTask...), TriggerPeriod: period, Height: height,
		ModelId: append([]byte(nil), modelID...),
	})
	state.Hits = kept
	live := uint32(0)
	for _, hit := range kept {
		if !hit.Consumed {
			live++
		}
	}
	if err := emitTypedEvent(ctx, &types.EventSporadicHitRecorded{Worker: worker, IncidentId: incident, HitsInWindow: live}); err != nil {
		return err
	}
	if live >= params.Verification.SporadicHitCheatThreshold {
		// The hits that confirm the cheat stay, consumed, for the
		// deduplication of their incidents; they no longer count.
		for i := range state.Hits {
			state.Hits[i].Consumed = true
		}
		if err := k.V1C2.SporadicHits.Set(ctx, key, state); err != nil {
			return err
		}
		if err := k.v1ScheduleFaultLedgerPrune(ctx, key, height, window); err != nil {
			return err
		}
		var trigger types.TaskKey
		if len(originTask) == types.Hash32Len {
			trigger = types.NewTaskKey(originTask)
		} else {
			// A probe batch has no single trigger task: the batch of the
			// current period is the one that answers for it.
			if period, _, err = k.periodOf(ctx, height, params); err != nil {
				return err
			}
		}
		return k.v1ConfirmCheat(ctx, params, worker, modelID, period, trigger, height)
	}
	if err := k.V1C2.SporadicHits.Set(ctx, key, state); err != nil {
		return err
	}
	return k.v1ScheduleFaultLedgerPrune(ctx, key, height, window)
}

// v1RehomeSporadicHit renames the incident of a hit whose origin task turned
// out to be a gray review or watch probe (§3.1 第 5 条): the hit and the probe
// batch then count once together.
func (k Keeper) v1RehomeSporadicHit(ctx context.Context, worker types.AddrKey, originTask []byte, incident uint64) error {
	state, err := k.V1C2.SporadicHits.Get(ctx, worker)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	changed := false
	for i := range state.Hits {
		if bytes.Equal(state.Hits[i].OriginTaskId, originTask) && state.Hits[i].IncidentId != incident {
			state.Hits[i].IncidentId = incident
			changed = true
		}
	}
	if !changed {
		return nil
	}
	// Two entries may now share an incident: keep the first.
	seen := map[uint64]bool{}
	kept := state.Hits[:0:0]
	for _, hit := range state.Hits {
		if seen[hit.IncidentId] {
			continue
		}
		seen[hit.IncidentId] = true
		kept = append(kept, hit)
	}
	state.Hits = kept
	return k.V1C2.SporadicHits.Set(ctx, worker, state)
}

// ---- gray window, review and watch (§3.1 第 1、2、5、6 条, §6.3) -------------

func (k Keeper) v1ModelGrayRates(ctx context.Context, params types.TaskParamsV1, modelID []byte) (types.V1GrayRates, error) {
	var honest, window, probe, watch uint32
	if hub, ok := k.v1Hub(); ok {
		config, found, err := hub.GetModelAuditConfig(ctx, modelID)
		if err != nil {
			return types.V1GrayRates{}, err
		}
		if found {
			honest, window, probe, watch = config.GrayRateHonestBps, config.GrayWindowTriggerCount, config.GrayProbeTriggerCount, config.GrayWatchTriggerCount
		}
	}
	return params.Verification.V1EffectiveGrayRates(honest, window, probe, watch), nil
}

// v1GrayWindowNote counts one randomly drawn result of the Worker and model.
// When the non-overlapping window is full it is tested once: more GRAY results
// than the trigger count opens a gray review. The window then starts over.
func (k Keeper) v1GrayWindowNote(ctx context.Context, params types.TaskParamsV1, worker types.AddrKey, workerAddr string, modelID []byte, gray bool, height uint64) error {
	key := v1ModelPair(worker, modelID)
	window, err := k.V1C2.GrayWindow.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	window.Worker, window.ModelId = workerAddr, append([]byte(nil), modelID...)
	window.SampleCount++
	if gray {
		window.GrayCount++
	}
	size := params.Verification.GrayWindowSize
	if size == 0 || window.SampleCount < size {
		return k.V1C2.GrayWindow.Set(ctx, key, window)
	}
	rates, err := k.v1ModelGrayRates(ctx, params, modelID)
	if err != nil {
		return err
	}
	exceeded := window.GrayCount > rates.WindowTriggerCount
	// The window starts over: an empty window keeps no row.
	if err := k.V1C2.GrayWindow.Remove(ctx, key); err != nil {
		return err
	}
	if !exceeded {
		return nil
	}
	if has, err := k.V1C2.GrayReview.Has(ctx, key); err != nil || has {
		return err
	}
	return k.v1OpenGrayReview(ctx, params, worker, workerAddr, modelID, height)
}

func (k Keeper) v1OpenGrayReview(ctx context.Context, params types.TaskParamsV1, worker types.AddrKey, workerAddr string, modelID []byte, height uint64) error {
	reviewID, err := k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextReviewSeq })
	if err != nil {
		return err
	}
	incident, err := k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextIncidentSeq })
	if err != nil {
		return err
	}
	deadline, overflow := checkedHeightAdd(height, params.Verification.GrayReviewMaxBlocks)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "gray review deadline overflows")
	}
	review := types.MinerGrayReviewState{
		Worker: workerAddr, ModelId: append([]byte(nil), modelID...), Active: true, ReviewId: reviewID, IncidentId: incident,
		OpenedHeight: height, LastDispatchHeight: height, DeadlineHeight: deadline, TargetProbes: params.Verification.GrayProbeOrders,
		BatchStartHeight: height,
	}
	if err := k.V1C2.GrayReview.Set(ctx, v1ModelPair(worker, modelID), review); err != nil {
		return err
	}
	if err := k.V1C2.GrayReviewDue.Set(ctx, collections.Join3(deadline, worker, types.Hash32Key(modelID))); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventMinerGrayReviewOpened{
		Worker: workerAddr, ModelId: append([]byte(nil), modelID...), ReviewId: reviewID, TargetProbes: review.TargetProbes,
	})
}

func (k Keeper) v1RemoveGrayReview(ctx context.Context, worker types.AddrKey, review types.MinerGrayReviewState) error {
	if !review.UnbondGateReleased {
		if err := k.V1C2.GrayReviewDue.Remove(ctx, collections.Join3(review.DeadlineHeight, worker, types.Hash32Key(review.ModelId))); err != nil {
			return err
		}
	}
	return k.V1C2.GrayReview.Remove(ctx, v1ModelPair(worker, review.ModelId))
}

// v1OpenGrayWatch starts (or restarts) the 30-day gray watch of a Worker and
// model with a fresh batch.
func (k Keeper) v1OpenGrayWatch(ctx context.Context, params types.TaskParamsV1, worker types.AddrKey, workerAddr string, modelID []byte, height uint64) error {
	key := v1ModelPair(worker, modelID)
	watch, err := k.V1C2.GrayWatch.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if err == nil {
		if err := k.V1C2.GrayWatchDue.Remove(ctx, collections.Join3(watch.WatchUntilHeight, worker, types.Hash32Key(modelID))); err != nil {
			return err
		}
	}
	incident, err := k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextIncidentSeq })
	if err != nil {
		return err
	}
	until, overflow := checkedHeightAdd(height, params.Verification.GrayWatchBlocks)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "gray watch end overflows")
	}
	watch = types.MinerGrayWatchState{
		Worker: workerAddr, ModelId: append([]byte(nil), modelID...), WatchUntilHeight: until, BatchIncidentId: incident,
		BatchStartHeight: height, ForcedPassUnclaimed: watch.ForcedPassUnclaimed,
	}
	if err := k.V1C2.GrayWatch.Set(ctx, key, watch); err != nil {
		return err
	}
	if err := k.V1C2.GrayWatchDue.Set(ctx, collections.Join3(until, worker, types.Hash32Key(modelID))); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventMinerGrayWatchOpened{
		Worker: workerAddr, ModelId: append([]byte(nil), modelID...), WatchUntilHeight: until, BatchIncidentId: incident,
	})
}

func (k Keeper) v1CloseGrayWatch(ctx context.Context, worker types.AddrKey, watch types.MinerGrayWatchState) error {
	if err := k.V1C2.GrayWatchDue.Remove(ctx, collections.Join3(watch.WatchUntilHeight, worker, types.Hash32Key(watch.ModelId))); err != nil {
		return err
	}
	if err := k.V1C2.GrayWatch.Remove(ctx, v1ModelPair(worker, watch.ModelId)); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventMinerGrayWatchClosed{Worker: watch.Worker, ModelId: append([]byte(nil), watch.ModelId...), BatchCount: watch.BatchCount})
}

// v1CreditForcedPass counts a forced audit that passed while a gray review or
// watch of the Worker and model is open: it bounds how many passed probes a
// later declaration may state (§6.3 第 4 条).
func (k Keeper) v1CreditForcedPass(ctx context.Context, worker types.AddrKey, modelID []byte) error {
	key := v1ModelPair(worker, modelID)
	review, err := k.V1C2.GrayReview.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if err == nil {
		if review.ForcedPassUnclaimed < ^uint32(0) {
			review.ForcedPassUnclaimed++
		}
		return k.V1C2.GrayReview.Set(ctx, key, review)
	}
	watch, err := k.V1C2.GrayWatch.Get(ctx, key)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if watch.ForcedPassUnclaimed < ^uint32(0) {
		watch.ForcedPassUnclaimed++
	}
	return k.V1C2.GrayWatch.Set(ctx, key, watch)
}

// v1CompleteGrayReview applies the end of a gray review (§3.1 第 5 条): more
// bad probes than the trigger count books one sporadic hit; in every case the
// gray window is cleared and the gray watch starts.
func (k Keeper) v1CompleteGrayReview(ctx context.Context, params types.TaskParamsV1, worker types.AddrKey, review types.MinerGrayReviewState, height uint64) error {
	rates, err := k.v1ModelGrayRates(ctx, params, review.ModelId)
	if err != nil {
		return err
	}
	if err := k.v1RemoveGrayReview(ctx, worker, review); err != nil {
		return err
	}
	if err := k.V1C2.GrayWindow.Remove(ctx, v1ModelPair(worker, review.ModelId)); err != nil {
		return err
	}
	if err := k.v1OpenGrayWatch(ctx, params, worker, review.Worker, review.ModelId, height); err != nil {
		return err
	}
	if review.BadProbes > rates.ProbeTriggerCount {
		return k.v1RecordSporadicHit(ctx, params, review.Worker, review.IncidentId, nil, 0, review.ModelId, height)
	}
	return nil
}

// v1GrayReviewDeadline releases the unbonding gate of a review at its
// deadline; it never deletes the review or clears its progress. A review
// whose bad probes are already over the line books its hit and moves on.
func (k Keeper) v1GrayReviewDeadline(ctx context.Context, worker types.AddrKey, modelID []byte, due, height uint64) error {
	key := v1ModelPair(worker, modelID)
	review, err := k.V1C2.GrayReview.Get(ctx, key)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil || review.DeadlineHeight != due || review.UnbondGateReleased {
		return err
	}
	params, err := k.v1C2Params(ctx)
	if err != nil {
		return err
	}
	rates, err := k.v1ModelGrayRates(ctx, params, modelID)
	if err != nil {
		return err
	}
	if review.BadProbes > rates.ProbeTriggerCount {
		return k.v1CompleteGrayReview(ctx, params, worker, review, height)
	}
	if err := k.V1C2.GrayReviewDue.Remove(ctx, collections.Join3(due, worker, types.Hash32Key(modelID))); err != nil {
		return err
	}
	review.UnbondGateReleased = true
	return k.V1C2.GrayReview.Set(ctx, key, review)
}

// v1OnDispatchForGrayReview is called when a dispatch of the Worker and model
// is recorded (§3.1 第 6 条): a review whose gate was released resumes, or,
// after a whole gray_review_max_blocks away, turns into the gray watch.
func (k Keeper) v1OnDispatchForGrayReview(ctx context.Context, params types.TaskParamsV1, worker types.AddrKey, modelID []byte, height uint64) error {
	key := v1ModelPair(worker, modelID)
	review, err := k.V1C2.GrayReview.Get(ctx, key)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if review.UnbondGateReleased {
		if height-min(height, review.LastDispatchHeight) >= params.Verification.GrayReviewMaxBlocks {
			if err := k.v1RemoveGrayReview(ctx, worker, review); err != nil {
				return err
			}
			if err := k.V1C2.GrayWindow.Remove(ctx, key); err != nil {
				return err
			}
			return k.v1OpenGrayWatch(ctx, params, worker, review.Worker, modelID, height)
		}
		deadline, overflow := checkedHeightAdd(height, params.Verification.GrayReviewMaxBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "gray review deadline overflows")
		}
		review.UnbondGateReleased = false
		review.DeadlineHeight = deadline
		if err := k.V1C2.GrayReviewDue.Set(ctx, collections.Join3(deadline, worker, types.Hash32Key(modelID))); err != nil {
			return err
		}
	}
	review.LastDispatchHeight = height
	return k.V1C2.GrayReview.Set(ctx, key, review)
}

// v1GrayWatchDeadline ends a gray watch that ran its course.
func (k Keeper) v1GrayWatchDeadline(ctx context.Context, worker types.AddrKey, modelID []byte, due uint64) error {
	watch, err := k.V1C2.GrayWatch.Get(ctx, v1ModelPair(worker, modelID))
	if errIsNotFound(err) {
		return nil
	}
	if err != nil || watch.WatchUntilHeight != due {
		return err
	}
	return k.v1CloseGrayWatch(ctx, worker, watch)
}

// v1EscalationUnverified applies the UNVERIFIED_TIMEOUT rule to an escalation
// order: in DRAIN it is resolved; otherwise its slot goes back to be drawn
// again.
func (k Keeper) v1EscalationUnverified(ctx context.Context, worker types.AddrKey, escalation types.MinerEscalationState, params types.TaskParamsV1, height uint64) error {
	if escalation.Phase == types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN {
		return k.v1AdvanceEscalation(ctx, worker, escalation, params, height)
	}
	if escalation.DrawnOrders > 0 {
		escalation.DrawnOrders--
	}
	return k.V1C2.Escalation.Set(ctx, worker, escalation)
}
