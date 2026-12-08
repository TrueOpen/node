package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

type SessionLifecycleSweepResult struct {
	SweptCount             uint64
	MarkedIdleCount        uint64
	ClosedCount            uint64
	WithdrawRequestedCount uint64
}

type sessionLifecycleResult struct {
	markedIdle        uint64
	closed            uint64
	withdrawRequested uint64
}

// sessionLifecycleDueHeights recomputes the two candidate due heights of a
// session from the *stored* stream row.
//
// The params are the ones the session was created under (ParamsForSession), so
// last_active_height plus them always reproduces the exact index key, even after
// a governance update changed the live TTLs. The sweep still deletes every
// visited row before re-arming it so an imported stale row cannot accumulate.
func sessionLifecycleDueHeights(params types.TaskParamsV1, lastActiveHeight uint64) (uint64, uint64, error) {
	idleDue, idleOverflow := checkedSessionAddUint64(lastActiveHeight, params.Session.SessionIdleTtlBlocks)
	closeDue, closeOverflow := checkedSessionAddUint64(lastActiveHeight, params.Session.SessionCloseTtlBlocks)
	if idleOverflow || closeOverflow {
		return 0, 0, errorsmod.Wrap(types.ErrInvariantBroken, "session lifecycle due height overflow")
	}
	return idleDue, closeDue, nil
}

// advanceSessionLifecycleForIndex is the single session lifecycle executor shared by
// EndBlock and MsgSweepDeadline(SessionLifecycleLocator). The caller has already
// removed the index row it is reporting, so this function is responsible for
// re-arming the authoritative row when the transition does not apply.
func (k Keeper) advanceSessionLifecycleForIndex(ctx context.Context, sessionKey types.SessionStoreKey, action types.SessionLifecycleAction, dueHeight, currentHeight uint64) (sessionLifecycleResult, error) {
	stream, err := k.ReadStream(ctx, sessionKey)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			// Provably stale row: the primary is gone. Nothing to re-arm.
			return sessionLifecycleResult{}, nil
		}
		return sessionLifecycleResult{}, err
	}
	storedKey, err := sessionStoreKey(stream.SessionId)
	if err != nil || !bytes.Equal(storedKey, sessionKey) {
		return sessionLifecycleResult{}, errorsmod.Wrap(types.ErrInvariantBroken, "session lifecycle index points to mismatched stream")
	}
	if stream.OpenPendingCount != 0 || currentHeight < dueHeight {
		// open_pending_count != 0 and not-yet-due are both no-ops.
		if err := k.refreshSessionLifecycleIndex(ctx, stream); err != nil {
			return sessionLifecycleResult{}, err
		}
		return sessionLifecycleResult{}, nil
	}
	params, err := k.ParamsForSession(ctx, sessionKey)
	if err != nil {
		return sessionLifecycleResult{}, err
	}
	idleDue, closeDue, err := sessionLifecycleDueHeights(params, stream.LastActiveHeight)
	if err != nil {
		return sessionLifecycleResult{}, err
	}
	previous := stream
	switch action {
	case types.SessionLifecycleAction_SESSION_LIFECYCLE_ACTION_MARK_IDLE:
		if stream.Status != types.SessionStatus_SESSION_STATUS_ACTIVE || idleDue != dueHeight {
			if err := k.refreshSessionLifecycleIndex(ctx, stream); err != nil {
				return sessionLifecycleResult{}, err
			}
			return sessionLifecycleResult{}, nil
		}
		stream.Status = types.SessionStatus_SESSION_STATUS_IDLE
		if err := k.replaceStreamState(ctx, previous, stream); err != nil {
			return sessionLifecycleResult{}, err
		}
		if err := emitSessionDeadlineSweptEvent(ctx, stream.SessionId,
			types.DeadlineTransitionCode_DEADLINE_TRANSITION_CODE_SESSION_ACTIVE_TO_IDLE); err != nil {
			return sessionLifecycleResult{}, err
		}
		return sessionLifecycleResult{markedIdle: 1}, nil

	case types.SessionLifecycleAction_SESSION_LIFECYCLE_ACTION_CLOSE:
		if stream.Status != types.SessionStatus_SESSION_STATUS_IDLE || closeDue != dueHeight {
			if err := k.refreshSessionLifecycleIndex(ctx, stream); err != nil {
				return sessionLifecycleResult{}, err
			}
			return sessionLifecycleResult{}, nil
		}
		balance, err := shared.ParseAmount(stream.Balance)
		if err != nil {
			return sessionLifecycleResult{}, err
		}
		if stream.PendingWithdrawKind == types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_CLOSE {
			return sessionLifecycleResult{}, nil
		}
		if balance != 0 {
			current, err := k.Params.Get(ctx)
			if err != nil {
				return sessionLifecycleResult{}, err
			}
			if err := k.requestSessionWithdrawal(ctx, &stream, types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_CLOSE, shared.NewAmount(0), currentHeight, current.Session.SessionWithdrawDelayBlocks); err != nil {
				return sessionLifecycleResult{}, err
			}
			if refund := stream.GetRefundTarget(); refund != nil && refund.Kind == types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE && previous.PendingWithdrawKind == types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_AMOUNT {
				hook := k.getShieldRefundHook()
				if hook == nil {
					return sessionLifecycleResult{}, errorsmod.Wrap(types.ErrInvariantBroken, "SHIELD_NOTE session refund hook is not wired")
				}
				if err := hook.ReleaseShieldPartialWithdrawSlot(ctx); err != nil {
					return sessionLifecycleResult{}, err
				}
			}
			if err := k.replaceStreamState(ctx, previous, stream); err != nil {
				return sessionLifecycleResult{}, err
			}
			return sessionLifecycleResult{withdrawRequested: 1}, nil
		}
		sweptReserve, err := k.sweepIsolatedOwnerReserveToEscrow(ctx, stream, 0)
		if err != nil {
			return sessionLifecycleResult{}, err
		}
		if refund := stream.GetRefundTarget(); refund != nil && refund.Kind == types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE {
			hook := k.getShieldRefundHook()
			if hook == nil {
				return sessionLifecycleResult{}, errorsmod.Wrap(types.ErrInvariantBroken, "SHIELD_NOTE session refund hook is not wired")
			}
			if previous.PendingWithdrawKind == types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_AMOUNT {
				if err := hook.ReleaseShieldPartialWithdrawSlot(ctx); err != nil {
					return sessionLifecycleResult{}, err
				}
			}
			if sweptReserve != 0 {
				coins, coinErr := k.sessionCoins(ctx, sweptReserve)
				if coinErr != nil {
					return sessionLifecycleResult{}, coinErr
				}
				if sendErr := k.bankKeeper.SendCoinsFromModuleToModule(ctx, shared.TaskEscrowModuleName, shared.ShieldPoolModuleName, coins); sendErr != nil {
					return sessionLifecycleResult{}, sendErr
				}
			}
			if err := hook.OnShieldSessionRefund(ctx, stream.SessionId, refund.GetNoteCommitment(), sweptReserve, true); err != nil {
				return sessionLifecycleResult{}, err
			}
		} else if sweptReserve != 0 {
			coins, coinErr := k.sessionCoins(ctx, sweptReserve)
			if coinErr != nil {
				return sessionLifecycleResult{}, coinErr
			}
			var recipient []byte
			if refund := stream.GetRefundTarget(); refund != nil {
				switch refund.Kind {
				case types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT:
					recipient, err = k.sessionAddressToStore("session lifecycle refund target", refund.GetAccountAddress())
					if err != nil {
						return sessionLifecycleResult{}, err
					}
				default:
					return sessionLifecycleResult{}, errorsmod.Wrapf(types.ErrInvariantBroken, "unsupported session refund kind %d", refund.Kind)
				}
			} else {
				recipient, err = k.sessionAddressToStore("session lifecycle owner", stream.OwnerUserAddress)
				if err != nil {
					return sessionLifecycleResult{}, err
				}
			}
			if sendErr := k.bankKeeper.SendCoinsFromModuleToAccount(ctx, shared.TaskEscrowModuleName, sdk.AccAddress(recipient), coins); sendErr != nil {
				return sessionLifecycleResult{}, sendErr
			}
		}
		if err := k.closeSessionState(ctx, previous, stream, currentHeight); err != nil {
			return sessionLifecycleResult{}, err
		}
		if err := emitSessionDeadlineSweptEvent(ctx, stream.SessionId,
			types.DeadlineTransitionCode_DEADLINE_TRANSITION_CODE_SESSION_IDLE_TO_CLOSED); err != nil {
			return sessionLifecycleResult{}, err
		}
		return sessionLifecycleResult{closed: 1}, nil

	default:
		// Unknown action value: provably not a legal row, drop it.
		return sessionLifecycleResult{}, nil
	}
}

// removeSessionByOwnerIndex is the only writer that deletes SessionByOwnerIndex.
// Before this, nothing in the module ever removed the row, so
// QuerySessionsByOwner enumerated CLOSED sessions forever.
func (k Keeper) removeSessionByOwnerIndex(ctx context.Context, owner string, sessionKey types.SessionStoreKey) error {
	raw, err := k.sessionAddressToStore("session owner index", owner)
	if err != nil {
		return err
	}
	key := types.NewSessionByOwnerKey(raw, sessionKey)
	has, err := k.SessionByOwnerIndex.Has(ctx, key)
	if err != nil || !has {
		return err
	}
	return k.SessionByOwnerIndex.Remove(ctx, key)
}

// SweepExpiredSessionLifecycle counts every due index row it visits, including
// stale and no-op rows, so poison entries cannot bypass the per-block bound.
func (k Keeper) SweepExpiredSessionLifecycle(ctx context.Context, currentHeight, limit uint64) (SessionLifecycleSweepResult, error) {
	if limit == 0 {
		return SessionLifecycleSweepResult{}, nil
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return SessionLifecycleSweepResult{}, err
	}
	localCap := uint64(params.Session.MaxSessionSweepPerBlock)
	if limit > localCap {
		limit = localCap
	}

	// Hash32KeyCodec.Decode copies (types/key_codec.go), so a session key held in
	// this slice past the Next() that invalidates the iterator buffer — and then
	// handed to a Remove on the same KeySet — is its own storage, not the
	// iterator's.
	type dueRow struct {
		dueHeight  uint64
		sessionKey types.SessionStoreKey
		action     types.SessionLifecycleAction
	}
	due := make([]dueRow, 0, limit)

	iter, err := k.SessionLifecycleIndex.Iterate(ctx, nil)
	if err != nil {
		return SessionLifecycleSweepResult{}, err
	}
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return SessionLifecycleSweepResult{}, err
		}
		if key.K1() > currentHeight {
			break
		}
		due = append(due, dueRow{dueHeight: key.K1(), sessionKey: key.K2(), action: types.SessionLifecycleAction(key.K3())})
		if uint64(len(due)) >= limit {
			break
		}
	}
	if err := iter.Close(); err != nil {
		return SessionLifecycleSweepResult{}, err
	}

	result := SessionLifecycleSweepResult{}
	for _, row := range due {
		result.SweptCount++
		// The visited row is always removed first; advanceSessionLifecycleForIndex
		// re-derives and re-arms the authoritative row when the transition does
		// not apply. That is what makes an orphaned row self-healing.
		if err := removeSessionLifecycleIndexIfExists(ctx, k.SessionLifecycleIndex,
			types.NewSessionLifecycleIndexKey(row.dueHeight, row.sessionKey, row.action)); err != nil {
			return result, err
		}
		advanced, err := k.advanceSessionLifecycleForIndex(ctx, row.sessionKey, row.action, row.dueHeight, currentHeight)
		if err != nil {
			return result, err
		}
		result.MarkedIdleCount += advanced.markedIdle
		result.ClosedCount += advanced.closed
		result.WithdrawRequestedCount += advanced.withdrawRequested
	}
	return result, nil
}

// SweepSessionLifecycleByID is the ByIDV1 branch of
// SessionLifecycleLocator. It resolves the due row from the authoritative
// StreamState instead of scanning the index, so it is O(1).
func (k Keeper) SweepSessionLifecycleByID(ctx context.Context, sessionKey types.SessionStoreKey, currentHeight uint64) (SessionLifecycleSweepResult, error) {
	stream, err := k.ReadStream(ctx, sessionKey)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return SessionLifecycleSweepResult{}, errorsmod.Wrapf(types.ErrInvalidSessionID, "session %s", hex32(sessionKey))
		}
		return SessionLifecycleSweepResult{}, err
	}
	params, err := k.ParamsForSession(ctx, sessionKey)
	if err != nil {
		return SessionLifecycleSweepResult{}, err
	}
	idleDue, closeDue, err := sessionLifecycleDueHeights(params, stream.LastActiveHeight)
	if err != nil {
		return SessionLifecycleSweepResult{}, err
	}

	var (
		dueHeight uint64
		action    types.SessionLifecycleAction
	)
	switch stream.Status {
	case types.SessionStatus_SESSION_STATUS_ACTIVE:
		dueHeight, action = idleDue, types.SessionLifecycleAction_SESSION_LIFECYCLE_ACTION_MARK_IDLE
	case types.SessionStatus_SESSION_STATUS_IDLE:
		dueHeight, action = closeDue, types.SessionLifecycleAction_SESSION_LIFECYCLE_ACTION_CLOSE
	default:
		// CLOSED is terminal: the lifecycle allows reactivation from IDLE only.
		return SessionLifecycleSweepResult{}, nil
	}
	if stream.OpenPendingCount != 0 || currentHeight < dueHeight {
		return SessionLifecycleSweepResult{}, nil
	}

	result := SessionLifecycleSweepResult{SweptCount: 1}
	if err := removeSessionLifecycleIndexIfExists(ctx, k.SessionLifecycleIndex,
		types.NewSessionLifecycleIndexKey(dueHeight, sessionKey, action)); err != nil {
		return result, err
	}
	advanced, err := k.advanceSessionLifecycleForIndex(ctx, sessionKey, action, dueHeight, currentHeight)
	if err != nil {
		return result, err
	}
	result.MarkedIdleCount = advanced.markedIdle
	result.ClosedCount = advanced.closed
	result.WithdrawRequestedCount = advanced.withdrawRequested
	return result, nil
}
