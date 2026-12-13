package keeper

import (
	"context"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	internaltypes "github.com/TrueOpen/node/x/hub/internal/types"
	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C3: the Hub half of the Verifier panel. The Verifier's own
// pause, capacity and reactivation live on its ServiceBondState (fields
// 19-24); the Task module reads the row to draw panels, suspends a Verifier
// after a fault and slashes it through the service-slash waterfall into the
// security fund. Nothing here is reached while the V1 protocol is off: the
// three messages are refused, and the Task module calls the methods only on
// V1 tasks.

// V1VerifierBond returns the operator's service bond row.
func (k Keeper) V1VerifierBond(ctx context.Context, operatorAddress string) (types.ServiceBondState, bool, error) {
	return k.loadServiceBond(ctx, operatorAddress)
}

// V1HubParams returns the Hub parameters in force.
func (k Keeper) V1HubParams(ctx context.Context) (types.HubParamsV2, error) {
	return k.Params.Get(ctx)
}

// SuspendV1Verifier takes the Verifier out of the panel draw until untilHeight
// (or a later suspension already in force). The suspension is effective at
// once; the Verifier returns with MsgReactivateVerifier once it has ended.
func (k Keeper) SuspendV1Verifier(ctx context.Context, operatorAddress string, untilHeight uint64) error {
	bond, exists, err := k.loadServiceBond(ctx, operatorAddress)
	if err != nil {
		return err
	}
	if !exists {
		// A Verifier without a bond row has nothing to suspend; the panel
		// draw never admits it.
		return nil
	}
	bond.VerifierAutoSuspended = true
	bond.VerifierSuspendedUntilHeight = max(bond.VerifierSuspendedUntilHeight, untilHeight)
	return k.WriteServiceBondValue(ctx, types.NewServiceBondKey(bond.OperatorAddress), bond)
}

// LiftV1VerifierSuspension shortens an automatic suspension to untilHeight
// after a penalty was cancelled (never lengthens it). The Verifier still
// ends it with MsgReactivateVerifier once it has run its course.
func (k Keeper) LiftV1VerifierSuspension(ctx context.Context, operatorAddress string, untilHeight uint64) error {
	bond, exists, err := k.loadServiceBond(ctx, operatorAddress)
	if err != nil || !exists || !bond.VerifierAutoSuspended || bond.VerifierSuspendedUntilHeight <= untilHeight {
		return err
	}
	bond.VerifierSuspendedUntilHeight = untilHeight
	return k.WriteServiceBondValue(ctx, types.NewServiceBondKey(bond.OperatorAddress), bond)
}

// ApplyV1VerifierPenalty slashes requested from the Verifier's bond into the
// security fund in one cache transaction. A replay of the same sourceID moves
// nothing again.
func (k Keeper) ApplyV1VerifierPenalty(ctx context.Context, operatorAddress string, taskID, sourceID []byte, requested, height uint64) (uint64, bool, error) {
	if requested == 0 {
		return 0, false, nil
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	sourceKey, err := types.SlashSummarySourceKey(types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, sourceID)
	if err != nil {
		return 0, false, err
	}
	if _, err := k.ReadSlashSummaryValue(cache, types.NewSlashSummaryKey(types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, sourceKey, 0)); err == nil {
		return 0, true, nil
	}
	slash, err := k.applyServiceSlashInCache(cache, ApplyServiceSlashRequest{
		OperatorAddress: operatorAddress, Duty: shared.DutyVerifier, TaskID: taskID,
		Requested: requested, Height: height,
		SummaryID: sourceID, SourceKind: types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, SourceID: sourceID,
		Destination: types.SlashDestination_SLASH_DESTINATION_SECURITY_FUND,
	})
	if err != nil {
		return 0, false, err
	}
	if err := k.CreditSecurityFund(cache, slash.Applied); err != nil {
		return 0, false, err
	}
	write()
	return slash.Applied, false, nil
}

// v1C3Windows reads the Task safety windows and requires the V1 protocol on.
func (m msgServer) v1C3Windows(ctx context.Context) (types.TaskSafetyWindows, error) {
	if m.taskSafetyWindows == nil {
		return types.TaskSafetyWindows{}, errorsmod.Wrap(types.ErrInvariantBroken, "task safety window dependency is unavailable")
	}
	windows, err := m.taskSafetyWindows.GetTaskSafetyWindows(ctx)
	if err != nil {
		return windows, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if !windows.V1ProtocolEnabled {
		return windows, errorsmod.Wrap(types.ErrInvalidServiceBond, "the V1 protocol is not enabled")
	}
	return windows, nil
}

// v1C3OwnBond loads the signer's bond row.
func (m msgServer) v1C3OwnBond(ctx context.Context, operator string) (types.ServiceBondState, error) {
	if _, err := m.k.addressCodec.StringToBytes(operator); err != nil {
		return types.ServiceBondState{}, errorsmod.Wrap(types.ErrInvalidServiceBond, "operator_address is not an address")
	}
	bond, exists, err := m.k.loadServiceBond(ctx, operator)
	if err != nil {
		return bond, err
	}
	if !exists {
		return bond, errorsmod.Wrap(types.ErrServiceBondNotFound, "operator has no service bond")
	}
	return bond, nil
}

// SetVerifierCapacity sets the declared in-flight verification cap:
// 1 <= value <= max_verifier_inflight_cap of the Task parameters.
func (m msgServer) SetVerifierCapacity(ctx context.Context, req *types.MsgSetVerifierCapacity) (*types.MsgSetVerifierCapacityResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, "request is required")
	}
	windows, err := m.v1C3Windows(ctx)
	if err != nil {
		return nil, err
	}
	if req.MaxConcurrentVerifications == 0 || req.MaxConcurrentVerifications > windows.V1MaxVerifierInflightCap {
		return nil, errorsmod.Wrapf(types.ErrInvalidServiceBond, "max_concurrent_verifications must be in [1, %d]", windows.V1MaxVerifierInflightCap)
	}
	bond, err := m.v1C3OwnBond(ctx, req.OperatorAddress)
	if err != nil {
		return nil, err
	}
	bond.MaxConcurrentVerifications = req.MaxConcurrentVerifications
	return &types.MsgSetVerifierCapacityResponse{}, m.k.WriteServiceBondValue(ctx, types.NewServiceBondKey(bond.OperatorAddress), bond)
}

// SetVerifierServicePause pauses the Verifier's draws at once; a resume needs
// verifier_pause_cooldown_blocks since the pause.
func (m msgServer) SetVerifierServicePause(ctx context.Context, req *types.MsgSetVerifierServicePause) (*types.MsgSetVerifierServicePauseResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, "request is required")
	}
	if _, err := m.v1C3Windows(ctx); err != nil {
		return nil, err
	}
	bond, err := m.v1C3OwnBond(ctx, req.OperatorAddress)
	if err != nil {
		return nil, err
	}
	if bond.VerifierPaused == req.Paused {
		return &types.MsgSetVerifierServicePauseResponse{}, nil
	}
	height := sdkContextHeight(sdk.UnwrapSDKContext(ctx))
	if !req.Paused {
		params, err := m.k.Params.Get(ctx)
		if err != nil {
			return nil, err
		}
		ready, overflow := shared.CheckedHeightAddV1(bond.VerifierPauseChangedHeight, params.Service.VerifierPauseCooldownBlocks)
		if overflow || height < ready {
			return nil, errorsmod.Wrapf(types.ErrInvalidServiceBond, "a paused Verifier may resume from height %d", ready)
		}
	}
	bond.VerifierPaused, bond.VerifierPauseChangedHeight = req.Paused, height
	return &types.MsgSetVerifierServicePauseResponse{}, m.k.WriteServiceBondValue(ctx, types.NewServiceBondKey(bond.OperatorAddress), bond)
}

// ReactivateVerifier ends an automatic suspension that has run its course.
func (m msgServer) ReactivateVerifier(ctx context.Context, req *types.MsgReactivateVerifier) (*types.MsgReactivateVerifierResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, "request is required")
	}
	if _, err := m.v1C3Windows(ctx); err != nil {
		return nil, err
	}
	bond, err := m.v1C3OwnBond(ctx, req.OperatorAddress)
	if err != nil {
		return nil, err
	}
	if !bond.VerifierAutoSuspended {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, "the Verifier is not suspended")
	}
	height := sdkContextHeight(sdk.UnwrapSDKContext(ctx))
	if height < bond.VerifierSuspendedUntilHeight {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, fmt.Sprintf("the suspension runs until height %d", bond.VerifierSuspendedUntilHeight))
	}
	bond.VerifierAutoSuspended, bond.VerifierSuspendedUntilHeight = false, 0
	return &types.MsgReactivateVerifierResponse{}, m.k.WriteServiceBondValue(ctx, types.NewServiceBondKey(bond.OperatorAddress), bond)
}

// SwitchServiceRoleLock sets the operator's one-way role. It is refused
// while the operator has any open Worker or Verifier obligation (an active
// task, an unsettled batch, a V1 audit or penalty, an open panel seat or a
// suspension in force).
func (m msgServer) SwitchServiceRoleLock(ctx context.Context, req *types.MsgSwitchServiceRoleLock) (*types.MsgSwitchServiceRoleLockResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, "request is required")
	}
	if req.NewRole != types.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER && req.NewRole != types.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, "new_role must be WORKER or VERIFIER")
	}
	if _, err := m.v1C3Windows(ctx); err != nil {
		return nil, err
	}
	bond, err := m.v1C3OwnBond(ctx, req.OperatorAddress)
	if err != nil {
		return nil, err
	}
	if bond.RoleLock == req.NewRole {
		return &types.MsgSwitchServiceRoleLockResponse{}, nil
	}
	if m.k.workerSettlement == nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "the Task obligations view is unavailable")
	}
	open, err := m.k.workerSettlement.WorkerHasOpenObligations(ctx, bond.OperatorAddress)
	if err != nil {
		return nil, err
	}
	if open {
		return nil, errorsmod.Wrap(types.ErrInvalidServiceBond, "the operator has open obligations; settle them before switching role")
	}
	bond.RoleLock = req.NewRole
	return &types.MsgSwitchServiceRoleLockResponse{}, m.k.WriteServiceBondValue(ctx, types.NewServiceBondKey(bond.OperatorAddress), bond)
}

// v1C3BondToStore converts the C3 fields of a bond row to their stored form
// (addresses as codec bytes).
func (k Keeper) v1C3BondToStore(state types.ServiceBondState) (internaltypes.ServiceBondStoreState, error) {
	out := internaltypes.ServiceBondStoreState{
		RoleLock: int32(state.RoleLock), VerifierPaused: state.VerifierPaused, VerifierPauseChangedHeight: state.VerifierPauseChangedHeight,
		VerifierAutoSuspended: state.VerifierAutoSuspended, VerifierSuspendedUntilHeight: state.VerifierSuspendedUntilHeight,
		MaxConcurrentVerifications: state.MaxConcurrentVerifications,
	}
	var err error
	if state.StakeOwnerAddress != "" {
		if out.StakeOwnerAddress, err = k.accountAddressToStore("stake owner", state.StakeOwnerAddress, false); err != nil {
			return out, err
		}
	}
	if state.RevenueRecipientAddress != "" {
		if out.RevenueRecipientAddress, err = k.accountAddressToStore("revenue recipient", state.RevenueRecipientAddress, false); err != nil {
			return out, err
		}
	}
	for _, funder := range state.AuthorizedFunderAddresses {
		stored, err := k.accountAddressToStore("authorized funder", funder, false)
		if err != nil {
			return out, err
		}
		out.AuthorizedFunderAddresses = append(out.AuthorizedFunderAddresses, stored)
	}
	return out, nil
}

// v1C3BondFromStore is the inverse of v1C3BondToStore.
func (k Keeper) v1C3BondFromStore(stored internaltypes.ServiceBondStoreState) (types.ServiceBondState, error) {
	out := types.ServiceBondState{
		RoleLock: types.ServiceRoleLockV1(stored.RoleLock), VerifierPaused: stored.VerifierPaused,
		VerifierPauseChangedHeight: stored.VerifierPauseChangedHeight, VerifierAutoSuspended: stored.VerifierAutoSuspended,
		VerifierSuspendedUntilHeight: stored.VerifierSuspendedUntilHeight, MaxConcurrentVerifications: stored.MaxConcurrentVerifications,
	}
	var err error
	if len(stored.StakeOwnerAddress) != 0 {
		if out.StakeOwnerAddress, err = k.accountAddressFromStore("stake owner", stored.StakeOwnerAddress, false); err != nil {
			return out, err
		}
	}
	if len(stored.RevenueRecipientAddress) != 0 {
		if out.RevenueRecipientAddress, err = k.accountAddressFromStore("revenue recipient", stored.RevenueRecipientAddress, false); err != nil {
			return out, err
		}
	}
	for _, funder := range stored.AuthorizedFunderAddresses {
		text, err := k.accountAddressFromStore("authorized funder", funder, false)
		if err != nil {
			return out, err
		}
		out.AuthorizedFunderAddresses = append(out.AuthorizedFunderAddresses, text)
	}
	return out, nil
}
