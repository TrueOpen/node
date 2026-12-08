package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

var _ tasktypes.ShieldRefundHook = Keeper{}

// ReserveShieldPartialWithdrawSlot checks remaining Merkle tree capacity and
// reserves one leaf slot for a scheduled SHIELD_NOTE partial withdrawal so
// EndBlock execution cannot fail with ErrTreeFull.
func (k Keeper) ReserveShieldPartialWithdrawSlot(ctx context.Context) error {
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return err
	}
	if err := k.checkTreeCapacity(ctx, tree, 1, 0); err != nil {
		return err
	}
	cur, err := k.getReservedPartialWithdrawSlots(ctx)
	if err != nil {
		return err
	}
	next, overflow := shared.CheckedAddUint64(cur, 1)
	if overflow {
		return types.ErrTreeFull.Wrap("reserved_partial_withdraw_slots overflow")
	}
	return k.ReservedPartialWithdrawSlots.Set(ctx, next)
}

// ReleaseShieldPartialWithdrawSlot releases one reserved partial-withdrawal
// leaf slot when a pending SHIELD_NOTE partial withdrawal is superseded by a
// session CLOSE (which already holds a reserved close leaf slot).
func (k Keeper) ReleaseShieldPartialWithdrawSlot(ctx context.Context) error {
	cur, err := k.getReservedPartialWithdrawSlots(ctx)
	if err != nil {
		return err
	}
	if cur == 0 {
		return types.ErrInvariantBroken.Wrap("reserved_partial_withdraw_slots underflow")
	}
	return k.ReservedPartialWithdrawSlots.Set(ctx, cur-1)
}

// OnShieldSessionRefund handles returning funds (and close-slot release) from a
// SHIELD_POOL-funded isolated session on partial withdrawal or final close.
//
// Returning session refunds from task_escrow are exempt from shield_pool_cap and
// shield_paused. When amount > 0, task_escrow has already transferred amount to
// shield_pool; this method updates pool_balance_total, allocates the next
// monotonic payout_seq, and enqueues ShieldPendingRefundV1 for bounded EndBlock
// Merkle insertion. When isFinalClose is true, the session's pre-reserved close
// slot is released (decrementing reserved_close_leaf_slots by 1).
func (k Keeper) OnShieldSessionRefund(
	ctx context.Context,
	sessionID []byte,
	refundOwnerBinding []byte,
	amount uint64,
	isFinalClose bool,
) error {
	if len(sessionID) != types.Hash32Len {
		return types.ErrInvalidSession.Wrap("session_id must be 32 bytes")
	}
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return err
	}

	if isFinalClose {
		if tree.ReservedCloseLeafSlots == 0 {
			return types.ErrInvariantBroken.Wrap("reserved_close_leaf_slots underflow on shielded session close")
		}
		tree.ReservedCloseLeafSlots--
	} else {
		if err := k.ReleaseShieldPartialWithdrawSlot(ctx); err != nil {
			return err
		}
		if amount > 0 {
			if err := k.checkTreeCapacity(ctx, tree, 1, 0); err != nil {
				return err
			}
		}
	}

	if err := k.Tree.Set(ctx, tree); err != nil {
		return err
	}

	if amount == 0 {
		return nil
	}

	if _, err := types.ValidateCanonicalFrBytes(refundOwnerBinding); err != nil || types.IsZero32(refundOwnerBinding) {
		return types.ErrInvalidCommitment.Wrap("refund_owner_binding must be a nonzero canonical BN254 Fr scalar")
	}

	refundState, err := k.SessionRefundStates.Get(ctx, sessionID)
	if err != nil {
		return types.ErrInvalidSession.Wrapf("missing shield session refund state: %v", err)
	}
	if refundState.NextPayoutSeq == 0 {
		return types.ErrInvariantBroken.Wrap("session refund next_payout_seq must be >= 1")
	}
	payoutSeq := refundState.NextPayoutSeq
	nextSeq, overflow := shared.CheckedAddUint64(payoutSeq, 1)
	if overflow {
		return types.ErrInvariantBroken.Wrap("session refund payout_seq overflow")
	}
	refundState.NextPayoutSeq = nextSeq
	if err := k.SessionRefundStates.Set(ctx, sessionID, refundState); err != nil {
		return err
	}

	queueID, err := k.NextPendingRefundID.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		queueID = 1
	} else if err != nil {
		return err
	}
	if queueID == 0 {
		queueID = 1
	}
	nextQueueID, overflow := shared.CheckedAddUint64(queueID, 1)
	if overflow {
		return types.ErrInvariantBroken.Wrap("next_pending_refund_id overflow")
	}
	if err := k.NextPendingRefundID.Set(ctx, nextQueueID); err != nil {
		return err
	}

	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	pending := types.ShieldPendingRefundV1{
		QueueId:            queueID,
		SessionId:          bytes.Clone(sessionID),
		PayoutSeq:          payoutSeq,
		RefundOwnerBinding: bytes.Clone(refundOwnerBinding),
		Amount:             shared.NewAmount(amount),
		QueuedHeight:       height,
		EncryptedMemo:      bytes.Clone(refundState.RefundEncryptedMemo),
	}
	if err := k.PendingRefunds.Set(ctx, queueID, pending); err != nil {
		return err
	}

	pendingCount, err := k.getPendingRefundCount(ctx)
	if err != nil {
		return err
	}
	nextCount, overflow := shared.CheckedAddUint64(pendingCount, 1)
	if overflow {
		return types.ErrInvariantBroken.Wrap("pending_refund_count overflow")
	}
	if err := k.PendingRefundCount.Set(ctx, nextCount); err != nil {
		return err
	}

	if _, err := k.addPoolBalance(ctx, amount); err != nil {
		return err
	}
	return nil
}

// EndBlocker drains queued close-to-pool and withdrawal-to-pool refunds in FIFO
// queue_id order up to max_shield_refund_inserts_per_block.
func (k Keeper) EndBlocker(ctx context.Context) error {
	return k.ProcessPendingShieldRefunds(ctx)
}

// ProcessPendingShieldRefunds batch-inserts up to max_shield_refund_inserts_per_block
// queued session refunds into the shielded pool Merkle tree via insertLeavesBatch.
func (k Keeper) ProcessPendingShieldRefunds(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	limit := uint64(params.MaxShieldRefundInsertsPerBlock)
	if limit == 0 {
		return nil
	}

	var batch []types.ShieldPendingRefundV1
	iter, err := k.PendingRefunds.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	for ; iter.Valid() && uint64(len(batch)) < limit; iter.Next() {
		kv, err := iter.KeyValue()
		if err != nil {
			_ = iter.Close()
			return err
		}
		batch = append(batch, kv.Value)
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}

	chainID := sdk.UnwrapSDKContext(ctx).ChainID()
	insertItems := make([]leafInsertItem, len(batch))
	for i, item := range batch {
		amt, err := shared.ParseAmount(item.Amount)
		if err != nil || amt == 0 {
			return types.ErrInvariantBroken.Wrapf("invalid pending refund amount for queue_id %d", item.QueueId)
		}
		_, saltFr, err := types.ShieldRefundSaltV1(chainID, item.SessionId, item.PayoutSeq)
		if err != nil {
			return err
		}
		commitment, err := types.DeriveNoteCommitment(amt, item.RefundOwnerBinding, saltFr)
		if err != nil {
			return err
		}
		insertItems[i] = leafInsertItem{
			commitment:    commitment,
			encryptedMemo: item.EncryptedMemo,
			provenance: &types.ShieldRefundProvenanceV1{
				SessionId: bytes.Clone(item.SessionId),
				PayoutSeq: item.PayoutSeq,
			},
		}
	}

	// EndBlock refund insertions are system-bounded by max_shield_refund_inserts_per_block
	// and execute with zero per-tx gas meter charge by using a zero-cost params copy.
	insertParams := params
	insertParams.TreeInsertGasCost = 0
	leafIndices, newRoot, err := k.insertLeavesBatch(ctx, insertParams, insertItems)
	if err != nil {
		return err
	}

	pendingCount, err := k.getPendingRefundCount(ctx)
	if err != nil {
		return err
	}
	if pendingCount < uint64(len(batch)) {
		return types.ErrInvariantBroken.Wrap("pending_refund_count underflow")
	}
	for _, item := range batch {
		if err := k.PendingRefunds.Remove(ctx, item.QueueId); err != nil {
			return err
		}
	}
	if err := k.PendingRefundCount.Set(ctx, pendingCount-uint64(len(batch))); err != nil {
		return err
	}

	for i, item := range batch {
		if err := emitTypedEvent(ctx, &types.EventShieldRefundNoteInserted{
			SessionId:      bytes.Clone(item.SessionId),
			PayoutSeq:      item.PayoutSeq,
			Amount:         item.Amount,
			LeafIndex:      leafIndices[i],
			NoteCommitment: insertItems[i].commitment,
			NewRoot:        newRoot,
		}); err != nil {
			return err
		}
	}
	return nil
}
