package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

// v1C3RetryBlocks is how far a failing C3 block item is pushed back.
const v1C3RetryBlocks = uint64(16)

// v1C3EndBlock runs the C3 deadlines after C1's draws and C2's steps, so a
// task sampled in this block gets its panel in this block. Work per block:
//
//	panel draws          V1PanelAssignPerBlock (each reads one pool
//	                     snapshot of at most V1MaxVerifiersPerEnvClass
//	                     entries, hashes and groups them, checks the live
//	                     eligibility of nodes in score order only until two
//	                     live entities are found with force_reference_majority
//	                     on, and reads at most V1MaxReferenceVerifiers
//	                     reference rows; L3)
//	panel deadlines      V1PanelDueItemsPerBlock (each touches at most six
//	                     seats and concludes at most one task)
//	Verifier penalties   V1VerifierPenaltiesPerBlock (one Hub slash each)
//
// Every item runs in a cache of its own: a failing item is pushed back by
// v1C3RetryBlocks and never blocks the items behind it or the block.
func (k Keeper) v1C3EndBlock(ctx context.Context, height uint64) {
	k.v1Step(ctx, "c3_panel_assign", func(c context.Context) error { return k.v1RunAssignQueue(c, height) })
	k.v1Step(ctx, "c3_panel_due", func(c context.Context) error { return k.v1RunPanelDue(c, height) })
	k.v1Step(ctx, "c3_verifier_penalties", func(c context.Context) error { return k.v1RunPenalties(c, height) })
}

func (k Keeper) v1RunAssignQueue(ctx context.Context, height uint64) error {
	keys, err := v1DueTasks(ctx, k.V1C3.AssignQueue, height, types.V1PanelAssignPerBlock)
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.v1PanelAssign(sdk.WrapSDKContext(cacheCtx), key.K2(), height); err != nil {
			sdkCtx.Logger().Error("V1 panel draw failed", "task_id", key.K2(), "error", err.Error())
			retry, writeRetry := sdkCtx.CacheContext()
			if k.v1RetryAssign(sdk.WrapSDKContext(retry), key, height+v1C3RetryBlocks) == nil {
				writeRetry()
			}
			continue
		}
		write()
	}
	return nil
}

func (k Keeper) v1RetryAssign(ctx context.Context, key types.DeadlineIndexKey, at uint64) error {
	if err := k.V1C3.AssignQueue.Remove(ctx, key); err != nil {
		return err
	}
	panel, err := k.V1C3.Panel.Get(ctx, key.K2())
	if err != nil {
		return err
	}
	panel.SampledHeight = at
	if err := k.V1C3.Panel.Set(ctx, key.K2(), panel); err != nil {
		return err
	}
	return k.V1C3.AssignQueue.Set(ctx, types.NewDeadlineIndexKey(at, key.K2()))
}

func (k Keeper) v1RunPanelDue(ctx context.Context, height uint64) error {
	keys, err := v1DueTasks(ctx, k.V1C3.PanelDue, height, types.V1PanelDueItemsPerBlock)
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.v1PanelDue(sdk.WrapSDKContext(cacheCtx), key.K2(), key.K1(), height); err != nil {
			sdkCtx.Logger().Error("V1 panel deadline failed", "task_id", key.K2(), "due", key.K1(), "error", err.Error())
			retry, writeRetry := sdkCtx.CacheContext()
			if k.v1RetryPanelDue(sdk.WrapSDKContext(retry), key, height+v1C3RetryBlocks) == nil {
				writeRetry()
			}
			continue
		}
		write()
	}
	return nil
}

func (k Keeper) v1RetryPanelDue(ctx context.Context, key types.DeadlineIndexKey, at uint64) error {
	panel, err := k.V1C3.Panel.Get(ctx, key.K2())
	if errIsNotFound(err) {
		return k.V1C3.PanelDue.Remove(ctx, key)
	}
	if err != nil {
		return err
	}
	panel.NextDueHeight = at
	return k.v1SavePanel(ctx, panel, key.K1())
}

func (k Keeper) v1RunPenalties(ctx context.Context, height uint64) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, uint64]], error) {
		return k.V1C3.PenaltyDue.Iterate(c, nil)
	}, func(key collections.Pair[uint64, uint64]) uint64 { return key.K1() },
		func(key collections.Pair[uint64, uint64]) collections.Pair[uint64, uint64] { return key }, height, types.V1VerifierPenaltiesPerBlock)
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.v1ExecutePenalty(sdk.WrapSDKContext(cacheCtx), key.K2(), height); err != nil {
			sdkCtx.Logger().Error("V1 Verifier penalty failed", "penalty_id", key.K2(), "error", err.Error())
			retry, writeRetry := sdkCtx.CacheContext()
			if k.v1RetryPenalty(sdk.WrapSDKContext(retry), key, height) == nil {
				writeRetry()
			}
			continue
		}
		write()
	}
	return nil
}

// v1RetryPenalty pushes a failed penalty back by v1C3RetryBlocks; after
// V1VerifierPenaltyMaxAttempts failures it is held for x/gov (L1): it stays
// pending (and keeps the bond in) until x/gov applies or cancels it.
func (k Keeper) v1RetryPenalty(ctx context.Context, key collections.Pair[uint64, uint64], height uint64) error {
	penalty, err := k.V1C3.Penalty.Get(ctx, key.K2())
	if err != nil {
		return err
	}
	if err := k.V1C3.PenaltyDue.Remove(ctx, key); err != nil {
		return err
	}
	penalty.FailedAttempts++
	if penalty.FailedAttempts >= types.V1VerifierPenaltyMaxAttempts {
		penalty.ManualHold = true
		if err := k.V1C3.Penalty.Set(ctx, key.K2(), penalty); err != nil {
			return err
		}
		return emitTypedEvent(ctx, &types.EventV1VerifierPenaltyHeld{PenaltyId: penalty.PenaltyId, Verifier: penalty.Verifier})
	}
	penalty.ExecuteAtHeight = height + v1C3RetryBlocks
	if err := k.V1C3.Penalty.Set(ctx, key.K2(), penalty); err != nil {
		return err
	}
	return k.V1C3.PenaltyDue.Set(ctx, collections.Join(penalty.ExecuteAtHeight, key.K2()))
}
