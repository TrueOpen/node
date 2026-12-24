package keeper

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

func (k Keeper) firstDueTaskFailurePrune(ctx context.Context, currentHeight uint64) (deadlineQueueHead, bool, error) {
	iter, err := k.TaskFailureClassWindowPruneIndex.Iterate(ctx, nil)
	if err != nil {
		return deadlineQueueHead{}, false, err
	}
	defer iter.Close()
	if !iter.Valid() {
		return deadlineQueueHead{}, false, nil
	}
	key, err := iter.Key()
	if err != nil || key.K1() > currentHeight {
		return deadlineQueueHead{}, false, err
	}
	return deadlineQueueHead{deadline: key.K1(), primaryID: key.K2()}, true, nil
}

func (k Keeper) SweepTaskFailureClassPrune(ctx context.Context, currentHeight, limit uint64) (uint64, error) {
	if limit == 0 {
		return 0, nil
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, err
	}
	if cap := uint64(params.Cleanup.MaxTaskFailureClassPruneItemsPerBlock); limit > cap {
		limit = cap
	}
	retention := k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).FreezeFailureIndexRetentionBlocks
	visited := uint64(0)
	for visited < limit {
		iter, err := k.TaskFailureClassWindowPruneIndex.Iterate(ctx, nil)
		if err != nil {
			return visited, err
		}
		if !iter.Valid() {
			iter.Close()
			break
		}
		key, err := iter.Key()
		iter.Close()
		if err != nil {
			return visited, err
		}
		if key.K1() > currentHeight {
			break
		}
		sdkCtx := sdk.UnwrapSDKContext(ctx)
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.pruneTaskFailureClass(sdk.WrapSDKContext(cacheCtx), key, currentHeight, retention); err != nil {
			return visited, err
		}
		write()
		visited++
	}
	return visited, nil
}

func (k Keeper) pruneTaskFailureClass(ctx context.Context, schedule types.TaskFailureClassPruneKey, currentHeight, retention uint64) error {
	taskKey, round := schedule.K2(), schedule.K3()
	primaryKey := types.NewVerifyRoundKey(taskKey, round)
	state, err := k.TaskFailureClass.Get(ctx, primaryKey)
	if errors.Is(err, collections.ErrNotFound) {
		return k.TaskFailureClassWindowPruneIndex.Remove(ctx, schedule)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(state.TaskId, taskKey) || state.VerifyRound != round ||
		state.XPruneHeight == nil || state.GetPruneHeight() != schedule.K1() ||
		state.XTaskFinalityHeight == nil || state.GetTaskFinalityHeight() > state.GetPruneHeight() {
		return fmt.Errorf("failure class prune schedule mismatch")
	}
	protected, err := k.hubKeeper.IsFreezeFailureWindowProtected(
		ctx, state.ModelId, state.ProfileVersion, state.GetTaskFinalityHeight(),
	)
	if err != nil {
		return err
	}
	if protected {
		if retention == 0 {
			return fmt.Errorf("freeze failure retention is zero")
		}
		next, overflow := checkedHeightAdd(currentHeight, retention)
		if overflow {
			return fmt.Errorf("failure class protected prune height overflow")
		}
		if err := k.TaskFailureClassWindowPruneIndex.Remove(ctx, schedule); err != nil {
			return err
		}
		state.XPruneHeight = &types.TaskFailureClassState_PruneHeight{PruneHeight: next}
		if err := k.TaskFailureClass.Set(ctx, primaryKey, state); err != nil {
			return err
		}
		return k.TaskFailureClassWindowPruneIndex.Set(ctx,
			types.NewTaskFailureClassPruneKey(next, taskKey, round))
	}
	return k.removeTaskFailureClass(ctx, primaryKey, state)
}

// removeTaskFailureClass deletes a finalized failure class with both of its
// index rows.
func (k Keeper) removeTaskFailureClass(ctx context.Context, primaryKey types.VerifyRoundKey, state types.TaskFailureClassState) error {
	taskKey, round := primaryKey.K1(), primaryKey.K2()
	if state.SupersededByVerifyRound == 0 &&
		state.FailureClass != types.TaskFailureClass_TASK_FAILURE_CLASS_NONE {
		if err := k.TaskFailureClassByProfileWindowIndex.Remove(ctx,
			types.NewTaskFailureClassByProfileWindowKey(
				state.ModelId, state.ProfileVersion, state.GetTaskFinalityHeight(),
				state.FailureClass, taskKey,
			)); err != nil {
			return err
		}
	}
	if err := k.TaskFailureClass.Remove(ctx, primaryKey); err != nil {
		return err
	}
	return k.TaskFailureClassWindowPruneIndex.Remove(ctx,
		types.NewTaskFailureClassPruneKey(state.GetPruneHeight(), taskKey, round))
}

// taskFailureClassHold reports whether the task still has a failure class and
// the height after the last of them is due. The terminal summary is what a
// failure class refers to once the task is compacted, so it has to outlive
// them; their retention is a separate, hub-owned parameter that may be longer.
func (k Keeper) taskFailureClassHold(ctx context.Context, taskKey types.TaskKey) (held bool, until uint64, err error) {
	iter, err := k.TaskFailureClass.Iterate(ctx, collections.NewPrefixedPairRange[types.TaskKey, uint32](taskKey))
	if err != nil {
		return false, 0, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		state, err := iter.Value()
		if err != nil {
			return false, 0, err
		}
		after, overflow := checkedHeightAdd(state.GetPruneHeight(), 1)
		if overflow {
			return false, 0, fmt.Errorf("task failure class prune height overflows")
		}
		held, until = true, max(until, after)
	}
	return held, until, nil
}

// RemoveOrphanedTaskFailureClasses deletes the failure classes whose task and
// terminal summary are both gone. Binaries before this one pruned the summary
// first, and a state with such a row fails its own export check. Every such
// task was final longer ago than the terminal summary retention. A row that an
// open freeze signal still counts is kept and logged: its own schedule removes
// it once the signal closes.
func (k Keeper) RemoveOrphanedTaskFailureClasses(ctx context.Context) error {
	type orphan struct {
		key   types.VerifyRoundKey
		state types.TaskFailureClassState
	}
	var orphans []orphan
	if err := k.TaskFailureClass.Walk(ctx, nil, func(key types.VerifyRoundKey, state types.TaskFailureClassState) (bool, error) {
		if live, err := k.TaskCore.Has(ctx, key.K1()); err != nil || live {
			return false, err
		}
		if summary, err := k.TaskTerminalSummary.Has(ctx, key.K1()); err != nil || summary {
			return false, err
		}
		orphans = append(orphans, orphan{key: key, state: state})
		return false, nil
	}); err != nil {
		return err
	}
	kept := 0
	for _, row := range orphans {
		protected, err := k.hubKeeper.IsFreezeFailureWindowProtected(
			ctx, row.state.ModelId, row.state.ProfileVersion, row.state.GetTaskFinalityHeight(),
		)
		if err != nil {
			return err
		}
		if protected {
			kept++
			continue
		}
		if err := k.removeTaskFailureClass(ctx, row.key, row.state); err != nil {
			return err
		}
	}
	sdk.UnwrapSDKContext(ctx).Logger().Info("removed task failure classes without a task",
		"removed", len(orphans)-kept, "kept_for_open_freeze_signal", kept)
	return nil
}
