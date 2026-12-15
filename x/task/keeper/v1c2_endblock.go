package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

// v1C2EndBlock is the C2 part of the V1 EndBlock. It runs only on a chain whose
// V1 outage clock exists (v1EndBlock returns before it otherwise). Per block it
// handles at most:
//
//	batch publication ends     V1C2DueItemsPerBlock
//	material window deadlines  V1C2DueItemsPerBlock
//	audit life caps            V1C2DueItemsPerBlock
//	escalation deadlines       V1C2DueItemsPerBlock
//	gray review deadlines      V1C2DueItemsPerBlock
//	gray watch ends            V1C2DueItemsPerBlock
//	review/watch gates judged  V1C2DueItemsPerBlock (each <= 1024 rows per kind)
//	pending effects executed   V1MaxPendingEffectsPerBlock
//	V1 stops ended             V1C2DueItemsPerBlock
//	probe roots and salts      max_probe_root_prune_per_block
//	recent late windows        V1C2DueItemsPerBlock
//	fault ledgers pruned       max_v1_fault_ledger_prune_per_block
//
//	ended V1 batches pruned     max_worker_batch_prune_per_block
//	Hub penalty summaries      max_worker_batch_prune_per_block
//
// Every item runs in a cache of its own: a failing item is deferred with the
// C1 quarantine backoff and never blocks the items behind it or the block.
func (k Keeper) v1C2EndBlock(ctx context.Context, height uint64, params types.TaskParamsV1) {
	if !params.Verification.V1ProtocolEnabled {
		// Switched off: the open items run to their end (v1C2Params).
		off, err := k.v1C2Params(ctx)
		if err != nil {
			sdk.UnwrapSDKContext(ctx).Logger().Error("V1 C2 parameters unavailable", "error", err.Error())
			return
		}
		params = off
	}
	limit := types.V1C2DueItemsPerBlock
	k.v1Step(ctx, "c2_batch_publication", func(c context.Context) error { return k.v1ProcessBatchPublications(c, height, limit) })
	k.v1Step(ctx, "c2_material_windows", func(c context.Context) error {
		return k.v1RunTaskDue(c, v1DeadlineMaterial, k.V1C2.MaterialDue, height, limit, k.v1MaterialWindowDue, k.v1RescheduleMaterialWindow)
	})
	k.v1Step(ctx, "c2_lifecycle_cap", func(c context.Context) error {
		return k.v1RunTaskDue(c, v1DeadlineLifeCap, k.V1C2.LifecycleCapDue, height, limit,
			func(cc context.Context, key types.DeadlineIndexKey, _ uint64) error {
				return k.v1LifecycleCapDue(cc, key)
			},
			k.v1RescheduleLifeCap)
	})
	k.v1Step(ctx, "c2_escalation", func(c context.Context) error { return k.v1RunEscalationDue(c, height, limit) })
	k.v1Step(ctx, "c2_gray_review", func(c context.Context) error {
		return k.v1RunModelDue(c, v1DeadlineGrayReview, k.V1C2.GrayReviewDue, height, limit,
			func(cc context.Context, worker types.AddrKey, model []byte, due uint64) error {
				return k.v1GrayReviewDeadline(cc, worker, model, due, height)
			})
	})
	k.v1Step(ctx, "c2_gray_watch", func(c context.Context) error {
		return k.v1RunModelDue(c, v1DeadlineGrayWatch, k.V1C2.GrayWatchDue, height, limit,
			func(cc context.Context, worker types.AddrKey, model []byte, due uint64) error {
				return k.v1GrayWatchDeadline(cc, worker, model, due)
			})
	})
	k.v1Step(ctx, "c2_gates", func(c context.Context) error { return k.v1ProcessGates(c, height, limit) })
	k.v1Step(ctx, "c2_pending_effects", func(c context.Context) error {
		return k.v1ProcessPendingEffects(c, height, types.V1MaxPendingEffectsPerBlock)
	})
	k.v1Step(ctx, "c2_jail_ends", func(c context.Context) error { return k.v1ProcessJailEnds(c, height, limit) })
	probePrune := int(params.Cleanup.MaxProbeRootPrunePerBlock)
	if probePrune == 0 {
		probePrune = int(types.RecommendedMaxProbeRootPrunePerBlock)
	}
	k.v1Step(ctx, "c2_probe_roots", func(c context.Context) error { return k.v1PruneProbeRoots(c, height, probePrune) })
	k.v1Step(ctx, "c5_probe_root_holds", func(c context.Context) error { return k.v1PruneProbeRootHolds(c, height, probePrune) })
	k.v1Step(ctx, "c2_recent_late", func(c context.Context) error { return k.v1PruneRecentLate(c, height, limit) })
	ledgerPrune := int(params.Cleanup.MaxV1FaultLedgerPrunePerBlock)
	if ledgerPrune == 0 {
		ledgerPrune = int(types.RecommendedMaxV1FaultLedgerPrunePerBlock)
	}
	k.v1Step(ctx, "c2_fault_ledgers", func(c context.Context) error { return k.v1PruneFaultLedgers(c, height, ledgerPrune, params) })
	batchPrune := int(params.Cleanup.MaxWorkerBatchPrunePerBlock)
	if batchPrune == 0 {
		batchPrune = int(types.RecommendedMaxWorkerBatchPrunePerBlock)
	}
	k.v1Step(ctx, "c2_batch_prune", func(c context.Context) error { return k.v1PruneBatches(c, height, batchPrune, params) })
	k.v1Step(ctx, "c2_penalty_summaries", func(c context.Context) error { return k.v1PrunePenaltySummaries(c, height, batchPrune) })
}

// v1RunTaskDue runs fn on each due (height, task) item in its own cache. A
// failing item is deferred with the C1 quarantine backoff by reschedule; its
// failure count is kept per item and cleared when it goes through.
func (k Keeper) v1RunTaskDue(ctx context.Context, kind uint32, set collections.KeySet[types.DeadlineIndexKey], height uint64, limit int,
	fn func(context.Context, types.DeadlineIndexKey, uint64) error,
	reschedule func(context.Context, types.DeadlineIndexKey, uint64, uint32) error,
) error {
	keys, err := v1DueTasks(ctx, set, height, uint32(limit))
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		err := fn(cache, key, height)
		if err == nil {
			err = k.v1ClearDeadlineRetry(cache, kind, key.K2())
		}
		if err != nil {
			sdkCtx.Logger().Error("V1 C2 deadline item failed", "kind", kind, "task_id", key.K2(), "due", key.K1(), "error", err.Error())
			retryCtx, writeRetry := sdkCtx.CacheContext()
			retry := sdk.WrapSDKContext(retryCtx)
			at, failures, rerr := k.v1DeferDeadline(retry, kind, key.K2(), height)
			if rerr == nil {
				rerr = set.Remove(retry, key)
			}
			if rerr == nil {
				rerr = reschedule(retry, key, at, failures)
			}
			if rerr == nil {
				writeRetry()
			}
			continue
		}
		write()
	}
	return nil
}

// v1RescheduleMaterialWindow moves a failing material window to its retry
// height, the record's due height with it (code audit round 1, 问题 6).
func (k Keeper) v1RescheduleMaterialWindow(ctx context.Context, key types.DeadlineIndexKey, at uint64, _ uint32) error {
	taskKey := types.NewTaskKey(key.K2())
	lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if lock.DueHeight != key.K1() {
		return nil
	}
	if lock.Phase == types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD {
		lock.ReuploadDeadlineHeight = at
	}
	lock.DueHeight = at
	return k.v1SetMaterial(ctx, taskKey, lock, 0)
}

// v1RescheduleLifeCap retries a failing life cap; after
// V1QueueFailureQuarantineThreshold failures the audit is force-closed the
// way C1 closes a quarantined task (full refund, no fault).
func (k Keeper) v1RescheduleLifeCap(ctx context.Context, key types.DeadlineIndexKey, at uint64, failures uint32) error {
	taskKey := types.NewTaskKey(key.K2())
	if failures >= types.V1QueueFailureQuarantineThreshold {
		height, err := currentBlockHeight(ctx)
		if err != nil {
			return err
		}
		sdkCtx := sdk.UnwrapSDKContext(ctx)
		closeCtx, writeClose := sdkCtx.CacheContext()
		if err := k.v1ForceCloseStuckAudit(sdk.WrapSDKContext(closeCtx), taskKey, height); err == nil {
			writeClose()
			return k.v1ClearDeadlineRetry(ctx, v1DeadlineLifeCap, taskKey)
		}
	}
	return k.V1C2.LifecycleCapDue.Set(ctx, types.NewDeadlineIndexKey(at, taskKey))
}

func (k Keeper) v1RunEscalationDue(ctx context.Context, height uint64, limit int) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, types.AddrKey]], error) {
		return k.V1C2.EscalationDue.Iterate(c, nil)
	}, func(key collections.Pair[uint64, types.AddrKey]) uint64 { return key.K1() },
		func(key collections.Pair[uint64, types.AddrKey]) collections.Pair[uint64, types.AddrKey] {
			return collections.Join(key.K1(), types.AddrKey(v1CloneBytes(key.K2())))
		}, height, limit)
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		err := k.V1C2.EscalationDue.Remove(cache, key)
		if err == nil {
			err = k.v1EscalationDeadline(cache, key.K2(), key.K1(), height)
		}
		if err == nil {
			err = k.v1ClearDeadlineRetry(cache, v1DeadlineEscalation, key.K2())
		}
		if err != nil {
			sdkCtx.Logger().Error("V1 escalation deadline failed", "due", key.K1(), "error", err.Error())
			retryCtx, writeRetry := sdkCtx.CacheContext()
			r := sdk.WrapSDKContext(retryCtx)
			at, _, rerr := k.v1DeferDeadline(r, v1DeadlineEscalation, key.K2(), height)
			if rerr == nil {
				rerr = k.V1C2.EscalationDue.Remove(r, key)
			}
			if rerr == nil {
				if escalation, gerr := k.V1C2.Escalation.Get(r, key.K2()); gerr == nil && escalation.PhaseDeadlineHeight == key.K1() {
					escalation.PhaseDeadlineHeight = at
					rerr = k.v1SetEscalation(r, key.K2(), escalation)
				}
			}
			if rerr == nil {
				writeRetry()
			}
			continue
		}
		write()
	}
	return nil
}

func (k Keeper) v1RunModelDue(ctx context.Context, kind uint32, set collections.KeySet[collections.Triple[uint64, types.AddrKey, types.Hash32Key]], height uint64, limit int,
	fn func(context.Context, types.AddrKey, []byte, uint64) error,
) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Triple[uint64, types.AddrKey, types.Hash32Key]], error) {
		return set.Iterate(c, nil)
	}, func(key collections.Triple[uint64, types.AddrKey, types.Hash32Key]) uint64 { return key.K1() },
		func(key collections.Triple[uint64, types.AddrKey, types.Hash32Key]) collections.Triple[uint64, types.AddrKey, types.Hash32Key] {
			return collections.Join3(key.K1(), types.AddrKey(v1CloneBytes(key.K2())), types.Hash32Key(v1CloneBytes(key.K3())))
		}, height, limit)
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range keys {
		itemKey := append(v1CloneBytes(key.K2()), key.K3()...)
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		err := fn(cache, key.K2(), key.K3(), key.K1())
		if err == nil {
			// A deadline the handler did not consume (a stale entry) is removed.
			err = set.Remove(cache, key)
		}
		if err == nil {
			err = k.v1ClearDeadlineRetry(cache, kind, itemKey)
		}
		if err != nil {
			sdkCtx.Logger().Error("V1 gray deadline failed", "kind", kind, "due", key.K1(), "error", err.Error())
			retryCtx, writeRetry := sdkCtx.CacheContext()
			r := sdk.WrapSDKContext(retryCtx)
			at, _, rerr := k.v1DeferDeadline(r, kind, itemKey, height)
			if rerr == nil {
				rerr = set.Remove(r, key)
			}
			if rerr == nil {
				rerr = k.v1RescheduleGrayDeadline(r, kind, key.K2(), key.K3(), key.K1(), at)
			}
			if rerr == nil {
				writeRetry()
			}
			continue
		}
		write()
	}
	return nil
}

// v1RescheduleGrayDeadline moves a failing review or watch deadline, the
// row's own deadline with it.
func (k Keeper) v1RescheduleGrayDeadline(ctx context.Context, kind uint32, worker types.AddrKey, model []byte, due, at uint64) error {
	key := v1ModelPair(worker, model)
	if kind == v1DeadlineGrayReview {
		review, err := k.V1C2.GrayReview.Get(ctx, key)
		if errIsNotFound(err) {
			return nil
		}
		if err != nil || review.DeadlineHeight != due {
			return err
		}
		review.DeadlineHeight = at
		if err := k.V1C2.GrayReview.Set(ctx, key, review); err != nil {
			return err
		}
		return k.V1C2.GrayReviewDue.Set(ctx, collections.Join3(at, worker, types.Hash32Key(model)))
	}
	watch, err := k.V1C2.GrayWatch.Get(ctx, key)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil || watch.WatchUntilHeight != due {
		return err
	}
	watch.WatchUntilHeight = at
	if err := k.V1C2.GrayWatch.Set(ctx, key, watch); err != nil {
		return err
	}
	return k.V1C2.GrayWatchDue.Set(ctx, collections.Join3(at, worker, types.Hash32Key(model)))
}

// v1WorkerHasOpenObligations is the C2 part of WorkerHasOpenObligations.
func (k Keeper) v1WorkerHasOpenObligations(ctx context.Context, worker types.AddrKey) (bool, error) {
	for _, iterate := range []func() (bool, error){
		func() (bool, error) {
			iter, err := k.V1C2.WorkerPendingIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, uint64](worker))
			if err != nil {
				return false, err
			}
			defer iter.Close()
			return iter.Valid(), nil
		},
		func() (bool, error) {
			// Every V1 audit not concluded yet: a conviction may still come.
			iter, err := k.V1C2.OpenAudit.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](worker))
			if err != nil {
				return false, err
			}
			defer iter.Close()
			return iter.Valid(), nil
		},
		func() (bool, error) {
			iter, err := k.V1C2.WorkerLateIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](worker))
			if err != nil {
				return false, err
			}
			defer iter.Close()
			return iter.Valid(), nil
		},
		func() (bool, error) {
			_, active, err := k.v1Escalation(ctx, worker)
			return active, err
		},
		func() (bool, error) {
			// A gray review (gate released or not) or a gray watch holds the
			// bond until the gate: the Worker's last V1 dispatch + probe root
			// validity + audit life cap (code audit round 2, 裁定 2).
			holds, err := k.v1GateHolds(ctx, worker)
			if err != nil || !holds {
				return false, err
			}
			for _, rows := range []func() (bool, error){
				func() (bool, error) {
					iter, err := k.V1C2.GrayReview.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](worker))
					if err != nil {
						return false, err
					}
					defer iter.Close()
					return iter.Valid(), nil
				},
				func() (bool, error) {
					iter, err := k.V1C2.GrayWatch.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](worker))
					if err != nil {
						return false, err
					}
					defer iter.Close()
					return iter.Valid(), nil
				},
			} {
				if has, err := rows(); err != nil || has {
					return has, err
				}
			}
			return false, nil
		},
	} {
		open, err := iterate()
		if err != nil || open {
			return open, err
		}
	}
	return false, nil
}

// v1ScheduleFaultLedgerPrune schedules a look at the Worker's fault ledgers
// once an entry written now leaves its window.
func (k Keeper) v1ScheduleFaultLedgerPrune(ctx context.Context, worker types.AddrKey, height, window uint64) error {
	if window == 0 {
		return nil
	}
	due, overflow := checkedHeightAdd(height, window)
	if overflow {
		return nil
	}
	return k.V1C2.FaultLedgerPruneDue.Set(ctx, collections.Join(due, worker))
}

// v1PruneFaultLedgers drops the entries of a Worker's sporadic hits, cheat
// history and late ledger that left their windows, and the rows left empty.
// The rows outlive the Worker's bond exit until then (N-24).
func (k Keeper) v1PruneFaultLedgers(ctx context.Context, height uint64, limit int, params types.TaskParamsV1) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, types.AddrKey]], error) {
		return k.V1C2.FaultLedgerPruneDue.Iterate(c, nil)
	}, func(key collections.Pair[uint64, types.AddrKey]) uint64 { return key.K1() },
		func(key collections.Pair[uint64, types.AddrKey]) collections.Pair[uint64, types.AddrKey] {
			return collections.Join(key.K1(), types.AddrKey(v1CloneBytes(key.K2())))
		}, height, limit)
	if err != nil {
		return err
	}
	v := params.Verification
	inWindow := func(at, window uint64) bool { return window == 0 || height-min(height, at) < window }
	for _, key := range keys {
		if err := k.V1C2.FaultLedgerPruneDue.Remove(ctx, key); err != nil {
			return err
		}
		worker := key.K2()
		if hits, err := k.V1C2.SporadicHits.Get(ctx, worker); err == nil {
			kept := hits.Hits[:0:0]
			for _, hit := range hits.Hits {
				if inWindow(hit.Height, v.CheatRollingWindowBlocks) {
					kept = append(kept, hit)
				}
			}
			if len(kept) == 0 {
				err = k.V1C2.SporadicHits.Remove(ctx, worker)
			} else {
				hits.Hits = kept
				err = k.V1C2.SporadicHits.Set(ctx, worker, hits)
			}
			if err != nil {
				return err
			}
		}
		if history, err := k.V1C2.CheatHistory.Get(ctx, worker); err == nil {
			kept := history.Entries[:0:0]
			for _, entry := range history.Entries {
				if inWindow(entry.Height, v.CheatRollingWindowBlocks) {
					kept = append(kept, entry)
				}
			}
			if len(kept) == 0 {
				err = k.V1C2.CheatHistory.Remove(ctx, worker)
			} else {
				history.Entries = kept
				err = k.V1C2.CheatHistory.Set(ctx, worker, history)
			}
			if err != nil {
				return err
			}
		}
		// C5: the probe refusal ledger shares the fault ledger schedule.
		if err := k.v1PruneProbeRefusals(ctx, worker, height, params); err != nil {
			return err
		}
		if ledger, err := k.V1C2.LateLedger.Get(ctx, worker); err == nil {
			late := ledger.LatePeriods[:0:0]
			for _, entry := range ledger.LatePeriods {
				if inWindow(entry.Height, v.AnchorTimeoutRollingWindowBlocks) {
					late = append(late, entry)
				}
			}
			unsubmitted := ledger.Unsubmitted[:0:0]
			for _, entry := range ledger.Unsubmitted {
				if inWindow(entry.Height, v.LateUnsubmittedWindowBlocks) {
					unsubmitted = append(unsubmitted, entry)
				}
			}
			if len(late) == 0 && len(unsubmitted) == 0 {
				err = k.V1C2.LateLedger.Remove(ctx, worker)
			} else {
				ledger.LatePeriods, ledger.Unsubmitted = late, unsubmitted
				err = k.V1C2.LateLedger.Set(ctx, worker, ledger)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}
