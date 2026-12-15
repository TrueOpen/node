package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 §3.2: the 24-hour publication window of a V1 batch.
//
//	OPEN ─close─► PUBLISHING ─window end─► QUEUED ─► SETTLED
//	                              └─ open tasks, late tasks or a pending cheat
//	                                 effect ─► CLOSING ─(all resolved)─► QUEUED
//
// A batch enters PUBLISHING only while the V1 protocol is on and
// batch_publication_window_blocks is set; otherwise the pre-V1 close applies.

// v1StartPublication moves a batch whose period ended into its publication
// window. It reports false, and changes nothing, outside the V1 protocol.
func (k Keeper) v1StartPublication(ctx context.Context, key collections.Pair[types.AddrKey, uint64], batch *types.WorkerBatchState, height uint64) (bool, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return false, err
	}
	window := params.Verification.BatchPublicationWindowBlocks
	if !v1TaskEnabled(params) || window == 0 {
		return false, nil
	}
	start := height
	if batch.CloseHeight != 0 {
		start = batch.CloseHeight
	}
	end, overflow := checkedHeightAdd(start, window)
	if overflow {
		return false, errorsmod.Wrap(types.ErrInvariantBroken, "publication end overflows")
	}
	batch.Status, batch.PublicationEndHeight = batchPublishing, end
	if err := k.V1C2.BatchPubDue.Set(ctx, collections.Join3(end, key.K1(), key.K2())); err != nil {
		return false, err
	}
	return true, emitTypedEvent(ctx, &types.EventWorkerBatchPublishing{
		OperatorAddress: batch.OperatorAddress, Period: batch.Period, PublicationEndHeight: end,
		WorkerDue: batch.WorkerDue, TaskCount: batch.TaskCount,
	})
}

// v1ProcessBatchPublications ends the publication windows that fell due: a
// batch with nothing left to wait for is queued for payment, any other waits
// (CLOSING) for its last task or for its pending effects.
func (k Keeper) v1ProcessBatchPublications(ctx context.Context, height uint64, limit int) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Triple[uint64, types.AddrKey, uint64]], error) {
		return k.V1C2.BatchPubDue.Iterate(c, nil)
	}, func(key collections.Triple[uint64, types.AddrKey, uint64]) uint64 { return key.K1() },
		func(key collections.Triple[uint64, types.AddrKey, uint64]) collections.Triple[uint64, types.AddrKey, uint64] {
			return collections.Join3(key.K1(), types.AddrKey(v1CloneBytes(key.K2())), key.K3())
		}, height, limit)
	if err != nil {
		return err
	}
	for _, due := range keys {
		if err := k.V1C2.BatchPubDue.Remove(ctx, due); err != nil {
			return err
		}
		key := collections.Join(due.K2(), due.K3())
		batch, err := k.WorkerBatch.Get(ctx, key)
		if errIsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if batch.Status != batchPublishing || batch.PublicationEndHeight != due.K1() {
			continue
		}
		batch.Status = batchClosing
		if workerBatchPayable(batch) {
			batch.Status, batch.QueuedHeight = batchQueued, height
			if err := k.WorkerBatchQueue.Set(ctx, collections.Join3(height, key.K1(), key.K2())); err != nil {
				return err
			}
			if err := emitTypedEvent(ctx, &types.EventWorkerBatchQueued{
				OperatorAddress: batch.OperatorAddress, Period: batch.Period, WorkerDue: batch.WorkerDue,
			}); err != nil {
				return err
			}
		}
		if err := k.WriteWorkerBatch(ctx, key, batch); err != nil {
			return err
		}
	}
	return nil
}

// v1TaskOfBatch reports whether a batch member task runs under the V1
// protocol.
func (k Keeper) v1TaskOfBatch(ctx context.Context, taskKey types.TaskKey) (bool, error) {
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		if errIsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return v1TaskEnabled(params), nil
}

// v1ForfeitToSecurityFund moves forfeited held earnings of a V1 batch into the
// security fund and books them on its ledger.
func (k Keeper) v1ForfeitToSecurityFund(ctx context.Context, amount uint64) error {
	hub, ok := k.v1C2Hub()
	if !ok {
		return errorsmod.Wrap(types.ErrInvariantBroken, "the Hub keeper does not support the security fund")
	}
	if err := k.moveHeldBatchFunds(ctx, hubtypes.SecurityFundModuleName, amount); err != nil {
		return err
	}
	return hub.CreditSecurityFund(ctx, amount)
}

var _ = shared.NewAmount
