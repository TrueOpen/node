package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

// v1Step runs one V1 block step in a cache of its own. A step that fails
// writes nothing and is logged; it never fails the block. Every step is
// deterministic, so a failure is the same on every node.
func (k Keeper) v1Step(ctx context.Context, name string, step func(context.Context) error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	if err := step(sdk.WrapSDKContext(cacheCtx)); err != nil {
		sdkCtx.Logger().Error("V1 block step failed", "step", name, "error", err.Error())
		return
	}
	write()
}

// v1EndBlock is the V1 part of EndBlock. It does nothing, and writes nothing,
// on a chain whose outage clock does not exist, which is every chain that has
// not run a V1 task. Per block it performs at most:
//
//	quarantine items        V1QuarantineItemsPerBlock (64; sent back, or closed with one settlement)
//	slow receipt expiries   V1DueItemsPerBlock
//	beacon reads            1, offered to at most max_vrf_wait_blocks + 2 anchor heights
//	draws                   max_draws_per_block (each settles or hands over one task)
//	billing hold expiries   V1DueItemsPerBlock
//	audit pool top-up       1
//	arrears payouts         max_arrears_payouts_per_block
//	pruned tree nodes       max_fenwick_prune_nodes_per_block
func (k Keeper) v1EndBlock(ctx context.Context) error {
	if _, found, err := k.v1Clock(ctx); err != nil || !found {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	draws := params.Verification.MaxDrawsPerBlock
	if draws == 0 {
		draws = types.RecommendedMaxDrawsPerBlock
	}
	arrears := params.Cleanup.MaxArrearsPayoutsPerBlock
	if arrears == 0 {
		arrears = types.RecommendedMaxArrearsPayoutsPerBlock
	}
	prune := params.Cleanup.MaxFenwickPruneNodesPerBlock
	if prune == 0 {
		prune = types.RecommendedMaxFenwickPruneNodesPerBlock
	}
	k.v1Step(ctx, "auto_outage", func(c context.Context) error { return k.v1AutoOutageCheck(c, height, params) })
	k.v1Step(ctx, "quarantine", func(c context.Context) error {
		return k.v1ProcessQuarantine(c, height, types.V1QuarantineItemsPerBlock)
	})
	k.v1Step(ctx, "slow_receipts", func(c context.Context) error { return k.v1ExpireSlowReceipts(c, height, types.V1DueItemsPerBlock) })
	k.v1Step(ctx, "collect_beacons", func(c context.Context) error { return k.v1CollectBeacons(c, height, params) })
	k.v1Step(ctx, "draws", func(c context.Context) error { return k.v1ProcessDraws(c, height, draws) })
	k.v1Step(ctx, "billing_holds", func(c context.Context) error { return k.v1ExpireBillingHolds(c, height, types.V1DueItemsPerBlock) })
	k.v1Step(ctx, "pool_top_up", func(c context.Context) error { return k.v1PoolTopUp(c, height, params) })
	k.v1Step(ctx, "arrears", func(c context.Context) error { return k.v1PoolPayArrears(c, height, arrears) })
	k.v1Step(ctx, "prune", func(c context.Context) error {
		return k.v1PruneWorkerPeriods(c, height, prune, params.Verification.BatchSettlementPeriodBlocks)
	})
	k.v1C2EndBlock(ctx, height, params)
	k.v1C3EndBlock(ctx, height)
	return nil
}
