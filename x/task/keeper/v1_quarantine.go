package keeper

import (
	"bytes"
	"context"
	"encoding/hex"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: quarantine of queue items that keep failing.
//
// The V1 block queues process each item in a cache of its own, so an item
// whose turn fails writes nothing and is tried again in the next block. An
// item that fails deterministically would be tried forever and keep its place
// at the head of the queue; enough of them would use up the whole per-block
// allowance. So each failure is counted on the item, and at
// V1QueueFailureQuarantineThreshold failures the item is taken out of its
// queue, kept in quarantine and announced by an event.
//
// A quarantined item is sent back to its queue automatically when its wait
// is over: V1QuarantineBackoffBaseBlocks for its first quarantine, twice as
// long for each further one, at most V1QuarantineBackoffMaxBlocks. Governance
// can send it back earlier with MsgRetryV1Quarantined. Its funds stay where
// they are while it waits.
//
// A draw, slow receipt or billing hold task that is still in quarantine
// V1QuarantineLifecycleBlocks after its first quarantine is closed: the user
// is refunded in full through the settlement an expired billing hold uses,
// the Worker is paid nothing for the task and is not faulted, and the task no
// longer holds up its Worker batch. It is never paid as unverified: a Worker
// that could make its own task's draw fail would otherwise be paid without an
// audit. An arrears row is only ever retried; what it is owed stays owed.
//
// The per-block bounds do not change: a failure costs the one turn it used,
// one counter write, and at most one move to quarantine; the quarantine step
// handles at most V1QuarantineItemsPerBlock (64) due items per block.

// v1ResetQueueProgress clears what a task's turns in its current queue left
// on its record, once the task has left that queue.
func v1ResetQueueProgress(meta *types.TaskAuditMetaState) {
	meta.QueueFailures, meta.QuarantineCount = 0, 0
	meta.FirstQuarantinedHeight, meta.QuarantineRetryHeight = 0, 0
	meta.QuarantinedQueue = types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED
}

// v1TaskQuarantineRetryHeight is the height a task quarantined at height is
// next looked at: its backoff, but no later than the end of its lifecycle,
// and always a later block.
func v1TaskQuarantineRetryHeight(meta types.TaskAuditMetaState, height, lifecycle uint64) uint64 {
	retry, overflow := checkedHeightAdd(height, types.V1QuarantineBackoff(meta.QuarantineCount))
	if overflow {
		retry = ^uint64(0)
	}
	if end, overflow := checkedHeightAdd(meta.FirstQuarantinedHeight, lifecycle); !overflow {
		retry = min(retry, end)
	}
	if retry <= height {
		retry = height + 1
	}
	return retry
}

func v1QuarantineKey(retryHeight uint64, queue types.V1QueueKindV1, taskKey types.TaskKey) collections.Triple[uint64, uint32, types.TaskKey] {
	return collections.Join3(retryHeight, uint32(queue), taskKey)
}

// v1NoteTaskQueueFailure counts a failed turn of a task in the draw, billing
// hold or slow receipt queue and, at the threshold, moves the task to
// quarantine. key is the task's row in that queue.
func (k Keeper) v1NoteTaskQueueFailure(ctx context.Context, queue types.V1QueueKindV1, key types.DeadlineIndexKey, height uint64) error {
	taskKey := key.K2()
	set, ok := k.v1TaskQueue(queue)
	if !ok {
		return errorsmod.Wrap(types.ErrInvariantBroken, "unknown V1 task queue")
	}
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		if errIsNotFound(err) {
			// A queue row without its audit record can never succeed.
			return set.Remove(ctx, key)
		}
		return err
	}
	if meta.QueueFailures < ^uint32(0) {
		meta.QueueFailures++
	}
	if meta.QueueFailures < types.V1QueueFailureQuarantineThreshold {
		return k.V1.AuditMeta.Set(ctx, taskKey, meta)
	}
	meta.QuarantinedQueue = queue
	if meta.QuarantineCount < ^uint32(0) {
		meta.QuarantineCount++
	}
	if meta.FirstQuarantinedHeight == 0 {
		meta.FirstQuarantinedHeight = height
	}
	meta.QuarantineRetryHeight = v1TaskQuarantineRetryHeight(meta, height, k.v1QuarantineLifecycle(ctx, taskKey))
	if err := set.Remove(ctx, key); err != nil {
		return err
	}
	if err := k.V1.Quarantine.Set(ctx, v1QuarantineKey(meta.QuarantineRetryHeight, queue, taskKey)); err != nil {
		return err
	}
	if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1QueueItemQuarantined{
		Queue: queue, TaskId: append([]byte(nil), taskKey...), Failures: meta.QueueFailures, Height: height,
		RetryHeight: meta.QuarantineRetryHeight, QuarantineCount: meta.QuarantineCount,
	})
}

// v1LeaveTaskQueue is called when a task leaves the queue named by queue
// other than by its own turn there: a late Task Builder check settles a held
// settlement or ends the slow receipt window. The failure and quarantine
// counts start afresh for the next queue, and a quarantine from this queue is
// lifted, since there is nothing left in it to retry. The caller writes meta.
func (k Keeper) v1LeaveTaskQueue(ctx context.Context, taskKey types.TaskKey, meta *types.TaskAuditMetaState, queue types.V1QueueKindV1) error {
	if meta.QuarantinedQueue == queue {
		if err := k.V1.Quarantine.Remove(ctx, v1QuarantineKey(meta.QuarantineRetryHeight, queue, taskKey)); err != nil {
			return err
		}
	}
	v1ResetQueueProgress(meta)
	return nil
}

func (k Keeper) v1TaskQueue(queue types.V1QueueKindV1) (collections.KeySet[types.DeadlineIndexKey], bool) {
	switch queue {
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW:
		return k.V1.PendingDraw, true
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD:
		return k.V1.BillingHoldDue, true
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT:
		return k.V1.SlowReceiptDue, true
	default:
		return collections.KeySet[types.DeadlineIndexKey]{}, false
	}
}

// v1TaskQueueHeight is the height a task is filed under in its queue.
func v1TaskQueueHeight(queue types.V1QueueKindV1, meta types.TaskAuditMetaState) uint64 {
	switch queue {
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW:
		return meta.AnchorHeight
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD:
		return meta.HoldExpireHeight
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT:
		return meta.SlowDueHeight
	default:
		return 0
	}
}

// v1RequeueQuarantinedTask sends a quarantined task back to its queue with
// its failure count cleared. Its quarantine count and first quarantine height
// stay: a further quarantine waits longer, and the lifecycle keeps running.
func (k Keeper) v1RequeueQuarantinedTask(ctx context.Context, taskKey types.TaskKey, meta types.TaskAuditMetaState, height uint64, automatic bool) error {
	queue := meta.QuarantinedQueue
	set, ok := k.v1TaskQueue(queue)
	if !ok {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantined task names no task queue")
	}
	queued := v1TaskQueueHeight(queue, meta)
	if queued == 0 {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantined task has no queue height")
	}
	if err := k.V1.Quarantine.Remove(ctx, v1QuarantineKey(meta.QuarantineRetryHeight, queue, taskKey)); err != nil {
		return err
	}
	meta.QuarantinedQueue = types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED
	meta.QueueFailures, meta.QuarantineRetryHeight = 0, 0
	if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return err
	}
	if err := set.Set(ctx, types.NewDeadlineIndexKey(queued, taskKey)); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1QuarantineRetried{
		Queue: queue, TaskId: append([]byte(nil), taskKey...), Height: height, Automatic: automatic,
	})
}

// RetryV1Quarantined sends one quarantined item back to its queue before its
// wait is over. Only governance may send it. It decides nothing about the
// item: the item takes its ordinary turn again, from the next block.
func (m msgServer) RetryV1Quarantined(ctx context.Context, req *types.MsgRetryV1Quarantined) (*types.MsgRetryV1QuarantinedResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "quarantine retry request is required")
	}
	authority, err := m.k.addressCodec.StringToBytes(req.Authority)
	if err != nil || !bytes.Equal(authority, m.k.authority) {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "authority does not match task authority")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	if req.Queue == types.V1QueueKindV1_V1_QUEUE_KIND_V1_ARREARS {
		if len(req.TaskId) != 0 {
			return nil, errorsmod.Wrap(types.ErrInvalidQuarantineRetry, "an arrears row is named by arrears_seq")
		}
		if err := m.k.v1RetryQuarantinedArrears(cache, req.ArrearsSeq, height, false); err != nil {
			return nil, err
		}
	} else {
		if _, ok := m.k.v1TaskQueue(req.Queue); !ok || len(req.TaskId) != types.Hash32Len || req.ArrearsSeq != 0 {
			return nil, errorsmod.Wrap(types.ErrInvalidQuarantineRetry, "a task queue item is named by its queue and task_id")
		}
		taskKey := types.NewTaskKey(req.TaskId)
		meta, err := m.k.V1.AuditMeta.Get(cache, taskKey)
		if err != nil || meta.QuarantinedQueue != req.Queue {
			return nil, errorsmod.Wrap(types.ErrInvalidQuarantineRetry, "the task is not quarantined from that queue")
		}
		if err := m.k.v1RequeueQuarantinedTask(cache, taskKey, meta, height, false); err != nil {
			return nil, err
		}
	}
	write()
	return &types.MsgRetryV1QuarantinedResponse{}, nil
}

// v1QuarantineArrears moves an arrears row that keeps failing out of the
// queue. What it is owed stays owed: it leaves arrears_total for
// quarantined_total, and the rows behind it are paid. It is retried when its
// wait is over.
func (k Keeper) v1QuarantineArrears(ctx context.Context, ledger *types.AuditPoolLedgerState, row types.VerifierArrearsState, due, height uint64) error {
	quarantined, err := shared.ParseAmount(v1AmountOrZero(ledger.QuarantinedTotal))
	if err != nil {
		return err
	}
	total, overflow := checkedAddUint64(quarantined, due)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantined arrears overflow")
	}
	if row.QuarantineCount < ^uint32(0) {
		row.QuarantineCount++
	}
	retry, overflow := checkedHeightAdd(height, types.V1QuarantineBackoff(row.QuarantineCount))
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "arrears retry height overflows")
	}
	row.QuarantineRetryHeight = retry
	ledger.QuarantinedTotal = shared.NewAmount(total)
	if err := k.V1.Arrears.Remove(ctx, row.Seq); err != nil {
		return err
	}
	if err := k.V1.ArrearsQuarantine.Set(ctx, row.Seq, row); err != nil {
		return err
	}
	if err := k.V1.ArrearsRetryDue.Set(ctx, collections.Join(retry, row.Seq)); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1QueueItemQuarantined{
		Queue: types.V1QueueKindV1_V1_QUEUE_KIND_V1_ARREARS, TaskId: append([]byte(nil), row.TaskId...),
		ArrearsSeq: row.Seq, Failures: row.Failures, Height: height,
		RetryHeight: retry, QuarantineCount: row.QuarantineCount,
	})
}

// v1RetryQuarantinedArrears sends a quarantined arrears row back to the
// arrears queue under its own sequence, ahead of everything filed after it.
func (k Keeper) v1RetryQuarantinedArrears(ctx context.Context, seq, height uint64, automatic bool) error {
	row, err := k.V1.ArrearsQuarantine.Get(ctx, seq)
	if err != nil {
		return errorsmod.Wrap(types.ErrInvalidQuarantineRetry, "no quarantined arrears row has that sequence")
	}
	net, err := shared.ParseAmount(row.NetDue)
	if err != nil {
		return err
	}
	maint, err := shared.ParseAmount(row.MaintDue)
	if err != nil {
		return err
	}
	due, overflow := checkedAddUint64(net, maint)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantined arrears row overflows")
	}
	ledger, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil {
		return err
	}
	quarantined, err := shared.ParseAmount(v1AmountOrZero(ledger.QuarantinedTotal))
	if err != nil || quarantined < due {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantined arrears total is below the row")
	}
	owed, overflow := checkedAddUint64(arrears, due)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "arrears total overflows")
	}
	ledger.QuarantinedTotal = shared.NewAmount(quarantined - due)
	if err := k.V1.ArrearsRetryDue.Remove(ctx, collections.Join(row.QuarantineRetryHeight, seq)); err != nil {
		return err
	}
	row.Failures, row.QuarantineRetryHeight = 0, 0
	if err := k.V1.ArrearsQuarantine.Remove(ctx, seq); err != nil {
		return err
	}
	if err := k.V1.Arrears.Set(ctx, seq, row); err != nil {
		return err
	}
	if seq < ledger.HeadSeq {
		ledger.HeadSeq = seq
	}
	if err := k.v1SetPoolLedger(ctx, ledger, balance, owed); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1QuarantineRetried{
		Queue: types.V1QueueKindV1_V1_QUEUE_KIND_V1_ARREARS, TaskId: append([]byte(nil), row.TaskId...),
		ArrearsSeq: seq, Height: height, Automatic: automatic,
	})
}

// v1ProcessQuarantine is the EndBlock step that sends quarantined items whose
// wait is over back to their queues, and closes the tasks whose lifecycle in
// quarantine has ended. It handles at most limit items, tasks first, each in a
// cache of its own. It runs before the queues, so an item sent back takes its
// turn in the same block.
func (k Keeper) v1ProcessQuarantine(ctx context.Context, height uint64, limit uint32) error {
	var tasks []collections.Triple[uint64, uint32, types.TaskKey]
	iter, err := k.V1.Quarantine.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	for ; iter.Valid() && uint32(len(tasks)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return err
		}
		if key.K1() > height {
			break
		}
		tasks = append(tasks, collections.Join3(key.K1(), key.K2(), append(types.TaskKey(nil), key.K3()...)))
	}
	if err := iter.Close(); err != nil {
		return err
	}
	var rows []collections.Pair[uint64, uint64]
	due, err := k.V1.ArrearsRetryDue.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	for ; due.Valid() && uint32(len(tasks)+len(rows)) < limit; due.Next() {
		key, err := due.Key()
		if err != nil {
			_ = due.Close()
			return err
		}
		if key.K1() > height {
			break
		}
		rows = append(rows, key)
	}
	if err := due.Close(); err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, key := range tasks {
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.v1QuarantinedTaskDue(sdk.WrapSDKContext(cacheCtx), key, height); err != nil {
			sdkCtx.Logger().Error("V1 quarantined task could not be retried; it waits another maximum backoff",
				"task_id", hex.EncodeToString(key.K3()), "error", err.Error())
			if err := k.v1PostponeQuarantinedTask(ctx, key, height); err != nil {
				return err
			}
			continue
		}
		write()
	}
	for _, key := range rows {
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.v1RetryQuarantinedArrears(sdk.WrapSDKContext(cacheCtx), key.K2(), height, true); err != nil {
			sdkCtx.Logger().Error("V1 quarantined arrears row could not be retried; it waits another maximum backoff",
				"seq", key.K2(), "error", err.Error())
			if err := k.v1PostponeQuarantinedArrears(ctx, key, height); err != nil {
				return err
			}
			continue
		}
		write()
	}
	return nil
}

// v1QuarantinedTaskDue handles a quarantined task whose wait is over.
func (k Keeper) v1QuarantinedTaskDue(ctx context.Context, key collections.Triple[uint64, uint32, types.TaskKey], height uint64) error {
	taskKey := key.K3()
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		if errIsNotFound(err) {
			return k.V1.Quarantine.Remove(ctx, key)
		}
		return err
	}
	if uint32(meta.QuarantinedQueue) != key.K2() || meta.QuarantineRetryHeight != key.K1() {
		// A stale entry: the task left the quarantine some other way.
		return k.V1.Quarantine.Remove(ctx, key)
	}
	if end, overflow := checkedHeightAdd(meta.FirstQuarantinedHeight, k.v1QuarantineLifecycle(ctx, taskKey)); !overflow && height >= end {
		return k.v1CloseQuarantinedTask(ctx, taskKey, meta, height)
	}
	return k.v1RequeueQuarantinedTask(ctx, taskKey, meta, height, true)
}

// v1PostponeQuarantinedTask moves a quarantined task whose retry failed by
// one maximum backoff, so that it does not hold the step up. The lifecycle
// still ends it.
func (k Keeper) v1PostponeQuarantinedTask(ctx context.Context, key collections.Triple[uint64, uint32, types.TaskKey], height uint64) error {
	if err := k.V1.Quarantine.Remove(ctx, key); err != nil {
		return err
	}
	meta, err := k.V1.AuditMeta.Get(ctx, key.K3())
	if err != nil {
		if errIsNotFound(err) {
			return nil
		}
		return err
	}
	retry, overflow := checkedHeightAdd(height, types.V1QuarantineBackoffMaxBlocks)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantine retry height overflows")
	}
	if end, overflow := checkedHeightAdd(meta.FirstQuarantinedHeight, k.v1QuarantineLifecycle(ctx, key.K3())); !overflow && end > height {
		retry = min(retry, end)
	}
	meta.QuarantineRetryHeight = retry
	if err := k.V1.AuditMeta.Set(ctx, key.K3(), meta); err != nil {
		return err
	}
	return k.V1.Quarantine.Set(ctx, collections.Join3(retry, key.K2(), key.K3()))
}

func (k Keeper) v1PostponeQuarantinedArrears(ctx context.Context, key collections.Pair[uint64, uint64], height uint64) error {
	if err := k.V1.ArrearsRetryDue.Remove(ctx, key); err != nil {
		return err
	}
	row, err := k.V1.ArrearsQuarantine.Get(ctx, key.K2())
	if err != nil {
		if errIsNotFound(err) {
			return nil
		}
		return err
	}
	retry, overflow := checkedHeightAdd(height, types.V1QuarantineBackoffMaxBlocks)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "arrears retry height overflows")
	}
	row.QuarantineRetryHeight = retry
	if err := k.V1.ArrearsQuarantine.Set(ctx, row.Seq, row); err != nil {
		return err
	}
	return k.V1.ArrearsRetryDue.Set(ctx, collections.Join(retry, row.Seq))
}

// v1CloseQuarantinedTask closes a task that is still in quarantine at the end
// of its lifecycle. It is settled as an expired billing hold is: the round is
// closed without a fault, the user is refunded in full and the Worker is paid
// nothing for the task, which also ends its place in the Worker batch. Should
// even that settlement fail, the task is still taken out of its batch so that
// the rest of the batch is paid, and its reservation stays in escrow.
//
// A task closed that way can only ever be settled as a refund. An upgrade
// that repairs it must not settle it as paid to the Worker: its batch member
// row is already final, so a payment would never reach the batch's due amount
// and would stay in the task_challenge_effect account.
//
// A draw or slow receipt task was never sampled and has no conclusion: the
// audit hooks are not called for it. A billing hold task was sampled and
// concluded UNVERIFIED_TIMEOUT, whose hook call waits for the hold to end; it
// is made here, once, whether or not the refund settled, so that C2 and C3
// can finish what they track for the task. UNVERIFIED_TIMEOUT is no fault of
// the Worker's. The hook runs in a cache of its own: should it fail, the close
// stands and the failure is logged, since the hook may be what kept the hold
// from expiring in the first place.
func (k Keeper) v1CloseQuarantinedTask(ctx context.Context, taskKey types.TaskKey, meta types.TaskAuditMetaState, height uint64) error {
	queue, first := meta.QuarantinedQueue, meta.FirstQuarantinedHeight
	if err := k.V1.Quarantine.Remove(ctx, v1QuarantineKey(meta.QuarantineRetryHeight, queue, taskKey)); err != nil {
		return err
	}
	v1ResetQueueProgress(&meta)
	meta.ForceClosedHeight = height
	switch queue {
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW:
		// The task no longer waits on its draw height.
		if err := k.v1LeaveDrawHeight(ctx, meta.AnchorHeight); err != nil {
			return err
		}
	case types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT:
		meta.SlowDueHeight = 0
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	refunded := false
	settleCtx, settleWrite := sdkCtx.CacheContext()
	settled := meta
	if err := k.v1SettleTask(sdk.WrapSDKContext(settleCtx), taskKey, &settled, false, 0, height); err != nil {
		sdkCtx.Logger().Error("V1 quarantined task could not be refunded; it is only taken out of its batch",
			"task_id", hex.EncodeToString(taskKey), "error", err.Error())
		meta.SettlementHeldForBilling = false
		batchCtx, batchWrite := sdkCtx.CacheContext()
		if err := k.closeWorkerBatchTask(sdk.WrapSDKContext(batchCtx), taskKey, 0, false,
			types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_UNSPECIFIED, false, height); err != nil {
			sdkCtx.Logger().Error("V1 quarantined task could not be taken out of its batch",
				"task_id", hex.EncodeToString(taskKey), "error", err.Error())
		} else {
			batchWrite()
		}
	} else {
		settleWrite()
		meta, refunded = settled, true
	}
	if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return err
	}
	// C2: the closed audit leaves the Worker's open list with its material.
	if err := k.v1ForgetAuditOfTask(ctx, taskKey); err != nil {
		return err
	}
	if err := emitTypedEvent(ctx, &types.EventV1QuarantinedTaskClosed{
		Queue: queue, TaskId: append([]byte(nil), taskKey...), Worker: meta.Worker,
		FirstQuarantinedHeight: first, Height: height, Refunded: refunded,
	}); err != nil {
		return err
	}
	if !meta.Sampled || meta.Conclusion == types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED {
		return nil
	}
	hookCtx, hookWrite := sdkCtx.CacheContext()
	if err := k.v1Hooks().OnAuditConcluded(sdk.WrapSDKContext(hookCtx), meta); err != nil {
		sdkCtx.Logger().Error("V1 audit hooks failed on a quarantined task closed after its conclusion; the close stands",
			"task_id", hex.EncodeToString(taskKey), "error", err.Error())
		return nil
	}
	hookWrite()
	return nil
}

// v1LeaveDrawHeight takes one task off the pending count of its draw height,
// as a draw does.
func (k Keeper) v1LeaveDrawHeight(ctx context.Context, anchor uint64) error {
	state, err := k.V1.DrawHeight.Get(ctx, anchor)
	if err != nil {
		if errIsNotFound(err) {
			return nil
		}
		return err
	}
	if state.PendingCount > 0 {
		state.PendingCount--
	}
	if state.PendingCount == 0 && state.Status == types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_READY {
		return k.V1.DrawHeight.Remove(ctx, anchor)
	}
	return k.V1.DrawHeight.Set(ctx, anchor, state)
}

func v1AmountOrZero(amount shared.Amount) shared.Amount {
	if amount.AtomicUnits == "" {
		return shared.NewAmount(0)
	}
	return amount
}

// v1QuarantineLifecycle is how long after its first quarantine a task that
// still fails is closed: the task's max_audit_lifecycle_blocks (C2), or
// V1QuarantineLifecycleBlocks for a body that does not set it.
func (k Keeper) v1QuarantineLifecycle(ctx context.Context, taskKey types.TaskKey) uint64 {
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil || params.Verification.MaxAuditLifecycleBlocks == 0 {
		return types.V1QuarantineLifecycleBlocks
	}
	return params.Verification.MaxAuditLifecycleBlocks
}
