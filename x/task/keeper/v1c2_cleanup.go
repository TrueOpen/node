package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 code audit round 1: open audits, the switch-off guard, the
// C2 deadline retry with the C1 quarantine backoff, and the bounded removal
// of ended batches, their period rows and the Hub penalty summaries.

// ---- open audits (疑点 1, 问题 1) --------------------------------------------

// v1NoteOpenAudit records a V1 audit of the Worker that is not concluded yet.
func (k Keeper) v1NoteOpenAudit(ctx context.Context, worker string, taskKey types.TaskKey) error {
	workerKey, err := k.v1WorkerKey(worker)
	if err != nil {
		return err
	}
	return k.V1C2.OpenAudit.Set(ctx, collections.Join(workerKey, types.Hash32Key(taskKey)))
}

// v1ForgetOpenAudit drops the audit from the Worker's open list.
func (k Keeper) v1ForgetOpenAudit(ctx context.Context, worker string, taskKey types.TaskKey) error {
	if worker == "" {
		return nil
	}
	workerKey, err := k.v1WorkerKey(worker)
	if err != nil {
		return err
	}
	return k.V1C2.OpenAudit.Remove(ctx, collections.Join(workerKey, types.Hash32Key(taskKey)))
}

// v1ForgetAuditOfTask is the cleanup's step: a task whose details are removed
// leaves the open list (an audit that never got a receipt ends here).
func (k Keeper) v1ForgetAuditOfTask(ctx context.Context, taskKey types.TaskKey) error {
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := k.v1ForgetOpenAudit(ctx, meta.Worker, taskKey); err != nil {
		return err
	}
	return k.V1C2.MaterialLock.Remove(ctx, taskKey)
}

// v1AuditIsOpen is the rule the open list follows, used to rebuild it.
func v1AuditIsOpen(meta types.TaskAuditMetaState) bool {
	return (meta.Conclusion == types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED && meta.ForceClosedHeight == 0) ||
		meta.SettlementHeldForBilling
}

func v1AnyKey[K any](ctx context.Context, set collections.KeySet[K]) (bool, error) {
	iter, err := set.Iterate(ctx, nil)
	if err != nil {
		return false, err
	}
	defer iter.Close()
	return iter.Valid(), nil
}

// v1RefuseSwitchOffWithOpenAudits is the switch-off guard: the V1 protocol
// cannot be switched off while any V1 audit is open or any pending effect
// waits. One key probe per store.
func (k Keeper) v1RefuseSwitchOffWithOpenAudits(ctx context.Context) error {
	if open, err := v1AnyKey(ctx, k.V1C2.OpenAudit); err != nil || open {
		if err != nil {
			return err
		}
		return errorsmod.Wrap(types.ErrTaskParamsRuntimeImmutable, "the V1 protocol cannot be switched off while a V1 audit is open")
	}
	iter, err := k.V1C2.PendingEffect.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	if iter.Valid() {
		return errorsmod.Wrap(types.ErrTaskParamsRuntimeImmutable, "the V1 protocol cannot be switched off while a pending cheat effect waits")
	}
	return nil
}

// ---- deadline retries (问题 6) ------------------------------------------------

const (
	v1DeadlineMaterial   = uint32(1)
	v1DeadlineLifeCap    = uint32(2)
	v1DeadlineEscalation = uint32(3)
	v1DeadlineGrayReview = uint32(4)
	v1DeadlineGrayWatch  = uint32(5)
)

// v1DeferDeadline counts one more failed turn of a deadline item and returns
// its retry height: the C1 quarantine backoff (256 blocks, doubling, at most
// 172,800). It emits EventV1DeadlineItemDeferred.
func (k Keeper) v1DeferDeadline(ctx context.Context, kind uint32, itemKey []byte, height uint64) (uint64, uint32, error) {
	key := collections.Join(kind, v1CloneBytes(itemKey))
	failures, err := k.V1C2.DeadlineRetry.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return 0, 0, err
	}
	if failures < ^uint32(0) {
		failures++
	}
	if err := k.V1C2.DeadlineRetry.Set(ctx, key, failures); err != nil {
		return 0, 0, err
	}
	retry, overflow := checkedHeightAdd(height, types.V1QuarantineBackoff(failures))
	if overflow {
		return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "deadline retry height overflows")
	}
	return retry, failures, emitTypedEvent(ctx, &types.EventV1DeadlineItemDeferred{
		Kind: kind, ItemKey: v1CloneBytes(itemKey), Failures: failures, RetryHeight: retry,
	})
}

// v1ClearDeadlineRetry forgets the failures of an item that went through.
func (k Keeper) v1ClearDeadlineRetry(ctx context.Context, kind uint32, itemKey []byte) error {
	return k.V1C2.DeadlineRetry.Remove(ctx, collections.Join(kind, v1CloneBytes(itemKey)))
}

// v1ForceCloseStuckAudit is the last resort of an audit whose life cap keeps
// failing: the C1 quarantine close (full refund to the user, nothing to the
// Worker, no fault, no hooks), and the C2 rows of the audit go with it.
func (k Keeper) v1ForceCloseStuckAudit(ctx context.Context, taskKey types.TaskKey, height uint64) error {
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	if err := k.v1CloseQuarantinedTask(ctx, taskKey, meta, height); err != nil {
		return err
	}
	meta, err = k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	if err := k.v1CloseMaterial(ctx, taskKey, meta, height); err != nil {
		return err
	}
	return k.v1ForgetOpenAudit(ctx, meta.Worker, taskKey)
}

// ---- ended batches and their rows (问题 2) ------------------------------------

// v1ScheduleBatchPrune schedules the removal of an ended V1 batch, its
// subsidy and its dispute counts, once no confirmed cheat can still reach it:
// cheat_rolling_window_blocks + batch_publication_window_blocks after it
// ended.
func (k Keeper) v1ScheduleBatchPrune(ctx context.Context, key collections.Pair[types.AddrKey, uint64], height uint64) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	wait, overflow := checkedHeightAdd(params.Verification.CheatRollingWindowBlocks, params.Verification.BatchPublicationWindowBlocks)
	if overflow {
		return nil
	}
	due, overflow := checkedHeightAdd(height, wait)
	if overflow {
		return nil
	}
	return k.V1C2.BatchPruneDue.Set(ctx, collections.Join3(due, key.K1(), key.K2()))
}

// v1PruneBatches removes ended V1 batches whose time has come, with their
// subsidy and dispute rows. A batch that still has member rows, open tasks
// or a pending effect is looked at again a period later. At most limit
// batches per block.
func (k Keeper) v1PruneBatches(ctx context.Context, height uint64, limit int, params types.TaskParamsV1) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Triple[uint64, types.AddrKey, uint64]], error) {
		return k.V1C2.BatchPruneDue.Iterate(c, nil)
	}, func(key collections.Triple[uint64, types.AddrKey, uint64]) uint64 { return key.K1() },
		func(key collections.Triple[uint64, types.AddrKey, uint64]) collections.Triple[uint64, types.AddrKey, uint64] {
			return collections.Join3(key.K1(), types.AddrKey(v1CloneBytes(key.K2())), key.K3())
		}, height, limit)
	if err != nil {
		return err
	}
	for _, due := range keys {
		if err := k.V1C2.BatchPruneDue.Remove(ctx, due); err != nil {
			return err
		}
		key := collections.Join(due.K2(), due.K3())
		batch, err := k.WorkerBatch.Get(ctx, key)
		if err != nil && !errIsNotFound(err) {
			return err
		}
		if err == nil {
			members, err := k.WorkerBatchTaskIndex.Iterate(ctx, collections.NewSuperPrefixedTripleRange[types.AddrKey, uint64, types.Hash32Key](key.K1(), key.K2()))
			if err != nil {
				return err
			}
			hasMembers := members.Valid()
			if err := members.Close(); err != nil {
				return err
			}
			if !workerBatchEnded(batch.Status) || batch.OpenTaskCount != 0 || batch.PendingCheatHoldCount != 0 || hasMembers {
				later, overflow := checkedHeightAdd(height, max(params.Verification.BatchSettlementPeriodBlocks, 1))
				if overflow {
					continue
				}
				if err := k.V1C2.BatchPruneDue.Set(ctx, collections.Join3(later, key.K1(), key.K2())); err != nil {
					return err
				}
				continue
			}
			if batch.PublicationEndHeight != 0 {
				if err := k.V1C2.BatchPubDue.Remove(ctx, collections.Join3(batch.PublicationEndHeight, key.K1(), key.K2())); err != nil {
					return err
				}
			}
			if err := k.WorkerBatch.Remove(ctx, key); err != nil {
				return err
			}
			if err := k.WorkerOpenBatchIndex.Remove(ctx, key); err != nil {
				return err
			}
		}
		if err := k.V1C2.AuditSubsidy.Remove(ctx, key); err != nil {
			return err
		}
		if err := k.V1C2.DisputeCounts.Remove(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// ---- Hub penalty summaries (问题 2) --------------------------------------------

// v1SchedulePenaltySummaryPrune schedules the removal of the Hub summary of
// one V1 penalty step after cheat_rolling_window_blocks: by then the step's
// pending effect is gone and its ledger entry has left its window, so it can
// no longer be replayed.
func (k Keeper) v1SchedulePenaltySummaryPrune(ctx context.Context, sourceID []byte, height uint64, params types.TaskParamsV1) error {
	due, overflow := checkedHeightAdd(height, max(params.Verification.CheatRollingWindowBlocks, params.Verification.AnchorTimeoutRollingWindowBlocks))
	if overflow {
		return nil
	}
	return k.V1C2.PenaltyPruneDue.Set(ctx, collections.Join(due, types.Hash32Key(v1CloneBytes(sourceID))))
}

func (k Keeper) v1PrunePenaltySummaries(ctx context.Context, height uint64, limit int) error {
	hub, ok := k.v1C2Hub()
	if !ok {
		return nil
	}
	keys, err := v1DueTasks(ctx, k.V1C2.PenaltyPruneDue, height, uint32(limit))
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		if err := k.V1C2.PenaltyPruneDue.Remove(ctx, key); err != nil {
			return err
		}
		if err := hub.DeleteV1PenaltySummary(ctx, key.K2()); err != nil {
			sdkCtx.Logger().Error("V1 penalty summary could not be removed", "error", err.Error())
		}
	}
	return nil
}
