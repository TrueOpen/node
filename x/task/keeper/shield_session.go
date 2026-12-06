package keeper

import (
	"bytes"
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

func (k Keeper) validateShieldedSessionCreate(ctx context.Context, req types.ShieldedSessionCreateRequest) (
	params types.TaskParamsV1,
	builderBytes []byte,
	ownerPubKey sdk.AccountI,
	ownerAccAddr sdk.AccAddress,
	ownerAddr string,
	initialDeposit uint64,
	adminReserve uint64,
	height uint64,
	err error,
) {
	params, err = k.Params.Get(ctx)
	if err != nil {
		return
	}
	if params.SchemaVersion < types.TaskParamsSchemaVersionV2 || !params.IsolatedSession.IsolatedSessionEnabled {
		err = types.ErrIsolatedSessionDisabled.Wrap("isolated sessions are disabled")
		return
	}
	if !params.IsolatedSession.HasFunderKind(types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL) {
		err = types.ErrIsolatedSessionFunderNotAllowed.Wrap("SHIELD_POOL funder kind is not enabled")
		return
	}

	initialDeposit, err = shared.ParseAmount(req.InitialDeposit)
	minimum, minErr := shared.ParseAmount(params.Session.SessionMinPrefund)
	if err != nil || minErr != nil || initialDeposit == 0 || minimum == 0 || initialDeposit < minimum {
		err = types.ErrSessionMinDeposit.Wrap("initial_deposit must meet session_min_prefund")
		return
	}
	adminReserve, err = shared.ParseAmount(req.AdminReserve)
	expectedReserve, expErr := shared.ParseAmount(params.IsolatedSession.IsolatedSessionAdminReserve)
	if err != nil || expErr != nil || expectedReserve == 0 || adminReserve != expectedReserve {
		err = types.ErrInvalidAdminReserve.Wrap("admin_reserve must equal isolated_session_admin_reserve")
		return
	}
	if len(req.RefundOwnerBinding) != types.Hash32Len {
		err = types.ErrInvalidRefundTarget.Wrap("refund_owner_binding must be 32 bytes")
		return
	}

	builderBytes, err = k.validateInitialBuilder(ctx, req.InitialBuilder)
	if err != nil {
		return
	}

	pubKey, accAddr, parseErr := types.ParseIsolatedOwnerPubKey(req.OwnerPubkey)
	if parseErr != nil {
		err = types.ErrInvalidIsolatedOwnerProof.Wrap(parseErr.Error())
		return
	}
	ownerAccAddr = accAddr
	ownerAddr, err = k.addressCodec.BytesToString(ownerAccAddr)
	if err != nil {
		err = types.ErrInvalidIsolatedOwnerProof.Wrap(err.Error())
		return
	}
	if k.bankKeeper.BlockedAddr(ownerAccAddr) {
		err = types.ErrInvalidIsolatedOwnerProof.Wrap("isolated owner address is blocked")
		return
	}

	// Permanent anti-replay across session close, pruning, and genesis export/import.
	if exists, checkErr := k.IsolatedOwnerAccounts.Has(ctx, types.AddrKey(ownerAccAddr)); checkErr != nil {
		err = checkErr
		return
	} else if exists {
		err = types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is already registered as an isolated owner")
		return
	}
	if hasNonce, checkErr := k.SessionNonce.Has(ctx, types.AddrKey(ownerAccAddr)); checkErr != nil {
		err = checkErr
		return
	} else if hasNonce {
		err = types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address already has session history")
		return
	}
	if hasOwned, checkErr := k.hasAnySessionByOwner(ctx, ownerAccAddr); checkErr != nil {
		err = checkErr
		return
	} else if hasOwned {
		err = types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address already owns an active session")
		return
	}
	if hasFunded, checkErr := k.hasAnySessionByFunder(ctx, ownerAccAddr); checkErr != nil {
		err = checkErr
		return
	} else if hasFunded {
		err = types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is an active session funder or refund target")
		return
	}
	if hasGasReimb, checkErr := k.hasAnyGasReimbursementFeePayer(ctx, ownerAccAddr); checkErr != nil {
		err = checkErr
		return
	} else if hasGasReimb {
		err = types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is referenced by a retained task gas reimbursement")
		return
	}

	existing := k.authKeeper.GetAccount(ctx, ownerAccAddr)
	if existing != nil {
		if _, isBase := existing.(*authtypes.BaseAccount); !isBase {
			err = types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is not a plain base account")
			return
		}
		if existing.GetPubKey() != nil || existing.GetSequence() != 0 {
			err = types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address already has a public key or nonzero sequence")
			return
		}
	}
	ownerPubKey = existing

	if err = k.requireAddressFreeOfProtocolRoles(ctx, ownerAccAddr, ownerAddr); err != nil {
		return
	}
	height, err = currentBlockHeight(ctx)
	if err != nil {
		return
	}
	if req.SessionKey != nil {
		if err = k.validateSessionKeyGrant(ctx, req.SessionKey, ownerAccAddr, height); err != nil {
			return
		}
	}

	proofInput := types.IsolatedSessionOwnerProofInput{
		ChainID:        sdk.UnwrapSDKContext(ctx).ChainID(),
		OwnerPubkey:    req.OwnerPubkey,
		OwnerAddress:   ownerAccAddr,
		FunderKind:     types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		FunderAccount:  nil,
		RefundKind:     types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
		RefundTarget:   req.RefundOwnerBinding,
		InitialBuilder: builderBytes,
		InitialDeposit: initialDeposit,
		AdminReserve:   adminReserve,
		SessionKey:     req.SessionKey,
	}
	if verifyErr := types.VerifyIsolatedSessionOwnerProof(pubKey, proofInput, req.OwnerProofSignature); verifyErr != nil {
		err = types.ErrInvalidIsolatedOwnerProof.Wrap(verifyErr.Error())
		return
	}
	return
}

// ValidateCreateShieldedIsolatedSession runs all cheap Task-side isolated session
// admission and owner-proof checks prior to Groth16 pairing verification.
func (k Keeper) ValidateCreateShieldedIsolatedSession(ctx context.Context, req types.ShieldedSessionCreateRequest) ([]byte, string, error) {
	_, builderBytes, _, _, ownerAddr, _, _, _, err := k.validateShieldedSessionCreate(ctx, req)
	if err != nil {
		return nil, "", err
	}
	return builderBytes, ownerAddr, nil
}

// CreateShieldedIsolatedSession opens a SHIELD_POOL-funded isolated session,
// funding admin_reserve from shield_pool to the fresh one-time owner account and
// initial_deposit from shield_pool to task_escrow.
func (k Keeper) CreateShieldedIsolatedSession(ctx context.Context, req types.ShieldedSessionCreateRequest) (types.ShieldedSessionCreateResult, error) {
	var result types.ShieldedSessionCreateResult
	_, _, existing, ownerAccAddr, ownerAddr, initialDeposit, adminReserve, height, err := k.validateShieldedSessionCreate(ctx, req)
	if err != nil {
		return result, err
	}
	pubKey, _, err := types.ParseIsolatedOwnerPubKey(req.OwnerPubkey)
	if err != nil {
		return result, types.ErrInvalidIsolatedOwnerProof.Wrap(err.Error())
	}

	const nonce = uint64(0)
	sessionID, err := DeriveSessionID(ownerAccAddr, nonce)
	if err != nil {
		return result, err
	}
	sessionKey, err := sessionStoreKey(sessionID)
	if err != nil {
		return result, err
	}
	if exists, err := k.Stream.Has(ctx, sessionKey); err != nil {
		return result, err
	} else if exists {
		return result, errorsmod.Wrap(types.ErrInvariantBroken, "derived session_id already exists")
	}

	if existing == nil {
		existing = k.authKeeper.NewAccountWithAddress(ctx, ownerAccAddr)
	}
	if err := existing.SetPubKey(pubKey); err != nil {
		return result, errorsmod.Wrap(types.ErrInvalidIsolatedOwnerProof, err.Error())
	}
	k.authKeeper.SetAccount(ctx, existing)

	// Transfer admin_reserve from shield_pool BEFORE registering owner in IsolatedOwnerAccounts.
	reserveCoins, err := k.sessionCoins(ctx, adminReserve)
	if err != nil {
		return result, err
	}
	if err := k.bankKeeper.SendCoinsFromModuleToAccount(ctx, shared.ShieldPoolModuleName, ownerAccAddr, reserveCoins); err != nil {
		return result, err
	}
	if err := k.IsolatedOwnerAccounts.Set(ctx, types.AddrKey(ownerAccAddr)); err != nil {
		return result, err
	}

	depositCoins, err := k.sessionCoins(ctx, initialDeposit)
	if err != nil {
		return result, err
	}
	if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, shared.ShieldPoolModuleName, shared.TaskEscrowModuleName, depositCoins); err != nil {
		return result, err
	}

	funder := &types.SessionFunderV1{
		Kind: types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
	}
	refundTarget := &types.SessionRefundTargetV1{
		Kind:        types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
		Destination: &types.SessionRefundTargetV1_NoteCommitment{NoteCommitment: bytes.Clone(req.RefundOwnerBinding)},
	}

	stream := types.StreamState{
		SessionId:             append([]byte(nil), sessionID...),
		OwnerUserAddress:      ownerAddr,
		LastActiveHeight:      height,
		Status:                types.SessionStatus_SESSION_STATUS_ACTIVE,
		SessionKeySpendCap:    shared.NewAmount(0),
		SessionKeySpent:       shared.NewAmount(0),
		Balance:               req.InitialDeposit,
		FrozenTotal:           shared.NewAmount(0),
		PendingWithdrawKind:   types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE,
		PendingWithdrawAmount: shared.NewAmount(0),
		BoundBuilder:          req.InitialBuilder,
		BoundChangeHeight:     height,
		XFunder:               &types.StreamState_Funder{Funder: funder},
		XRefundTarget:         &types.StreamState_RefundTarget{RefundTarget: refundTarget},
	}
	if req.SessionKey != nil {
		setSessionKey(&stream, req.SessionKey, height)
	}
	if err := k.PinSessionParams(ctx, sessionKey); err != nil {
		return result, err
	}
	if err := k.setStreamState(ctx, stream); err != nil {
		return result, err
	}
	if err := k.SessionByOwnerIndex.Set(ctx, types.NewSessionByOwnerKey(ownerAccAddr, sessionKey)); err != nil {
		return result, err
	}
	if err := k.WriteSessionNonce(ctx, ownerAddr, types.SessionNonceState{
		UserAddress:      ownerAddr,
		NextSessionNonce: nonce + 1,
	}); err != nil {
		return result, err
	}

	funderEventCopy := *funder
	if err := emitTypedEvent(ctx, &types.EventSessionCreated{
		SessionId:     sessionID,
		Owner:         ownerAddr,
		Nonce:         nonce,
		XFunder:       &types.EventSessionCreated_Funder{Funder: &funderEventCopy},
		XRefundTarget: &types.EventSessionCreated_RefundTarget{RefundTarget: cloneRefundTarget(refundTarget)},
		AdminReserve:  req.AdminReserve,
	}); err != nil {
		return result, err
	}
	funderDepositCopy := *funder
	if err := emitTypedEvent(ctx, &types.EventSessionDeposited{
		SessionId: sessionID,
		Owner:     ownerAddr,
		Amount:    req.InitialDeposit,
		Balance:   stream.Balance,
		XFunder:   &types.EventSessionDeposited_Funder{Funder: &funderDepositCopy},
	}); err != nil {
		return result, err
	}
	if err := emitTypedEvent(ctx, &types.EventSessionBuilderBound{
		SessionId:         sessionID,
		NewBuilder:        stream.BoundBuilder,
		Trigger:           types.SessionBuilderBoundTriggerV1_SESSION_BUILDER_BOUND_TRIGGER_V1_CREATE,
		BoundChangeHeight: height,
	}); err != nil {
		return result, err
	}
	if req.SessionKey != nil {
		if err := emitSessionKeyUpdated(ctx, stream); err != nil {
			return result, err
		}
	}

	return types.ShieldedSessionCreateResult{
		SessionID:    sessionID,
		OwnerAddress: ownerAddr,
		SessionNonce: nonce,
	}, nil
}

// GetShieldedSessionForDeposit validates that sessionID is an open SHIELD_POOL-funded
// isolated session with a SHIELD_NOTE refund target, checks that adding depositAmount
// stays within uint64 max, and returns its immutable refund_owner_binding.
func (k Keeper) GetShieldedSessionForDeposit(ctx context.Context, sessionID []byte, depositAmount shared.Amount) ([]byte, error) {
	key, err := sessionStoreKey(sessionID)
	if err != nil {
		return nil, err
	}
	stream, err := k.ReadStream(ctx, key)
	if err != nil {
		return nil, err
	}
	if stream.Status != types.SessionStatus_SESSION_STATUS_ACTIVE && stream.Status != types.SessionStatus_SESSION_STATUS_IDLE {
		return nil, errorsmod.Wrap(types.ErrInvalidSessionID, "session is closed")
	}
	if stream.PendingWithdrawKind == types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_CLOSE {
		return nil, types.ErrSessionWithdrawPending
	}
	funder := stream.GetFunder()
	if funder == nil || funder.Kind != types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL {
		return nil, types.ErrIsolatedSessionFunderNotAllowed.Wrap("target session is not SHIELD_POOL-funded")
	}
	refund := stream.GetRefundTarget()
	if refund == nil || refund.Kind != types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE || len(refund.GetNoteCommitment()) != types.Hash32Len {
		return nil, types.ErrInvalidRefundTarget.Wrap("target session does not have a valid SHIELD_NOTE refund target")
	}
	deposit, err := shared.ParseAmount(depositAmount)
	if err != nil || deposit == 0 {
		return nil, errorsmod.Wrap(types.ErrSessionMinDeposit, "deposit amount must be positive")
	}
	balance, err := shared.ParseAmount(stream.Balance)
	if err != nil {
		return nil, err
	}
	if _, overflow := shared.CheckedAddUint64(balance, deposit); overflow {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "resulting session balance exceeds uint64 maximum")
	}
	return bytes.Clone(refund.GetNoteCommitment()), nil
}

// DepositShieldedIsolatedSession moves depositAmount from shield_pool to task_escrow
// and credits the target SHIELD_POOL-funded isolated session.
func (k Keeper) DepositShieldedIsolatedSession(ctx context.Context, sessionID []byte, depositAmount shared.Amount) (shared.Amount, error) {
	if _, err := k.GetShieldedSessionForDeposit(ctx, sessionID, depositAmount); err != nil {
		return shared.Amount{}, err
	}
	key, err := sessionStoreKey(sessionID)
	if err != nil {
		return shared.Amount{}, err
	}
	stream, err := k.ReadStream(ctx, key)
	if err != nil {
		return shared.Amount{}, err
	}
	deposit, err := shared.ParseAmount(depositAmount)
	if err != nil {
		return shared.Amount{}, err
	}
	balance, err := shared.ParseAmount(stream.Balance)
	if err != nil {
		return shared.Amount{}, err
	}
	nextBalance, overflow := shared.CheckedAddUint64(balance, deposit)
	if overflow {
		return shared.Amount{}, errorsmod.Wrap(types.ErrInvariantBroken, "session balance overflow")
	}
	coins, err := k.sessionCoins(ctx, deposit)
	if err != nil {
		return shared.Amount{}, err
	}
	if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, shared.ShieldPoolModuleName, shared.TaskEscrowModuleName, coins); err != nil {
		return shared.Amount{}, err
	}
	previous := stream
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return shared.Amount{}, err
	}
	stream.Balance = shared.NewAmount(nextBalance)
	stream.LastActiveHeight = height
	stream.Status = types.SessionStatus_SESSION_STATUS_ACTIVE
	if err := k.replaceStreamState(ctx, previous, stream); err != nil {
		return shared.Amount{}, err
	}
	funderCopy := *stream.GetFunder()
	if err := emitTypedEvent(ctx, &types.EventSessionDeposited{
		SessionId: bytes.Clone(sessionID),
		Owner:     stream.OwnerUserAddress,
		Amount:    depositAmount,
		Balance:   stream.Balance,
		XFunder:   &types.EventSessionDeposited_Funder{Funder: &funderCopy},
	}); err != nil {
		return shared.Amount{}, err
	}
	return stream.Balance, nil
}
