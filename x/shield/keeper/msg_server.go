package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
)

type msgServer struct {
	k Keeper
}

// NewMsgServerImpl returns an implementation of the shield MsgServer interface.
func NewMsgServerImpl(keeper Keeper) types.MsgServer {
	return &msgServer{k: keeper}
}

var _ types.MsgServer = (*msgServer)(nil)

func (m *msgServer) UpdateShieldParams(ctx context.Context, req *types.MsgUpdateShieldParams) (*types.MsgUpdateShieldParamsResponse, error) {
	if req == nil {
		return nil, types.ErrInvalidParams.Wrap("nil request")
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	resp, err := m.updateShieldParams(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return resp, nil
}

func (m *msgServer) updateShieldParams(ctx context.Context, req *types.MsgUpdateShieldParams) (*types.MsgUpdateShieldParamsResponse, error) {
	if req.Authority != m.k.GetAuthority() {
		return nil, types.ErrInvalidAuthority.Wrapf("expected %s, got %s", m.k.GetAuthority(), req.Authority)
	}
	meta, err := m.k.ParamsMeta.Get(ctx)
	if err != nil {
		return nil, err
	}
	if req.ExpectedVersion != meta.ParamsVersion {
		return nil, types.ErrParamsVersionMismatch.Wrapf("expected version %d, current %d", req.ExpectedVersion, meta.ParamsVersion)
	}
	if err := types.ValidateShieldParams(req.Params); err != nil {
		return nil, err
	}
	newVersion, overflow := shared.CheckedAddUint64(meta.ParamsVersion, 1)
	if overflow {
		return nil, types.ErrInvariantBroken.Wrap("shield params version overflow")
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	paramsHash, err := types.ShieldParamsHashV1(sdkCtx.ChainID(), newVersion, req.Params)
	if err != nil {
		return nil, err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	newMeta := types.ShieldParamsMetaState{
		ParamsVersion: newVersion,
		ParamsHash:    paramsHash,
		UpdatedHeight: height,
	}
	hist := types.ShieldParamsHistoryState{
		ParamsVersion: newVersion,
		Params:        req.Params,
		ParamsHash:    bytes.Clone(paramsHash),
		UpdatedHeight: height,
	}
	if err := m.k.Params.Set(ctx, req.Params); err != nil {
		return nil, err
	}
	if err := m.k.ParamsMeta.Set(ctx, newMeta); err != nil {
		return nil, err
	}
	if err := m.k.ParamsHistory.Set(ctx, newVersion, hist); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventShieldParamsUpdated{
		OldVersion: meta.ParamsVersion,
		NewVersion: newVersion,
		ParamsHash: bytes.Clone(paramsHash),
	}); err != nil {
		return nil, err
	}
	return &types.MsgUpdateShieldParamsResponse{
		NewVersion: newVersion,
		ParamsHash: paramsHash,
		Status:     shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}

func (m *msgServer) UpdateShieldCircuitStatus(ctx context.Context, req *types.MsgUpdateShieldCircuitStatus) (*types.MsgUpdateShieldCircuitStatusResponse, error) {
	if req == nil {
		return nil, types.ErrInvalidCircuit.Wrap("nil request")
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	resp, err := m.updateShieldCircuitStatus(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return resp, nil
}

func (m *msgServer) updateShieldCircuitStatus(ctx context.Context, req *types.MsgUpdateShieldCircuitStatus) (*types.MsgUpdateShieldCircuitStatusResponse, error) {
	if req.Authority != m.k.GetAuthority() {
		return nil, types.ErrInvalidAuthority.Wrapf("expected %s, got %s", m.k.GetAuthority(), req.Authority)
	}
	rec, err := m.k.Circuits.Get(ctx, req.CircuitVersion)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, types.ErrInvalidCircuit.Wrapf("circuit_version %d not found", req.CircuitVersion)
	}
	if err != nil {
		return nil, err
	}
	if err := types.ValidateCircuitStatusForKind(rec.Kind, req.Status); err != nil {
		return nil, err
	}
	oldStatus := rec.Status
	supportsWithdrawOnly := rec.Kind == types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW ||
		rec.Kind == types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT
	allowed := false
	switch oldStatus {
	case types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE:
		allowed = req.Status == types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_DISABLED ||
			(supportsWithdrawOnly &&
				req.Status == types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY)
	case types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY:
		allowed = supportsWithdrawOnly &&
			req.Status == types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_DISABLED
	}
	if !allowed {
		return nil, types.ErrInvalidCircuit.Wrapf("illegal circuit status transition %s -> %s for kind %s", oldStatus, req.Status, rec.Kind)
	}
	rec.Status = req.Status
	if err := m.k.Circuits.Set(ctx, rec.CircuitVersion, rec); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventShieldCircuitStatusUpdated{
		CircuitVersion: rec.CircuitVersion,
		OldStatus:      oldStatus,
		NewStatus:      req.Status,
	}); err != nil {
		return nil, err
	}
	return &types.MsgUpdateShieldCircuitStatusResponse{
		CircuitVersion: rec.CircuitVersion,
		Status:         req.Status,
		MutationStatus: shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}

func (m *msgServer) DepositShield(ctx context.Context, req *types.MsgDepositShield) (*types.MsgDepositShieldResponse, error) {
	if req == nil {
		return nil, types.ErrInvalidAmount.Wrap("nil request")
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	resp, err := m.depositShield(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return resp, nil
}

func (m *msgServer) depositShield(ctx context.Context, req *types.MsgDepositShield) (*types.MsgDepositShieldResponse, error) {
	params, err := m.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if params.ShieldPaused {
		return nil, types.ErrShieldPaused
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	hasActiveCircuit, err := m.k.hasActiveWithdrawalCircuit(ctx, height)
	if err != nil {
		return nil, err
	}
	if !hasActiveCircuit {
		return nil, types.ErrCircuitNotActive.Wrap("shield deposits require at least one active withdrawal-capable circuit")
	}
	depBytes, depAddr, err := m.k.canonicalAddress("depositor_address", req.DepositorAddress)
	if err != nil {
		return nil, err
	}
	if m.k.bankKeeper.BlockedAddr(sdk.AccAddress(depBytes)) {
		return nil, types.ErrInvalidAddress.Wrap("depositor_address is blocked")
	}
	amount, err := shared.ParseAmount(req.Amount)
	if err != nil || amount == 0 {
		return nil, types.ErrInvalidAmount.Wrap("deposit amount must be positive")
	}
	if !params.HasDenomination(amount) {
		return nil, types.ErrInvalidDenomination.Wrapf("amount %d is not in shield_denominations", amount)
	}
	if _, err := types.ValidateCanonicalFrBytes(req.NoteSecretCommitment); err != nil {
		return nil, err
	}
	if uint32(len(req.EncryptedMemo)) > params.MaxEncryptedMemoBytes {
		return nil, types.ErrInvalidMemo.Wrapf("encrypted_memo exceeds max_encrypted_memo_bytes (%d)", params.MaxEncryptedMemoBytes)
	}

	poolCap, err := shared.ParseAmount(params.ShieldPoolCap)
	if err != nil {
		return nil, err
	}
	poolBal, err := m.k.getPoolBalanceTotal(ctx)
	if err != nil {
		return nil, err
	}
	nextPoolBal, overflow := shared.CheckedAddUint64(poolBal, amount)
	if overflow || (poolCap > 0 && nextPoolBal > poolCap) {
		return nil, types.ErrPoolCapExceeded.Wrapf("deposit would bring pool balance to %d exceeding cap %d", nextPoolBal, poolCap)
	}

	depCap, err := shared.ParseAmount(params.ShieldDepositCapPerAddress)
	if err != nil {
		return nil, err
	}
	var prevDep uint64
	if existing, err := m.k.DepositorTotals.Get(ctx, depBytes); err == nil {
		prevDep, err = shared.ParseAmount(existing.TotalDeposited)
		if err != nil {
			return nil, err
		}
	} else if !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	nextDep, overflow := shared.CheckedAddUint64(prevDep, amount)
	if overflow || (depCap > 0 && nextDep > depCap) {
		return nil, types.ErrDepositorCapExceeded.Wrapf("cumulative deposits %d exceed per-address cap %d", nextDep, depCap)
	}

	ownerBinding, err := types.DeriveOwnerBinding(depBytes, req.NoteSecretCommitment)
	if err != nil {
		return nil, err
	}
	noteCommitment, err := types.DeriveNoteCommitment(amount, ownerBinding, nil)
	if err != nil {
		return nil, err
	}
	if types.IsZero32(noteCommitment) {
		return nil, types.ErrInvalidCommitment.Wrap("derived note_commitment must be nonzero")
	}

	tree, err := m.k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.checkTreeCapacity(ctx, tree, 1, 0); err != nil {
		return nil, err
	}

	coins, err := m.k.shieldCoins(ctx, amount)
	if err != nil {
		return nil, err
	}
	if err := m.k.bankKeeper.SendCoinsFromAccountToModule(ctx, sdk.AccAddress(depBytes), types.PoolModuleName, coins); err != nil {
		return nil, err
	}
	if err := m.k.PoolBalanceTotal.Set(ctx, shared.NewAmount(nextPoolBal)); err != nil {
		return nil, err
	}
	if err := m.k.DepositorTotals.Set(ctx, depBytes, types.ShieldDepositorTotalV1{
		DepositorAddress: depAddr,
		TotalDeposited:   shared.NewAmount(nextDep),
	}); err != nil {
		return nil, err
	}

	leafIndex, newRoot, err := m.k.insertLeaf(ctx, params, noteCommitment, req.EncryptedMemo, nil)
	if err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventShieldDeposited{
		DepositorAddress: depAddr,
		Amount:           req.Amount,
		LeafIndex:        leafIndex,
		NoteCommitment:   noteCommitment,
		NewRoot:          newRoot,
	}); err != nil {
		return nil, err
	}
	return &types.MsgDepositShieldResponse{
		LeafIndex:      leafIndex,
		NoteCommitment: noteCommitment,
		NewRoot:        newRoot,
		Status:         shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}

type spendAdmission struct {
	params     types.ShieldParamsV1
	circuit    types.ShieldCircuitRecordV1
	height     uint64
	rootFr     fr.Element
	nullifiers []fr.Element
	relayFee   uint64
}

func (m *msgServer) prepareSpendAdmission(
	ctx context.Context,
	expectedKind types.ShieldCircuitKindV1,
	circuitVersion uint32,
	proofBytes []byte,
	merkleRoot []byte,
	nullifiers [][]byte,
	relayFeeAmt shared.Amount,
) (spendAdmission, error) {
	return m.prepareSpendAdmissionWithDustSweep(
		ctx,
		expectedKind,
		circuitVersion,
		proofBytes,
		merkleRoot,
		nullifiers,
		relayFeeAmt,
		false,
	)
}

func (m *msgServer) prepareSpendAdmissionWithDustSweep(
	ctx context.Context,
	expectedKind types.ShieldCircuitKindV1,
	circuitVersion uint32,
	proofBytes []byte,
	merkleRoot []byte,
	nullifiers [][]byte,
	relayFeeAmt shared.Amount,
	allowDustSweep bool,
) (spendAdmission, error) {
	var out spendAdmission
	params, err := m.k.Params.Get(ctx)
	if err != nil {
		return out, err
	}
	if params.ShieldPaused {
		return out, types.ErrShieldPaused
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return out, err
	}
	rec, err := m.k.Circuits.Get(ctx, circuitVersion)
	if errors.Is(err, collections.ErrNotFound) {
		return out, types.ErrInvalidCircuit.Wrapf("circuit_version %d not found", circuitVersion)
	}
	if err != nil {
		return out, err
	}
	if rec.Kind != expectedKind && rec.Kind != types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT {
		return out, types.ErrInvalidCircuit.Wrapf("circuit_version %d kind %s does not match %s", circuitVersion, rec.Kind, expectedKind)
	}
	if height < rec.ActivatedHeight {
		return out, types.ErrCircuitNotActive.Wrapf("circuit_version %d activates at height %d (current %d)", circuitVersion, rec.ActivatedHeight, height)
	}
	switch rec.Status {
	case types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE:
	case types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY:
		if expectedKind != types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW {
			return out, types.ErrCircuitNotActive.Wrap("WITHDRAW_ONLY circuit is not usable for non-withdraw actions")
		}
	default:
		return out, types.ErrCircuitNotActive.Wrapf("circuit_version %d status %s is disabled", circuitVersion, rec.Status)
	}

	if len(proofBytes) != types.ProofSize {
		return out, types.ErrInvalidProof.Wrapf("proof must be %d bytes, got %d", types.ProofSize, len(proofBytes))
	}
	rootFr, err := types.ValidateCanonicalFrBytes(merkleRoot)
	if err != nil {
		return out, types.ErrInvalidRoot.Wrap(err.Error())
	}
	if err := m.k.checkRootSpendable(ctx, params, merkleRoot); err != nil {
		return out, err
	}

	if len(nullifiers) != int(rec.InputCount) {
		return out, types.ErrInvalidFieldElement.Wrapf("expected %d nullifiers, got %d", rec.InputCount, len(nullifiers))
	}
	nfFrs := make([]fr.Element, len(nullifiers))
	seen := make(map[string]struct{}, len(nullifiers))
	for i, nf := range nullifiers {
		el, err := types.ValidateCanonicalFrBytes(nf)
		if err != nil {
			return out, types.ErrInvalidFieldElement.Wrapf("nullifiers[%d]: %v", i, err)
		}
		key := string(nf)
		if _, dup := seen[key]; dup {
			return out, types.ErrDuplicateNullifier.Wrapf("duplicate nullifier at index %d", i)
		}
		seen[key] = struct{}{}
		spent, err := m.k.Nullifiers.Has(ctx, nf)
		if err != nil {
			return out, err
		}
		if spent {
			return out, types.ErrNullifierAlreadySpent.Wrapf("nullifier[%d] already spent", i)
		}
		nfFrs[i] = el
	}

	relayFee, err := shared.ParseAmount(relayFeeAmt)
	if err != nil {
		return out, types.ErrInvalidAmount.Wrapf("relay_fee: %v", err)
	}
	relayMax, err := shared.ParseAmount(params.ShieldRelayFeeMax)
	if err != nil {
		return out, err
	}
	maxRelayFee := relayMax
	if allowDustSweep {
		minDenom, err := params.MinDenomination()
		if err != nil {
			return out, err
		}
		sum, overflow := shared.CheckedAddUint64(relayMax, minDenom-1)
		if overflow {
			maxRelayFee = ^uint64(0)
		} else {
			maxRelayFee = sum
		}
	}
	if relayFee > maxRelayFee {
		return out, types.ErrRelayFeeExceeded.Wrapf("relay_fee %d exceeds max allowed relay_fee %d", relayFee, maxRelayFee)
	}
	if allowDustSweep && rec.Status == types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE && relayFee > 0 {
		quantStep, err := params.RelayFeeQuantizationStep()
		if err != nil {
			return out, err
		}
		if quantStep > 1 && relayFee%quantStep != 0 {
			return out, types.ErrInvalidAmount.Wrapf(
				"dust-sweep relay_fee %d must be quantized to fixed bucket step %d while circuit is ACTIVE (anti-fingerprinting S-4)",
				relayFee, quantStep,
			)
		}
	}

	out = spendAdmission{
		params:     params,
		circuit:    rec,
		height:     height,
		rootFr:     rootFr,
		nullifiers: nfFrs,
		relayFee:   relayFee,
	}
	return out, nil
}

func (m *msgServer) verifySpendProof(ctx context.Context, adm spendAdmission, proofBytes []byte, publicInputs []fr.Element) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if adm.params.ProofVerifyGasCost > 0 && sdkCtx.GasMeter() != nil {
		sdkCtx.GasMeter().ConsumeGas(adm.params.ProofVerifyGasCost, "shield_groth16_verify")
	}
	vk, err := m.k.getVerifyingKey(adm.circuit)
	if err != nil {
		return err
	}
	proof, err := types.DecodeProof(proofBytes)
	if err != nil {
		return err
	}
	return types.VerifyGroth16(vk, proof, publicInputs)
}

func (m *msgServer) markNullifiersSpent(ctx context.Context, nullifiers [][]byte, height uint64) error {
	for _, nf := range nullifiers {
		entry := types.ShieldNullifierEntryV1{
			Nullifier:   bytes.Clone(nf),
			SpentHeight: height,
		}
		if err := m.k.Nullifiers.Set(ctx, nf, entry); err != nil {
			return err
		}
	}
	return nil
}

func validateChangeCommitmentAndMemo(changeCommitment, changeMemo []byte, maxMemoBytes uint32) (changeFr fr.Element, hasChange bool, err error) {
	changeFr, err = types.ValidateCanonicalFrBytes(changeCommitment)
	if err != nil {
		return changeFr, false, types.ErrInvalidCommitment.Wrapf("change_commitment: %v", err)
	}
	if types.IsZero32(changeCommitment) {
		if len(changeMemo) != 0 {
			return changeFr, false, types.ErrInvalidMemo.Wrap("change_encrypted_memo must be empty when change_commitment is zero")
		}
		return changeFr, false, nil
	}
	if uint32(len(changeMemo)) > maxMemoBytes {
		return changeFr, false, types.ErrInvalidMemo.Wrapf("change_encrypted_memo exceeds max_encrypted_memo_bytes (%d)", maxMemoBytes)
	}
	return changeFr, true, nil
}

func (m *msgServer) CreateShieldedSession(ctx context.Context, req *types.MsgCreateShieldedSession) (*types.MsgCreateShieldedSessionResponse, error) {
	if req == nil {
		return nil, types.ErrInvalidSession.Wrap("nil request")
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	resp, err := m.createShieldedSession(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return resp, nil
}

func (m *msgServer) createShieldedSession(ctx context.Context, req *types.MsgCreateShieldedSession) (*types.MsgCreateShieldedSessionResponse, error) {
	adm, err := m.prepareSpendAdmission(
		ctx,
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION,
		req.CircuitVersion,
		req.Proof,
		req.MerkleRoot,
		req.Nullifiers,
		req.RelayFee,
	)
	if err != nil {
		return nil, err
	}
	relayerBytes, relayerAddr, err := m.k.requireActiveRelayer(ctx, req.RelayerAddress)
	if err != nil {
		return nil, err
	}
	initialDeposit, err := shared.ParseAmount(req.InitialDeposit)
	if err != nil || initialDeposit == 0 {
		return nil, types.ErrInvalidAmount.Wrap("initial_deposit must be positive")
	}
	if !adm.params.HasDenomination(initialDeposit) {
		return nil, types.ErrInvalidDenomination.Wrapf("initial_deposit %d is not in shield_denominations", initialDeposit)
	}
	adminReserve, err := shared.ParseAmount(req.AdminReserve)
	if err != nil || adminReserve == 0 {
		return nil, types.ErrInvalidAmount.Wrap("admin_reserve must be positive")
	}
	changeFr, hasChange, err := validateChangeCommitmentAndMemo(req.ChangeCommitment, req.ChangeEncryptedMemo, adm.params.MaxEncryptedMemoBytes)
	if err != nil {
		return nil, err
	}
	refundBindingFr, err := types.ValidateCanonicalFrBytes(req.RefundOwnerBinding)
	if err != nil || types.IsZero32(req.RefundOwnerBinding) {
		return nil, types.ErrInvalidCommitment.Wrap("refund_owner_binding must be a nonzero canonical BN254 Fr scalar")
	}
	if uint32(len(req.RefundEncryptedMemo)) > adm.params.MaxEncryptedMemoBytes {
		return nil, types.ErrInvalidMemo.Wrapf("refund_encrypted_memo exceeds max_encrypted_memo_bytes (%d)", adm.params.MaxEncryptedMemoBytes)
	}

	var changeLeaves uint64
	if hasChange {
		changeLeaves = 1
	}
	tree, err := m.k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.checkTreeCapacity(ctx, tree, changeLeaves, 1); err != nil {
		return nil, err
	}

	// Pre-validate Task isolated session rules and strict low-S owner proof BEFORE Groth16 pairing.
	createReq := types.ShieldedSessionCreateRequest{
		OwnerPubkey:         req.OwnerPubkey,
		OwnerProofSignature: req.OwnerProofSignature,
		InitialBuilder:      req.InitialBuilder,
		SessionKey:          req.SessionKey,
		InitialDeposit:      req.InitialDeposit,
		AdminReserve:        req.AdminReserve,
		RefundOwnerBinding:  req.RefundOwnerBinding,
	}
	initialBuilderBytes, _, err := m.k.taskKeeper.ValidateCreateShieldedIsolatedSession(ctx, createReq)
	if err != nil {
		return nil, err
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	_, bindingFrBytes, err := types.ShieldCreateSessionBindingV1(types.ShieldCreateSessionBindingInput{
		ChainID:             sdkCtx.ChainID(),
		CircuitVersion:      req.CircuitVersion,
		RelayerAddress:      relayerBytes,
		OwnerPubkey:         req.OwnerPubkey,
		InitialBuilder:      initialBuilderBytes,
		SessionKey:          req.SessionKey,
		RefundOwnerBinding:  req.RefundOwnerBinding,
		InitialDeposit:      initialDeposit,
		AdminReserve:        adminReserve,
		RelayFee:            adm.relayFee,
		ChangeCommitment:    req.ChangeCommitment,
		ChangeEncryptedMemo: req.ChangeEncryptedMemo,
		RefundEncryptedMemo: req.RefundEncryptedMemo,
	})
	if err != nil {
		return nil, err
	}
	bindingFr, err := types.ValidateCanonicalFrBytes(bindingFrBytes)
	if err != nil {
		return nil, err
	}

	sessionOutflow, overflow := shared.CheckedAddUint64(initialDeposit, adminReserve)
	if overflow {
		return nil, types.ErrInvalidAmount.Wrap("session funding outflow overflow")
	}

	var publicInputs []fr.Element
	if adm.circuit.Kind == types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT {
		publicInputs, err = types.BuildUniversalJoinSplitPublicInputs(
			adm.rootFr,
			adm.nullifiers,
			changeFr,
			fr.Element{},
			sessionOutflow,
			adm.relayFee,
			refundBindingFr,
			types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION,
			bindingFr,
		)
		if err != nil {
			return nil, err
		}
	} else {
		// V1 public input order: [merkle_root, nullifiers..., initial_deposit, admin_reserve, relay_fee, change_commitment, refund_owner_binding, binding_hash_fr]
		publicInputs = make([]fr.Element, 0, len(adm.nullifiers)+7)
		publicInputs = append(publicInputs, adm.rootFr)
		publicInputs = append(publicInputs, adm.nullifiers...)
		publicInputs = append(publicInputs,
			types.Uint64ToFr(initialDeposit),
			types.Uint64ToFr(adminReserve),
			types.Uint64ToFr(adm.relayFee),
			changeFr,
			refundBindingFr,
			bindingFr,
		)
	}

	if err := m.verifySpendProof(ctx, adm, req.Proof, publicInputs); err != nil {
		return nil, err
	}

	totalOutflow, overflow := shared.CheckedAddUint64(sessionOutflow, adm.relayFee)
	if overflow {
		return nil, types.ErrInvalidAmount.Wrap("session funding outflow overflow")
	}

	if err := m.markNullifiersSpent(ctx, req.Nullifiers, adm.height); err != nil {
		return nil, err
	}
	if _, err := m.k.subPoolBalance(ctx, totalOutflow); err != nil {
		return nil, err
	}
	if adm.relayFee > 0 {
		feeCoins, err := m.k.shieldCoins(ctx, adm.relayFee)
		if err != nil {
			return nil, err
		}
		if err := m.k.bankKeeper.SendCoinsFromModuleToAccount(ctx, types.PoolModuleName, sdk.AccAddress(relayerBytes), feeCoins); err != nil {
			return nil, err
		}
	}

	created, err := m.k.taskKeeper.CreateShieldedIsolatedSession(ctx, createReq)
	if err != nil {
		return nil, err
	}

	// Reserve one close leaf slot for this open shielded session.
	tree, err = m.k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	tree.ReservedCloseLeafSlots++
	if err := m.k.Tree.Set(ctx, tree); err != nil {
		return nil, err
	}

	if err := m.k.SessionRefundStates.Set(ctx, created.SessionID, types.ShieldSessionRefundStateV1{
		SessionId:           bytes.Clone(created.SessionID),
		NextPayoutSeq:       1,
		RefundEncryptedMemo: bytes.Clone(req.RefundEncryptedMemo),
	}); err != nil {
		return nil, err
	}

	var changeLeafIdx *uint64
	newRoot := bytes.Clone(tree.CurrentRoot)
	if hasChange {
		idx, root, err := m.k.insertLeaf(ctx, adm.params, req.ChangeCommitment, req.ChangeEncryptedMemo, nil)
		if err != nil {
			return nil, err
		}
		changeLeafIdx = &idx
		newRoot = root
	}

	event := &types.EventShieldSessionCreated{
		RelayerAddress:     relayerAddr,
		CircuitVersion:     req.CircuitVersion,
		SessionId:          bytes.Clone(created.SessionID),
		OwnerAddress:       created.OwnerAddress,
		Nullifiers:         cloneByteSlices(req.Nullifiers),
		InitialDeposit:     req.InitialDeposit,
		AdminReserve:       req.AdminReserve,
		RelayFee:           req.RelayFee,
		ChangeCommitment:   bytes.Clone(req.ChangeCommitment),
		RefundOwnerBinding: bytes.Clone(req.RefundOwnerBinding),
		NewRoot:            bytes.Clone(newRoot),
	}
	resp := &types.MsgCreateShieldedSessionResponse{
		SessionId:    created.SessionID,
		OwnerAddress: created.OwnerAddress,
		SessionNonce: created.SessionNonce,
		NewRoot:      newRoot,
		Status:       shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}
	if changeLeafIdx != nil {
		event.XChangeLeafIndex = &types.EventShieldSessionCreated_ChangeLeafIndex{ChangeLeafIndex: *changeLeafIdx}
		resp.XChangeLeafIndex = &types.MsgCreateShieldedSessionResponse_ChangeLeafIndex{ChangeLeafIndex: *changeLeafIdx}
	}
	if err := emitTypedEvent(ctx, event); err != nil {
		return nil, err
	}
	return resp, nil
}

func (m *msgServer) DepositShieldedSession(ctx context.Context, req *types.MsgDepositShieldedSession) (*types.MsgDepositShieldedSessionResponse, error) {
	if req == nil {
		return nil, types.ErrInvalidSession.Wrap("nil request")
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	resp, err := m.depositShieldedSession(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return resp, nil
}

func (m *msgServer) depositShieldedSession(ctx context.Context, req *types.MsgDepositShieldedSession) (*types.MsgDepositShieldedSessionResponse, error) {
	adm, err := m.prepareSpendAdmission(
		ctx,
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION,
		req.CircuitVersion,
		req.Proof,
		req.MerkleRoot,
		req.Nullifiers,
		req.RelayFee,
	)
	if err != nil {
		return nil, err
	}
	relayerBytes, relayerAddr, err := m.k.requireActiveRelayer(ctx, req.RelayerAddress)
	if err != nil {
		return nil, err
	}
	depositAmount, err := shared.ParseAmount(req.DepositAmount)
	if err != nil || depositAmount == 0 {
		return nil, types.ErrInvalidAmount.Wrap("deposit_amount must be positive")
	}
	if !adm.params.HasDenomination(depositAmount) {
		return nil, types.ErrInvalidDenomination.Wrapf("deposit_amount %d is not in shield_denominations", depositAmount)
	}
	changeFr, hasChange, err := validateChangeCommitmentAndMemo(req.ChangeCommitment, req.ChangeEncryptedMemo, adm.params.MaxEncryptedMemoBytes)
	if err != nil {
		return nil, err
	}
	var changeLeaves uint64
	if hasChange {
		changeLeaves = 1
	}
	tree, err := m.k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.checkTreeCapacity(ctx, tree, changeLeaves, 0); err != nil {
		return nil, err
	}

	// Read immutable refund_owner_binding from the target session and verify uint64 balance cap BEFORE pairing.
	refundOwnerBinding, err := m.k.taskKeeper.GetShieldedSessionForDeposit(ctx, req.SessionId, req.DepositAmount)
	if err != nil {
		return nil, err
	}
	refundBindingFr, err := types.ValidateCanonicalFrBytes(refundOwnerBinding)
	if err != nil || types.IsZero32(refundOwnerBinding) {
		return nil, types.ErrInvariantBroken.Wrap("session refund_owner_binding is invalid")
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	_, bindingFrBytes, err := types.ShieldDepositSessionBindingV1(types.ShieldDepositSessionBindingInput{
		ChainID:             sdkCtx.ChainID(),
		CircuitVersion:      req.CircuitVersion,
		RelayerAddress:      relayerBytes,
		SessionID:           req.SessionId,
		RefundOwnerBinding:  refundOwnerBinding,
		DepositAmount:       depositAmount,
		RelayFee:            adm.relayFee,
		ChangeCommitment:    req.ChangeCommitment,
		ChangeEncryptedMemo: req.ChangeEncryptedMemo,
	})
	if err != nil {
		return nil, err
	}
	bindingFr, err := types.ValidateCanonicalFrBytes(bindingFrBytes)
	if err != nil {
		return nil, err
	}

	var publicInputs []fr.Element
	if adm.circuit.Kind == types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT {
		publicInputs, err = types.BuildUniversalJoinSplitPublicInputs(
			adm.rootFr,
			adm.nullifiers,
			changeFr,
			fr.Element{},
			depositAmount,
			adm.relayFee,
			refundBindingFr,
			types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION,
			bindingFr,
		)
		if err != nil {
			return nil, err
		}
	} else {
		// V1 public input order: [merkle_root, nullifiers..., deposit_amount, relay_fee, change_commitment, refund_owner_binding, binding_hash_fr]
		publicInputs = make([]fr.Element, 0, len(adm.nullifiers)+6)
		publicInputs = append(publicInputs, adm.rootFr)
		publicInputs = append(publicInputs, adm.nullifiers...)
		publicInputs = append(publicInputs,
			types.Uint64ToFr(depositAmount),
			types.Uint64ToFr(adm.relayFee),
			changeFr,
			refundBindingFr,
			bindingFr,
		)
	}

	if err := m.verifySpendProof(ctx, adm, req.Proof, publicInputs); err != nil {
		return nil, err
	}

	totalOutflow, overflow := shared.CheckedAddUint64(depositAmount, adm.relayFee)
	if overflow {
		return nil, types.ErrInvalidAmount.Wrap("session top-up outflow overflow")
	}
	if err := m.markNullifiersSpent(ctx, req.Nullifiers, adm.height); err != nil {
		return nil, err
	}
	if _, err := m.k.subPoolBalance(ctx, totalOutflow); err != nil {
		return nil, err
	}
	if adm.relayFee > 0 {
		feeCoins, err := m.k.shieldCoins(ctx, adm.relayFee)
		if err != nil {
			return nil, err
		}
		if err := m.k.bankKeeper.SendCoinsFromModuleToAccount(ctx, types.PoolModuleName, sdk.AccAddress(relayerBytes), feeCoins); err != nil {
			return nil, err
		}
	}

	newBalance, err := m.k.taskKeeper.DepositShieldedIsolatedSession(ctx, req.SessionId, req.DepositAmount)
	if err != nil {
		return nil, err
	}

	var changeLeafIdx *uint64
	newRoot := bytes.Clone(tree.CurrentRoot)
	if hasChange {
		idx, root, err := m.k.insertLeaf(ctx, adm.params, req.ChangeCommitment, req.ChangeEncryptedMemo, nil)
		if err != nil {
			return nil, err
		}
		changeLeafIdx = &idx
		newRoot = root
	}

	event := &types.EventShieldSessionDeposited{
		RelayerAddress:   relayerAddr,
		CircuitVersion:   req.CircuitVersion,
		SessionId:        bytes.Clone(req.SessionId),
		Nullifiers:       cloneByteSlices(req.Nullifiers),
		DepositAmount:    req.DepositAmount,
		RelayFee:         req.RelayFee,
		ChangeCommitment: bytes.Clone(req.ChangeCommitment),
		NewRoot:          bytes.Clone(newRoot),
	}
	resp := &types.MsgDepositShieldedSessionResponse{
		Balance: newBalance,
		NewRoot: newRoot,
		Status:  shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}
	if changeLeafIdx != nil {
		event.XChangeLeafIndex = &types.EventShieldSessionDeposited_ChangeLeafIndex{ChangeLeafIndex: *changeLeafIdx}
		resp.XChangeLeafIndex = &types.MsgDepositShieldedSessionResponse_ChangeLeafIndex{ChangeLeafIndex: *changeLeafIdx}
	}
	if err := emitTypedEvent(ctx, event); err != nil {
		return nil, err
	}
	return resp, nil
}

func (m *msgServer) MergeSplitShield(ctx context.Context, req *types.MsgMergeSplitShield) (*types.MsgMergeSplitShieldResponse, error) {
	if req == nil {
		return nil, types.ErrInvalidCommitment.Wrap("nil request")
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	resp, err := m.mergeSplitShield(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return resp, nil
}

func (m *msgServer) mergeSplitShield(ctx context.Context, req *types.MsgMergeSplitShield) (*types.MsgMergeSplitShieldResponse, error) {
	adm, err := m.prepareSpendAdmission(
		ctx,
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT,
		req.CircuitVersion,
		req.Proof,
		req.MerkleRoot,
		req.Nullifiers,
		req.RelayFee,
	)
	if err != nil {
		return nil, err
	}
	relayerBytes, relayerAddr, err := m.k.requireActiveRelayer(ctx, req.RelayerAddress)
	if err != nil {
		return nil, err
	}
	if len(req.OutputCommitments) != int(adm.circuit.OutputCount) {
		return nil, types.ErrInvalidCommitment.Wrapf("expected %d output_commitments, got %d", adm.circuit.OutputCount, len(req.OutputCommitments))
	}
	if len(req.EncryptedMemos) != 0 && len(req.EncryptedMemos) != len(req.OutputCommitments) {
		return nil, types.ErrInvalidMemo.Wrap("encrypted_memos must be empty or match output_commitments length")
	}

	outFrs := make([]fr.Element, len(req.OutputCommitments))
	var nonzeroCount uint64
	for i, cm := range req.OutputCommitments {
		el, err := types.ValidateCanonicalFrBytes(cm)
		if err != nil {
			return nil, types.ErrInvalidCommitment.Wrapf("output_commitments[%d]: %v", i, err)
		}
		outFrs[i] = el
		if types.IsZero32(cm) {
			if len(req.EncryptedMemos) > 0 && len(req.EncryptedMemos[i]) != 0 {
				return nil, types.ErrInvalidMemo.Wrapf("encrypted_memos[%d] must be empty for zero commitment", i)
			}
		} else {
			nonzeroCount++
			if len(req.EncryptedMemos) > 0 && uint32(len(req.EncryptedMemos[i])) > adm.params.MaxEncryptedMemoBytes {
				return nil, types.ErrInvalidMemo.Wrapf("encrypted_memos[%d] exceeds max_encrypted_memo_bytes (%d)", i, adm.params.MaxEncryptedMemoBytes)
			}
		}
	}
	if nonzeroCount == 0 {
		return nil, types.ErrInvalidCommitment.Wrap("at least one output_commitment must be nonzero")
	}

	tree, err := m.k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.checkTreeCapacity(ctx, tree, nonzeroCount, 0); err != nil {
		return nil, err
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	_, bindingFrBytes, err := types.ShieldMergeSplitBindingV1(types.ShieldMergeSplitBindingInput{
		ChainID:           sdkCtx.ChainID(),
		CircuitVersion:    req.CircuitVersion,
		RelayerAddress:    relayerBytes,
		OutputCommitments: req.OutputCommitments,
		RelayFee:          adm.relayFee,
		EncryptedMemos:    req.EncryptedMemos,
	})
	if err != nil {
		return nil, err
	}
	bindingFr, err := types.ValidateCanonicalFrBytes(bindingFrBytes)
	if err != nil {
		return nil, err
	}

	var publicInputs []fr.Element
	if adm.circuit.Kind == types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT {
		publicInputs, err = types.BuildUniversalJoinSplitPublicInputs(
			adm.rootFr,
			adm.nullifiers,
			outFrs[0],
			outFrs[1],
			0,
			adm.relayFee,
			fr.Element{},
			types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT,
			bindingFr,
		)
		if err != nil {
			return nil, err
		}
	} else {
		// V1 public input order: [merkle_root, nullifiers..., output_commitments..., relay_fee, binding_hash_fr]
		publicInputs = make([]fr.Element, 0, len(adm.nullifiers)+len(outFrs)+3)
		publicInputs = append(publicInputs, adm.rootFr)
		publicInputs = append(publicInputs, adm.nullifiers...)
		publicInputs = append(publicInputs, outFrs...)
		publicInputs = append(publicInputs, types.Uint64ToFr(adm.relayFee), bindingFr)
	}

	if err := m.verifySpendProof(ctx, adm, req.Proof, publicInputs); err != nil {
		return nil, err
	}

	if err := m.markNullifiersSpent(ctx, req.Nullifiers, adm.height); err != nil {
		return nil, err
	}
	if adm.relayFee > 0 {
		if _, err := m.k.subPoolBalance(ctx, adm.relayFee); err != nil {
			return nil, err
		}
		feeCoins, err := m.k.shieldCoins(ctx, adm.relayFee)
		if err != nil {
			return nil, err
		}
		if err := m.k.bankKeeper.SendCoinsFromModuleToAccount(ctx, types.PoolModuleName, sdk.AccAddress(relayerBytes), feeCoins); err != nil {
			return nil, err
		}
	}

	batchItems := make([]leafInsertItem, 0, nonzeroCount)
	outputSlots := make([]uint32, 0, nonzeroCount)
	for i, cm := range req.OutputCommitments {
		if types.IsZero32(cm) {
			continue
		}
		var memo []byte
		if len(req.EncryptedMemos) > 0 {
			memo = req.EncryptedMemos[i]
		}
		batchItems = append(batchItems, leafInsertItem{
			commitment:    cm,
			encryptedMemo: memo,
		})
		outputSlots = append(outputSlots, uint32(i))
	}
	leafIndices, newRoot, err := m.k.insertLeavesBatch(ctx, adm.params, batchItems)
	if err != nil {
		return nil, err
	}
	inserted := make([]types.ShieldInsertedLeafV1, len(batchItems))
	for i := range batchItems {
		inserted[i] = types.ShieldInsertedLeafV1{
			OutputSlot:     outputSlots[i],
			LeafIndex:      leafIndices[i],
			NoteCommitment: bytes.Clone(batchItems[i].commitment),
		}
	}

	if err := emitTypedEvent(ctx, &types.EventShieldMergedSplit{
		RelayerAddress: relayerAddr,
		CircuitVersion: req.CircuitVersion,
		Nullifiers:     cloneByteSlices(req.Nullifiers),
		InsertedLeaves: inserted,
		RelayFee:       req.RelayFee,
		NewRoot:        bytes.Clone(newRoot),
	}); err != nil {
		return nil, err
	}
	return &types.MsgMergeSplitShieldResponse{
		InsertedLeaves: inserted,
		NewRoot:        newRoot,
		Status:         shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}

func (m *msgServer) WithdrawShield(ctx context.Context, req *types.MsgWithdrawShield) (*types.MsgWithdrawShieldResponse, error) {
	if req == nil {
		return nil, types.ErrInvalidAmount.Wrap("nil request")
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	resp, err := m.withdrawShield(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	commit()
	return resp, nil
}

func (m *msgServer) withdrawShield(ctx context.Context, req *types.MsgWithdrawShield) (*types.MsgWithdrawShieldResponse, error) {
	allowDustSweep := false
	if types.IsZero32(req.ChangeCommitment) {
		_, signerCanonical, sErr := m.k.canonicalAddress("signer_address", req.SignerAddress)
		_, recipCanonical, rErr := m.k.canonicalAddress("recipient_address", req.RecipientAddress)
		if sErr == nil && rErr == nil && signerCanonical != recipCanonical {
			allowDustSweep = true
		}
	}
	adm, err := m.prepareSpendAdmissionWithDustSweep(
		ctx,
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
		req.CircuitVersion,
		req.Proof,
		req.MerkleRoot,
		req.Nullifiers,
		req.RelayFee,
		allowDustSweep,
	)
	if err != nil {
		return nil, err
	}
	signerBytes, signerAddr, err := m.k.canonicalAddress("signer_address", req.SignerAddress)
	if err != nil {
		return nil, err
	}
	recipientBytes, recipientAddr, err := m.k.canonicalAddress("recipient_address", req.RecipientAddress)
	if err != nil {
		return nil, err
	}
	if m.k.bankKeeper.BlockedAddr(sdk.AccAddress(recipientBytes)) {
		return nil, types.ErrInvalidAddress.Wrap("recipient_address is blocked")
	}
	if signerAddr == recipientAddr {
		if adm.relayFee != 0 {
			return nil, types.ErrRelayFeeExceeded.Wrap("relay_fee must be 0 when recipient signs withdrawal directly")
		}
	} else {
		if _, _, err := m.k.requireActiveRelayer(ctx, signerAddr); err != nil {
			return nil, err
		}
	}

	withdrawAmount, err := shared.ParseAmount(req.WithdrawAmount)
	if err != nil || withdrawAmount == 0 {
		return nil, types.ErrInvalidAmount.Wrap("withdraw_amount must be positive")
	}
	if !adm.params.HasDenomination(withdrawAmount) {
		return nil, types.ErrInvalidDenomination.Wrapf("withdraw_amount %d is not in shield_denominations", withdrawAmount)
	}
	changeFr, hasChange, err := validateChangeCommitmentAndMemo(req.ChangeCommitment, req.ChangeEncryptedMemo, adm.params.MaxEncryptedMemoBytes)
	if err != nil {
		return nil, err
	}
	var changeLeaves uint64
	if hasChange {
		changeLeaves = 1
	}
	tree, err := m.k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.checkTreeCapacity(ctx, tree, changeLeaves, 0); err != nil {
		return nil, err
	}

	recipientFrBytes, err := types.AddressToFr(recipientBytes)
	if err != nil {
		return nil, err
	}
	recipientFr, err := types.ValidateCanonicalFrBytes(recipientFrBytes)
	if err != nil {
		return nil, err
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	_, bindingFrBytes, err := types.ShieldWithdrawBindingV1(types.ShieldWithdrawBindingInput{
		ChainID:             sdkCtx.ChainID(),
		CircuitVersion:      req.CircuitVersion,
		SignerAddress:       signerBytes,
		RecipientAddress:    recipientBytes,
		WithdrawAmount:      withdrawAmount,
		RelayFee:            adm.relayFee,
		ChangeCommitment:    req.ChangeCommitment,
		ChangeEncryptedMemo: req.ChangeEncryptedMemo,
	})
	if err != nil {
		return nil, err
	}
	bindingFr, err := types.ValidateCanonicalFrBytes(bindingFrBytes)
	if err != nil {
		return nil, err
	}

	var publicInputs []fr.Element
	if adm.circuit.Kind == types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT {
		publicInputs, err = types.BuildUniversalJoinSplitPublicInputs(
			adm.rootFr,
			adm.nullifiers,
			changeFr,
			fr.Element{},
			withdrawAmount,
			adm.relayFee,
			recipientFr,
			types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
			bindingFr,
		)
		if err != nil {
			return nil, err
		}
	} else {
		// V1 public input order: [merkle_root, nullifiers..., recipient_addr_fr, withdraw_amount, relay_fee, change_commitment, binding_hash_fr]
		publicInputs = make([]fr.Element, 0, len(adm.nullifiers)+6)
		publicInputs = append(publicInputs, adm.rootFr)
		publicInputs = append(publicInputs, adm.nullifiers...)
		publicInputs = append(publicInputs,
			recipientFr,
			types.Uint64ToFr(withdrawAmount),
			types.Uint64ToFr(adm.relayFee),
			changeFr,
			bindingFr,
		)
	}

	if err := m.verifySpendProof(ctx, adm, req.Proof, publicInputs); err != nil {
		return nil, err
	}

	totalOutflow, overflow := shared.CheckedAddUint64(withdrawAmount, adm.relayFee)
	if overflow {
		return nil, types.ErrInvalidAmount.Wrap("withdrawal outflow overflow")
	}
	if err := m.markNullifiersSpent(ctx, req.Nullifiers, adm.height); err != nil {
		return nil, err
	}
	if _, err := m.k.subPoolBalance(ctx, totalOutflow); err != nil {
		return nil, err
	}

	withdrawCoins, err := m.k.shieldCoins(ctx, withdrawAmount)
	if err != nil {
		return nil, err
	}
	if err := m.k.bankKeeper.SendCoinsFromModuleToAccount(ctx, types.PoolModuleName, sdk.AccAddress(recipientBytes), withdrawCoins); err != nil {
		return nil, err
	}
	if adm.relayFee > 0 {
		feeCoins, err := m.k.shieldCoins(ctx, adm.relayFee)
		if err != nil {
			return nil, err
		}
		if err := m.k.bankKeeper.SendCoinsFromModuleToAccount(ctx, types.PoolModuleName, sdk.AccAddress(signerBytes), feeCoins); err != nil {
			return nil, err
		}
	}

	var changeLeafIdx *uint64
	newRoot := bytes.Clone(tree.CurrentRoot)
	if hasChange {
		idx, root, err := m.k.insertLeaf(ctx, adm.params, req.ChangeCommitment, req.ChangeEncryptedMemo, nil)
		if err != nil {
			return nil, err
		}
		changeLeafIdx = &idx
		newRoot = root
	}

	event := &types.EventShieldWithdrawn{
		SignerAddress:    signerAddr,
		RecipientAddress: recipientAddr,
		CircuitVersion:   req.CircuitVersion,
		Nullifiers:       cloneByteSlices(req.Nullifiers),
		WithdrawAmount:   req.WithdrawAmount,
		RelayFee:         req.RelayFee,
		ChangeCommitment: bytes.Clone(req.ChangeCommitment),
		NewRoot:          bytes.Clone(newRoot),
	}
	resp := &types.MsgWithdrawShieldResponse{
		NewRoot: newRoot,
		Status:  shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}
	if changeLeafIdx != nil {
		event.XChangeLeafIndex = &types.EventShieldWithdrawn_ChangeLeafIndex{ChangeLeafIndex: *changeLeafIdx}
		resp.XChangeLeafIndex = &types.MsgWithdrawShieldResponse_ChangeLeafIndex{ChangeLeafIndex: *changeLeafIdx}
	}
	if err := emitTypedEvent(ctx, event); err != nil {
		return nil, err
	}
	return resp, nil
}

func cloneByteSlices(in [][]byte) [][]byte {
	out := make([][]byte, len(in))
	for i, b := range in {
		out[i] = bytes.Clone(b)
	}
	return out
}
