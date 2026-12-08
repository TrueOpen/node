package keeper

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

var _ hubtypes.IsolatedOwnerChecker = Keeper{}

type isolatedReserveSweepKey struct{}

func withIsolatedReserveSweepAllowance(ctx context.Context, ownerAddr sdk.AccAddress) context.Context {
	if len(ownerAddr) == 0 {
		return ctx
	}
	allowed := append(sdk.AccAddress(nil), ownerAddr...)
	sdkCtx := sdk.UnwrapSDKContext(ctx).WithValue(isolatedReserveSweepKey{}, allowed)
	return sdk.WrapSDKContext(sdkCtx)
}

// IsIsolatedReserveSweepAllowed reports whether ctx carries a module-internal
// terminal session close sweep allowance for moving remaining admin_reserve out
// of the one-time isolated session owner account into task_escrow.
func IsIsolatedReserveSweepAllowed(ctx context.Context, fromAddr, toAddr, taskEscrowAddr sdk.AccAddress) bool {
	if len(fromAddr) == 0 || !toAddr.Equals(taskEscrowAddr) {
		return false
	}
	var raw any
	if v := ctx.Value(sdk.SdkContextKey); v != nil {
		raw = v.(sdk.Context).Value(isolatedReserveSweepKey{})
	} else {
		raw = ctx.Value(isolatedReserveSweepKey{})
	}
	allowed, ok := raw.(sdk.AccAddress)
	return ok && len(allowed) > 0 && fromAddr.Equals(allowed)
}

// sweepIsolatedOwnerReserveToEscrow transfers any unused settlement-denom balance
// remaining in an isolated session's one-time owner account into task_escrow on
// terminal session close so it is merged into the session's final refund.
func (k Keeper) sweepIsolatedOwnerReserveToEscrow(ctx context.Context, stream types.StreamState, basePayout uint64) (uint64, error) {
	if stream.GetFunder() == nil {
		return 0, nil
	}
	ownerBytes, err := k.sessionAddressToStore("isolated session owner", stream.OwnerUserAddress)
	if err != nil {
		return 0, err
	}
	ownerAcc := sdk.AccAddress(ownerBytes)
	isIsolated, err := k.IsIsolatedOwnerAccount(ctx, ownerAcc)
	if err != nil || !isIsolated {
		return 0, err
	}
	denom := k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).BusinessDenom
	if denom == "" {
		return 0, fmt.Errorf("session reserve sweep requires a business denomination")
	}
	bal := k.bankKeeper.GetBalance(ctx, ownerAcc, denom)
	if !bal.Amount.IsPositive() {
		return 0, nil
	}
	maxAdd := ^uint64(0) - basePayout
	if maxAdd == 0 {
		return 0, nil
	}
	var sweepAmt uint64
	if bal.Amount.IsUint64() {
		sweepAmt = bal.Amount.Uint64()
	} else {
		sweepAmt = maxAdd
	}
	if sweepAmt > maxAdd {
		sweepAmt = maxAdd
	}
	if sweepAmt == 0 {
		return 0, nil
	}
	coins, err := k.sessionCoins(ctx, sweepAmt)
	if err != nil {
		return 0, err
	}
	sweepCtx := withIsolatedReserveSweepAllowance(ctx, ownerAcc)
	if err := k.bankKeeper.SendCoinsFromAccountToModule(sweepCtx, ownerAcc, shared.TaskEscrowModuleName, coins); err != nil {
		return 0, err
	}
	return sweepAmt, nil
}

func (m *msgServer) CreateIsolatedSession(ctx context.Context, req *types.MsgCreateIsolatedSession) (*types.MsgCreateIsolatedSessionResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	response, err := m.createIsolatedSession(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return response, nil
}

func (m *msgServer) createIsolatedSession(ctx context.Context, req *types.MsgCreateIsolatedSession) (*types.MsgCreateIsolatedSessionResponse, error) {
	params, err := m.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if params.SchemaVersion < types.TaskParamsSchemaVersionV2 || !params.IsolatedSession.IsolatedSessionEnabled {
		return nil, types.ErrIsolatedSessionDisabled.Wrap("isolated sessions are disabled")
	}
	if !params.IsolatedSession.HasFunderKind(types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT) {
		return nil, types.ErrIsolatedSessionFunderNotAllowed.Wrap("ACCOUNT funder kind is not enabled")
	}

	funderBytes, funderAddr, err := m.k.canonicalAddress("funder_address", req.FunderAddress)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, err.Error())
	}
	if restricted, err := m.k.IsIsolatedOwnerAccount(ctx, sdk.AccAddress(funderBytes)); err != nil {
		return nil, err
	} else if restricted {
		return nil, types.ErrIsolatedOwnerAccountRestricted.Wrap("isolated owner account cannot fund another isolated session")
	}

	initialDeposit, err := shared.ParseAmount(req.InitialDeposit)
	minimum, minErr := shared.ParseAmount(params.Session.SessionMinPrefund)
	if err != nil || minErr != nil || initialDeposit == 0 || minimum == 0 || initialDeposit < minimum {
		return nil, types.ErrSessionMinDeposit.Wrap("initial_deposit must meet session_min_prefund")
	}

	adminReserve, err := shared.ParseAmount(req.AdminReserve)
	expectedReserve, expErr := shared.ParseAmount(params.IsolatedSession.IsolatedSessionAdminReserve)
	if err != nil || expErr != nil || expectedReserve == 0 || adminReserve != expectedReserve {
		return nil, types.ErrInvalidAdminReserve.Wrap("admin_reserve must equal isolated_session_admin_reserve")
	}

	if req.RefundTarget.Kind != types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT {
		return nil, types.ErrInvalidRefundTarget.Wrap("ACCOUNT-funded isolated session requires ACCOUNT refund_target")
	}
	refundBranch, ok := req.RefundTarget.Destination.(*types.SessionRefundTargetV1_AccountAddress)
	if !ok || refundBranch == nil {
		return nil, types.ErrInvalidRefundTarget.Wrap("ACCOUNT refund_target must select account_address")
	}
	refundBytes, refundAddr, err := m.k.canonicalAddress("refund_target.account_address", refundBranch.AccountAddress)
	if err != nil {
		return nil, types.ErrInvalidRefundTarget.Wrap(err.Error())
	}
	if refundAddr != funderAddr {
		return nil, types.ErrInvalidRefundTarget.Wrap("refund_target.account_address must equal funder_address")
	}
	if m.k.bankKeeper.BlockedAddr(sdk.AccAddress(refundBytes)) {
		return nil, types.ErrInvalidRefundTarget.Wrap("refund_target address is blocked")
	}

	builderBytes, err := m.k.validateInitialBuilder(ctx, req.InitialBuilder)
	if err != nil {
		return nil, err
	}

	ownerPubKey, ownerAccAddr, err := types.ParseIsolatedOwnerPubKey(req.OwnerPubkey)
	if err != nil {
		return nil, types.ErrInvalidIsolatedOwnerProof.Wrap(err.Error())
	}
	ownerAddr, err := m.k.addressCodec.BytesToString(ownerAccAddr)
	if err != nil {
		return nil, types.ErrInvalidIsolatedOwnerProof.Wrap(err.Error())
	}
	if bytes.Equal(ownerAccAddr, funderBytes) {
		return nil, types.ErrInvalidIsolatedOwnerProof.Wrap("isolated owner address must differ from funder_address")
	}
	if m.k.bankKeeper.BlockedAddr(ownerAccAddr) {
		return nil, types.ErrInvalidIsolatedOwnerProof.Wrap("isolated owner address is blocked")
	}

	// Permanent anti-replay across session close, pruning, and genesis export/import.
	if exists, err := m.k.IsolatedOwnerAccounts.Has(ctx, types.AddrKey(ownerAccAddr)); err != nil {
		return nil, err
	} else if exists {
		return nil, types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is already registered as an isolated owner")
	}
	if hasNonce, err := m.k.SessionNonce.Has(ctx, types.AddrKey(ownerAccAddr)); err != nil {
		return nil, err
	} else if hasNonce {
		return nil, types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address already has session history")
	}
	if hasOwned, err := m.k.hasAnySessionByOwner(ctx, ownerAccAddr); err != nil {
		return nil, err
	} else if hasOwned {
		return nil, types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address already owns an active session")
	}
	if hasFunded, err := m.k.hasAnySessionByFunder(ctx, ownerAccAddr); err != nil {
		return nil, err
	} else if hasFunded {
		return nil, types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is an active session funder or refund target")
	}
	if hasGasReimb, err := m.k.hasAnyGasReimbursementFeePayer(ctx, ownerAccAddr); err != nil {
		return nil, err
	} else if hasGasReimb {
		return nil, types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is referenced by a retained task gas reimbursement")
	}

	existing := m.k.authKeeper.GetAccount(ctx, ownerAccAddr)
	if existing != nil {
		if _, isBase := existing.(*authtypes.BaseAccount); !isBase {
			return nil, types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is not a plain base account")
		}
		if existing.GetPubKey() != nil || existing.GetSequence() != 0 {
			return nil, types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address already has a public key or nonzero sequence")
		}
	}
	if err := m.k.requireAddressFreeOfProtocolRoles(ctx, ownerAccAddr, ownerAddr); err != nil {
		return nil, err
	}

	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	if req.SessionKey != nil {
		if err := m.k.validateSessionKeyGrant(ctx, req.SessionKey, ownerAccAddr, height); err != nil {
			return nil, err
		}
		if bytes.Equal(req.SessionKey.SessionKey, funderBytes) {
			return nil, errorsmod.Wrap(types.ErrSessionKeyInvalid, "session_key must differ from funder_address")
		}
	}

	proofInput := types.IsolatedSessionOwnerProofInput{
		ChainID:        sdk.UnwrapSDKContext(ctx).ChainID(),
		OwnerPubkey:    req.OwnerPubkey,
		OwnerAddress:   ownerAccAddr,
		FunderKind:     types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		FunderAccount:  funderBytes,
		RefundKind:     types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		RefundTarget:   refundBytes,
		InitialBuilder: builderBytes,
		InitialDeposit: initialDeposit,
		AdminReserve:   adminReserve,
		SessionKey:     req.SessionKey,
	}
	if err := types.VerifyIsolatedSessionOwnerProof(ownerPubKey, proofInput, req.OwnerProofSignature); err != nil {
		return nil, types.ErrInvalidIsolatedOwnerProof.Wrap(err.Error())
	}

	if err := m.k.ensureActiveSessionQuota(ctx, funderBytes, params.Session.MaxActiveSessionsPerAccount); err != nil {
		return nil, err
	}

	const nonce = uint64(0)
	sessionID, err := DeriveSessionID(ownerAccAddr, nonce)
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

	// Initialize or adopt the one-time owner account and bind its public key.
	if existing == nil {
		existing = m.k.authKeeper.NewAccountWithAddress(ctx, ownerAccAddr)
	}
	if err := existing.SetPubKey(ownerPubKey); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidIsolatedOwnerProof, err.Error())
	}
	m.k.authKeeper.SetAccount(ctx, existing)

	// Transfer admin_reserve BEFORE registering the owner in IsolatedOwnerAccounts
	// so the bank send-restriction guard allows this initial funding atomically and
	// blocks every subsequent incoming or outgoing non-fee transfer.
	reserveCoins, err := m.k.sessionCoins(ctx, adminReserve)
	if err != nil {
		return nil, err
	}
	if err := m.k.bankKeeper.SendCoins(ctx, sdk.AccAddress(funderBytes), ownerAccAddr, reserveCoins); err != nil {
		return nil, err
	}
	if err := m.k.IsolatedOwnerAccounts.Set(ctx, types.AddrKey(ownerAccAddr)); err != nil {
		return nil, err
	}

	funder := &types.SessionFunderV1{
		Kind:           types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		AccountAddress: funderAddr,
	}
	refundTarget := &types.SessionRefundTargetV1{
		Kind:        types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		Destination: &types.SessionRefundTargetV1_AccountAddress{AccountAddress: refundAddr},
	}

	stream := types.StreamState{
		SessionId:             append([]byte(nil), sessionID...),
		OwnerUserAddress:      ownerAddr,
		LastActiveHeight:      height,
		Status:                types.SessionStatus_SESSION_STATUS_ACTIVE,
		SessionKeySpendCap:    shared.NewAmount(0),
		SessionKeySpent:       shared.NewAmount(0),
		Balance:               shared.NewAmount(0),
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
	if err := m.k.depositSessionFunds(ctx, funderBytes, &stream, req.InitialDeposit); err != nil {
		return nil, err
	}
	if err := m.k.PinSessionParams(ctx, sessionKey); err != nil {
		return nil, err
	}
	if err := m.k.setStreamState(ctx, stream); err != nil {
		return nil, err
	}
	if err := m.k.SessionByOwnerIndex.Set(ctx, types.NewSessionByOwnerKey(ownerAccAddr, sessionKey)); err != nil {
		return nil, err
	}
	if err := m.k.SessionByFunderIndex.Set(ctx, types.NewSessionByFunderKey(funderBytes, sessionKey)); err != nil {
		return nil, err
	}
	if err := m.k.WriteSessionNonce(ctx, ownerAddr, types.SessionNonceState{
		UserAddress:      ownerAddr,
		NextSessionNonce: nonce + 1,
	}); err != nil {
		return nil, err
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
		return nil, err
	}
	funderDepositCopy := *funder
	if err := emitTypedEvent(ctx, &types.EventSessionDeposited{
		SessionId: sessionID,
		Owner:     ownerAddr,
		Amount:    req.InitialDeposit,
		Balance:   stream.Balance,
		XFunder:   &types.EventSessionDeposited_Funder{Funder: &funderDepositCopy},
	}); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventSessionBuilderBound{
		SessionId:         sessionID,
		NewBuilder:        stream.BoundBuilder,
		Trigger:           types.SessionBuilderBoundTriggerV1_SESSION_BUILDER_BOUND_TRIGGER_V1_CREATE,
		BoundChangeHeight: height,
	}); err != nil {
		return nil, err
	}
	if req.SessionKey != nil {
		if err := emitSessionKeyUpdated(ctx, stream); err != nil {
			return nil, err
		}
	}

	return &types.MsgCreateIsolatedSessionResponse{
		SessionId:    sessionID,
		OwnerAddress: ownerAddr,
		SessionNonce: nonce,
		Status:       shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}

func (k Keeper) removeSessionByFunderIndex(ctx context.Context, funder string, sessionKey types.SessionStoreKey) error {
	raw, err := k.sessionAddressToStore("session funder index", funder)
	if err != nil {
		return err
	}
	key := types.NewSessionByFunderKey(raw, sessionKey)
	has, err := k.SessionByFunderIndex.Has(ctx, key)
	if err != nil || !has {
		return err
	}
	return k.SessionByFunderIndex.Remove(ctx, key)
}

func (k Keeper) exportIsolatedOwnerAccounts(ctx context.Context) ([]string, error) {
	iter, err := k.IsolatedOwnerAccounts.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	accounts := []string{}
	for ; iter.Valid(); iter.Next() {
		raw, err := iter.Key()
		if err != nil {
			return nil, err
		}
		addr, err := k.sessionAddressFromStore("isolated owner account", raw)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, addr)
	}
	return accounts, nil
}

func cloneRefundTarget(src *types.SessionRefundTargetV1) *types.SessionRefundTargetV1 {
	if src == nil {
		return nil
	}
	out := &types.SessionRefundTargetV1{Kind: src.Kind}
	switch d := src.Destination.(type) {
	case *types.SessionRefundTargetV1_AccountAddress:
		out.Destination = &types.SessionRefundTargetV1_AccountAddress{AccountAddress: d.AccountAddress}
	case *types.SessionRefundTargetV1_NoteCommitment:
		out.Destination = &types.SessionRefundTargetV1_NoteCommitment{NoteCommitment: bytes.Clone(d.NoteCommitment)}
	}
	return out
}

func sameStreamIsolation(a, b types.StreamState) bool {
	fa, fb := a.GetFunder(), b.GetFunder()
	if (fa == nil) != (fb == nil) {
		return false
	}
	if fa != nil && (fa.Kind != fb.Kind || fa.AccountAddress != fb.AccountAddress) {
		return false
	}
	ra, rb := a.GetRefundTarget(), b.GetRefundTarget()
	if (ra == nil) != (rb == nil) {
		return false
	}
	if ra != nil {
		if ra.Kind != rb.Kind || ra.GetAccountAddress() != rb.GetAccountAddress() || !bytes.Equal(ra.GetNoteCommitment(), rb.GetNoteCommitment()) {
			return false
		}
	}
	return true
}

func setUniqueIsolatedOwnerAccount(ctx context.Context, k Keeper, address string) error {
	raw, err := k.sessionAddressToStore("isolated owner account", address)
	if err != nil {
		return err
	}
	has, err := k.IsolatedOwnerAccounts.Has(ctx, raw)
	if err != nil {
		return err
	}
	if has {
		return fmt.Errorf("duplicate isolated owner account")
	}
	return k.IsolatedOwnerAccounts.Set(ctx, raw)
}

func (k Keeper) requireAddressFreeOfProtocolRoles(ctx context.Context, ownerAccAddr sdk.AccAddress, ownerAddr string) error {
	if k.stakingKeeper != nil {
		if _, err := k.stakingKeeper.GetValidator(ctx, sdk.ValAddress(ownerAccAddr)); err == nil {
			return types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is a registered validator operator")
		} else if !errors.Is(err, stakingtypes.ErrNoValidatorFound) {
			return err
		}
	}
	if hasVoteKey, err := k.AnchorVoteKey.Has(ctx, ownerAccAddr); err != nil {
		return err
	} else if hasVoteKey {
		return types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address has a registered anchor vote delegation")
	}
	requireGasForIteratorOpen(ctx, isolatedIteratorOpenMinGas)
	iter, err := k.AnchorVoteKey.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		row, err := iter.Value()
		if err != nil {
			return err
		}
		if row.VoteAddress == ownerAddr {
			return types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is a registered anchor vote key")
		}
	}
	if checker, ok := k.hubKeeper.(types.HubParticipantAddressChecker); ok {
		used, err := checker.IsRegisteredParticipantOrServiceAddress(ctx, ownerAccAddr)
		if err != nil {
			return err
		}
		if used {
			return types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is already bound to a hub participant or service role")
		}
	}
	if k.distrWithdrawChecker != nil {
		used, err := k.distrWithdrawChecker.IsDistributionWithdrawAddress(ctx, ownerAccAddr)
		if err != nil {
			return err
		}
		if used {
			return types.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is registered as a distribution withdraw address")
		}
	}
	return nil
}

// isolatedIteratorOpenMinGas bounds the first-seek flat + key/value gas charged
// inside gaskv.Store.Iterator before returning the iterator to callers. Ensuring
// at least this much gas remains before opening an iterator guarantees that an
// OutOfGas panic happens prior to creating any underlying Pebble/IAVL iterator.
const isolatedIteratorOpenMinGas = uint64(1024)

func requireGasForIteratorOpen(ctx context.Context, minGas uint64) {
	gm := sdk.UnwrapSDKContext(ctx).GasMeter()
	if gm == nil || gm.Limit() == 0 {
		return
	}
	if gm.GasRemaining() < minGas {
		gm.ConsumeGas(minGas, "iterator_open_guard")
	}
}

func (k Keeper) hasAnySessionByOwner(ctx context.Context, addr []byte) (bool, error) {
	requireGasForIteratorOpen(ctx, isolatedIteratorOpenMinGas)
	iter, err := k.SessionByOwnerIndex.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](addr))
	if err != nil {
		return false, err
	}
	defer iter.Close()
	return iter.Valid(), nil
}

func (k Keeper) hasAnySessionByFunder(ctx context.Context, addr []byte) (bool, error) {
	requireGasForIteratorOpen(ctx, isolatedIteratorOpenMinGas)
	iter, err := k.SessionByFunderIndex.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](addr))
	if err != nil {
		return false, err
	}
	defer iter.Close()
	return iter.Valid(), nil
}

func (k Keeper) hasAnyGasReimbursementFeePayer(ctx context.Context, addr []byte) (bool, error) {
	requireGasForIteratorOpen(ctx, isolatedIteratorOpenMinGas)
	iter, err := k.GasReimbursementByFeePayerIndex.Iterate(ctx, collections.NewPrefixedQuadRange[types.AddrKey, types.Hash32Key, types.Hash32Key, uint32](addr))
	if err != nil {
		return false, err
	}
	defer iter.Close()
	return iter.Valid(), nil
}
