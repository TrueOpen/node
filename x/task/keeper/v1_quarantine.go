package keeper

import (
	"bytes"
	"context"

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
// queue, kept in quarantine and announced by an event. Nothing is decided
// about it there: its funds stay where they are. Governance sends it back
// with MsgRetryV1Quarantined once the cause is fixed.
//
// The per-block bounds do not change: a failure costs the one turn it used,
// one counter write, and at most one move to quarantine.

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
	if err := set.Remove(ctx, key); err != nil {
		return err
	}
	if err := k.V1.Quarantine.Set(ctx, collections.Join(uint32(queue), taskKey)); err != nil {
		return err
	}
	if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1QueueItemQuarantined{
		Queue: queue, TaskId: append([]byte(nil), taskKey...), Failures: meta.QueueFailures, Height: height,
	})
}

// v1LeaveTaskQueue is called when a task leaves the queue named by queue
// other than by its own turn there: a late Task Builder check settles a held
// settlement or ends the slow receipt window. The failure count starts afresh
// for the next queue, and a quarantine from this queue is lifted, since there
// is nothing left in it to retry. The caller writes meta.
func (k Keeper) v1LeaveTaskQueue(ctx context.Context, taskKey types.TaskKey, meta *types.TaskAuditMetaState, queue types.V1QueueKindV1) error {
	meta.QueueFailures = 0
	if meta.QuarantinedQueue != queue {
		return nil
	}
	meta.QuarantinedQueue = types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED
	return k.V1.Quarantine.Remove(ctx, collections.Join(uint32(queue), taskKey))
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

// RetryV1Quarantined sends one quarantined item back to its queue with its
// failure count cleared. Only governance may send it. It decides nothing
// about the item: the item takes its ordinary turn again, from the next block.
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
		if err := m.k.v1RetryQuarantinedArrears(cache, req.ArrearsSeq); err != nil {
			return nil, err
		}
	} else {
		set, ok := m.k.v1TaskQueue(req.Queue)
		if !ok || len(req.TaskId) != types.Hash32Len || req.ArrearsSeq != 0 {
			return nil, errorsmod.Wrap(types.ErrInvalidQuarantineRetry, "a task queue item is named by its queue and task_id")
		}
		taskKey := types.NewTaskKey(req.TaskId)
		meta, err := m.k.V1.AuditMeta.Get(cache, taskKey)
		if err != nil || meta.QuarantinedQueue != req.Queue {
			return nil, errorsmod.Wrap(types.ErrInvalidQuarantineRetry, "the task is not quarantined from that queue")
		}
		queued := v1TaskQueueHeight(req.Queue, meta)
		if queued == 0 {
			return nil, errorsmod.Wrap(types.ErrInvariantBroken, "quarantined task has no queue height")
		}
		meta.QuarantinedQueue, meta.QueueFailures = types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, 0
		if err := m.k.V1.AuditMeta.Set(cache, taskKey, meta); err != nil {
			return nil, err
		}
		if err := m.k.V1.Quarantine.Remove(cache, collections.Join(uint32(req.Queue), taskKey)); err != nil {
			return nil, err
		}
		if err := set.Set(cache, types.NewDeadlineIndexKey(queued, taskKey)); err != nil {
			return nil, err
		}
	}
	if err := emitTypedEvent(cache, &types.EventV1QuarantineRetried{
		Queue: req.Queue, TaskId: append([]byte(nil), req.TaskId...), ArrearsSeq: req.ArrearsSeq, Height: height,
	}); err != nil {
		return nil, err
	}
	write()
	return &types.MsgRetryV1QuarantinedResponse{}, nil
}

// v1QuarantineArrears moves an arrears row that keeps failing out of the
// queue. What it is owed stays owed: it leaves arrears_total for
// quarantined_total, and the rows behind it are paid.
func (k Keeper) v1QuarantineArrears(ctx context.Context, ledger *types.AuditPoolLedgerState, row types.VerifierArrearsState, due, height uint64) error {
	quarantined, err := shared.ParseAmount(v1AmountOrZero(ledger.QuarantinedTotal))
	if err != nil {
		return err
	}
	total, overflow := checkedAddUint64(quarantined, due)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantined arrears overflow")
	}
	ledger.QuarantinedTotal = shared.NewAmount(total)
	if err := k.V1.Arrears.Remove(ctx, row.Seq); err != nil {
		return err
	}
	if err := k.V1.ArrearsQuarantine.Set(ctx, row.Seq, row); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1QueueItemQuarantined{
		Queue: types.V1QueueKindV1_V1_QUEUE_KIND_V1_ARREARS, TaskId: append([]byte(nil), row.TaskId...),
		ArrearsSeq: row.Seq, Failures: row.Failures, Height: height,
	})
}

func (k Keeper) v1RetryQuarantinedArrears(ctx context.Context, seq uint64) error {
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
	due := net + maint
	ledger, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil {
		return err
	}
	quarantined, err := shared.ParseAmount(v1AmountOrZero(ledger.QuarantinedTotal))
	if err != nil || quarantined < due {
		return errorsmod.Wrap(types.ErrInvariantBroken, "quarantined arrears total is below the row")
	}
	ledger.QuarantinedTotal = shared.NewAmount(quarantined - due)
	row.Failures = 0
	if err := k.V1.ArrearsQuarantine.Remove(ctx, seq); err != nil {
		return err
	}
	// The row returns under its own sequence, ahead of everything filed after it.
	if err := k.V1.Arrears.Set(ctx, seq, row); err != nil {
		return err
	}
	if seq < ledger.HeadSeq {
		ledger.HeadSeq = seq
	}
	return k.v1SetPoolLedger(ctx, ledger, balance, arrears+due)
}

func v1AmountOrZero(amount shared.Amount) shared.Amount {
	if amount.AtomicUnits == "" {
		return shared.NewAmount(0)
	}
	return amount
}
