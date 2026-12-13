package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: the settlement period schedule.
//
// Before V1 a settlement period is height / batch_settlement_period_blocks.
// That numbering restarts from an unrelated number whenever the period length
// changes, and a period number met again would reuse the batch, quota and
// brake rows of the earlier period. The schedule replaces it: an append-only
// list of segments in which every change of the length, and the first switch
// to V1, opens a segment whose first period is one above every period number
// in use, so no number is ever met twice.
//
// The schedule is created when V1 is first switched on and stays in force
// from then on, whether V1 is on or off: going back to height / length would
// meet the numbers of earlier batches again. A chain that never switched V1 on
// has no schedule, and a parameter body below schema version 3, which is all
// such a chain has, never reads one.

// v1LegacyPeriod is the pre-V1 rule.
func v1LegacyPeriod(height, length uint64) (period, closeHeight uint64, ok bool) {
	period, ok = hubtypes.WorkerSettlementPeriod(height, length)
	if !ok {
		return 0, 0, false
	}
	closeHeight, overflow := checkedHeightAdd(period*length, length)
	if overflow {
		closeHeight = 0
	}
	return period, closeHeight, true
}

func v1ScheduledPeriod(schedule types.SettlementPeriodBaseState, height uint64) (period, closeHeight uint64, ok bool) {
	// The schedule is ascending in base_height and short (it grows by one
	// entry per change of the period length).
	index := -1
	for i, epoch := range schedule.Epochs {
		if epoch.BaseHeight > height {
			break
		}
		index = i
	}
	if index < 0 || schedule.Epochs[index].PeriodBlocks == 0 {
		return 0, 0, false
	}
	epoch := schedule.Epochs[index]
	offset := (height - epoch.BaseHeight) / epoch.PeriodBlocks
	period = epoch.BasePeriod + offset
	closeHeight = epoch.BaseHeight + (offset+1)*epoch.PeriodBlocks
	return period, closeHeight, true
}

// settlementPeriodAt is the settlement period of height and the height that
// period closes at. ok is false when the parameters set no settlement period.
// scheduled says the numbers come from the schedule rather than from
// height / length.
func (k Keeper) settlementPeriodAt(ctx context.Context, height uint64, params types.TaskParamsV1) (period, closeHeight uint64, ok, scheduled bool, err error) {
	length := params.Verification.BatchSettlementPeriodBlocks
	if length == 0 {
		return 0, 0, false, false, nil
	}
	if params.SchemaVersion >= types.TaskParamsSchemaVersionV3 {
		schedule, err := k.V1.PeriodBase.Get(ctx)
		if err != nil && !errIsNotFound(err) {
			return 0, 0, false, false, err
		}
		if period, closeHeight, ok = v1ScheduledPeriod(schedule, height); ok {
			return period, closeHeight, true, true, nil
		}
	}
	period, closeHeight, ok = v1LegacyPeriod(height, length)
	return period, closeHeight, ok, false, nil
}

// periodOf is settlementPeriodAt for the callers that only need the number.
func (k Keeper) periodOf(ctx context.Context, height uint64, params types.TaskParamsV1) (uint64, bool, error) {
	period, _, ok, _, err := k.settlementPeriodAt(ctx, height, params)
	return period, ok, err
}

// taskSettlementPeriod is the settlement period a task was recorded in. Under
// the schedule it is read from the task's batch membership, which stores the
// number the record was given: recomputing it from the record height would be
// wrong for a record that shares its block with a change of the schedule.
func (k Keeper) taskSettlementPeriod(ctx context.Context, taskKey types.TaskKey, recordHeight uint64, params types.TaskParamsV1) (uint64, bool, error) {
	if params.Verification.BatchSettlementPeriodBlocks != 0 && params.SchemaVersion >= types.TaskParamsSchemaVersionV3 {
		member, err := k.WorkerBatchTask.Get(ctx, taskKey)
		if err == nil {
			return member.Period, true, nil
		}
		if !errIsNotFound(err) {
			return 0, false, err
		}
	}
	return k.periodOf(ctx, recordHeight, params)
}

// CurrentWorkerSettlementPeriod is the settlement period of height under the
// parameters in force. The Hub's quota query uses it.
func (k Keeper) CurrentWorkerSettlementPeriod(ctx context.Context, height uint64) (uint64, bool, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, false, err
	}
	return k.periodOf(ctx, height, params)
}

// v1MaxPeriodInUse is the highest settlement period number any stored row
// carries: Worker batches, anchor brakes, and the Hub's Worker quotas. It is a
// full scan of the three tables and runs only when the schedule changes.
func (k Keeper) v1MaxPeriodInUse(ctx context.Context) (uint64, error) {
	highest := uint64(0)
	batches, err := k.WorkerBatch.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	for ; batches.Valid(); batches.Next() {
		key, err := batches.Key()
		if err != nil {
			_ = batches.Close()
			return 0, err
		}
		highest = max(highest, key.K2())
	}
	if err := batches.Close(); err != nil {
		return 0, err
	}
	brakes, err := k.AnchorBrake.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	for ; brakes.Valid(); brakes.Next() {
		key, err := brakes.Key()
		if err != nil {
			_ = brakes.Close()
			return 0, err
		}
		highest = max(highest, key.K2())
	}
	if err := brakes.Close(); err != nil {
		return 0, err
	}
	if hub, ok := k.v1Hub(); ok {
		quota, err := hub.MaxWorkerQuotaPeriod(ctx)
		if err != nil {
			return 0, err
		}
		highest = max(highest, quota)
	}
	return highest, nil
}

// v1MaxSettlementSegments bounds the schedule.
const v1MaxSettlementSegments = 32

// v1OnParamsUpdate opens a new segment of the schedule when a parameter
// update first switches the V1 protocol on, or changes the period length
// while a schedule exists (with V1 on or off). The segment starts in this
// block: a dispatch recorded later in the block is numbered by it, and every
// batch still open under the earlier numbering is closed now. Two changes in
// one block leave two segments with the same base height, of which the later
// applies.
func (k Keeper) v1OnParamsUpdate(ctx context.Context, current, next types.TaskParamsV1, height uint64) error {
	length := next.Verification.BatchSettlementPeriodBlocks
	if next.SchemaVersion < types.TaskParamsSchemaVersionV3 || length == 0 {
		return nil
	}
	schedule, err := k.V1.PeriodBase.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	count := len(schedule.Epochs)
	if count == 0 && !v1TaskEnabled(next) {
		// V1 was never on: there is no schedule to keep.
		return nil
	}
	if count > 0 && schedule.Epochs[count-1].PeriodBlocks == length {
		return nil
	}
	if count >= v1MaxSettlementSegments {
		return fmt.Errorf("the settlement period schedule already has %d segments", v1MaxSettlementSegments)
	}
	highest, err := k.v1MaxPeriodInUse(ctx)
	if err != nil {
		return err
	}
	// The number the running rule hands out in this block.
	if period, _, ok, _, err := k.settlementPeriodAt(ctx, height, current); err != nil {
		return err
	} else if ok {
		highest = max(highest, period)
	}
	if count > 0 {
		if period, _, ok := v1ScheduledPeriod(schedule, height); ok {
			highest = max(highest, period)
		}
		highest = max(highest, schedule.Epochs[count-1].BasePeriod)
	}
	if highest == ^uint64(0) {
		return errorsmod.Wrap(types.ErrInvariantBroken, "settlement period schedule overflows")
	}
	schedule.Epochs = append(schedule.Epochs, types.SettlementPeriodEpochV1{BaseHeight: height, BasePeriod: highest + 1, PeriodBlocks: length})
	if err := k.V1.PeriodBase.Set(ctx, schedule); err != nil {
		return err
	}
	return k.v1CloseOpenBatchesNow(ctx, height)
}

// v1CloseOpenBatchesNow brings the close of every open batch forward to
// height, so that the next batch sweep closes it. The scan covers the batches
// that are open, one per Worker at most.
func (k Keeper) v1CloseOpenBatchesNow(ctx context.Context, height uint64) error {
	iter, err := k.WorkerBatchCloseIndex.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	var later []collections.Triple[uint64, types.AddrKey, uint64]
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return err
		}
		if key.K1() > height {
			later = append(later, collections.Join3(key.K1(), append(types.AddrKey(nil), key.K2()...), key.K3()))
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}
	for _, key := range later {
		if err := k.WorkerBatchCloseIndex.Remove(ctx, key); err != nil {
			return err
		}
		if err := k.WorkerBatchCloseIndex.Set(ctx, collections.Join3(height, key.K2(), key.K3())); err != nil {
			return err
		}
		batch, err := k.WorkerBatch.Get(ctx, collections.Join(key.K2(), key.K3()))
		if err != nil {
			if errIsNotFound(err) {
				continue
			}
			return err
		}
		batch.CloseHeight = height
		if err := k.WriteWorkerBatch(ctx, collections.Join(key.K2(), key.K3()), batch); err != nil {
			return err
		}
	}
	return nil
}

// v1EnsurePeriodSchedule gives a chain that starts with the V1 protocol on a
// schedule whose first segment continues the height / length numbering from
// height zero. A chain that switches V1 on later gets its first segment from
// the parameter update.
func (k Keeper) v1EnsurePeriodSchedule(ctx context.Context, params types.TaskParamsV1) error {
	if !v1TaskEnabled(params) {
		return nil
	}
	if has, err := k.V1.PeriodBase.Has(ctx); err != nil || has {
		return err
	}
	return k.V1.PeriodBase.Set(ctx, types.SettlementPeriodBaseState{Epochs: []types.SettlementPeriodEpochV1{{
		BaseHeight: 0, BasePeriod: 0, PeriodBlocks: params.Verification.BatchSettlementPeriodBlocks,
	}}})
}
