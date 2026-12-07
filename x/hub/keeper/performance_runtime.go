package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// performanceDayBase returns the day numbering anchor; a chain that never
// changed performance_day_blocks has none and counts from height 0.
func (k Keeper) performanceDayBase(ctx context.Context) (types.PerformanceDayBaseState, error) {
	base, err := k.PerformanceDayBase.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return types.PerformanceDayBaseState{}, nil
	}
	return base, err
}

// PerformanceToday is the counting day of height under the current parameters.
func (k Keeper) PerformanceToday(ctx context.Context, params types.HubParamsV2, height uint64) (uint64, error) {
	base, err := k.performanceDayBase(ctx)
	if err != nil {
		return 0, err
	}
	return types.PerformanceDay(height, base, params.DispatchWeight.PerformanceDayBlocks)
}

func (k Keeper) loadPerformanceCounter(ctx context.Context, operator string, bucketID []byte, duty shared.Duty) (types.PerformanceCounterState, error) {
	row, err := k.PerformanceCounter.Get(ctx, types.NewPerformanceCounterKey(operator, bucketID, duty))
	if errors.Is(err, collections.ErrNotFound) {
		return types.NewPerformanceCounter(operator, bucketID, duty), nil
	}
	return row, err
}

func (k Keeper) savePerformanceCounter(ctx context.Context, row types.PerformanceCounterState) error {
	return k.PerformanceCounter.Set(ctx, types.NewPerformanceCounterKey(row.OperatorAddress, row.BucketId, row.Duty), row)
}

func (k Keeper) loadPerformanceOperator(ctx context.Context, operator string) (types.PerformanceOperatorState, error) {
	row, err := k.PerformanceOperator.Get(ctx, operator)
	if errors.Is(err, collections.ErrNotFound) {
		return types.PerformanceOperatorState{SchemaVersion: types.PerformanceOperatorSchemaVersionV1, OperatorAddress: operator}, nil
	}
	return row, err
}

func (k Keeper) loadBucketTotals(ctx context.Context, bucketID []byte, duty shared.Duty) (types.PerformanceBucketTotalsState, error) {
	row, err := k.PerformanceBucketTotals.Get(ctx, types.NewPerformanceBucketKey(bucketID, duty))
	if errors.Is(err, collections.ErrNotFound) {
		return types.NewBucketTotals(bucketID, duty), nil
	}
	return row, err
}

// updateCounter applies one change to a counter row in its own read-write, so
// an operator that appears twice in one fact sees its earlier change.
func (k Keeper) updateCounter(ctx context.Context, operator string, bucketID []byte, duty shared.Duty, change func(*types.PerformanceCounterState) error) error {
	row, err := k.loadPerformanceCounter(ctx, operator, bucketID, duty)
	if err != nil {
		return err
	}
	if err := change(&row); err != nil {
		return err
	}
	return k.savePerformanceCounter(ctx, row)
}

// RecordDispatchAttempts counts the attempts of an accepted dispatch record.
// The winner's accept is applied last so a NO_CAPACITY reject by the same node
// earlier in the record can still be offset by it.
func (k Keeper) RecordDispatchAttempts(ctx context.Context, fact types.DispatchAttemptsFact) error {
	if len(fact.BucketID) != shared.Hash32KeySize || fact.Height == 0 {
		return fmt.Errorf("dispatch attempt fact is invalid")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	today, err := k.PerformanceToday(ctx, params, fact.Height)
	if err != nil {
		return err
	}
	window := params.DispatchWeight.CollisionWindowBlocks
	var accepts []string
	for _, attempt := range fact.Attempts {
		switch attempt.Count {
		case types.DispatchAttemptUncounted:
		case types.DispatchAttemptAccepted:
			accepts = append(accepts, attempt.Operator)
		case types.DispatchAttemptRejected:
			if err := k.countReject(ctx, attempt.Operator, fact.BucketID, today, true); err != nil {
				return err
			}
		case types.DispatchAttemptNoCapacity:
			op, err := k.loadPerformanceOperator(ctx, attempt.Operator)
			if err != nil {
				return err
			}
			counted := types.NoteNoCapacityReject(&op, fact.Height, today, window, fact.BucketID) == types.CollisionCounted
			if err := k.PerformanceOperator.Set(ctx, attempt.Operator, op); err != nil {
				return err
			}
			if err := k.countReject(ctx, attempt.Operator, fact.BucketID, today, counted); err != nil {
				return err
			}
		case types.DispatchAttemptLiabilityExhausted:
			holds, err := k.liabilityExhaustionHolds(ctx, params, attempt.Operator, fact.OrderValue, fact.StakelessAdmission, fact.Height)
			if err != nil {
				return err
			}
			if err := k.countReject(ctx, attempt.Operator, fact.BucketID, today, !holds); err != nil {
				return err
			}
		default:
			return fmt.Errorf("dispatch attempt count %d is invalid", attempt.Count)
		}
	}
	for _, operator := range accepts {
		op, err := k.loadPerformanceOperator(ctx, operator)
		if err != nil {
			return err
		}
		revoked, found := types.NoteAccept(&op, fact.Height, window)
		if err := k.PerformanceOperator.Set(ctx, operator, op); err != nil {
			return err
		}
		if found {
			if err := k.updateCounter(ctx, operator, revoked.BucketID, shared.DutyWorker, func(row *types.PerformanceCounterState) error {
				row.RevokeReject(revoked.Day)
				return nil
			}); err != nil {
				return err
			}
		}
		if err := k.updateCounter(ctx, operator, fact.BucketID, shared.DutyWorker, func(row *types.PerformanceCounterState) error {
			row.AddDispatch(today, false)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// countReject counts a recorded reject as a dispatch and a reject. An exempt
// reject (a collision, or a liability exhaustion the chain confirmed) is
// neither, so it leaves the reject rate's denominator alone too.
func (k Keeper) countReject(ctx context.Context, operator string, bucket []byte, today uint64, counted bool) error {
	if !counted {
		return nil
	}
	return k.updateCounter(ctx, operator, bucket, shared.DutyWorker, func(row *types.PerformanceCounterState) error {
		row.AddDispatch(today, true)
		return nil
	})
}

// liabilityExhaustionHolds checks a LIABILITY_EXHAUSTED reject at record
// height: the Worker's bond in force is below worker_bond_order_value_multiple
// times the order's value (a Worker without a bond row has a bond of zero), a
// bonded Worker's available bond is below this order's reservation, or a
// Worker with no bond is at the in-flight cap.
func (k Keeper) liabilityExhaustionHolds(ctx context.Context, params types.HubParamsV2, operator string, orderValue uint64, stakeless bool, height uint64) (bool, error) {
	bond, exists, err := k.loadServiceBond(ctx, operator)
	if err != nil {
		return false, err
	}
	epoch := epochForHeight(height, normalizedEpochLengthBlocks(params))
	if !exists {
		return types.BondBelowOrderMultiple(0, orderValue, params.Service.WorkerBondOrderValueMultiple), nil
	}
	effective := types.EffectiveActiveBond(bond, epoch)
	if types.BondBelowOrderMultiple(effective, orderValue, params.Service.WorkerBondOrderValueMultiple) {
		return true, nil
	}
	if effective == 0 {
		if !stakeless {
			return false, nil
		}
		node, found, err := k.loadCortexNode(ctx, operator)
		if err != nil || !found {
			return false, err
		}
		return node.ActiveTaskLiabilityCount >= params.DispatchWeight.UnstakedInflightCap, nil
	}
	slashBps, minLiability, coverageBps, err := taskLiabilityEconomics(params.Service)
	if err != nil {
		return false, err
	}
	required, err := types.RequiredTaskLiabilityForMode(stakeless, effective, orderValue, coverageBps, slashBps, minLiability)
	if err != nil {
		// An order too large to cover cannot be reserved at all.
		return true, nil
	}
	return types.AvailableBond(bond, epoch) < required, nil
}

// RecordDispatchIneligible counts a winner the chain refused at record time as
// one dispatch and one reject.
func (k Keeper) RecordDispatchIneligible(ctx context.Context, operator string, bucketID []byte, height uint64) error {
	return k.recordWorkerReject(ctx, operator, bucketID, height, true)
}

// RecordInferTimeoutReject counts a missed receipt deadline as a reject; its
// dispatch was counted when the record was accepted.
func (k Keeper) RecordInferTimeoutReject(ctx context.Context, operator string, bucketID []byte, height uint64) error {
	return k.recordWorkerReject(ctx, operator, bucketID, height, false)
}

func (k Keeper) recordWorkerReject(ctx context.Context, operator string, bucketID []byte, height uint64, dispatched bool) error {
	if len(bucketID) != shared.Hash32KeySize || height == 0 {
		return fmt.Errorf("worker reject fact is invalid")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	today, err := k.PerformanceToday(ctx, params, height)
	if err != nil {
		return err
	}
	return k.updateCounter(ctx, operator, bucketID, shared.DutyWorker, func(row *types.PerformanceCounterState) error {
		if dispatched {
			row.AddDispatch(today, true)
		} else {
			row.AddReject(today)
		}
		return nil
	})
}

// RecordVerifierWindow counts window membership and hand-raises when a legal
// set is frozen.
func (k Keeper) RecordVerifierWindow(ctx context.Context, fact types.VerifierWindowFact) error {
	if len(fact.BucketID) != shared.Hash32KeySize || fact.Height == 0 || len(fact.Window) != len(fact.Handraised) {
		return fmt.Errorf("verifier window fact is invalid")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	today, err := k.PerformanceToday(ctx, params, fact.Height)
	if err != nil {
		return err
	}
	for i, operator := range fact.Window {
		handraised := fact.Handraised[i]
		if err := k.updateCounter(ctx, operator, fact.BucketID, shared.DutyVerifier, func(row *types.PerformanceCounterState) error {
			row.AddWindow(today, handraised)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// RecordSettlementPerformance counts one normal settlement for the paid
// Worker and every Verifier selection, and mirrors settled counts and speed
// into the bucket totals.
func (k Keeper) RecordSettlementPerformance(ctx context.Context, fact types.SettlementPerformanceFact) error {
	if len(fact.BucketID) != shared.Hash32KeySize || fact.Height == 0 {
		return fmt.Errorf("settlement performance fact is invalid")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	today, err := k.PerformanceToday(ctx, params, fact.Height)
	if err != nil {
		return err
	}
	if fact.Worker != "" && fact.WorkerPaid {
		op, err := k.loadPerformanceOperator(ctx, fact.Worker)
		if err != nil {
			return err
		}
		speed, hasSpeed := settlementSpeed(fact, op)
		if err := k.updateCounter(ctx, fact.Worker, fact.BucketID, shared.DutyWorker, func(row *types.PerformanceCounterState) error {
			row.AddSettled(today, params.DispatchWeight.EffectiveWeekMinSettled, speed, hasSpeed)
			return nil
		}); err != nil {
			return err
		}
		if err := k.addBucketSettled(ctx, fact.BucketID, shared.DutyWorker, today, speed, hasSpeed); err != nil {
			return err
		}
		if err := k.touchOperatorActivity(ctx, fact.Worker, fact.Height); err != nil {
			return err
		}
	}
	verifierWeek := params.DispatchWeight.EffectiveWeekMinSettled
	if fact.AnchorBucket {
		verifierWeek = params.DispatchWeight.AnchorVerifierEffectiveWeekMinSettled
	}
	for _, selection := range fact.Verifiers {
		if err := k.updateCounter(ctx, selection.Operator, fact.BucketID, shared.DutyVerifier, func(row *types.PerformanceCounterState) error {
			if err := row.AddSelection(today, selection.Reliable); err != nil {
				return err
			}
			if selection.Paid {
				row.AddSettled(today, verifierWeek, 0, false)
			}
			return nil
		}); err != nil {
			return err
		}
		if !selection.Paid {
			continue
		}
		if err := k.addBucketSettled(ctx, fact.BucketID, shared.DutyVerifier, today, 0, false); err != nil {
			return err
		}
		if err := k.touchOperatorActivity(ctx, selection.Operator, fact.Height); err != nil {
			return err
		}
	}
	return nil
}

// settlementSpeed is blocks per output token scaled by 1e6. Orders recorded
// while the Worker prepared anchor material, and orders without output, carry
// no speed value.
func settlementSpeed(fact types.SettlementPerformanceFact, op types.PerformanceOperatorState) (uint64, bool) {
	if fact.GeneratedTokens == 0 || fact.ReceiptHeight < fact.RecordHeight || op.InAnchorPrep(fact.RecordHeight) {
		return 0, false
	}
	blocks := fact.ReceiptHeight - fact.RecordHeight
	speed := types.SlashByFraction(blocks, types.CandidateWeightScale, fact.GeneratedTokens)
	return speed, true
}

func (k Keeper) addBucketSettled(ctx context.Context, bucketID []byte, duty shared.Duty, today, speed uint64, hasSpeed bool) error {
	totals, err := k.loadBucketTotals(ctx, bucketID, duty)
	if err != nil {
		return err
	}
	totals.AddSettled(today, speed, hasSpeed)
	return k.PerformanceBucketTotals.Set(ctx, types.NewPerformanceBucketKey(bucketID, duty), totals)
}

// NoteAnchorPrep records the window in which a sampled Worker prepares anchor
// material; its orders recorded inside the window do not count toward speed.
func (k Keeper) NoteAnchorPrep(ctx context.Context, operator string, from, until uint64) error {
	op, err := k.loadPerformanceOperator(ctx, operator)
	if err != nil {
		return err
	}
	types.NoteAnchorPrep(&op, from, until)
	return k.PerformanceOperator.Set(ctx, operator, op)
}

// applyPenaltyForFault records the penalty a newly recorded role fault carries.
func (k Keeper) applyPenaltyForFault(ctx context.Context, operator string, duty shared.Duty, faultType string, height uint64) error {
	kind, trigger, ok := types.PenaltyForFaultType(faultType)
	if !ok {
		return nil
	}
	return k.applyPenalty(ctx, operator, duty, kind, trigger, height)
}

func (k Keeper) applyPenalty(ctx context.Context, operator string, duty shared.Duty, kind types.PenaltyEventKind, trigger types.PenaltyTriggerV1, height uint64) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	key := types.NewPenaltyStateKey(operator, duty)
	current, err := k.PenaltyState.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		current = types.PenaltyState{SchemaVersion: types.PenaltyStateSchemaVersionV1, OperatorAddress: operator, Duty: duty}
	} else if err != nil {
		return err
	}
	next, err := types.ApplyPenaltyEvent(current, kind, height)
	if err != nil {
		return err
	}
	if err := k.PenaltyState.Set(ctx, key, next); err != nil {
		return err
	}
	if next.JailTier == current.JailTier && next.Cheat == current.Cheat {
		// A fault at the deepest tier only restarts recovery: the factor, and
		// so the announcement and the snapshot inputs, stay as they were.
		return nil
	}
	return k.penaltyChanged(ctx, current, next, trigger, params)
}

// advancePenaltyRecovery credits a fault-free released duty. units is the
// anchor panel unit for an audit panel duty and 1 otherwise.
func (k Keeper) advancePenaltyRecovery(ctx context.Context, operator string, duty shared.Duty, auditPanel bool, height uint64) error {
	key := types.NewPenaltyStateKey(operator, duty)
	current, err := k.PenaltyState.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	units := uint32(1)
	if auditPanel {
		units = params.DispatchWeight.AnchorVerifierRecoveryUnit
	}
	next, changed := types.AdvancePenaltyRecovery(current, units, params.DispatchWeight, height)
	if types.PenaltyCleared(next) {
		if err := k.PenaltyState.Remove(ctx, key); err != nil {
			return err
		}
	} else if err := k.PenaltyState.Set(ctx, key, next); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	return k.penaltyChanged(ctx, current, next, types.PenaltyTriggerV1_PENALTY_TRIGGER_V1_RECOVERY, params)
}

// penaltyChanged announces a changed tier or cheat mark and refreshes the
// node's unsealed snapshot inputs, which freeze the penalty factor.
func (k Keeper) penaltyChanged(ctx context.Context, before, after types.PenaltyState, trigger types.PenaltyTriggerV1, params types.HubParamsV2) error {
	mustEmitHubEvent(ctx, &types.EventPenaltyChanged{
		Operator: after.OperatorAddress, Duty: after.Duty,
		OldJailTier: before.JailTier, NewJailTier: after.JailTier, Cheat: after.Cheat,
		Trigger: trigger, PenaltyFactorPpm: types.PenaltyFactorPPM(after, params.DispatchWeight),
	})
	return k.refreshCandidateWeightInputs(ctx, after.OperatorAddress)
}

// penaltyFactor reads one duty's current factor; no row means no penalty.
func (k Keeper) penaltyFactor(ctx context.Context, params types.HubParamsV2, operator string, duty shared.Duty) (uint32, error) {
	state, err := k.PenaltyState.Get(ctx, types.NewPenaltyStateKey(operator, duty))
	if errors.Is(err, collections.ErrNotFound) {
		return uint32(types.CandidateWeightScale), nil
	}
	if err != nil {
		return 0, err
	}
	return types.PenaltyFactorPPM(state, params.DispatchWeight), nil
}

// stakelessAdmission reads the live switch. Admission and bond status follow
// the current parameters; dispatch reads the switch frozen in its snapshot.
func (k Keeper) stakelessAdmission(ctx context.Context) (bool, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return false, err
	}
	return params.DispatchWeight.StakelessAdmission, nil
}

// applyDispatchWeightTransition writes the state a parameter update implies, in
// the update's transaction: a new day numbering anchor when the day length
// changes, and the jail migration cursor when the weight rule moves to 2.
func (k Keeper) applyDispatchWeightTransition(ctx context.Context, current, next types.DispatchWeightParamsV1, height uint64) error {
	if next.PerformanceDayBlocks != current.PerformanceDayBlocks {
		base, err := k.performanceDayBase(ctx)
		if err != nil {
			return err
		}
		nextBase, err := types.NextPerformanceDayBase(height, base, current.PerformanceDayBlocks)
		if err != nil {
			return err
		}
		if err := k.PerformanceDayBase.Set(ctx, nextBase); err != nil {
			return err
		}
	}
	if current.WeightRuleVersion == types.WeightRuleVersionV1 && next.WeightRuleVersion == types.WeightRuleVersionV2 {
		return k.JailMigrationCursor.Set(ctx, types.JailMigrationCursorState{})
	}
	return nil
}

func (k Keeper) weightRuleV2(ctx context.Context) (bool, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return false, err
	}
	return params.DispatchWeight.WeightRuleVersion == types.WeightRuleVersionV2, nil
}
