package keeper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// candidatePoolSegmentOverheadMaxBytes covers the protobuf tag/length and the
// fixed segment metadata/hash around candidate_bitmap_segment_bytes.
const candidatePoolSegmentOverheadMaxBytes = uint64(128)

// endblockFixedRowMaxBytes bounds every fixed-shape row a Hub EndBlock processor
// decodes or writes back (ModelSupportState, ModelSupportRecheckCursorState,
// UnbondingState, UnbondingReceiptState, DailySupportState, MarkGateState,
// FreezeSignalState and EarningsPendingState,
// ProfileState, ModelState, CandidatePoolCurrentState, CandidatePoolDirtyState
// and the CandidatePoolSnapshot header). The widest fixed row carries a handful of
// bech32 addresses, a handful of 32-byte digests and roughly thirty uint64
// fields, i.e. well under 1 KiB; 4 KiB leaves headroom without a new parameter.
const endblockFixedRowMaxBytes = uint64(4096)

// maxEndblockRowBytes is the derived per-row serialized upper bound behind the
// EndBlock serialized-bytes budget. The bound is computed from existing
// parameters instead of introducing another consensus parameter.
// CandidatePoolActiveSegmentState and ParameterBucketVersionState are the two
// variable-length values touched by Hub EndBlock. Their bodies are bounded by
// candidate_bitmap_segment_bytes and max_parameter_bucket_update_bytes. One
// activation reads both the old and new bucket body, so the latter bound is
// counted twice:
//
//	maxEndblockRowBytes = endblockFixedRowMaxBytes
//	                    + candidate_bitmap_segment_bytes
//	                    + candidatePoolSegmentOverheadMaxBytes
//	                    + 2 * max_parameter_bucket_update_bytes
//
// The previous layout inlined the whole member vector into the
// snapshot header, so the derived bound was
//
//	4096 + candidate_slot_hard_capacity * 256 = 4096 + 4096*256 = 1_052_672 B
//	whole block: max_endblock_visited_items_total * that = 10_000 * 1_052_672
//	           = 10_526_720_000 B ~= 9.80 GiB
//
// The current layout uses one fixed CandidatePoolMemberState per stable slot
// plus a fixed-width bitmap segment, so slot capacity no longer multiplies the
// candidate portion. The independently registered bucket payload cap now
// dominates the combined bound at the defaults:
//
//	4096 + 512 + 128 + 2*1_048_576 = 2_101_888 B
//	whole block: 10_000 * 2_101_888 = 21_018_880_000 B ~= 19.57 GiB
//
// Snapshot members are one fixed row per stable slot and are never inlined into
// the header, so slot capacity must not multiply the per-row bound.
func maxEndblockRowBytes(params types.HubParamsV2) uint64 {
	return saturatingAdd(
		endblockFixedRowMaxBytes,
		saturatingAdd(
			saturatingAdd(uint64(params.CandidatePool.CandidateBitmapSegmentBytes), candidatePoolSegmentOverheadMaxBytes),
			saturatingMul(2, params.Bucket.MaxParameterBucketUpdateBytes),
		),
	)
}

// endblockBudget carries the two per-processor ceilings and the work already
// booked against them. Processors must call charge exactly once per visited row,
// including stale, poison and already-settled rows, and must pass the serialized
// size of at most one row per call. That keeps the identity
// bytes <= visited * maxEndblockRowBytes, so the total can only overshoot
// bytesLimit by the single row that crossed the line.
type endblockBudget struct {
	visitedLimit uint64
	bytesLimit   uint64
	visited      uint64
	bytes        uint64
}

func newEndblockBudget(visitedLimit, bytesLimit uint64) *endblockBudget {
	return &endblockBudget{visitedLimit: visitedLimit, bytesLimit: bytesLimit}
}

func (b *endblockBudget) exhausted() bool {
	return b.visited >= b.visitedLimit || b.bytes >= b.bytesLimit
}

func (b *endblockBudget) charge(rowBytes int) {
	b.visited++
	if rowBytes > 0 {
		b.bytes = saturatingAdd(b.bytes, uint64(rowBytes))
	}
}

func (b *endblockBudget) result() (uint64, uint64) {
	return b.visited, b.bytes
}

// BeginBlocker runs the future-effective activations that must be
// visible before this block's transactions. It deliberately takes
// no visited budget: the only thing registered here is the governed BuilderSet
// replacement, which is a single Item and therefore bounded by the store shape
// rather than by a cursor. Anything unbounded belongs in EndBlocker instead.
func (k Keeper) BeginBlocker(ctx context.Context) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if sdkCtx.BlockHeight() <= 0 {
		return nil
	}
	return k.ActivateDueBuilderSetReplacements(ctx, uint64(sdkCtx.BlockHeight()))
}

// MaxConsecutiveHubEndBlockStepFailures bounds how many consecutive blocks a
// Hub EndBlock step may fail before EndBlocker stops isolating the error and
// halts consensus loudly instead of leaving a subsystem silently frozen forever
// (R3-node-02).
const MaxConsecutiveHubEndBlockStepFailures uint64 = 100

// EventTypeHubEndBlockStepError is emitted whenever an EndBlock sweep step
// encounters an error, recording the step name, consecutive failure count,
// block height, and error string on chain (R3-node-02).
const EventTypeHubEndBlockStepError = "hub_endblock_step_error"

// GetEndBlockStepConsecutiveFailures returns the persisted consecutive-failure
// count for a named Hub EndBlock step (0 when the step is healthy).
func (k Keeper) GetEndBlockStepConsecutiveFailures(ctx context.Context, step string) (uint64, error) {
	count, err := k.EndBlockStepFailures.Get(ctx, step)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return count, err
}

func (k Keeper) clearEndBlockStepFailure(ctx context.Context, step string) error {
	has, err := k.EndBlockStepFailures.Has(ctx, step)
	if err != nil || !has {
		return err
	}
	return k.EndBlockStepFailures.Remove(ctx, step)
}

func (k Keeper) recordEndBlockStepFailure(ctx context.Context, step string, height uint64, stepErr error) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	prev, err := k.GetEndBlockStepConsecutiveFailures(ctx, step)
	if err != nil {
		return err
	}
	failures := prev + 1
	if err := k.EndBlockStepFailures.Set(ctx, step, failures); err != nil {
		return err
	}
	sdkCtx.Logger().Error("hub endblock sweep failed; recording step failure",
		"step", step, "consecutive_failures", failures, "height", height, "err", stepErr)
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		EventTypeHubEndBlockStepError,
		sdk.NewAttribute("step", step),
		sdk.NewAttribute("consecutive_failures", strconv.FormatUint(failures, 10)),
		sdk.NewAttribute("height", strconv.FormatUint(height, 10)),
		sdk.NewAttribute("error", stepErr.Error()),
	))
	if failures >= MaxConsecutiveHubEndBlockStepFailures {
		return fmt.Errorf("hub endblock step %s failed for %d consecutive blocks at height %d: %w", step, failures, height, stepErr)
	}
	return nil
}

// EndBlocker advances bounded indexes under one shared visited-item budget and
// one shared serialized-bytes budget.
func (k Keeper) EndBlocker(ctx context.Context) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if sdkCtx.BlockHeight() <= 0 {
		return nil
	}
	height := uint64(sdkCtx.BlockHeight())
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	epochLength := normalizedEpochLengthBlocks(params)
	epoch := epochForHeight(height, epochLength)
	rowBytes := maxEndblockRowBytes(params)
	remaining := uint64(params.QueryEvent.MaxEndblockVisitedItemsTotal)
	remainingBytes := saturatingMul(remaining, rowBytes)
	runStep := func(step string, commitHealthySiblings bool, local uint32, processor func(ctx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error)) error {
		limit := min(uint64(local), remaining)
		if limit == 0 {
			return nil
		}
		bytesLimit := min(saturatingMul(limit, rowBytes), remainingBytes)
		if bytesLimit == 0 {
			return nil
		}
		cacheCtx, write := sdkCtx.CacheContext()
		visited, consumed, err := processor(sdk.WrapSDKContext(cacheCtx), limit, bytesLimit)
		if visited > limit {
			return errorsmod.Wrap(types.ErrInvariantBroken, "endblock processor exceeded its visited-item budget")
		}
		// A loop that checks its budget before each row can only cross bytesLimit
		// by the one row that crossed it, so one maxEndblockRowBytes of slack is
		// the exact tolerance; anything beyond it is a processor accounting bug.
		if consumed > saturatingAdd(bytesLimit, rowBytes) {
			return errorsmod.Wrap(types.ErrInvariantBroken, "endblock processor exceeded its serialized-bytes budget")
		}
		if err != nil {
			if commitHealthySiblings {
				// Row-isolated processors wrap every row in its own inner CacheContext,
				// so cacheCtx holds ONLY committed healthy sibling rows.
				write()
			}
			charged := min(max(visited, 1), limit)
			remaining -= charged
			chargedBytes := max(consumed, saturatingMul(charged, rowBytes))
			if chargedBytes >= remainingBytes {
				remainingBytes = 0
			} else {
				remainingBytes -= chargedBytes
			}
			return k.recordEndBlockStepFailure(ctx, step, height, err)
		}
		write()
		remaining -= visited
		if consumed >= remainingBytes {
			remainingBytes = 0
		} else {
			remainingBytes -= consumed
		}
		return k.clearEndBlockStepFailure(ctx, step)
	}
	run := func(step string, local uint32, processor func(ctx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error)) error {
		return runStep(step, false, local, processor)
	}
	runRowIsolated := func(step string, local uint32, processor func(ctx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error)) error {
		return runStep(step, true, local, processor)
	}
	// The epoch boundary
	// activates any pending limit before the new usage window opens, then retires
	// windows past their retention under the registered per-block budget.
	// The budget here is the general EndBlock allowance, not the prune allowance:
	// activating a due limit and opening the usage window are correctness steps
	// that must happen even on a chain that prunes nothing per block.
	if err := run("bridge_epoch_boundary", params.QueryEvent.MaxEndblockVisitedItemsTotal, func(stepCtx context.Context, visitedLimit, _ uint64) (uint64, uint64, error) {
		visited, err := k.ProcessBridgeEpochBoundary(stepCtx, epoch, visitedLimit)
		return visited, 0, err
	}); err != nil {
		return err
	}
	if err := runRowIsolated("parameter_bucket_activations", params.QueryEvent.MaxEndblockVisitedItemsTotal, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessParameterBucketActivations(stepCtx, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	// Activation is fixed at the final EndBlock of the preceding
	// epoch. That commit must already contain epoch E+1's active key before the
	// first E+1 ProcessProposal runs; scanning with the current epoch on every
	// block would activate one block too late.
	_, epochEnd, err := epochHeightRange(epoch, epochLength)
	if err != nil {
		return err
	}
	if height == epochEnd {
		nextEpoch, err := checkedAdd(epoch, 1)
		if err != nil {
			return err
		}
		nextHeight, err := checkedAdd(height, 1)
		if err != nil {
			return err
		}
		if err := k.processServiceKeyRotationsEndBlock(ctx, nextHeight); err != nil {
			if recErr := k.recordEndBlockStepFailure(ctx, "service_key_rotations", height, err); recErr != nil {
				return recErr
			}
		} else if clrErr := k.clearEndBlockStepFailure(ctx, "service_key_rotations"); clrErr != nil {
			return clrErr
		}
		if err := k.activateDueVrfKeysEndBlock(ctx, nextEpoch); err != nil {
			if recErr := k.recordEndBlockStepFailure(ctx, "vrf_key_activations", height, err); recErr != nil {
				return recErr
			}
		} else if clrErr := k.clearEndBlockStepFailure(ctx, "vrf_key_activations"); clrErr != nil {
			return clrErr
		}
	}
	if err := run("vrf_key_history_prunes", params.QueryEvent.MaxEndblockVisitedItemsTotal, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessVrfKeyHistoryPrunes(stepCtx, epoch, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := runRowIsolated("service_bond_effective_activations", params.Service.MaxServiceBondEffectiveItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessServiceBondEffectiveActivations(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("beacon_prunes", params.Beacon.MaxBeaconPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessBeaconPrunes(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("parameter_bucket_prunes", params.Bucket.MaxParameterBucketPruneItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessParameterBucketPrunes(stepCtx, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	var rewardEpochVisited uint64
	if err := runRowIsolated("due_reward_epochs", params.Reward.MaxRewardEpochItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		visited, err := k.ProcessDueRewardEpochs(stepCtx, height, limit)
		rewardEpochVisited = visited
		return visited, err
	})); err != nil {
		return err
	}
	if uint64(params.Reward.MaxRewardEpochItemsPerBlock) > rewardEpochVisited {
		pruneAllowance := params.Reward.MaxRewardEpochItemsPerBlock - uint32(rewardEpochVisited)
		if err := run("due_reward_epoch_prunes", pruneAllowance, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
			return k.ProcessDueRewardEpochPrunes(stepCtx, epoch, height, limit)
		})); err != nil {
			return err
		}
	}
	// Epoch/recipient cleanup must precede receipt pruning at the same height:
	// retained receipts are the reconstruction authority until cleanup completes.
	if err := run("treasury_spend_cleanups", params.Treasury.MaxTreasurySpendReceiptPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		visited, err := k.ProcessTreasurySpendEpochCleanups(stepCtx, height, limit)
		if err != nil || visited == limit {
			return visited, err
		}
		pruned, err := k.ProcessTreasurySpendReceiptPrunes(stepCtx, height, limit-visited)
		return visited + pruned, err
	})); err != nil {
		return err
	}
	if err := run("builder_set_prunes", params.Builder.MaxBuilderSetPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessBuilderSetPrunes(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("builder_fault_prunes", params.Builder.MaxBuilderFaultPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessBuilderFaultPrunes(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("candidate_pool_expiries", params.CandidatePool.MaxCandidatePoolPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessCandidatePoolExpiries(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("freeze_risk_window_schedules", params.Freeze.MaxFreezeSignalScheduleItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessFreezeRiskWindowSchedules(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("freeze_signal_builds", params.Freeze.MaxFreezeSignalBuildItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessFreezeSignalBuilds(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("close_expired_freeze_signals", params.Freeze.MaxFreezeSignalScheduleItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.CloseExpiredFreezeSignals(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("freeze_signal_prunes", params.Freeze.MaxFreezeSignalPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessFreezeSignalPrunes(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("expired_model_supports", params.Support.MaxSupportExpiryItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessExpiredModelSupports(stepCtx, epoch, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := run("model_support_deactivations", params.Support.MaxModelSupportDeactivateItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessModelSupportDeactivations(stepCtx, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := run("model_support_rechecks", params.Support.MaxModelSupportRecheckItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessModelSupportRechecks(stepCtx, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := run("unbonding_maturities", params.Service.MaxUnbondingMaturityItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessUnbondingMaturities(stepCtx, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := run("model_support_prunes", params.Support.MaxModelSupportPruneItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessModelSupportPrunes(stepCtx, epoch, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := run("daily_support_expiries", params.Support.MaxModelSupportPruneItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessDailySupportExpiries(stepCtx, epoch, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := run("unbonding_receipt_prunes", params.Service.MaxUnbondingReceiptPruneItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessUnbondingReceiptPrunes(stepCtx, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	if err := run("role_fault_prunes", params.Service.MaxRoleFaultPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessRoleFaultPrunes(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("dispatch_fault_prunes", params.Service.MaxRoleFaultPruneItemsPerBlock, func(stepCtx context.Context, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
		return k.ProcessDispatchFaultPrunes(stepCtx, height, visitedLimit, bytesLimit)
	}); err != nil {
		return err
	}
	// Dispatch weight upkeep runs before the pool build so a slot it frees or
	// fills is seen by this block's build step.
	if err := run("jail_migration", params.DispatchWeight.MaxJailMigrationItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessJailMigration(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("candidate_slot_waitlist", params.DispatchWeight.MaxCandidateSlotWaitlistScanPerRelease, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessCandidateSlotWaitlist(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("idle_slot_replacement", params.DispatchWeight.MaxCandidateSlotWaitlistScanPerRelease, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessIdleSlotReplacement(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("unstaked_idle_exits", params.DispatchWeight.MaxIdleExitItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessUnstakedIdleExits(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("performance_build_bucket_prunes", params.CandidatePool.MaxCandidatePoolPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.PrunePerformanceBuildBuckets(stepCtx, epoch, limit)
	})); err != nil {
		return err
	}
	if err := run("dirty_candidate_pools", params.CandidatePool.MaxCandidatePoolBuildMembersPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessDirtyCandidatePools(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	if err := run("candidate_snapshot_prunes", params.CandidatePool.MaxCandidatePoolPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessCandidateSnapshotPrunes(stepCtx, height, limit)
	})); err != nil {
		return err
	}
	// Once due, visit at most
	// max_candidate_slot_binding_prune_items_per_block rows per block and delete the
	// binding/index.
	// Without this the released bindings and their prune index rows grow without
	// bound: the processor existed but had no EndBlock caller.
	if err := run("candidate_slot_binding_prunes", params.CandidatePool.MaxCandidateSlotBindingPruneItemsPerBlock, visitedOnlyProcessor(rowBytes, func(stepCtx context.Context, limit uint64) (uint64, error) {
		return k.ProcessCandidateSlotBindingPrunes(stepCtx, epoch, limit)
	})); err != nil {
		return err
	}
	return k.setEndBlockBudget(ctx, height, remaining, remainingBytes)
}

// visitedOnlyProcessor adapts a fixed-shape row sweep that tracks only visited
// items by charging visited * rowBytes against the shared serialized-bytes
// budget, preserving bytes <= visited * maxEndblockRowBytes.
func visitedOnlyProcessor(rowBytes uint64, processor func(context.Context, uint64) (uint64, error)) func(context.Context, uint64, uint64) (uint64, uint64, error) {
	return func(stepCtx context.Context, visitedLimit, _ uint64) (uint64, uint64, error) {
		visited, err := processor(stepCtx, visitedLimit)
		return visited, saturatingMul(visited, rowBytes), err
	}
}

// saturatingAdd already lives in hub_keeper_write.go; only the multiply is new.
func saturatingMul(a, b uint64) uint64 {
	return shared.SaturatingMulUint64(a, b)
}

func (k Keeper) ProcessExpiredModelSupports(ctx context.Context, currentEpoch, currentHeight, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
	budget := newEndblockBudget(visitedLimit, bytesLimit)
	keys, err := dueKeys(ctx, k.ModelSupportExpiryIndex, currentEpoch, visitedLimit)
	if err != nil {
		return 0, 0, err
	}
	for _, key := range keys {
		if budget.exhausted() {
			break
		}
		sdkCtx := sdk.UnwrapSDKContext(ctx)
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		expiresEpoch, suffix := key.K1(), key.K2()
		operator, modelID := suffix.K1(), suffix.K2()
		state, err := k.ModelSupport.Get(cache, suffix)
		if err != nil {
			if errors.Is(err, collections.ErrNotFound) {
				// A dangling derived key carries no business state. Retire it so an
				// interrupted legacy cleanup cannot halt every later EndBlock.
				if err := k.ModelSupportExpiryIndex.Remove(cache, key); err != nil && !errors.Is(err, collections.ErrNotFound) {
					visited, consumed := budget.result()
					return visited, consumed, err
				}
				write()
				budget.charge(0)
				continue
			}
			// Unexpected store decode/read error: defer by one epoch rather than
			// deleting the index row or halting EndBlocker (R2-node-04).
			sdkCtx.Logger().Error("expired model support primary read failed; deferring row",
				"operator", operator, "err", err)
			retryEpoch := saturatingAdd(currentEpoch, 1)
			if rmErr := k.ModelSupportExpiryIndex.Remove(ctx, key); rmErr != nil && !errors.Is(rmErr, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, rmErr
			}
			if setErr := k.ModelSupportExpiryIndex.Set(ctx, types.NewModelSupportExpiryIndexKey(retryEpoch, operator, modelID)); setErr != nil {
				visited, consumed := budget.result()
				return visited, consumed, setErr
			}
			budget.charge(0)
			continue
		}
		rowBytes := state.Size()
		// Accept expiresEpoch >= state.SupportFreshUntilEpoch when the support is
		// already due (state.SupportFreshUntilEpoch <= currentEpoch) so a deferred
		// expiry row actually deactivates expired support instead of being discarded
		// as mismatched (R2-node-04).
		if !state.DeclaredSupport || state.SupportFreshUntilEpoch == 0 ||
			expiresEpoch < state.SupportFreshUntilEpoch || state.SupportFreshUntilEpoch > currentEpoch {
			if err := k.ModelSupportExpiryIndex.Remove(cache, key); err != nil && !errors.Is(err, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, err
			}
			write()
			budget.charge(rowBytes)
			continue
		}
		updated, err := k.DeactivateModelSupport(cache, operator, modelID, types.ModelSupportDeactivateExpired, currentHeight)
		if err != nil {
			// Drop cacheCtx and defer the failing expiry row so a single corrupt row
			// cannot halt EndBlocker or starve subsequent rows.
			sdkCtx.Logger().Error("expired model support deactivation failed; deferring row",
				"operator", operator, "err", err)
			retryEpoch := saturatingAdd(currentEpoch, 1)
			if rmErr := k.ModelSupportExpiryIndex.Remove(ctx, key); rmErr != nil && !errors.Is(rmErr, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, rmErr
			}
			if setErr := k.ModelSupportExpiryIndex.Set(ctx, types.NewModelSupportExpiryIndexKey(retryEpoch, operator, modelID)); setErr != nil {
				visited, consumed := budget.result()
				return visited, consumed, setErr
			}
			budget.charge(rowBytes)
			continue
		}
		// Ensure any deferred index key (expiresEpoch > SupportFreshUntilEpoch) is
		// also removed alongside the canonical expiry key removed by DeactivateModelSupport.
		if err := k.ModelSupportExpiryIndex.Remove(cache, key); err != nil && !errors.Is(err, collections.ErrNotFound) {
			visited, consumed := budget.result()
			return visited, consumed, err
		}
		write()
		budget.charge(max(rowBytes, updated.Size()))
	}
	visited, consumed := budget.result()
	return visited, consumed, nil
}

const unbondingMaturityFailureRetryBlocksV1 = uint64(7200)

func (k Keeper) deferUnbondingMaturityRow(
	ctx context.Context,
	key types.UnbondingMaturityIndexKeyTriple,
	currentHeight uint64,
	operator string,
	id []byte,
) error {
	if err := k.UnbondingMaturityIndex.Remove(ctx, key); err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	return k.UnbondingMaturityIndex.Set(ctx, collections.Join3(saturatingAdd(currentHeight, unbondingMaturityFailureRetryBlocksV1), operator, id))
}

func (k Keeper) ProcessUnbondingMaturities(ctx context.Context, currentHeight, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
	budget := newEndblockBudget(visitedLimit, bytesLimit)
	keys, err := dueTripleKeys(ctx, k.UnbondingMaturityIndex, currentHeight, visitedLimit)
	if err != nil {
		return 0, 0, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		if budget.exhausted() {
			break
		}
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		matureHeight, operator, id := key.K1(), key.K2(), key.K3()
		stateKey := types.NewUnbondingKey(operator, id)
		state, err := k.ReadUnbondingValue(cache, stateKey)
		if err != nil {
			if errors.Is(err, collections.ErrNotFound) {
				sdkCtx.Logger().Error("unbonding maturity index references missing primary; retiring dangling index row",
					"operator", operator, "mature_height", matureHeight)
				if rmErr := k.UnbondingMaturityIndex.Remove(ctx, key); rmErr != nil && !errors.Is(rmErr, collections.ErrNotFound) {
					visited, consumed := budget.result()
					return visited, consumed, rmErr
				}
				budget.charge(0)
				continue
			}
			sdkCtx.Logger().Error("unbonding maturity primary read failed; deferring row",
				"operator", operator, "mature_height", matureHeight, "err", err)
			if defErr := k.deferUnbondingMaturityRow(ctx, key, currentHeight, operator, id); defErr != nil {
				visited, consumed := budget.result()
				return visited, consumed, defErr
			}
			budget.charge(0)
			continue
		}
		rowBytes := state.Size()
		// Accept matureHeight >= state.MatureHeight when state.MatureHeight <= currentHeight
		// so a row deferred to height + 7200 transitions cleanly instead of being
		// retired as misaligned (R2-node-04).
		if state.OperatorAddress != operator || !bytes.Equal(state.UnbondingId, id) ||
			state.MatureHeight == 0 || matureHeight < state.MatureHeight || state.MatureHeight > currentHeight {
			sdkCtx.Logger().Error("unbonding maturity index identity mismatch; retiring mismatched index row",
				"operator", operator, "mature_height", matureHeight, "state_mature_height", state.MatureHeight)
			if rmErr := k.UnbondingMaturityIndex.Remove(ctx, key); rmErr != nil && !errors.Is(rmErr, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, rmErr
			}
			budget.charge(rowBytes)
			continue
		}
		if state.Status == types.UnbondingStatusOpen {
			oldStatusKey := types.NewUnbondingByOperatorStatusKey(operator, state.Status, state.MatureHeight, id)
			state.Status = types.UnbondingStatusMature
			if err := k.WriteUnbondingValue(cache, stateKey, state); err != nil {
				sdkCtx.Logger().Error("unbonding maturity transition write failed; deferring row",
					"operator", operator, "mature_height", matureHeight, "err", err)
				if defErr := k.deferUnbondingMaturityRow(ctx, key, currentHeight, operator, id); defErr != nil {
					visited, consumed := budget.result()
					return visited, consumed, defErr
				}
				budget.charge(rowBytes)
				continue
			}
			rowBytes = max(rowBytes, state.Size())
			if err := k.UnbondingByOperatorStatusIndex.Remove(cache, oldStatusKey); err != nil && !errors.Is(err, collections.ErrNotFound) {
				sdkCtx.Logger().Error("unbonding status index remove failed; deferring row",
					"operator", operator, "err", err)
				if defErr := k.deferUnbondingMaturityRow(ctx, key, currentHeight, operator, id); defErr != nil {
					visited, consumed := budget.result()
					return visited, consumed, defErr
				}
				budget.charge(rowBytes)
				continue
			}
			if err := k.UnbondingByOperatorStatusIndex.Set(cache, types.NewUnbondingByOperatorStatusKey(operator, state.Status, state.MatureHeight, id)); err != nil {
				sdkCtx.Logger().Error("unbonding status index set failed; deferring row",
					"operator", operator, "err", err)
				if defErr := k.deferUnbondingMaturityRow(ctx, key, currentHeight, operator, id); defErr != nil {
					visited, consumed := budget.result()
					return visited, consumed, defErr
				}
				budget.charge(rowBytes)
				continue
			}
		} else if state.Status != types.UnbondingStatusMature {
			sdkCtx.Logger().Error("unbonding maturity index references non-open status; retiring stale index row",
				"operator", operator, "status", state.Status)
			if rmErr := k.UnbondingMaturityIndex.Remove(ctx, key); rmErr != nil && !errors.Is(rmErr, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, rmErr
			}
			budget.charge(rowBytes)
			continue
		}
		if err := k.UnbondingMaturityIndex.Remove(cache, key); err != nil && !errors.Is(err, collections.ErrNotFound) {
			sdkCtx.Logger().Error("unbonding maturity index remove failed; deferring row", "operator", operator, "err", err)
			if defErr := k.deferUnbondingMaturityRow(ctx, key, currentHeight, operator, id); defErr != nil {
				visited, consumed := budget.result()
				return visited, consumed, defErr
			}
			budget.charge(rowBytes)
			continue
		}
		write()
		budget.charge(rowBytes)
	}
	visited, consumed := budget.result()
	return visited, consumed, nil
}

func (k Keeper) ProcessModelSupportPrunes(ctx context.Context, currentEpoch, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
	budget := newEndblockBudget(visitedLimit, bytesLimit)
	keys, err := dueSupportPruneKeys(ctx, k.ModelSupportPruneIndex, currentEpoch, visitedLimit)
	if err != nil {
		return 0, 0, err
	}
	for _, key := range keys {
		if budget.exhausted() {
			break
		}
		sdkCtx := sdk.UnwrapSDKContext(ctx)
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		supportKey := key.K2()
		state, err := k.ModelSupport.Get(cache, supportKey)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			visited, consumed := budget.result()
			return visited, consumed, err
		}
		rowBytes := 0
		if err == nil {
			rowBytes = state.Size()
			// A row can legitimately come back to life inside its retention
			// window: deactivate at epoch e writes a prune key at
			// e + model_support_row_retention_epochs, and the operator may
			// re-declare at e+1 and keep refreshing. The prune key that was
			// scheduled for the dead row is then simply stale, so it is dropped
			// and the row is left alone; a later deactivation schedules a fresh
			// prune key. Treating this as a broken invariant would halt the chain
			// on a reachable, legal sequence.
			if !state.DeclaredSupport && !state.SupportActive && state.ActiveSupportStakeSnapshot == 0 && state.SupportFreshUntilEpoch <= currentEpoch {
				if err := k.ModelSupport.Remove(cache, supportKey); err != nil {
					visited, consumed := budget.result()
					return visited, consumed, err
				}
				if state.SupportFreshUntilEpoch != 0 {
					if err := k.ModelSupportExpiryIndex.Remove(cache, types.NewModelSupportExpiryIndexKey(state.SupportFreshUntilEpoch, state.OperatorAddress, state.ModelId)); err != nil && !errors.Is(err, collections.ErrNotFound) {
						visited, consumed := budget.result()
						return visited, consumed, err
					}
				}
				if err := k.ModelCapability.Remove(cache, types.NewModelCapabilityKey(state.OperatorAddress, state.ModelId)); err != nil && !errors.Is(err, collections.ErrNotFound) {
					visited, consumed := budget.result()
					return visited, consumed, err
				}
				if err := k.AuditCapabilityDeclaredEpoch.Remove(cache, types.NewModelCapabilityKey(state.OperatorAddress, state.ModelId)); err != nil && !errors.Is(err, collections.ErrNotFound) {
					visited, consumed := budget.result()
					return visited, consumed, err
				}
				if err := k.ModelSupportByModelIndex.Remove(cache, types.NewModelSupportByModelIndexKey(state.ModelId, state.OperatorAddress)); err != nil && !errors.Is(err, collections.ErrNotFound) {
					visited, consumed := budget.result()
					return visited, consumed, err
				}
				if err := k.ModelSupportByOperatorIndex.Remove(cache, types.NewModelSupportByOperatorIndexKey(state.OperatorAddress, state.ModelId)); err != nil && !errors.Is(err, collections.ErrNotFound) {
					visited, consumed := budget.result()
					return visited, consumed, err
				}
			}
		} else {
			// If an older cleanup removed the primary first, all same-identity
			// projections are orphans and can deterministically self-heal here.
			operator, modelID := supportKey.K1(), supportKey.K2()
			if err := k.ModelCapability.Remove(cache, types.NewModelCapabilityKey(operator, modelID)); err != nil && !errors.Is(err, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, err
			}
			if err := k.AuditCapabilityDeclaredEpoch.Remove(cache, types.NewModelCapabilityKey(operator, modelID)); err != nil && !errors.Is(err, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, err
			}
			if err := k.ModelSupportByModelIndex.Remove(cache, types.NewModelSupportByModelIndexKey(modelID, operator)); err != nil && !errors.Is(err, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, err
			}
			if err := k.ModelSupportByOperatorIndex.Remove(cache, types.NewModelSupportByOperatorIndexKey(operator, modelID)); err != nil && !errors.Is(err, collections.ErrNotFound) {
				visited, consumed := budget.result()
				return visited, consumed, err
			}
		}
		if err := k.ModelSupportPruneIndex.Remove(cache, key); err != nil {
			visited, consumed := budget.result()
			return visited, consumed, err
		}
		write()
		budget.charge(rowBytes)
	}
	visited, consumed := budget.result()
	return visited, consumed, nil
}

// ProcessDailySupportExpiries and ProcessUnbondingReceiptPrunes never decode the
// value they retire, so they report zero serialized bytes: the visited-item
// budget is the only cost they incur.
func (k Keeper) ProcessDailySupportExpiries(ctx context.Context, currentEpoch, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
	budget := newEndblockBudget(visitedLimit, bytesLimit)
	keys, err := dueDailyKeys(ctx, k.DailySupportExpiryIndex, currentEpoch, visitedLimit)
	if err != nil {
		return 0, 0, err
	}
	for _, key := range keys {
		if budget.exhausted() {
			break
		}
		// DailySupportExpiryIndex is (expiry_epoch, operator_address, support_epoch)
		//, so the primary key is (K3, K2).
		stateKey := types.NewDailySupportKey(key.K3(), key.K2())
		if err := k.DailySupport.Remove(ctx, stateKey); err != nil && !errors.Is(err, collections.ErrNotFound) {
			visited, consumed := budget.result()
			return visited, consumed, err
		}
		if err := k.DailySupportExpiryIndex.Remove(ctx, key); err != nil {
			visited, consumed := budget.result()
			return visited, consumed, err
		}
		budget.charge(0)
	}
	visited, consumed := budget.result()
	return visited, consumed, nil
}

func (k Keeper) ProcessUnbondingReceiptPrunes(ctx context.Context, currentHeight, visitedLimit, bytesLimit uint64) (uint64, uint64, error) {
	budget := newEndblockBudget(visitedLimit, bytesLimit)
	keys, err := dueReceiptKeys(ctx, k.UnbondingReceiptPruneIndex, currentHeight, visitedLimit)
	if err != nil {
		return 0, 0, err
	}
	for _, key := range keys {
		if budget.exhausted() {
			break
		}
		if err := k.UnbondingReceipt.Remove(ctx, key.K2()); err != nil && !errors.Is(err, collections.ErrNotFound) {
			visited, consumed := budget.result()
			return visited, consumed, err
		}
		if err := k.UnbondingReceiptPruneIndex.Remove(ctx, key); err != nil {
			visited, consumed := budget.result()
			return visited, consumed, err
		}
		budget.charge(0)
	}
	visited, consumed := budget.result()
	return visited, consumed, nil
}

func dueKeys(ctx context.Context, index collections.KeySet[types.ModelSupportExpiryIndexKeyPair], height, limit uint64) ([]types.ModelSupportExpiryIndexKeyPair, error) {
	iter, err := index.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	keys := make([]types.ModelSupportExpiryIndexKeyPair, 0, limit)
	for ; iter.Valid() && uint64(len(keys)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return nil, err
		}
		if key.K1() > height {
			break
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func dueTripleKeys(ctx context.Context, index collections.KeySet[types.UnbondingMaturityIndexKeyTriple], height, limit uint64) ([]types.UnbondingMaturityIndexKeyTriple, error) {
	iter, err := index.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	keys := make([]types.UnbondingMaturityIndexKeyTriple, 0, limit)
	for ; iter.Valid() && uint64(len(keys)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return nil, err
		}
		if key.K1() > height {
			break
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func dueSupportPruneKeys(ctx context.Context, index collections.KeySet[types.ModelSupportPruneIndexKeyPair], epoch, limit uint64) ([]types.ModelSupportPruneIndexKeyPair, error) {
	iter, err := index.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	keys := make([]types.ModelSupportPruneIndexKeyPair, 0, limit)
	for ; iter.Valid() && uint64(len(keys)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return nil, err
		}
		if key.K1() > epoch {
			break
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func dueDailyKeys(ctx context.Context, index collections.KeySet[types.DailySupportExpiryIndexKeyTriple], epoch, limit uint64) ([]types.DailySupportExpiryIndexKeyTriple, error) {
	iter, err := index.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	keys := make([]types.DailySupportExpiryIndexKeyTriple, 0, limit)
	for ; iter.Valid() && uint64(len(keys)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return nil, err
		}
		if key.K1() > epoch {
			break
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func dueReceiptKeys(ctx context.Context, index collections.KeySet[types.UnbondingReceiptPruneKey], height, limit uint64) ([]types.UnbondingReceiptPruneKey, error) {
	iter, err := index.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	keys := make([]types.UnbondingReceiptPruneKey, 0, limit)
	for ; iter.Valid() && uint64(len(keys)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return nil, err
		}
		if key.K1() > height {
			break
		}
		keys = append(keys, key)
	}
	return keys, nil
}
