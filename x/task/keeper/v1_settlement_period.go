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
// brake rows of the earlier period. Under V1 the numbering follows an
// append-only schedule: every change of the length, and the switch to V1
// itself, opens a segment whose first period is one above every period number
// in use, so no number is ever met twice.
//
// A task whose frozen parameters do not enable V1 keeps the old rule, and no
// call below reads the schedule for it.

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

// settlementPeriodAt is the settlement period of height for a task with the
// given frozen parameters, and the height that period closes at. ok is false
// when the parameters set no settlement period. scheduled is false when a V1
// body finds no segment of the schedule for the height: that is the block in
// which the schedule changed, and nothing may be dispatched into it.
func (k Keeper) settlementPeriodAt(ctx context.Context, height uint64, params types.TaskParamsV1) (period, closeHeight uint64, ok, scheduled bool, err error) {
	length := params.Verification.BatchSettlementPeriodBlocks
	if !v1TaskEnabled(params) {
		period, closeHeight, ok = v1LegacyPeriod(height, length)
		return period, closeHeight, ok, true, nil
	}
	schedule, err := k.V1.PeriodBase.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return 0, 0, false, false, err
	}
	if period, closeHeight, ok = v1ScheduledPeriod(schedule, height); ok {
		return period, closeHeight, true, true, nil
	}
	// No segment: a task recorded before the schedule existed keeps the
	// numbering it was recorded under.
	period, closeHeight, ok = v1LegacyPeriod(height, length)
	return period, closeHeight, ok, false, nil
}

// periodOf is settlementPeriodAt for the callers that only need the number.
func (k Keeper) periodOf(ctx context.Context, height uint64, params types.TaskParamsV1) (uint64, bool, error) {
	period, _, ok, _, err := k.settlementPeriodAt(ctx, height, params)
	return period, ok, err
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
// update switches the V1 protocol on or changes the period length under it.
// The segment starts at the next block: the rest of this block belongs to no
// segment, and no V1 dispatch is admitted in it. Every batch still open under
// the old numbering is closed now.
func (k Keeper) v1OnParamsUpdate(ctx context.Context, current, next types.TaskParamsV1, height uint64) error {
	if !v1TaskEnabled(next) {
		return nil
	}
	length := next.Verification.BatchSettlementPeriodBlocks
	schedule, err := k.V1.PeriodBase.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if count := len(schedule.Epochs); count > 0 && v1TaskEnabled(current) && schedule.Epochs[count-1].PeriodBlocks == length {
		return nil
	}
	if len(schedule.Epochs) >= v1MaxSettlementSegments {
		return fmt.Errorf("the settlement period schedule already has %d segments", v1MaxSettlementSegments)
	}
	highest, err := k.v1MaxPeriodInUse(ctx)
	if err != nil {
		return err
	}
	// Numbers the running rule could still hand out in this block.
	if period, _, ok, _, err := k.settlementPeriodAt(ctx, height, current); err != nil {
		return err
	} else if ok {
		highest = max(highest, period)
	}
	if count := len(schedule.Epochs); count > 0 {
		highest = max(highest, schedule.Epochs[count-1].BasePeriod)
	}
	base, overflow := checkedHeightAdd(height, 1)
	if overflow || highest == ^uint64(0) {
		return errorsmod.Wrap(types.ErrInvariantBroken, "settlement period schedule overflows")
	}
	if count := len(schedule.Epochs); count > 0 && schedule.Epochs[count-1].BaseHeight >= base {
		// Two changes in one block: the later one replaces the segment the
		// earlier one opened, which has not started yet.
		schedule.Epochs = schedule.Epochs[:count-1]
	}
	schedule.Epochs = append(schedule.Epochs, types.SettlementPeriodEpochV1{BaseHeight: base, BasePeriod: highest + 1, PeriodBlocks: length})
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
