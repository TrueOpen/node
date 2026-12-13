package keeper

import (
	"context"
	"fmt"
	"math"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: the Worker's position in a settlement period.
//
// Tasks are counted in the order their dispatch records reach the chain
// (dispatch_seq, from 1). The audit rate of a task depends on what was already
// on chain, among the tasks dispatched before it, when it is drawn: the number
// of receipts and their verified revenue. Both are prefix sums over
// dispatch_seq, kept in a binary indexed tree so that a receipt arriving out of
// dispatch order costs a logarithmic number of writes.

// v1TaskEnabled reports whether a task with these frozen parameters runs
// under the V1 protocol.
func v1TaskEnabled(params types.TaskParamsV1) bool {
	return params.SchemaVersion >= types.TaskParamsSchemaVersionV3 && params.Verification.V1ProtocolEnabled
}

func v1ActorPeriodKey(actor types.AddrKey, period uint64) collections.Pair[types.AddrKey, uint64] {
	return collections.Join(actor, period)
}

// v1ResolveFloorTier is the floor tier threshold of one model: its own
// override, or the default of the task's frozen parameters.
func (k Keeper) v1ResolveFloorTier(ctx context.Context, modelID []byte, params types.TaskParamsV1) (uint64, error) {
	fallback, err := shared.ParseAmount(types.V1Amount(params.Verification.DefaultFloorTierAmount))
	if err != nil {
		return 0, err
	}
	hub, ok := k.v1Hub()
	if !ok {
		return fallback, nil
	}
	config, found, err := hub.GetModelAuditConfig(ctx, modelID)
	if err != nil {
		return 0, err
	}
	if !found || !config.OverrideFloorTier {
		return fallback, nil
	}
	return shared.ParseAmount(config.FloorTierAmount)
}

// v1OnDispatchRecorded runs when a dispatch record is applied: it fixes the
// task's settlement period and dispatch sequence, raises the Worker's floor of
// the period and opens the audit record. It is a no-op for a task whose frozen
// parameters do not enable the V1 protocol.
func (k Keeper) v1OnDispatchRecorded(ctx context.Context, taskKey types.TaskKey, worker string, modelID []byte, height uint64, params types.TaskParamsV1) error {
	if !v1TaskEnabled(params) {
		return nil
	}
	hub, ok := k.v1Hub()
	if !ok {
		return errorsmod.Wrap(types.ErrInvariantBroken, "the Hub keeper does not support the V1 audit draw")
	}
	workerKey, err := k.sessionAddressToStore("worker_operator_address", worker)
	if err != nil {
		return err
	}
	member, err := k.WorkerBatchTask.Get(ctx, taskKey)
	if err != nil {
		// Every V1 task settles in its Worker's batch; the period is the batch's.
		return errorsmod.Wrap(types.ErrInvariantBroken, "V1 task has no Worker batch membership")
	}
	period := member.Period
	key := v1ActorPeriodKey(workerKey, period)
	last, err := k.V1.WorkerSeq.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	seq := last + 1
	if seq >= uint64(types.V1FenwickCapacity) {
		return rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_WINNER_NOT_ELIGIBLE,
			fmt.Errorf("Worker reached the dispatch capacity of one settlement period"))
	}
	if err := k.V1.WorkerSeq.Set(ctx, key, seq); err != nil {
		return err
	}

	floor, err := k.V1.WorkerFloor.Get(ctx, key)
	first := errIsNotFound(err)
	if err != nil && !first {
		return err
	}
	raised := floor
	tier, err := k.v1ResolveFloorTier(ctx, modelID, params)
	if err != nil {
		return err
	}
	raised = max(raised, tier)
	if first {
		// First record of the period: the floor starts at the highest tier among
		// every model the Worker declares, not only the one it was just given.
		models, err := hub.WorkerDeclaredInferenceModels(ctx, worker)
		if err != nil {
			return err
		}
		for _, declared := range models {
			tier, err := k.v1ResolveFloorTier(ctx, declared, params)
			if err != nil {
				return err
			}
			raised = max(raised, tier)
		}
	}
	if first || raised != floor {
		if err := k.V1.WorkerFloor.Set(ctx, key, raised); err != nil {
			return err
		}
	}
	if first {
		// The counters of the period are removed after its batch has ended;
		// the first look is one period after the period closes.
		length := params.Verification.BatchSettlementPeriodBlocks
		_, closeHeight, _, _, err := k.settlementPeriodAt(ctx, height, params)
		if err != nil {
			return err
		}
		if end, overflow := checkedHeightAdd(closeHeight, length); !overflow {
			if err := k.V1.PruneDue.Set(ctx, collections.Join3(end, types.AddrKey(workerKey), period)); err != nil {
				return err
			}
		}
	}

	if has, err := k.V1.AuditMeta.Has(ctx, taskKey); err != nil {
		return err
	} else if has {
		return errorsmod.Wrap(types.ErrInvariantBroken, "V1 audit record already exists for a new dispatch")
	}
	if err := k.v1EnsureClock(ctx, height); err != nil {
		return err
	}
	if err := k.V1.AuditMeta.Set(ctx, taskKey, types.TaskAuditMetaState{
		TaskId: append([]byte(nil), taskKey...), DispatchPeriod: period, DispatchSeq: seq, RecordHeight: height,
		ReceiptGrossAmount: shared.NewAmount(0), FenwickRevenue: shared.NewAmount(0), Worker: worker,
	}); err != nil {
		return err
	}
	// C2: the audit is open until its conclusion.
	if err := k.v1NoteOpenAudit(ctx, worker, taskKey); err != nil {
		return err
	}
	if err := k.v1NoteV1Dispatch(ctx, workerKey, height, params); err != nil {
		return err
	}
	// C2: a gray review of the Worker and model resumes, or turns into the
	// gray watch, when the Worker takes the model's orders again.
	return k.v1OnDispatchForGrayReview(ctx, params, workerKey, modelID, height)
}

// V1RaiseWorkerPeriodFloor raises the Worker's floor of the period that
// contains height to the tier of a model it has just declared. The Hub calls
// it when a Worker declares inference capability; the floor never falls, so a
// later withdrawal of the declaration changes nothing in the period.
func (k Keeper) V1RaiseWorkerPeriodFloor(ctx context.Context, worker string, modelID []byte, height uint64) error {
	if _, err := k.V1.OutageClock.Get(ctx); err != nil {
		if errIsNotFound(err) {
			return nil
		}
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if !v1TaskEnabled(params) {
		return nil
	}
	workerKey, err := k.sessionAddressToStore("worker_operator_address", worker)
	if err != nil {
		return err
	}
	period, ok, err := k.periodOf(ctx, height, params)
	if err != nil || !ok {
		return err
	}
	key := v1ActorPeriodKey(workerKey, period)
	floor, err := k.V1.WorkerFloor.Get(ctx, key)
	if err != nil {
		if errIsNotFound(err) {
			// No dispatch in the period yet: the first one scans every declared model.
			return nil
		}
		return err
	}
	tier, err := k.v1ResolveFloorTier(ctx, modelID, params)
	if err != nil {
		return err
	}
	if tier <= floor {
		return nil
	}
	return k.V1.WorkerFloor.Set(ctx, key, tier)
}

// v1FenwickAdd adds (count, revenue) at dispatch sequence seq: at most
// V1FenwickLevels reads and writes. The revenue saturates instead of wrapping.
func (k Keeper) v1FenwickAdd(ctx context.Context, worker types.AddrKey, period, seq uint64, count uint32, revenue uint64) error {
	if seq == 0 || seq >= uint64(types.V1FenwickCapacity) {
		return errorsmod.Wrap(types.ErrInvariantBroken, "dispatch sequence is outside the revenue tree")
	}
	if count == 0 && revenue == 0 {
		return nil
	}
	for index := uint32(seq); index < types.V1FenwickCapacity; index += index & (^index + 1) {
		key := collections.Join3(worker, period, index)
		node, err := k.V1.Fenwick.Get(ctx, key)
		if err != nil && !errIsNotFound(err) {
			return err
		}
		if node.ReceiptCount > math.MaxUint32-count {
			return errorsmod.Wrap(types.ErrInvariantBroken, "revenue tree receipt count overflows")
		}
		node.ReceiptCount += count
		if node.GrossRevenue > math.MaxUint64-revenue {
			node.GrossRevenue = math.MaxUint64
		} else {
			node.GrossRevenue += revenue
		}
		if err := k.V1.Fenwick.Set(ctx, key, node); err != nil {
			return err
		}
	}
	return nil
}

// v1FenwickPrefix sums the receipts and revenue of dispatch sequences 1..seq:
// at most V1FenwickLevels reads.
func (k Keeper) v1FenwickPrefix(ctx context.Context, worker types.AddrKey, period, seq uint64) (count uint64, revenue uint64, err error) {
	if seq >= uint64(types.V1FenwickCapacity) {
		return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "dispatch sequence is outside the revenue tree")
	}
	for index := uint32(seq); index > 0; index -= index & (^index + 1) {
		node, err := k.V1.Fenwick.Get(ctx, collections.Join3(worker, period, index))
		if err != nil {
			if errIsNotFound(err) {
				continue
			}
			return 0, 0, err
		}
		count += uint64(node.ReceiptCount)
		if revenue > math.MaxUint64-node.GrossRevenue {
			revenue = math.MaxUint64
		} else {
			revenue += node.GrossRevenue
		}
	}
	return count, revenue, nil
}

// v1PeriodCountersLive reports whether the Worker period's counters still
// exist: a pruned period takes no late revenue entry.
func (k Keeper) v1PeriodCountersLive(ctx context.Context, worker types.AddrKey, period uint64) (bool, error) {
	return k.V1.WorkerSeq.Has(ctx, v1ActorPeriodKey(worker, period))
}

// v1BuilderPruneMarker prefixes the actor of a prune row that stands for a
// Task Builder's forced-audit counter instead of a Worker period. No account
// address of this chain is 21 or 33 bytes long, so the two cannot collide.
const v1BuilderPruneMarker = byte(0xff)

func v1BuilderPruneActor(builder types.AddrKey) types.AddrKey {
	return append(types.AddrKey{v1BuilderPruneMarker}, builder...)
}

func v1IsBuilderPruneActor(actor types.AddrKey) bool {
	return (len(actor) == 21 || len(actor) == 33) && actor[0] == v1BuilderPruneMarker
}

// v1PruneWorkerPeriods removes due period counters: at most limit tree nodes
// (and rows) per block. A Worker period is removed only once its batch has
// ended, so no task of the period is still waiting for its draw; until then
// the row is pushed back. The tree goes first; the period's counters go in the
// block the last node does.
func (k Keeper) v1PruneWorkerPeriods(ctx context.Context, height uint64, limit uint32, periodBlocks uint64) error {
	budget := limit
	for budget > 0 {
		iter, err := k.V1.PruneDue.Iterate(ctx, collections.NewPrefixUntilTripleRange[uint64, types.AddrKey, uint64](height))
		if err != nil {
			return err
		}
		if !iter.Valid() {
			return iter.Close()
		}
		due, err := iter.Key()
		closeErr := iter.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		budget--
		actor, period := append(types.AddrKey(nil), due.K2()...), due.K3()
		if v1IsBuilderPruneActor(actor) {
			if err := k.V1.BuilderOpsCnt.Remove(ctx, v1ActorPeriodKey(actor[1:], period)); err != nil {
				return err
			}
			if err := k.V1.PruneDue.Remove(ctx, due); err != nil {
				return err
			}
			continue
		}
		batch, err := k.WorkerBatch.Get(ctx, collections.Join(actor, period))
		if err != nil && !errIsNotFound(err) {
			return err
		}
		if err == nil && !workerBatchEnded(batch.Status) {
			next, overflow := checkedHeightAdd(height, periodBlocks/8+1)
			if overflow {
				return nil
			}
			if err := k.V1.PruneDue.Remove(ctx, due); err != nil {
				return err
			}
			if err := k.V1.PruneDue.Set(ctx, collections.Join3(next, actor, period)); err != nil {
				return err
			}
			continue
		}
		emptied, used, err := k.v1DeleteFenwickNodes(ctx, actor, period, budget)
		if err != nil {
			return err
		}
		budget -= min(budget, used)
		if !emptied {
			return nil
		}
		key := v1ActorPeriodKey(actor, period)
		for _, remove := range []func() error{
			func() error { return k.V1.WorkerSeq.Remove(ctx, key) },
			func() error { return k.V1.WorkerFloor.Remove(ctx, key) },
			func() error { return k.V1.WorkerSlowCnt.Remove(ctx, key) },
			func() error { return k.V1.PruneDue.Remove(ctx, due) },
		} {
			if err := remove(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (k Keeper) v1DeleteFenwickNodes(ctx context.Context, worker types.AddrKey, period uint64, limit uint32) (emptied bool, used uint32, err error) {
	iter, err := k.V1.Fenwick.Iterate(ctx, collections.NewSuperPrefixedTripleRange[types.AddrKey, uint64, uint32](worker, period))
	if err != nil {
		return false, 0, err
	}
	keys := make([]collections.Triple[types.AddrKey, uint64, uint32], 0, limit)
	for ; iter.Valid() && uint32(len(keys)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return false, 0, err
		}
		keys = append(keys, key)
	}
	emptied = !iter.Valid()
	if err := iter.Close(); err != nil {
		return false, 0, err
	}
	for _, key := range keys {
		if err := k.V1.Fenwick.Remove(ctx, key); err != nil {
			return false, 0, err
		}
	}
	return emptied, uint32(len(keys)), nil
}
