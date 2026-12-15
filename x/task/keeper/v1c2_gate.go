package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 code audit round 2 (裁定 2): the unbonding gate of gray
// reviews and gray watches.
//
// A review (gate released or not) and a watch keep the Worker's bond in only
// until gate_until = its last V1 dispatch record height + probe_root_ttl_blocks
// + max_audit_lifecycle_blocks, and (C5) at least until the draw height of its
// last sampled task + max_audit_lifecycle_blocks + probe_root_ttl_blocks. After
// that no probe of the Worker can be revealed: the reveal needs the gate, and
// C5 keeps every probe root until no gate that needs it can still be open. At that height the
// chain judges what the Worker holds (a review over its probe trigger, a
// watch batch over its watch trigger, each records one sporadic hit) and the
// gate stops holding the bond. A probe reveal needs the gate of the Worker
// still to be judged, so nothing can change the judged counts afterwards.

// v1NoteV1Dispatch moves the Worker's gate to cover a new V1 dispatch.
func (k Keeper) v1NoteV1Dispatch(ctx context.Context, workerKey types.AddrKey, height uint64, params types.TaskParamsV1) error {
	until, overflow := checkedHeightAdd(height, params.Verification.ProbeRootTtlBlocks)
	if !overflow {
		until, overflow = checkedHeightAdd(until, params.Verification.MaxAuditLifecycleBlocks)
	}
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "gate height overflows")
	}
	return k.v1PushGate(ctx, workerKey, until)
}

// v1PushGate moves the Worker's gate to until when that is later (C5: also
// from the draw of a sampled task, C2 代码审计第三轮保留事项「新 2」).
func (k Keeper) v1PushGate(ctx context.Context, workerKey types.AddrKey, until uint64) error {
	current, err := k.V1C2.Gate.Get(ctx, workerKey)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	if err == nil {
		if current >= until {
			return nil
		}
		if err := k.V1C2.GateDue.Remove(ctx, collections.Join(current, workerKey)); err != nil {
			return err
		}
	}
	if err := k.V1C2.Gate.Set(ctx, workerKey, until); err != nil {
		return err
	}
	return k.V1C2.GateDue.Set(ctx, collections.Join(until, workerKey))
}

// v1GateHolds reports whether the Worker's gate is still to be judged. The
// gate row lives from the first V1 dispatch to the judgment (a later dispatch
// moves it on), so a gate that fell due but waits in the per-block budget
// still holds: no withdrawal slips in between the due height and the judgment.
func (k Keeper) v1GateHolds(ctx context.Context, workerKey types.AddrKey) (bool, error) {
	return k.V1C2.Gate.Has(ctx, workerKey)
}

// v1JudgeAtGate is the judgment at the gate: every review over its probe
// trigger completes with its hit (and turns into a watch), every watch batch
// over its watch trigger records its hit. Rows are read first (at most
// MaxDeclaredModelsScanV1 per kind), then changed.
func (k Keeper) v1JudgeAtGate(ctx context.Context, workerKey types.AddrKey, height uint64) error {
	params, err := k.v1C2Params(ctx)
	if err != nil {
		return err
	}
	var reviews []types.MinerGrayReviewState
	if err := k.V1C2.GrayReview.Walk(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](workerKey),
		func(_ collections.Pair[types.AddrKey, types.Hash32Key], review types.MinerGrayReviewState) (bool, error) {
			reviews = append(reviews, review)
			return len(reviews) >= v1GateScanLimit, nil
		}); err != nil {
		return err
	}
	for _, review := range reviews {
		rates, err := k.v1ModelGrayRates(ctx, params, review.ModelId)
		if err != nil {
			return err
		}
		if review.BadProbes > rates.ProbeTriggerCount {
			if err := k.v1CompleteGrayReview(ctx, params, workerKey, review, height); err != nil {
				return err
			}
		}
	}
	var watches []types.MinerGrayWatchState
	if err := k.V1C2.GrayWatch.Walk(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](workerKey),
		func(_ collections.Pair[types.AddrKey, types.Hash32Key], watch types.MinerGrayWatchState) (bool, error) {
			watches = append(watches, watch)
			return len(watches) >= v1GateScanLimit, nil
		}); err != nil {
		return err
	}
	for _, watch := range watches {
		rates, err := k.v1ModelGrayRates(ctx, params, watch.ModelId)
		if err != nil {
			return err
		}
		if watch.WatchBadCount <= rates.WatchTriggerCount {
			continue
		}
		// The batch is closed as declared with nothing more: over the line it
		// books its hit and restarts the watch, as a declaration would.
		if err := k.v1CompleteWatchBatch(ctx, params, workerKey, watch, 0, 0, height); err != nil {
			return err
		}
	}
	return nil
}

const v1GateScanLimit = 1024

// v1ProcessGates judges the gates that fell due. A failing gate is retried
// with the C1 quarantine backoff (the judgment is not skipped).
func (k Keeper) v1ProcessGates(ctx context.Context, height uint64, limit int) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, types.AddrKey]], error) {
		return k.V1C2.GateDue.Iterate(c, nil)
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
		err := k.V1C2.GateDue.Remove(cache, key)
		if err == nil {
			var until uint64
			until, err = k.V1C2.Gate.Get(cache, key.K2())
			if err == nil && until <= key.K1() {
				// Not moved by a later dispatch: judge, then the gate is gone.
				err = k.v1JudgeAtGate(cache, key.K2(), height)
				if err == nil {
					err = k.V1C2.Gate.Remove(cache, key.K2())
				}
			} else if errIsNotFound(err) {
				err = nil
			}
		}
		if err == nil {
			err = k.v1ClearDeadlineRetry(cache, v1DeadlineGate, key.K2())
		}
		if err != nil {
			sdkCtx.Logger().Error("V1 gate judgment failed", "due", key.K1(), "error", err.Error())
			retryCtx, writeRetry := sdkCtx.CacheContext()
			r := sdk.WrapSDKContext(retryCtx)
			at, _, rerr := k.v1DeferDeadline(r, v1DeadlineGate, key.K2(), height)
			if rerr == nil {
				rerr = k.V1C2.GateDue.Remove(r, key)
			}
			if rerr == nil {
				rerr = k.V1C2.GateDue.Set(r, collections.Join(at, key.K2()))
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
