package keeper

import (
	"context"
	"errors"
	"math"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
)

// isolateItem runs one item's writes in a cache context and commits them only
// on success. A failing item is skipped and logged instead of failing the
// block: these steps clean up or admit one node at a time, and an error in one
// node's data must not halt the chain. Every node fails the same item the same
// way, so skipping stays deterministic.
func isolateItem(ctx context.Context, step string, operator string, apply func(context.Context) error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cache, commit := sdkCtx.CacheContext()
	if err := apply(cache); err != nil {
		sdkCtx.Logger().Error("dispatch weight endblock item skipped", "step", step, "operator", operator, "error", err)
		return
	}
	commit()
}

// ProcessJailMigration clears the legacy jail counters of up to limit service
// bonds after the weight rule moved to 2, then removes the cursor.
func (k Keeper) ProcessJailMigration(ctx context.Context, height, limit uint64) (uint64, error) {
	cursor, err := k.JailMigrationCursor.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var start *collections.Range[string]
	if cursor.NextOperatorAddress != "" {
		start = new(collections.Range[string]).StartInclusive(cursor.NextOperatorAddress)
	}
	iter, err := k.ServiceBond.Iterate(ctx, start)
	if err != nil {
		return 0, err
	}
	var operators []string
	next := ""
	for ; iter.Valid(); iter.Next() {
		operator, err := iter.Key()
		if err != nil {
			iter.Close()
			return 0, err
		}
		if uint64(len(operators)) == limit {
			next = operator
			break
		}
		operators = append(operators, operator)
	}
	iter.Close()
	for _, operator := range operators {
		isolateItem(ctx, "jail_migration", operator, func(cache context.Context) error {
			return k.migrateLegacyJail(cache, operator, height)
		})
	}
	if next == "" {
		return uint64(len(operators)), k.JailMigrationCursor.Remove(ctx)
	}
	return uint64(len(operators)), k.JailMigrationCursor.Set(ctx, types.JailMigrationCursorState{NextOperatorAddress: next})
}

// migrateLegacyJail clears one bond's jail counter and restores what the jail
// suspended. Tombstoned bonds keep their terminal status.
func (k Keeper) migrateLegacyJail(ctx context.Context, operator string, height uint64) error {
	bond, exists, err := k.loadServiceBond(ctx, operator)
	if err != nil || !exists || bond.Status == types.ServiceBondStatusTombstoned {
		return err
	}
	if bond.JailCount == 0 && bond.NormalActionCountSinceJail == 0 {
		return nil
	}
	oldJailCount := bond.JailCount
	bond.JailCount = 0
	bond.NormalActionCountSinceJail = 0
	if bond.Status == types.ServiceBondStatusJailed {
		bond.Status = types.ServiceBondStatusRegistered
	}
	if err := bond.Validate(); err != nil {
		return err
	}
	if err := k.WriteServiceBondValue(ctx, types.NewServiceBondKey(operator), bond); err != nil {
		return err
	}
	if types.IsLiveServiceBondStatus(bond.Status) {
		if _, err := k.restoreSupportsAfterJailClear(ctx, operator, height); err != nil {
			return err
		}
		if err := k.syncLiveServiceBondStatus(ctx, operator); err != nil {
			return err
		}
	}
	if err := k.invalidateCandidatePoolsForOperator(ctx, operator, height); err != nil {
		return err
	}
	mustEmitHubEvent(ctx, &types.EventJailMigrated{Operator: operator, OldJailCount: oldJailCount})
	return nil
}

// ProcessCandidateSlotWaitlist places waiting nodes while slots are available.
// The scan bound is the waitlist parameter, never more than limit.
func (k Keeper) ProcessCandidateSlotWaitlist(ctx context.Context, height, limit uint64) (uint64, error) {
	params, err := k.Params.Get(ctx)
	if err != nil || !params.DispatchWeight.StakelessAdmission || limit == 0 {
		return 0, err
	}
	params.DispatchWeight.MaxCandidateSlotWaitlistScanPerRelease = uint32(min(uint64(params.DispatchWeight.MaxCandidateSlotWaitlistScanPerRelease), limit))
	isolateItem(ctx, "slot_waitlist", "", func(cache context.Context) error {
		return k.fillCandidateSlotsFromWaitlist(cache, params, height)
	})
	return uint64(params.DispatchWeight.MaxCandidateSlotWaitlistScanPerRelease), nil
}

// ProcessIdleSlotReplacement retires unbonded holders idle for
// unstaked_slot_idle_blocks while the unbonded share is full and an unbonded
// node waits. Holders are checked in allocation order, each block resuming
// where the previous one stopped and wrapping to the oldest at the end, so
// active early holders cannot shield idle later ones.
func (k Keeper) ProcessIdleSlotReplacement(ctx context.Context, height, limit uint64) (uint64, error) {
	params, err := k.Params.Get(ctx)
	if err != nil || !params.DispatchWeight.StakelessAdmission || limit == 0 {
		return 0, err
	}
	if needed, err := k.unbondedSlotReplacementNeeded(ctx, params); err != nil || !needed {
		return 0, err
	}
	holders, err := k.nextIdleScanHolders(ctx, limit)
	if err != nil {
		return 0, err
	}
	for _, operator := range holders {
		isolateItem(ctx, "idle_slot_replacement", operator, func(cache context.Context) error {
			op, err := k.loadPerformanceOperator(cache, operator)
			if err != nil {
				return err
			}
			if height < op.LastActiveHeight || height-op.LastActiveHeight < params.DispatchWeight.UnstakedSlotIdleBlocks {
				return nil
			}
			// Each replacement places one waiter; re-check so a block never
			// retires more idle holders than unbonded nodes are waiting.
			needed, err := k.unbondedSlotReplacementNeeded(cache, params)
			if err != nil || !needed {
				return err
			}
			return k.evictCandidateSlotHolder(cache, operator, "", height, types.CandidateSlotEvictReason_CANDIDATE_SLOT_EVICT_REASON_IDLE)
		})
	}
	return uint64(len(holders)), nil
}

// nextIdleScanHolders returns up to limit unbonded holders from the idle
// cursor on, wrapping to the oldest allocation, and moves the cursor past the
// last one returned.
func (k Keeper) nextIdleScanHolders(ctx context.Context, limit uint64) ([]string, error) {
	start, err := k.CandidateSlotIdleCursor.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		start = 0
	} else if err != nil {
		return nil, err
	}
	var holders []string
	next := start
	collect := func(ranger collections.Ranger[collections.Pair[uint64, string]], below uint64) error {
		iter, err := k.CandidateSlotUnstakedBySeq.Iterate(ctx, ranger)
		if err != nil {
			return err
		}
		defer iter.Close()
		for ; iter.Valid() && uint64(len(holders)) < limit; iter.Next() {
			key, err := iter.Key()
			if err != nil {
				return err
			}
			if key.K1() >= below {
				return nil
			}
			holders = append(holders, key.K2())
			next = key.K1() + 1
		}
		return nil
	}
	if err := collect(new(collections.Range[collections.Pair[uint64, string]]).StartInclusive(collections.PairPrefix[uint64, string](start)), math.MaxUint64); err != nil {
		return nil, err
	}
	if uint64(len(holders)) < limit && start > 0 {
		if err := collect(nil, start); err != nil {
			return nil, err
		}
	}
	if len(holders) == 0 {
		return nil, nil
	}
	return holders, k.CandidateSlotIdleCursor.Set(ctx, next)
}

// ProcessUnstakedIdleExits exits nodes with no bond and no in-flight duty that
// stayed inactive for unstaked_idle_exit_blocks. The index is ordered by last
// activity, so the scan stops at the first node not yet due.
func (k Keeper) ProcessUnstakedIdleExits(ctx context.Context, height, limit uint64) (uint64, error) {
	params, err := k.Params.Get(ctx)
	if err != nil || !params.DispatchWeight.StakelessAdmission || limit == 0 {
		return 0, err
	}
	iter, err := k.UnstakedIdleIndex.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	type due struct {
		operator   string
		lastActive uint64
	}
	var candidates []due
	for ; iter.Valid() && uint64(len(candidates)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			iter.Close()
			return 0, err
		}
		if key.K1() > height || height-key.K1() < params.DispatchWeight.UnstakedIdleExitBlocks {
			break
		}
		candidates = append(candidates, due{operator: key.K2(), lastActive: key.K1()})
	}
	iter.Close()
	for _, candidate := range candidates {
		isolateItem(ctx, "unstaked_idle_exit", candidate.operator, func(cache context.Context) error {
			exited, err := k.exitZeroBondService(cache, candidate.operator, height)
			if err != nil {
				return err
			}
			if !exited {
				return k.dropStaleIdleEntry(cache, params, candidate.operator, candidate.lastActive)
			}
			mustEmitHubEvent(cache, &types.EventServiceAutoExited{Operator: candidate.operator, LastActiveHeight: candidate.lastActive})
			return nil
		})
	}
	return uint64(len(candidates)), nil
}

// dropStaleIdleEntry removes an idle-exit key that no longer describes a node
// waiting to exit - its bond is gone, it holds a bond or left the live states,
// or its activity moved on - so such keys cannot hold the head of the queue.
// A node that only still has work in flight keeps its key and is retried.
func (k Keeper) dropStaleIdleEntry(ctx context.Context, params types.HubParamsV2, operator string, lastActive uint64) error {
	key := collections.Join(lastActive, operator)
	op, err := k.loadPerformanceOperator(ctx, operator)
	if err != nil {
		return err
	}
	bond, exists, err := k.loadServiceBond(ctx, operator)
	if err != nil {
		return err
	}
	if !exists || op.LastActiveHeight != lastActive {
		return k.UnstakedIdleIndex.Remove(ctx, key)
	}
	return k.syncUnstakedIdleIndex(ctx, params, bond)
}

// unbondedSlotReplacementNeeded: the unbonded share is full and an unbonded
// node is waiting for it.
func (k Keeper) unbondedSlotReplacementNeeded(ctx context.Context, params types.HubParamsV2) (bool, error) {
	count, err := k.unstakedSlotCount(ctx)
	if err != nil || count < unstakedSlotShare(params) {
		return false, err
	}
	waiting, err := k.CandidateSlotWaitlist.Iterate(ctx, collections.NewPrefixedTripleRange[uint32, uint64, string](types.CandidateSlotClassUnbonded))
	if err != nil {
		return false, err
	}
	defer waiting.Close()
	return waiting.Valid(), nil
}
