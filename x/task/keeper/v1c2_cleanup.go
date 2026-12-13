package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 code audit rounds 1-2: open audits, the unbonding gate of
// reviews and watches, the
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

// ---- after the switch is turned off (code audit round 2, 裁定 1) -------------

// v1C2Params returns the parameters of the C2 items kept per Worker or per
// batch (escalations, gray reviews and watches, gates, pending effects, batch
// prunes). While the V1 protocol is on it is the body in force. Turning the
// switch off does not end the items already open: they run to their end on
// the V1 fields the off body kept (an off body that would validate with the
// switch on), or, when the off body cleared them, on the recommended V1
// fields. The items bound to a task read the task's frozen parameters.
func (k Keeper) v1C2Params(ctx context.Context) (types.TaskParamsV1, error) {
	params, err := k.Params.Get(ctx)
	if err != nil || params.Verification.V1ProtocolEnabled {
		return params, err
	}
	on := params
	on.Verification.V1ProtocolEnabled = true
	if on.Validate() == nil {
		return params, nil
	}
	recommended := params.WithV1Recommended(max(params.Verification.MinDistinctVrfProposers, 1))
	recommended.Verification.V1ProtocolEnabled = false
	return recommended, nil
}

// ---- deadline retries (问题 6) ------------------------------------------------

const (
	v1DeadlineMaterial   = uint32(1)
	v1DeadlineLifeCap    = uint32(2)
	v1DeadlineEscalation = uint32(3)
	v1DeadlineGrayReview = uint32(4)
	v1DeadlineGrayWatch  = uint32(5)
	v1DeadlineGate       = uint32(6)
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
// Worker, no fault), and the C2 rows of the audit go with it. Its escalation
// order and its panel are settled as an UNVERIFIED_TIMEOUT conclusion would.
func (k Keeper) v1ForceCloseStuckAudit(ctx context.Context, taskKey types.TaskKey, height uint64) error {
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	// A concluded audit has had its conclusion hook (escalation and panel)
	// already; C1's close runs it again only for such an audit.
	unconcluded := meta.Conclusion == types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED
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
	if err := k.v1ForgetOpenAudit(ctx, meta.Worker, taskKey); err != nil {
		return err
	}
	// The escalation order it carried is settled like an UNVERIFIED_TIMEOUT
	// (slot returned, or resolved in DRAIN), and the panel releases the task
	// (code audit round 2, 新 2).
	if !unconcluded {
		return nil
	}
	if meta.TriggerKind == types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION && meta.EscalationId != 0 && meta.Worker != "" {
		workerKey, err := k.v1WorkerKey(meta.Worker)
		if err != nil {
			return err
		}
		escalation, active, err := k.v1Escalation(ctx, workerKey)
		if err != nil {
			return err
		}
		if active && escalation.EscalationId == meta.EscalationId {
			params, err := k.ParamsForTask(ctx, taskKey)
			if err != nil {
				return err
			}
			if err := k.v1EscalationUnverified(ctx, workerKey, escalation, params, height); err != nil {
				return err
			}
		}
	}
	return k.v1PanelOf().OnAuditClosed(ctx, meta)
}

// ---- ended batches and their rows (问题 2) ------------------------------------

// v1ScheduleBatchPrune schedules the removal of an ended V1 batch, its
// subsidy and its dispute counts, once no confirmed cheat can still reach it:
// cheat_rolling_window_blocks + batch_publication_window_blocks after it
// ended.
func (k Keeper) v1ScheduleBatchPrune(ctx context.Context, key collections.Pair[types.AddrKey, uint64], height uint64) error {
	params, err := k.v1C2Params(ctx)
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
			pending, err := k.v1PeriodHasPendingEffect(ctx, key.K1(), key.K2())
			if err != nil {
				return err
			}
			if !workerBatchEnded(batch.Status) || batch.OpenTaskCount != 0 || batch.PendingCheatHoldCount != 0 || hasMembers || pending {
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

// v1PeriodHasPendingEffect reports whether a pending effect of the Worker
// targets the period (a paid batch carries no hold count, but a held effect
// still needs it for the claw-back; code audit round 2, 新 1). It reads the
// Worker's pending effects, a short list.
func (k Keeper) v1PeriodHasPendingEffect(ctx context.Context, worker types.AddrKey, period uint64) (bool, error) {
	iter, err := k.V1C2.WorkerPendingIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, uint64](worker))
	if err != nil {
		return false, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return false, err
		}
		effect, err := k.V1C2.PendingEffect.Get(ctx, key.K2())
		if errIsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if effect.TriggerPeriod == period {
			return true, nil
		}
	}
	return false, nil
}
