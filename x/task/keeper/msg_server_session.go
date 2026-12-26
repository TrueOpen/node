package keeper

import (
	"bytes"
	"context"
	"errors"
	"math"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

func (m *msgServer) UpdateTaskParams(ctx context.Context, req *types.MsgUpdateTaskParams) (*types.MsgUpdateTaskParamsResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	authority, err := m.k.addressCodec.StringToBytes(req.Authority)
	if err != nil || !bytes.Equal(authority, m.k.authority) {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "authority does not match task authority")
	}
	current, err := m.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := req.Params.Validate(); err != nil {
		return nil, err
	}

	meta, err := m.k.GetTaskParamsMeta(ctx)
	if err != nil {
		return nil, err
	}
	if req.ExpectedVersion != meta.ParamsVersion {
		return nil, errorsmod.Wrapf(
			types.ErrTaskParamsVersionMismatch,
			"expected_version %d does not match current params_version %d",
			req.ExpectedVersion,
			meta.ParamsVersion,
		)
	}
	if req.Params.SchemaVersion < current.SchemaVersion {
		return nil, errorsmod.Wrapf(types.ErrTaskParamsRuntimeImmutable, "schema_version cannot downgrade from %d to %d", current.SchemaVersion, req.Params.SchemaVersion)
	}
	if field, changed := types.GenesisOnlyTaskParamsChanged(current, req.Params); changed {
		return nil, errorsmod.Wrap(types.ErrTaskParamsGenesisOnly, field)
	}
	if group, changed := types.RuntimeImmutableTaskParamsChanged(current, req.Params); changed {
		return nil, errorsmod.Wrap(types.ErrTaskParamsRuntimeImmutable, group)
	}
	if err := m.k.validateV1Switch(ctx, req.Params); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if !current.Verification.V1ProtocolEnabled && req.Params.Verification.V1ProtocolEnabled {
		// Switching the V1 protocol on: the model audit configurations must
		// meet the V1 rules (CHAINFIX1; checked here only, see
		// v1ValidateModelAuditConfigsForV1).
		if err := m.k.v1ValidateModelAuditConfigsForV1(ctx); err != nil {
			return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
		}
	}
	hubParams := m.k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx))
	windows, err := m.k.GetTaskSafetyWindows(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	nextWindows, err := taskSafetyWindowsFromParams(req.Params)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	windows = mergeTaskSafetyWindows(windows, nextWindows)
	if hubParams.BuilderSetUpdateLeadBlocks < windows.MinimumBuilderSetLeadBlocks {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, shared.ErrBuilderSetNoticeTooShort.Error())
	}
	if err := hubtypes.ValidateServiceUnbondingCoverage(
		hubParams.ServiceUnbondingPeriodBlocks,
		hubParams.UnbondingSlashSafetyMarginBlocks,
		hubtypes.ProfileChallengeOpenWindowMaxBlocks,
		windows.ChallengeResolveWindowBlocks,
		windows.EvidenceResponseWindowBlocks,
	); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if err := types.ValidateVerifyOpenClock(
		req.Params.Deadlines,
		hubParams.DeltaWBlocks,
		hubParams.OpenVerifyBuilderProposalWindowBlocks,
	); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if req.Params.Proposals.MaxCandidateUnionMembersPerStage > hubParams.CandidateSlotHardCapacity {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "candidate union cap exceeds Hub candidate slot capacity")
	}
	if err := types.ValidateSessionCloseHorizon(req.Params, hubtypes.ProfileChallengeOpenWindowMaxBlocks); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	newVersion, overflow := checkedAddUint64(meta.ParamsVersion, 1)
	if overflow {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "params_version overflow")
	}
	// Fee rule 4: a change of the shares or of the notice waits out the notice
	// in force; the rest of the update takes effect now.
	applied, pendingFee, err := m.k.scheduleFeeRuleV4Change(ctx, current, req.Params, newVersion)
	if err != nil {
		return nil, err
	}
	req.Params = applied
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	paramsHash, err := types.TaskParamsHashV1(sdkCtx.ChainID(), newVersion, req.Params)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	nextMeta := types.TaskParamsMetaState{
		ParamsVersion: newVersion,
		ParamsHash:    paramsHash,
		UpdatedHeight: uint64(sdkCtx.BlockHeight()),
	}
	if err := nextMeta.Validate(); err != nil {
		return nil, err
	}
	cacheCtx, commit := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	// Rows created under the version being replaced keep reading it from the history.
	if err := m.k.archiveParamsForUpdate(cache, meta.ParamsVersion, current); err != nil {
		return nil, err
	}
	// V1 protocol: a switch to V1 or a change of the period length under it
	// opens a new segment of the settlement period schedule.
	if err := m.k.v1OnParamsUpdate(cache, current, req.Params, uint64(sdkCtx.BlockHeight())); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if err := m.k.Params.Set(cache, req.Params); err != nil {
		return nil, err
	}
	if err := m.k.ParamsMeta.Set(cache, nextMeta); err != nil {
		return nil, err
	}
	if pendingFee != nil {
		if err := m.k.FeeV4.PendingFeeChange.Set(cache, *pendingFee); err != nil {
			return nil, err
		}
		if err := emitTypedEvent(cache, &types.EventTaskFeeChangeScheduled{
			ScheduledHeight: pendingFee.ScheduledHeight, EffectiveHeight: pendingFee.EffectiveHeight,
			ScheduledParamsVersion: pendingFee.ScheduledParamsVersion,
		}); err != nil {
			return nil, err
		}
	}
	if err := emitTypedEvent(cache, &types.EventTaskParamsUpdated{
		OldVersion: meta.ParamsVersion,
		NewVersion: newVersion,
		ParamsHash: append([]byte(nil), paramsHash...),
	}); err != nil {
		return nil, err
	}
	commit()
	return &types.MsgUpdateTaskParamsResponse{
		NewVersion: newVersion,
		ParamsHash: append([]byte(nil), paramsHash...),
		Status:     shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}

func (k Keeper) GetTaskParamsMeta(ctx context.Context) (types.TaskParamsMetaState, error) {
	meta, err := k.ParamsMeta.Get(ctx)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return types.TaskParamsMetaState{}, nil
		}
		return types.TaskParamsMetaState{}, err
	}
	return meta, nil
}

func (m *msgServer) CreateSession(ctx context.Context, req *types.MsgCreateSession) (*types.MsgCreateSessionResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	response, err := m.createSession(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return response, nil
}

func (m *msgServer) createSession(ctx context.Context, req *types.MsgCreateSession) (*types.MsgCreateSessionResponse, error) {
	ownerBytes, owner, err := m.k.canonicalAddress("signer_address", req.SignerAddress)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, err.Error())
	}
	if err := m.k.validateInitialSessionFunding(ctx, ownerBytes, req); err != nil {
		return nil, err
	}
	nonceState, err := m.k.ReadSessionNonce(ctx, owner)
	if err != nil {
		if !errors.Is(err, collections.ErrNotFound) {
			return nil, err
		}
		nonceState = types.SessionNonceState{UserAddress: owner}
	}
	if nonceState.UserAddress != "" && nonceState.UserAddress != owner {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "session nonce key does not match state owner")
	}
	nonce := nonceState.NextSessionNonce
	if nonce == math.MaxUint64 {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "session nonce exhausted")
	}
	sessionID, err := DeriveSessionID(ownerBytes, nonce)
	if err != nil {
		return nil, err
	}
	sessionKey, err := sessionStoreKey(sessionID)
	if err != nil {
		return nil, err
	}
	if exists, err := m.k.Stream.Has(ctx, sessionKey); err != nil {
		return nil, err
	} else if exists {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "derived session_id already exists")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	stream := types.StreamState{
		SessionId:          append([]byte(nil), sessionID...),
		OwnerUserAddress:   owner,
		LastActiveHeight:   height,
		Status:             types.SessionStatus_SESSION_STATUS_ACTIVE,
		SessionKeySpendCap: shared.NewAmount(0), SessionKeySpent: shared.NewAmount(0),
		Balance: shared.NewAmount(0), FrozenTotal: shared.NewAmount(0),
		PendingWithdrawKind:   types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE,
		PendingWithdrawAmount: shared.NewAmount(0), BoundBuilder: req.InitialBuilder, BoundChangeHeight: height,
	}
	if req.SessionKey != nil {
		if err := m.k.validateSessionKeyGrant(ctx, req.SessionKey, ownerBytes, height); err != nil {
			return nil, err
		}
		setSessionKey(&stream, req.SessionKey, height)
	}
	if err := m.k.depositSessionFunds(ctx, ownerBytes, &stream, req.InitialDeposit); err != nil {
		return nil, err
	}
	// Pinned before the first lifecycle index row is written: that row's key is
	// computed from this session's own TTLs.
	if err := m.k.PinSessionParams(ctx, sessionKey); err != nil {
		return nil, err
	}
	if err := m.k.setStreamState(ctx, stream); err != nil {
		return nil, err
	}
	if err := m.k.SessionByOwnerIndex.Set(ctx, types.NewSessionByOwnerKey(ownerBytes, sessionKey)); err != nil {
		return nil, err
	}
	nonceState.UserAddress = owner
	nonceState.NextSessionNonce = nonce + 1
	if err := m.k.WriteSessionNonce(ctx, owner, nonceState); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventSessionCreated{SessionId: sessionID, Owner: owner, Nonce: nonce, AdminReserve: shared.NewAmount(0)}); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventSessionDeposited{SessionId: sessionID, Owner: owner, Amount: req.InitialDeposit, Balance: stream.Balance}); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventSessionBuilderBound{SessionId: sessionID, NewBuilder: stream.BoundBuilder, Trigger: types.SessionBuilderBoundTriggerV1_SESSION_BUILDER_BOUND_TRIGGER_V1_CREATE, BoundChangeHeight: height}); err != nil {
		return nil, err
	}
	if req.SessionKey != nil {
		if err := emitSessionKeyUpdated(ctx, stream); err != nil {
			return nil, err
		}
	}
	return &types.MsgCreateSessionResponse{
		SessionId:    sessionID,
		SessionNonce: nonce,
		Status:       shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}

func (m *msgServer) CancelOrder(ctx context.Context, req *types.MsgCancelOrder) (*types.MsgCancelOrderResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidOrderSequence, "nil request")
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	response, err := m.cancelOrder(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return response, nil
}
