package keeper

import (
	"bytes"
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: the review of Verifier penalties (LEAD_DECISIONS 7, H3),
// the governance lift of a dispatch pause (M2) and the pruning of class pool
// entries that can no longer serve (M3).

// ResolveVerifierPenalty acts on pending Verifier penalties, the same way
// as on a Worker's pending cheat effects: x/gov may CANCEL, HOLD or APPLY;
// the cheat review authority may CANCEL or HOLD only. A pending penalty
// waits out batch_publication_window_blocks (24 hours) before it executes,
// which is the review window; a held one waits for x/gov. While it is
// pending or held it keeps the Verifier's bond in.
func (m msgServer) ResolveVerifierPenalty(ctx context.Context, req *types.MsgResolveVerifierPenalty) (*types.MsgResolveVerifierPenaltyResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "resolve request is required")
	}
	if len(req.PenaltyIds) == 0 || len(req.PenaltyIds) > types.V1MaxPendingCheatEffectsPerTx || len(req.Reason) > types.V1CheatReviewReasonMaxBytes {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "penalty_ids must hold 1..64 ids and reason at most 512 bytes")
	}
	authority, err := m.k.addressCodec.StringToBytes(req.Authority)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "authority is not an address")
	}
	governance := bytes.Equal(authority, m.k.authority)
	if !governance {
		params, err := m.k.v1C2Params(ctx)
		if err != nil {
			return nil, err
		}
		review := params.Verification.CheatReviewAuthority
		if review == "" || review != req.Authority {
			return nil, status.Error(codes.PermissionDenied, "signer is neither x/gov nor the cheat review authority")
		}
	}
	switch req.Action {
	case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_CANCEL,
		types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_HOLD:
	case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY:
		if !governance {
			return nil, status.Error(codes.PermissionDenied, "only x/gov may apply a pending Verifier penalty")
		}
	default:
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "action is not registered")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[uint64]bool{}
	resolved := uint32(0)
	for _, id := range req.PenaltyIds {
		if seen[id] {
			return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "penalty_ids repeat an id")
		}
		seen[id] = true
		penalty, err := m.k.V1C3.Penalty.Get(ctx, id)
		if errIsNotFound(err) {
			return nil, errorsmod.Wrapf(types.ErrInvalidV1PanelRegistry, "penalty %d is not pending", id)
		}
		if err != nil {
			return nil, err
		}
		switch req.Action {
		case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_CANCEL:
			err = m.k.v1CancelVerifierPenalty(ctx, penalty, height)
		case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_HOLD:
			if penalty.ManualHold {
				continue
			}
			err = m.k.v1HoldVerifierPenalty(ctx, penalty)
		case types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY:
			err = m.k.v1ExecutePenalty(ctx, id, height)
		}
		if err != nil {
			return nil, err
		}
		resolved++
		if err := emitTypedEvent(ctx, &types.EventV1VerifierPenaltyResolved{
			PenaltyId: id, Verifier: penalty.Verifier, Action: uint32(req.Action), Authority: req.Authority,
		}); err != nil {
			return nil, err
		}
	}
	return &types.MsgResolveVerifierPenaltyResponse{Resolved: resolved}, nil
}

// v1HoldVerifierPenalty takes a pending penalty off the execution schedule;
// only x/gov's APPLY or CANCEL ends it.
func (k Keeper) v1HoldVerifierPenalty(ctx context.Context, penalty types.V1VerifierPendingPenaltyState) error {
	if err := k.V1C3.PenaltyDue.Remove(ctx, collections.Join(penalty.ExecuteAtHeight, penalty.PenaltyId)); err != nil {
		return err
	}
	penalty.ManualHold = true
	return k.V1C3.Penalty.Set(ctx, penalty.PenaltyId, penalty)
}

// v1CancelVerifierPenalty withdraws a pending penalty: the penalty goes, so
// does the fault ledger entry it was queued for (the finding no longer
// counts toward a later tier), and the Verifier's automatic suspension is
// shortened to what its remaining findings impose. A ledger entry is a whole
// period's finding: cancelling the penalty of a period's first wrong vote
// also forgives the wrong votes of that period that were merged into it, and
// they are not charged again (L6). The review authority cancels knowing
// this; to keep the period charged it holds instead.
func (k Keeper) v1CancelVerifierPenalty(ctx context.Context, penalty types.V1VerifierPendingPenaltyState, height uint64) error {
	if err := k.v1DropPenalty(ctx, penalty); err != nil {
		return err
	}
	raw, err := k.v1C3AddrKey("verifier", penalty.Verifier)
	if err != nil {
		return err
	}
	standing, err := k.v1Standing(ctx, raw, penalty.Verifier)
	if err != nil {
		return err
	}
	id := penalty.PenaltyId
	missed := standing.MissedPeriods_30D[:0]
	for _, entry := range standing.MissedPeriods_30D {
		if entry.PenaltyId != id {
			missed = append(missed, entry)
		}
	}
	standing.MissedPeriods_30D = missed
	unrevealed := standing.UnrevealedCommitPeriods_90D[:0]
	for _, entry := range standing.UnrevealedCommitPeriods_90D {
		if entry.PenaltyId != id {
			unrevealed = append(unrevealed, entry)
		}
	}
	standing.UnrevealedCommitPeriods_90D = unrevealed
	wrong := standing.WrongVotes_90D[:0]
	for _, entry := range standing.WrongVotes_90D {
		if entry.PenaltyId != id {
			wrong = append(wrong, entry)
		}
	}
	standing.WrongVotes_90D = wrong
	if err := k.V1C3.Standing.Set(ctx, raw, standing); err != nil {
		return err
	}
	params, err := k.v1C2Params(ctx)
	if err != nil {
		return err
	}
	hub, err := k.v1C3Hub()
	if err != nil {
		return err
	}
	return hub.LiftV1VerifierSuspension(ctx, penalty.Verifier, v1SuspensionOf(standing, params.Verification))
}

// v1SuspensionOf is the end of the automatic suspension a Verifier's
// recorded findings impose.
func v1SuspensionOf(standing types.V1VerifierStandingState, v types.VerificationParamsV1) uint64 {
	until := uint64(0)
	extend := func(at, blocks uint64) {
		if end, overflow := checkedHeightAdd(at, blocks); overflow {
			until = ^uint64(0)
		} else {
			until = max(until, end)
		}
	}
	for _, entry := range standing.MissedPeriods_30D {
		extend(entry.Height, v.VerifierMissSuspendBlocks)
	}
	for _, entry := range standing.UnrevealedCommitPeriods_90D {
		if entry.Level == types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_WRONG {
			extend(entry.Height, v.VerifierWrongVoteSuspendBlocks)
		} else {
			extend(entry.Height, v.VerifierMissSuspendBlocks)
		}
	}
	for _, entry := range standing.WrongVotes_90D {
		if entry.Tombstone {
			extend(entry.JudgedHeight, v.VerifierWrongVoteWindowBlocks)
		} else {
			extend(entry.JudgedHeight, v.VerifierWrongVoteSuspendBlocks)
		}
	}
	return until
}

// ResumeModelEnvDispatch is x/gov lifting the reference backlog pause of a
// (model, environment class) (M2). A pause for lost coverage ends only when
// a reference Verifier covers the pair again.
func (m msgServer) ResumeModelEnvDispatch(ctx context.Context, req *types.MsgResumeModelEnvDispatch) (*types.MsgResumeModelEnvDispatchResponse, error) {
	if req == nil || len(req.ModelId) != types.Hash32Len || !hubtypes.ValidEnvClassIDV1(req.EnvClassId) {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "model_id must be Hash32 and env_class_id a valid environment class id")
	}
	if err := m.k.v1RequireGovernance(req.Authority); err != nil {
		return nil, err
	}
	if err := m.k.v1RequireOn(ctx); err != nil {
		return nil, err
	}
	has, err := m.k.V1C3.Backlog.Has(ctx, v1BacklogKey(req.ModelId, req.EnvClassId))
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "the model and environment class have no backlog")
	}
	backlog, err := m.k.v1Backlog(ctx, req.ModelId, req.EnvClassId)
	if err != nil {
		return nil, err
	}
	if !backlog.PausedNewDispatch {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "new dispatch of the model and environment class is not paused for the backlog")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.v1ResumeBacklog(ctx, &backlog, height); err != nil {
		return nil, err
	}
	return &types.MsgResumeModelEnvDispatchResponse{}, m.k.v1SetBacklog(ctx, backlog)
}

// v1ResumeBacklog lifts a backlog pause.
func (k Keeper) v1ResumeBacklog(ctx context.Context, backlog *types.ModelEnvVerifyBacklogState, height uint64) error {
	backlog.PausedNewDispatch, backlog.PausedAtHeight, backlog.PauseReason = false, 0, 0
	return emitTypedEvent(ctx, &types.EventModelEnvDispatchResumed{
		ModelId: v1CloneBytes(backlog.ModelId), EnvClassId: backlog.EnvClassId, Reason: types.V1BacklogPauseReasonReference, Height: height,
	})
}

// PruneEnvPoolMember removes from its class pool an operator that can no
// longer serve as an independent Verifier: no bond row, a bond that is
// unbonding, exited or tombstoned, a tombstoned node, or a role other than
// VERIFIER (M3). Anyone may submit it.
func (m msgServer) PruneEnvPoolMember(ctx context.Context, req *types.MsgPruneEnvPoolMember) (*types.MsgPruneEnvPoolMemberResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if _, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	raw, operator, err := m.k.canonicalAddress("operator_address", req.OperatorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	state, err := m.k.V1C3.EnvClass.Get(ctx, raw)
	if errIsNotFound(err) || (err == nil && !state.InPool) {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "the operator is in no environment class pool")
	}
	if err != nil {
		return nil, err
	}
	hub, err := m.k.v1C3Hub()
	if err != nil {
		return nil, err
	}
	bond, exists, err := hub.V1VerifierBond(ctx, operator)
	if err != nil {
		return nil, err
	}
	gone := !exists || bond.RoleLock != hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER
	switch bond.Status {
	case hubtypes.ServiceBondStatus_SERVICE_BOND_STATUS_UNBONDING, hubtypes.ServiceBondStatus_SERVICE_BOND_STATUS_EXITED,
		hubtypes.ServiceBondStatus_SERVICE_BOND_STATUS_TOMBSTONED:
		gone = true
	}
	if m.k.hubKeeper.GetNodeTombstone(sdk.UnwrapSDKContext(ctx), sdk.AccAddress(raw)) {
		gone = true
	}
	if !gone {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "the operator can still serve as an independent Verifier")
	}
	if err := m.k.V1C3.EnvPool.Remove(ctx, collections.Join(types.Hash32Key(types.V1EnvClassHash(state.EnvClassId)), types.AddrKey(raw))); err != nil {
		return nil, err
	}
	state.InPool = false
	return &types.MsgPruneEnvPoolMemberResponse{}, m.k.V1C3.EnvClass.Set(ctx, raw, state)
}
