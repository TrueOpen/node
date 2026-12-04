package keeper

import (
	"context"
	"errors"
	"fmt"
	"math"

	"cosmossdk.io/collections"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// initDispatchWeightGenesis imports the dispatch weight state after service
// bonds and candidate slots, then rebuilds every derived index from its
// primary rows. Bond import already ran the slot and idle hooks against a
// half-imported store, so the derived indexes are cleared before the rebuild.
func (k Keeper) initDispatchWeightGenesis(ctx context.Context, gs types.GenesisState, height uint64) error {
	params := gs.Params
	if gs.PerformanceDayBase != nil {
		if gs.PerformanceDayBase.BaseHeight > height {
			return fmt.Errorf("performance day base is in the future")
		}
		if err := k.PerformanceDayBase.Set(ctx, *gs.PerformanceDayBase); err != nil {
			return err
		}
	}
	today, err := k.PerformanceToday(ctx, params, height)
	if err != nil {
		return err
	}
	for _, row := range gs.PerformanceCounters {
		if err := row.Validate(today); err != nil {
			return err
		}
		key := types.NewPerformanceCounterKey(row.OperatorAddress, row.BucketId, row.Duty)
		if err := setUnique(ctx, k.PerformanceCounter, key, row, "performance counter"); err != nil {
			return err
		}
	}
	for _, row := range gs.PerformanceOperators {
		if err := row.Validate(); err != nil {
			return err
		}
		if err := setUnique(ctx, k.PerformanceOperator, row.OperatorAddress, row, "performance operator"); err != nil {
			return err
		}
	}
	for _, row := range gs.PerformanceBucketTotals {
		if err := row.Validate(today); err != nil {
			return err
		}
		if err := setUnique(ctx, k.PerformanceBucketTotals, types.NewPerformanceBucketKey(row.BucketId, row.Duty), row, "performance bucket totals"); err != nil {
			return err
		}
	}
	if err := k.EnsurePerformanceBucketTotalsInvariant(ctx, today); err != nil {
		return err
	}
	for _, row := range gs.PerformanceBuildBuckets {
		if len(row.BucketId) != shared.Hash32KeySize || !validQueryDuty(row.Duty) {
			return fmt.Errorf("performance build bucket row is invalid")
		}
		if err := setUnique(ctx, k.PerformanceBuildBucket, types.NewPerformanceBuildBucketKey(row.TargetEpoch, row.BucketId, row.Duty), row, "performance build bucket"); err != nil {
			return err
		}
	}
	for _, row := range gs.PenaltyStates {
		if err := row.Validate(); err != nil {
			return err
		}
		if err := setUnique(ctx, k.PenaltyState, types.NewPenaltyStateKey(row.OperatorAddress, row.Duty), row, "penalty state"); err != nil {
			return err
		}
	}
	if gs.JailMigrationCursor != nil {
		if params.DispatchWeight.WeightRuleVersion != types.WeightRuleVersionV2 {
			return fmt.Errorf("jail migration cursor exists under weight rule 1")
		}
		if err := k.JailMigrationCursor.Set(ctx, *gs.JailMigrationCursor); err != nil {
			return err
		}
	}
	if gs.CandidateSlotSeq != nil {
		if err := k.CandidateSlotSeq.Set(ctx, *gs.CandidateSlotSeq); err != nil {
			return err
		}
	}
	if err := k.rebuildCandidateSlotAdmission(ctx, gs); err != nil {
		return err
	}
	return k.rebuildUnstakedIdleIndex(ctx, params)
}

// setUnique writes an imported row and refuses a second row under the same key.
func setUnique[K, V any](ctx context.Context, m collections.Map[K, V], key K, value V, name string) error {
	has, err := m.Has(ctx, key)
	if err != nil {
		return err
	}
	if has {
		return fmt.Errorf("duplicate %s in genesis", name)
	}
	return m.Set(ctx, key, value)
}

// EnsurePerformanceBucketTotalsInvariant checks, for every day of the window
// that ends on today, that each totals slot equals the sum of its members'
// slots of that day and that no member slot holds settled data for a day its
// bucket slot never saw. A ring slot is cleared only when it is written again,
// so an idle member's slot and its bucket's slot may hold different old days;
// slots outside the window are not compared.
func (k Keeper) EnsurePerformanceBucketTotalsInvariant(ctx context.Context, today uint64) error {
	type sums struct{ settled, speedSum, speedCount uint64 }
	type slotKey struct {
		bucket string
		duty   shared.Duty
		index  int
		day    uint64
	}
	members := map[slotKey]sums{}
	iter, err := k.PerformanceCounter.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	for ; iter.Valid(); iter.Next() {
		row, err := iter.Value()
		if err != nil {
			iter.Close()
			return err
		}
		for i, slot := range row.Days {
			if !types.InPerformanceWindow(slot.Day, today) || slot.Settled == 0 && slot.SpeedCount == 0 {
				continue
			}
			key := slotKey{string(row.BucketId), row.Duty, i, slot.Day}
			s := members[key]
			s.settled += uint64(slot.Settled)
			s.speedSum += slot.SpeedSum
			s.speedCount += uint64(slot.SpeedCount)
			members[key] = s
		}
	}
	iter.Close()
	totals, err := k.PerformanceBucketTotals.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer totals.Close()
	for ; totals.Valid(); totals.Next() {
		row, err := totals.Value()
		if err != nil {
			return err
		}
		for i, slot := range row.Days {
			if !types.InPerformanceWindow(slot.Day, today) {
				continue
			}
			key := slotKey{string(row.BucketId), row.Duty, i, slot.Day}
			got := members[key]
			if got.settled != slot.Settled || got.speedSum != slot.SpeedSum || got.speedCount != slot.SpeedCount {
				return fmt.Errorf("performance bucket totals disagree with member counters")
			}
			delete(members, key)
		}
	}
	for key, s := range members {
		if s.settled != 0 || s.speedCount != 0 {
			return fmt.Errorf("performance counter slot %d of day %d has no bucket totals", key.index, key.day)
		}
	}
	return nil
}

// rebuildCandidateSlotAdmission imports the waitlist and the allocation order
// and rebuilds the bonded index, the unbonded count, both reverse maps and the
// free-slot index from the slot table, checking both directions.
func (k Keeper) rebuildCandidateSlotAdmission(ctx context.Context, gs types.GenesisState) error {
	for _, clear := range []func() error{
		func() error { return k.CandidateSlotStakedByBond.Clear(ctx, nil) },
		func() error { return k.CandidateSlotUnstakedBySeq.Clear(ctx, nil) },
		func() error { return k.CandidateSlotUnstakedSeqByOperator.Clear(ctx, nil) },
		func() error { return k.CandidateSlotWaitlist.Clear(ctx, nil) },
		func() error { return k.CandidateSlotWaitlistByOperator.Clear(ctx, nil) },
		func() error { return k.CandidateSlotFreeIndex.Clear(ctx, nil) },
	} {
		if err := clear(); err != nil {
			return err
		}
	}
	seqLimit := uint64(0)
	if gs.CandidateSlotSeq != nil {
		seqLimit = gs.CandidateSlotSeq.NextSeq
	}
	unbonded := map[string]uint64{}
	for _, entry := range gs.CandidateSlotUnstakedBySeq {
		if entry.AllocSeq >= seqLimit {
			return fmt.Errorf("unbonded slot sequence %d is not below next_seq", entry.AllocSeq)
		}
		if _, dup := unbonded[entry.OperatorAddress]; dup {
			return fmt.Errorf("duplicate unbonded slot holder %s", entry.OperatorAddress)
		}
		unbonded[entry.OperatorAddress] = entry.AllocSeq
		if err := k.CandidateSlotUnstakedBySeq.Set(ctx, collections.Join(entry.AllocSeq, entry.OperatorAddress)); err != nil {
			return err
		}
		if err := k.CandidateSlotUnstakedSeqByOperator.Set(ctx, entry.OperatorAddress, entry.AllocSeq); err != nil {
			return err
		}
	}
	iter, err := k.CandidateSlotCurrent.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	var slots []types.CandidateSlotCurrentState
	for ; iter.Valid(); iter.Next() {
		stored, err := iter.Value()
		if err != nil {
			iter.Close()
			return err
		}
		slot, err := k.ProjectCandidateSlotCurrentStore(stored)
		if err != nil {
			iter.Close()
			return err
		}
		slots = append(slots, slot)
	}
	iter.Close()
	holders := map[string]bool{}
	for _, slot := range slots {
		if err := k.noteCandidateSlotStatus(ctx, slot); err != nil {
			return err
		}
		if slot.Status != candidateSlotAllocated {
			continue
		}
		bond, err := k.GetServiceBondState(ctx, slot.OperatorAddress)
		if err != nil {
			return err
		}
		amount := candidateSlotBond(bond)
		_, listed := unbonded[slot.OperatorAddress]
		if (amount == 0) != listed {
			return fmt.Errorf("slot holder %s and the unbonded allocation order disagree", slot.OperatorAddress)
		}
		holders[slot.OperatorAddress] = true
		if amount > 0 {
			if err := k.CandidateSlotStakedByBond.Set(ctx, collections.Join(amount, slot.OperatorAddress)); err != nil {
				return err
			}
		}
	}
	for operator := range unbonded {
		if !holders[operator] {
			return fmt.Errorf("unbonded allocation order lists %s, which holds no allocated slot", operator)
		}
	}
	if err := k.CandidateSlotUnstakedCount.Set(ctx, uint64(len(unbonded))); err != nil {
		return err
	}
	for _, entry := range gs.CandidateSlotWaitlist {
		if err := k.validateWaitlistEntry(ctx, entry, seqLimit); err != nil {
			return err
		}
		if has, err := k.CandidateSlotWaitlistByOperator.Has(ctx, entry.OperatorAddress); err != nil {
			return err
		} else if has {
			return fmt.Errorf("operator %s waits twice", entry.OperatorAddress)
		}
		if err := k.CandidateSlotWaitlist.Set(ctx, types.NewCandidateSlotWaitlistKey(entry), entry); err != nil {
			return err
		}
		if err := k.CandidateSlotWaitlistByOperator.Set(ctx, entry.OperatorAddress, entry); err != nil {
			return err
		}
	}
	return nil
}

// validateWaitlistEntry checks the class against the current bond and the rank
// against that class: a bonded waiter ranks by bond, an unbonded one by a
// sequence below next_seq.
func (k Keeper) validateWaitlistEntry(ctx context.Context, entry types.CandidateSlotWaitlistState, seqLimit uint64) error {
	if _, _, err := k.requireCanonicalAddress("operator_address", entry.OperatorAddress); err != nil {
		return err
	}
	bond, err := k.GetServiceBondState(ctx, entry.OperatorAddress)
	if err != nil {
		return err
	}
	amount := candidateSlotBond(bond)
	switch entry.Class {
	case types.CandidateSlotClassBonded:
		if amount == 0 || entry.RankKey != math.MaxUint64-amount {
			return fmt.Errorf("bonded waitlist entry of %s has a stale rank", entry.OperatorAddress)
		}
	case types.CandidateSlotClassUnbonded:
		if amount != 0 || entry.RankKey >= seqLimit {
			return fmt.Errorf("unbonded waitlist entry of %s is invalid", entry.OperatorAddress)
		}
	default:
		return fmt.Errorf("waitlist class %d is invalid", entry.Class)
	}
	return nil
}

// rebuildUnstakedIdleIndex lists every live node without a bond by its last
// activity while stakeless admission is on, and rejects a live zero bond while
// it is off, where such a row could never arise.
func (k Keeper) rebuildUnstakedIdleIndex(ctx context.Context, params types.HubParamsV2) error {
	if err := k.UnstakedIdleIndex.Clear(ctx, nil); err != nil {
		return err
	}
	iter, err := k.ServiceBond.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	var bonds []types.ServiceBondState
	for ; iter.Valid(); iter.Next() {
		operator, err := iter.Key()
		if err != nil {
			iter.Close()
			return err
		}
		bond, _, err := k.loadServiceBond(ctx, operator)
		if err != nil {
			iter.Close()
			return err
		}
		bonds = append(bonds, bond)
	}
	iter.Close()
	for _, bond := range bonds {
		live := types.IsLiveServiceBondStatus(bond.Status) || bond.Status == types.ServiceBondStatusJailed
		if live && bond.ActiveBond == 0 && !params.DispatchWeight.StakelessAdmission {
			return fmt.Errorf("live service bond %s is zero without stakeless admission", bond.OperatorAddress)
		}
		if err := k.syncUnstakedIdleIndex(ctx, params, bond); err != nil {
			return err
		}
	}
	return nil
}

// exportDispatchWeightGenesis writes every exported dispatch weight row.
func (k Keeper) exportDispatchWeightGenesis(ctx context.Context, genesis *types.GenesisState) error {
	var err error
	if genesis.PerformanceCounters, err = collectMapValues(ctx, k.PerformanceCounter); err != nil {
		return err
	}
	if genesis.PerformanceOperators, err = collectMapValues(ctx, k.PerformanceOperator); err != nil {
		return err
	}
	if genesis.PerformanceBucketTotals, err = collectMapValues(ctx, k.PerformanceBucketTotals); err != nil {
		return err
	}
	if genesis.PerformanceBuildBuckets, err = collectMapValues(ctx, k.PerformanceBuildBucket); err != nil {
		return err
	}
	if genesis.PenaltyStates, err = collectMapValues(ctx, k.PenaltyState); err != nil {
		return err
	}
	if genesis.CandidateSlotWaitlist, err = collectMapValues(ctx, k.CandidateSlotWaitlist); err != nil {
		return err
	}
	if cursor, err := k.JailMigrationCursor.Get(ctx); err == nil {
		genesis.JailMigrationCursor = &cursor
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if seq, err := k.CandidateSlotSeq.Get(ctx); err == nil {
		genesis.CandidateSlotSeq = &seq
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if base, err := k.PerformanceDayBase.Get(ctx); err == nil {
		genesis.PerformanceDayBase = &base
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	iter, err := k.CandidateSlotUnstakedBySeq.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	genesis.CandidateSlotUnstakedBySeq = []types.CandidateSlotUnstakedBySeqEntry{}
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return err
		}
		genesis.CandidateSlotUnstakedBySeq = append(genesis.CandidateSlotUnstakedBySeq, types.CandidateSlotUnstakedBySeqEntry{AllocSeq: key.K1(), OperatorAddress: key.K2()})
	}
	return nil
}
