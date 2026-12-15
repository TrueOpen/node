package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C5: the probe gate and the probe root retention follow the
// draw of a sampled task (C2 代码审计第三轮保留事项「新 2」).
//
// A sampled V1 task concludes by draw_height + max_audit_lifecycle_blocks at
// the latest (C2's life cap counts from the draw), and its probe reveal comes
// after the conclusion, so:
//
//   - the Worker's gate (which refuses a reveal once judged) is pushed to
//     draw_height + max_audit_lifecycle_blocks + probe_root_ttl_blocks when the
//     task is drawn, besides the dispatch-height push C2 already does: the
//     Builder has probe_root_ttl_blocks after the life cap to reveal;
//   - a probe root is kept until valid_until + max_audit_lifecycle_blocks +
//     2 * probe_root_ttl_blocks. A task issued under it at issue height
//     I <= valid_until and drawn at D <= I + probe_root_ttl_blocks can no
//     longer be revealed after D + max_audit_lifecycle_blocks +
//     probe_root_ttl_blocks, which is not later. A task drawn later than that
//     (a long inference) writes a hold on its issue-height bucket, and a root
//     whose validity overlaps a held bucket is kept until the hold ends.
//
// So no root a reveal needs is pruned while the Worker's gate still accepts
// the reveal. Holds are rare (only tasks drawn more than probe_root_ttl_blocks
// after their issue height), at most one row per 4096-block bucket.

// v1ProbeRootPruneHeight is the height at which a probe root valid until
// validUntil is pruned unless a hold keeps it.
func v1ProbeRootPruneHeight(validUntil uint64, params types.TaskParamsV1) (uint64, bool) {
	v := params.Verification
	at, overflow := checkedHeightAdd(validUntil, v.MaxAuditLifecycleBlocks)
	if !overflow {
		at, overflow = checkedHeightAdd(at, v.ProbeRootTtlBlocks)
	}
	if !overflow {
		at, overflow = checkedHeightAdd(at, v.ProbeRootTtlBlocks)
	}
	return at, overflow
}

// v1C5OnTaskSampled pushes the Worker's probe gate past the last reveal of
// the drawn task and holds the probe roots that cover its issue height when
// their regular retention would end before it.
func (k Keeper) v1C5OnTaskSampled(ctx context.Context, meta types.TaskAuditMetaState) error {
	taskKey := types.NewTaskKey(meta.TaskId)
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return err
	}
	if !v1TaskEnabled(params) {
		return nil
	}
	draw := meta.DrawHeight
	if draw == 0 {
		if draw, err = currentBlockHeight(ctx); err != nil {
			return err
		}
	}
	v := params.Verification
	horizon, overflow := checkedHeightAdd(draw, v.MaxAuditLifecycleBlocks)
	if !overflow {
		horizon, overflow = checkedHeightAdd(horizon, v.ProbeRootTtlBlocks)
	}
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "probe gate height overflows")
	}
	workerKey, err := k.v1WorkerKey(meta.Worker)
	if err != nil {
		return err
	}
	if err := k.v1PushGate(ctx, workerKey, horizon); err != nil {
		return err
	}
	issued, err := k.v1OrderIssueHeight(ctx, meta.TaskId)
	if err != nil {
		if errIsNotFound(err) {
			// No dispatch record: no probe root can name it either.
			return nil
		}
		return err
	}
	// A root covering the issue height has valid_until >= issued and was
	// committed with a retention at least the floor (C5-6: the parameters in
	// force at its commit, not the task's).
	retention, overflow := v1ProbeRootPruneHeight(0, params)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "probe root retention overflows")
	}
	floor, err := k.V1C5.RootRetentionFloor.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if err == nil && floor < retention {
		retention = floor
	}
	kept, overflow := checkedHeightAdd(issued, retention)
	if !overflow && horizon <= kept {
		return nil
	}
	return k.v1HoldProbeRoots(ctx, issued, horizon)
}

// v1NoteProbeRootRetention lowers the retention floor to a new root's
// retention.
func (k Keeper) v1NoteProbeRootRetention(ctx context.Context, retention uint64) error {
	floor, err := k.V1C5.RootRetentionFloor.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if err == nil && floor <= retention {
		return nil
	}
	return k.V1C5.RootRetentionFloor.Set(ctx, retention)
}

// v1HoldProbeRoots keeps the roots covering issued's bucket until until.
func (k Keeper) v1HoldProbeRoots(ctx context.Context, issued, until uint64) error {
	bucket := issued / types.V1ProbeRootHoldBucketBlocks
	hold, err := k.V1C5.ProbeRootHold.Get(ctx, bucket)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if err == nil {
		if hold.HoldUntilHeight >= until {
			return nil
		}
		if err := k.V1C5.ProbeRootHoldDue.Remove(ctx, collections.Join(hold.HoldUntilHeight, bucket)); err != nil {
			return err
		}
	}
	hold = types.ProbeRootHoldState{Bucket: bucket, BucketWidth: types.V1ProbeRootHoldBucketBlocks, HoldUntilHeight: until}
	if err := k.V1C5.ProbeRootHold.Set(ctx, bucket, hold); err != nil {
		return err
	}
	return k.V1C5.ProbeRootHoldDue.Set(ctx, collections.Join(until, bucket))
}

// v1ProbeRootHeldUntil is the latest hold over the buckets a root's validity
// overlaps, 0 when none. At most valid span / 4096 + 2 reads.
func (k Keeper) v1ProbeRootHeldUntil(ctx context.Context, committed, validUntil uint64) (uint64, error) {
	if validUntil < committed {
		return 0, nil
	}
	held := uint64(0)
	for bucket := committed / types.V1ProbeRootHoldBucketBlocks; bucket <= validUntil/types.V1ProbeRootHoldBucketBlocks; bucket++ {
		hold, err := k.V1C5.ProbeRootHold.Get(ctx, bucket)
		if errIsNotFound(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		held = max(held, hold.HoldUntilHeight)
	}
	return held, nil
}

// v1DeferHeldProbeRoot moves the prune of a held root to the end of its hold.
// It reports whether the root was deferred.
func (k Keeper) v1DeferHeldProbeRoot(ctx context.Context, key collections.Pair[uint64, uint64], height uint64) (bool, error) {
	root, err := k.V1C2.ProbeRoot.Get(ctx, key.K2())
	if errIsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	held, err := k.v1ProbeRootHeldUntil(ctx, root.CommittedHeight, root.ValidUntilHeight)
	if err != nil || held <= height {
		return false, err
	}
	if err := k.V1C2.ProbeRootPruneDue.Remove(ctx, key); err != nil {
		return false, err
	}
	return true, k.V1C2.ProbeRootPruneDue.Set(ctx, collections.Join(held, key.K2()))
}

// v1PruneProbeRootHolds removes the holds that ended, at most limit per block.
func (k Keeper) v1PruneProbeRootHolds(ctx context.Context, height uint64, limit int) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, uint64]], error) {
		return k.V1C5.ProbeRootHoldDue.Iterate(c, nil)
	}, func(key collections.Pair[uint64, uint64]) uint64 { return key.K1() },
		func(key collections.Pair[uint64, uint64]) collections.Pair[uint64, uint64] { return key }, height, limit)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := k.V1C5.ProbeRootHoldDue.Remove(ctx, key); err != nil {
			return err
		}
		hold, err := k.V1C5.ProbeRootHold.Get(ctx, key.K2())
		if errIsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if hold.HoldUntilHeight <= key.K1() {
			if err := k.V1C5.ProbeRootHold.Remove(ctx, key.K2()); err != nil {
				return err
			}
		}
	}
	return nil
}
