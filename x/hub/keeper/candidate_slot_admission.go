package keeper

import (
	"context"
	"errors"
	"fmt"
	"math"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
)

// candidateSlotBond is the bond slot admission ranks a node by: the stored
// effective amount. It changes only when the bond is written - a decrease at
// once, a top-up when the effective-bond runner normalizes it - so the index
// key of a holder can always be rebuilt from its previous stored bond.
func candidateSlotBond(bond types.ServiceBondState) uint64 {
	return bond.EffectiveActiveBond
}

// unstakedSlotShare is the most ALLOCATED slots holders without a bond may hold.
func unstakedSlotShare(params types.HubParamsV2) uint64 {
	return uint64(params.CandidatePool.CandidateSlotHardCapacity) * uint64(params.DispatchWeight.UnstakedSlotSharePpm) / types.CandidateWeightScale
}

func (k Keeper) unstakedSlotCount(ctx context.Context) (uint64, error) {
	count, err := k.CandidateSlotUnstakedCount.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return count, err
}

func (k Keeper) nextCandidateSlotSeq(ctx context.Context) (uint64, error) {
	seq, err := k.CandidateSlotSeq.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		seq = types.CandidateSlotSeqState{}
	} else if err != nil {
		return 0, err
	}
	value := seq.NextSeq
	if value == math.MaxUint64 {
		return 0, fmt.Errorf("candidate slot sequence overflow")
	}
	seq.NextSeq = value + 1
	return value, k.CandidateSlotSeq.Set(ctx, seq)
}

// indexSlotHolder adds an ALLOCATED holder to the index its bond selects.
func (k Keeper) indexSlotHolder(ctx context.Context, operator string, bond uint64) error {
	if bond > 0 {
		return k.CandidateSlotStakedByBond.Set(ctx, collections.Join(bond, operator))
	}
	seq, err := k.nextCandidateSlotSeq(ctx)
	if err != nil {
		return err
	}
	if err := k.CandidateSlotUnstakedBySeq.Set(ctx, collections.Join(seq, operator)); err != nil {
		return err
	}
	if err := k.CandidateSlotUnstakedSeqByOperator.Set(ctx, operator, seq); err != nil {
		return err
	}
	count, err := k.unstakedSlotCount(ctx)
	if err != nil {
		return err
	}
	return k.CandidateSlotUnstakedCount.Set(ctx, count+1)
}

// unindexSlotHolder removes a holder that leaves ALLOCATED or changes class.
func (k Keeper) unindexSlotHolder(ctx context.Context, operator string, bond uint64) error {
	if bond > 0 {
		return k.CandidateSlotStakedByBond.Remove(ctx, collections.Join(bond, operator))
	}
	seq, err := k.CandidateSlotUnstakedSeqByOperator.Get(ctx, operator)
	if errors.Is(err, collections.ErrNotFound) {
		return fmt.Errorf("unbonded slot holder %s has no allocation sequence", operator)
	}
	if err != nil {
		return err
	}
	if err := k.CandidateSlotUnstakedBySeq.Remove(ctx, collections.Join(seq, operator)); err != nil {
		return err
	}
	if err := k.CandidateSlotUnstakedSeqByOperator.Remove(ctx, operator); err != nil {
		return err
	}
	count, err := k.unstakedSlotCount(ctx)
	if err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("unbonded slot count underflow")
	}
	return k.CandidateSlotUnstakedCount.Set(ctx, count-1)
}

// noteCandidateSlotStatus keeps FreeIndex equal to the set of FREE slots that
// can still be reused. WriteCandidateSlotCurrent calls it on every write.
func (k Keeper) noteCandidateSlotStatus(ctx context.Context, state types.CandidateSlotCurrentState) error {
	if state.Status == candidateSlotFree && state.SlotVersion != math.MaxUint64 {
		return k.CandidateSlotFreeIndex.Set(ctx, state.Slot)
	}
	return k.CandidateSlotFreeIndex.Remove(ctx, state.Slot)
}

// candidateSlotAvailable reports in at most two reads whether a slot can be
// bound: a reusable FREE slot, or an index past the last slot ever written.
// Allocation keeps binding the lowest such index.
func (k Keeper) candidateSlotAvailable(ctx context.Context, capacity uint32) (bool, error) {
	free, err := k.CandidateSlotFreeIndex.Iterate(ctx, nil)
	if err != nil {
		return false, err
	}
	hasFree := free.Valid()
	free.Close()
	if hasFree {
		return true, nil
	}
	last, err := k.CandidateSlotCurrent.Iterate(ctx, new(collections.Range[uint32]).Descending())
	if err != nil {
		return false, err
	}
	defer last.Close()
	if !last.Valid() {
		return capacity > 0, nil
	}
	slot, err := last.Key()
	if err != nil {
		return false, err
	}
	return uint64(slot)+1 < uint64(capacity), nil
}

// rekeyCandidateSlotHolder follows a bond write. The previous stored bond
// gives the old index key exactly, so a holder moves between ranks or between
// the bonded and unbonded indexes without a scan.
func (k Keeper) rekeyCandidateSlotHolder(ctx context.Context, previous *types.ServiceBondState, next types.ServiceBondState) error {
	if previous == nil || candidateSlotBond(*previous) == candidateSlotBond(next) {
		return nil
	}
	operator := next.OperatorAddress
	if err := k.rekeyCandidateSlotWaiter(ctx, operator, candidateSlotBond(next)); err != nil {
		return err
	}
	reverse, err := k.ReadOperatorCandidateSlot(ctx, operator)
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := k.ReadCandidateSlotCurrent(ctx, reverse.Slot)
	if err != nil {
		return err
	}
	if current.Status != candidateSlotAllocated {
		return nil
	}
	if err := k.unindexSlotHolder(ctx, operator, candidateSlotBond(*previous)); err != nil {
		return err
	}
	if err := k.indexSlotHolder(ctx, operator, candidateSlotBond(next)); err != nil {
		return err
	}
	if candidateSlotBond(next) != 0 {
		return nil
	}
	// A holder whose bond fell to zero counts as a holder without a bond. When
	// those already filled their share, it gives its slot up and waits.
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if !params.DispatchWeight.StakelessAdmission {
		return nil
	}
	count, err := k.unstakedSlotCount(ctx)
	if err != nil || count <= unstakedSlotShare(params) {
		return err
	}
	return k.evictCandidateSlotHolder(ctx, operator, "", sdkContextHeight(sdk.UnwrapSDKContext(ctx)),
		types.CandidateSlotEvictReason_CANDIDATE_SLOT_EVICT_REASON_BOND_LOST)
}

// waitlistEntry returns the operator's waiting entry, if any.
func (k Keeper) waitlistEntry(ctx context.Context, operator string) (types.CandidateSlotWaitlistState, bool, error) {
	entry, err := k.CandidateSlotWaitlistByOperator.Get(ctx, operator)
	if errors.Is(err, collections.ErrNotFound) {
		return types.CandidateSlotWaitlistState{}, false, nil
	}
	return entry, err == nil, err
}

// enqueueCandidateSlot puts a node in the waitlist. A node already waiting in
// the same class keeps its place, so repeated membership syncs neither churn
// the queue nor repeat the event.
func (k Keeper) enqueueCandidateSlot(ctx context.Context, operator string, bond, height uint64, reason types.CandidateSlotWaitReason) error {
	class := types.CandidateSlotClassUnbonded
	if bond > 0 {
		class = types.CandidateSlotClassBonded
	}
	existing, waiting, err := k.waitlistEntry(ctx, operator)
	if err != nil {
		return err
	}
	if waiting && existing.Class == class && (class == types.CandidateSlotClassUnbonded || existing.RankKey == math.MaxUint64-bond) {
		return nil
	}
	if waiting {
		if err := k.dequeueCandidateSlot(ctx, operator); err != nil {
			return err
		}
	}
	rank := math.MaxUint64 - bond
	if class == types.CandidateSlotClassUnbonded {
		if rank, err = k.nextCandidateSlotSeq(ctx); err != nil {
			return err
		}
	}
	entry := types.CandidateSlotWaitlistState{Class: class, RankKey: rank, OperatorAddress: operator, EnqueuedHeight: height}
	if err := k.CandidateSlotWaitlist.Set(ctx, types.NewCandidateSlotWaitlistKey(entry), entry); err != nil {
		return err
	}
	if err := k.CandidateSlotWaitlistByOperator.Set(ctx, operator, entry); err != nil {
		return err
	}
	mustEmitHubEvent(ctx, &types.EventCandidateSlotWaitlisted{Operator: operator, Class: class, Reason: reason})
	return nil
}

func (k Keeper) dequeueCandidateSlot(ctx context.Context, operator string) error {
	entry, waiting, err := k.waitlistEntry(ctx, operator)
	if err != nil || !waiting {
		return err
	}
	if err := k.CandidateSlotWaitlist.Remove(ctx, types.NewCandidateSlotWaitlistKey(entry)); err != nil {
		return err
	}
	return k.CandidateSlotWaitlistByOperator.Remove(ctx, operator)
}

// rekeyCandidateSlotWaiter moves a waiting node when its bond changes class or
// amount. A bonded waiter is ranked by its current bond.
func (k Keeper) rekeyCandidateSlotWaiter(ctx context.Context, operator string, bond uint64) error {
	entry, waiting, err := k.waitlistEntry(ctx, operator)
	if err != nil || !waiting {
		return err
	}
	class := types.CandidateSlotClassUnbonded
	if bond > 0 {
		class = types.CandidateSlotClassBonded
	}
	if entry.Class == class && (class == types.CandidateSlotClassUnbonded || entry.RankKey == math.MaxUint64-bond) {
		return nil
	}
	if err := k.dequeueCandidateSlot(ctx, operator); err != nil {
		return err
	}
	rank := math.MaxUint64 - bond
	if class == types.CandidateSlotClassUnbonded {
		if rank, err = k.nextCandidateSlotSeq(ctx); err != nil {
			return err
		}
	}
	entry = types.CandidateSlotWaitlistState{Class: class, RankKey: rank, OperatorAddress: operator, EnqueuedHeight: entry.EnqueuedHeight}
	if err := k.CandidateSlotWaitlist.Set(ctx, types.NewCandidateSlotWaitlistKey(entry), entry); err != nil {
		return err
	}
	return k.CandidateSlotWaitlistByOperator.Set(ctx, operator, entry)
}

// admitWithoutCapacityFailure places an eligible node that holds no slot under
// stakeless admission. It never fails the pool build: a node that cannot be
// placed waits, and a bonded newcomer may displace one holder.
func (k Keeper) admitWithoutCapacityFailure(ctx context.Context, params types.HubParamsV2, operator string, operatorBytes []byte, epoch, height uint64) error {
	bond, err := k.GetServiceBondState(ctx, operator)
	if err != nil {
		return err
	}
	amount := candidateSlotBond(bond)
	capacity := params.CandidatePool.CandidateSlotHardCapacity
	if amount == 0 {
		count, err := k.unstakedSlotCount(ctx)
		if err != nil {
			return err
		}
		if count >= unstakedSlotShare(params) {
			return k.enqueueCandidateSlot(ctx, operator, 0, height, types.CandidateSlotWaitReason_CANDIDATE_SLOT_WAIT_REASON_UNSTAKED_SHARE_FULL)
		}
	}
	available, err := k.candidateSlotAvailable(ctx, capacity)
	if err != nil {
		return err
	}
	if available {
		bound, err := k.bindLowestCandidateSlot(ctx, operator, operatorBytes, epoch, height, capacity)
		if err != nil || bound {
			return err
		}
	}
	_, waiting, err := k.waitlistEntry(ctx, operator)
	if err != nil {
		return err
	}
	if err := k.enqueueCandidateSlot(ctx, operator, amount, height, types.CandidateSlotWaitReason_CANDIDATE_SLOT_WAIT_REASON_NO_FREE_SLOT); err != nil {
		return err
	}
	// Only a newcomer displaces a holder; a node already waiting must not
	// displace another holder on every later sync.
	if amount == 0 || waiting {
		return nil
	}
	victim, found, err := k.candidateSlotVictim(ctx, amount)
	if err != nil || !found {
		return err
	}
	return k.evictCandidateSlotHolder(ctx, victim, operator, height, types.CandidateSlotEvictReason_CANDIDATE_SLOT_EVICT_REASON_OUTBID)
}

// candidateSlotVictim is the last-allocated holder without a bond, or else the
// lowest-bonded holder whose bond is strictly below the newcomer's. Every
// displacement therefore raises the holders' total bond, so it cannot cycle.
func (k Keeper) candidateSlotVictim(ctx context.Context, newcomerBond uint64) (string, bool, error) {
	unbonded, err := k.CandidateSlotUnstakedBySeq.Iterate(ctx, new(collections.Range[collections.Pair[uint64, string]]).Descending())
	if err != nil {
		return "", false, err
	}
	if unbonded.Valid() {
		key, err := unbonded.Key()
		unbonded.Close()
		if err != nil {
			return "", false, err
		}
		return key.K2(), true, nil
	}
	unbonded.Close()
	bonded, err := k.CandidateSlotStakedByBond.Iterate(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer bonded.Close()
	if !bonded.Valid() {
		return "", false, nil
	}
	key, err := bonded.Key()
	if err != nil {
		return "", false, err
	}
	if key.K1() >= newcomerBond {
		return "", false, nil
	}
	return key.K2(), true, nil
}

// evictCandidateSlotHolder retires an ALLOCATED holder in favor of the waitlist
// and queues it again. Its slot frees through the ordinary release judgment.
func (k Keeper) evictCandidateSlotHolder(ctx context.Context, operator, replacedBy string, height uint64, reason types.CandidateSlotEvictReason) error {
	reverse, err := k.ReadOperatorCandidateSlot(ctx, operator)
	if err != nil {
		return err
	}
	current, err := k.ReadCandidateSlotCurrent(ctx, reverse.Slot)
	if err != nil {
		return err
	}
	if current.Status != candidateSlotAllocated || current.OperatorAddress != operator {
		return fmt.Errorf("candidate slot eviction target is not an allocated holder")
	}
	bond, err := k.GetServiceBondState(ctx, operator)
	if err != nil {
		return err
	}
	if err := k.unindexSlotHolder(ctx, operator, candidateSlotBond(bond)); err != nil {
		return err
	}
	current.Status = candidateSlotRetiring
	current.RetiredHeight = height
	if err := k.WriteCandidateSlotCurrent(ctx, current.Slot, current); err != nil {
		return err
	}
	if err := k.noteCandidateMembershipChange(ctx, current.Slot, height); err != nil {
		return err
	}
	mustEmitHubEvent(ctx, &types.EventCandidateSlotEvicted{
		Operator: operator, Slot: current.Slot, SlotVersion: current.SlotVersion, ReplacedByOrEmpty: replacedBy, Reason: reason,
	})
	if err := k.enqueueCandidateSlot(ctx, operator, candidateSlotBond(bond), height, types.CandidateSlotWaitReason_CANDIDATE_SLOT_WAIT_REASON_EVICTED); err != nil {
		return err
	}
	return k.tryReleaseCandidateSlot(ctx, current, height)
}

// fillCandidateSlotsFromWaitlist places waiting nodes in key order while a slot
// is available, checking at most limit entries. Ineligible entries are dropped;
// an unbonded entry waits while the unbonded share is full.
func (k Keeper) fillCandidateSlotsFromWaitlist(ctx context.Context, params types.HubParamsV2, height uint64) error {
	if !params.DispatchWeight.StakelessAdmission {
		return nil
	}
	capacity := params.CandidatePool.CandidateSlotHardCapacity
	epoch := epochForHeight(height, normalizedEpochLengthBlocks(params))
	limit := params.DispatchWeight.MaxCandidateSlotWaitlistScanPerRelease
	var cursor *collections.Range[types.CandidateSlotWaitlistKeyTriple]
	for checked := uint32(0); checked < limit; checked++ {
		available, err := k.candidateSlotAvailable(ctx, capacity)
		if err != nil || !available {
			return err
		}
		if cursor == nil {
			cursor = new(collections.Range[types.CandidateSlotWaitlistKeyTriple])
		}
		iter, err := k.CandidateSlotWaitlist.Iterate(ctx, cursor)
		if err != nil {
			return err
		}
		if !iter.Valid() {
			iter.Close()
			return nil
		}
		entry, err := iter.Value()
		iter.Close()
		if err != nil {
			return err
		}
		cursor = new(collections.Range[types.CandidateSlotWaitlistKeyTriple]).StartExclusive(types.NewCandidateSlotWaitlistKey(entry))
		placed, keep, err := k.placeWaitingNode(ctx, params, entry, epoch, height, capacity)
		if err != nil {
			return err
		}
		if placed || !keep {
			if err := k.dequeueCandidateSlot(ctx, entry.OperatorAddress); err != nil {
				return err
			}
		}
	}
	return nil
}

// placeWaitingNode binds a slot for one waiting node. keep is false when the
// entry no longer qualifies to wait.
func (k Keeper) placeWaitingNode(ctx context.Context, params types.HubParamsV2, entry types.CandidateSlotWaitlistState, epoch, height uint64, capacity uint32) (placed, keep bool, err error) {
	operatorBytes, operator, err := k.requireCanonicalAddress("operator_address", entry.OperatorAddress)
	if err != nil {
		return false, false, nil
	}
	eligible, err := k.isGlobalCandidateMember(ctx, operator, epoch)
	if err != nil || !eligible {
		return false, false, err
	}
	if _, err := k.ReadOperatorCandidateSlot(ctx, operator); err == nil {
		// An evicted holder waits until its RETIRING slot is released.
		return false, true, nil
	} else if !errors.Is(err, collections.ErrNotFound) {
		return false, false, err
	}
	if entry.Class == types.CandidateSlotClassUnbonded {
		count, err := k.unstakedSlotCount(ctx)
		if err != nil {
			return false, false, err
		}
		if count >= unstakedSlotShare(params) {
			return false, true, nil
		}
	}
	bound, err := k.bindLowestCandidateSlot(ctx, operator, operatorBytes, epoch, height, capacity)
	return bound, true, err
}

// bindLowestCandidateSlot binds the lowest reusable slot: a never-written slot
// or a FREE one whose version can still advance. It is the one allocation
// choice of both admission modes and reports false when none is left.
func (k Keeper) bindLowestCandidateSlot(ctx context.Context, operator string, operatorBytes []byte, epoch, height uint64, capacity uint32) (bool, error) {
	for candidate := uint64(0); candidate < uint64(capacity); candidate++ {
		slot := uint32(candidate)
		current, err := k.ReadCandidateSlotCurrent(ctx, slot)
		if errors.Is(err, collections.ErrNotFound) {
			return true, k.bindCandidateSlot(ctx, slot, 1, operator, operatorBytes, epoch, height)
		}
		if err != nil {
			return false, err
		}
		if current.Slot != slot {
			return false, fmt.Errorf("candidate slot state does not match key")
		}
		if current.Status != candidateSlotFree || current.SlotVersion == math.MaxUint64 {
			continue
		}
		return true, k.bindCandidateSlot(ctx, slot, current.SlotVersion+1, operator, operatorBytes, epoch, height)
	}
	return false, nil
}

// touchOperatorActivity records a registration or a normal settlement. A node
// without a bond is tracked in UnstakedIdleIndex for the inactivity exit.
func (k Keeper) touchOperatorActivity(ctx context.Context, operator string, height uint64) error {
	op, err := k.loadPerformanceOperator(ctx, operator)
	if err != nil {
		return err
	}
	if height <= op.LastActiveHeight {
		return nil
	}
	previous := op.LastActiveHeight
	op.LastActiveHeight = height
	if err := k.PerformanceOperator.Set(ctx, operator, op); err != nil {
		return err
	}
	has, err := k.UnstakedIdleIndex.Has(ctx, collections.Join(previous, operator))
	if err != nil || !has {
		return err
	}
	if err := k.UnstakedIdleIndex.Remove(ctx, collections.Join(previous, operator)); err != nil {
		return err
	}
	return k.UnstakedIdleIndex.Set(ctx, collections.Join(height, operator))
}

// syncUnstakedIdleIndex keeps a registered node with no bond in the idle index
// while stakeless admission is on; a bond, an exit or the mode off removes it.
func (k Keeper) syncUnstakedIdleIndex(ctx context.Context, params types.HubParamsV2, bond types.ServiceBondState) error {
	op, err := k.loadPerformanceOperator(ctx, bond.OperatorAddress)
	if err != nil {
		return err
	}
	key := collections.Join(op.LastActiveHeight, bond.OperatorAddress)
	live := bond.Status == types.ServiceBondStatusRegistered || bond.Status == types.ServiceBondStatusActive || bond.Status == types.ServiceBondStatusJailed
	if params.DispatchWeight.StakelessAdmission && live && bond.ActiveBond == 0 {
		return k.UnstakedIdleIndex.Set(ctx, key)
	}
	return k.UnstakedIdleIndex.Remove(ctx, key)
}

// exitZeroBondService ends a live node that holds no bond, no unbonding and no
// in-flight duty, without an unbonding wait: there is nothing to slash later.
// It reports false, writing nothing, when the node does not qualify; the
// inactivity exit then retries in a later block.
func (k Keeper) exitZeroBondService(ctx context.Context, operator string, height uint64) (bool, error) {
	node, found, err := k.loadCortexNode(ctx, operator)
	if err != nil || !found {
		return false, err
	}
	bond, exists, err := k.loadServiceBond(ctx, operator)
	if err != nil || !exists {
		return false, err
	}
	if !types.IsLiveServiceBondStatus(bond.Status) || bond.ActiveBond != 0 || bond.PendingUnbondingTotal != 0 ||
		bond.ReservedLiability != 0 || node.ActiveTaskLiabilityCount != 0 {
		return false, nil
	}
	if bond.BondVersion == math.MaxUint64 {
		return false, fmt.Errorf("service bond version overflow")
	}
	bond.BondVersion++
	bond.EffectiveActiveBond = 0
	bond.Status = types.ServiceBondStatusExited
	if err := bond.Validate(); err != nil {
		return false, err
	}
	if err := k.WriteServiceBondValue(ctx, types.NewServiceBondKey(operator), bond); err != nil {
		return false, err
	}
	if err := k.dequeueCandidateSlot(ctx, operator); err != nil {
		return false, err
	}
	if err := k.syncCandidateSlotMembershipOnBondExit(ctx, operator, bond, height); err != nil {
		return false, err
	}
	if err := k.retryCandidateSlotRelease(ctx, operator, height); err != nil {
		return false, err
	}
	return true, k.removeCortexIdentityOnTerminalBond(ctx, operator)
}
