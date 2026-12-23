package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/node/x/task/types"
)

// feeRuleV4Stores are the stores of fee rule 4: the governance fee change
// waiting out its notice, and the Builder TEE records. Both stay empty on a
// chain whose fee rule is not 4.
type feeRuleV4Stores struct {
	PendingFeeChange collections.Item[types.PendingTaskFeeChangeState]
	// BuilderTee is keyed by the Builder operator address.
	BuilderTee collections.Map[types.AddrKey, types.BuilderTeeAttestationState]
}

func newFeeRuleV4Stores(sb *collections.SchemaBuilder, cdc codec.Codec) feeRuleV4Stores {
	return feeRuleV4Stores{
		PendingFeeChange: collections.NewItem(sb, types.PendingFeeChangeKey, "fee_v4_pending_fee_change", codec.CollValue[types.PendingTaskFeeChangeState](cdc)),
		BuilderTee:       collections.NewMap(sb, types.BuilderTeeAttestationKey, "fee_v4_builder_tee", types.AddrKeyCodec, codec.CollValue[types.BuilderTeeAttestationState](cdc)),
	}
}

// feeChangeGovernedFieldsDiffer reports whether two fee sections differ in a
// field a fee rule 4 change must give notice of: the five shares and the
// notice itself (TaskFeeParamsV1 fields 10-15).
func feeChangeGovernedFieldsDiffer(a, b types.TaskFeeParamsV1) bool {
	return a.TreasuryBps != b.TreasuryBps || a.BuilderBps != b.BuilderBps || a.ValidatorBps != b.ValidatorBps ||
		a.VerifyShareBps != b.VerifyShareBps || a.RoyaltyCapBps != b.RoyaltyCapBps ||
		a.FeeChangeNoticeBlocks != b.FeeChangeNoticeBlocks
}

// withFeeChangeGovernedFields returns base with fields 10-15 taken from from.
func withFeeChangeGovernedFields(base, from types.TaskFeeParamsV1) types.TaskFeeParamsV1 {
	base.TreasuryBps, base.BuilderBps, base.ValidatorBps = from.TreasuryBps, from.BuilderBps, from.ValidatorBps
	base.VerifyShareBps, base.RoyaltyCapBps = from.VerifyShareBps, from.RoyaltyCapBps
	base.FeeChangeNoticeBlocks = from.FeeChangeNoticeBlocks
	return base
}

// scheduleFeeRuleV4Change splits a governance update of a fee rule 4 body into
// what takes effect now and what waits for its notice. A change of fields
// 10-15 while fee_change_notice_blocks is positive keeps the fields in force in
// the returned body and is recorded as the pending change, effective at the
// current height plus the notice in force; a later change replaces it and
// restarts the notice. Any other field of the update takes effect at once.
// A body that changes none of fields 10-15 leaves a pending change as it is.
func (k Keeper) scheduleFeeRuleV4Change(ctx context.Context, current, next types.TaskParamsV1, newVersion uint64) (types.TaskParamsV1, *types.PendingTaskFeeChangeState, error) {
	if current.Fee.FeeRuleVersion != types.TaskFeeRuleVersionV4 || current.Fee.FeeChangeNoticeBlocks == 0 ||
		!feeChangeGovernedFieldsDiffer(current.Fee, next.Fee) {
		return next, nil, nil
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return types.TaskParamsV1{}, nil, err
	}
	effective, overflow := checkedHeightAdd(height, current.Fee.FeeChangeNoticeBlocks)
	if overflow {
		return types.TaskParamsV1{}, nil, errorsmod.Wrap(types.ErrInvariantBroken, "fee change effective height overflows")
	}
	pending := types.PendingTaskFeeChangeState{
		Fee: next.Fee, ScheduledHeight: height, EffectiveHeight: effective, ScheduledParamsVersion: newVersion,
	}
	applied := next
	applied.Fee = withFeeChangeGovernedFields(next.Fee, current.Fee)
	return applied, &pending, nil
}

// applyDueFeeChange puts a pending fee change in force at the end of the
// block its notice runs out in, as a new params version. Only fields 10-15
// are taken from the pending change, so a later update of any other field
// stands. A change that no longer validates against the body in force is
// dropped with an error log rather than halting the chain.
func (k Keeper) applyDueFeeChange(ctx context.Context, height uint64) error {
	pending, err := k.FeeV4.PendingFeeChange.Get(ctx)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if height < pending.EffectiveHeight {
		return nil
	}
	if err := k.FeeV4.PendingFeeChange.Remove(ctx); err != nil {
		return err
	}
	current, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	meta, err := k.GetTaskParamsMeta(ctx)
	if err != nil {
		return err
	}
	next := current
	next.Fee = withFeeChangeGovernedFields(current.Fee, pending.Fee)
	if current.Fee.FeeRuleVersion != types.TaskFeeRuleVersionV4 {
		sdk.UnwrapSDKContext(ctx).Logger().Error("pending fee change dropped: the fee rule is no longer 4")
		return nil
	}
	if err := next.Validate(); err != nil {
		sdk.UnwrapSDKContext(ctx).Logger().Error("pending fee change dropped: it does not validate", "err", err)
		return nil
	}
	cacheCtx, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	if err := k.writeParamsVersion(cacheCtx, meta, current, next); err != nil {
		return err
	}
	if err := emitTypedEvent(cacheCtx, &types.EventTaskFeeChangeApplied{
		EffectiveHeight: height, ParamsVersion: meta.ParamsVersion + 1,
	}); err != nil {
		return err
	}
	commit()
	return nil
}

// RecordBuilderTee stores the TEE record of an active Builder. Non-NONE
// hardware TEE declarations require an active on-chain attestation verifier
// configured on the Keeper; when none is active, only TEE_TYPE_V1_NONE may be
// recorded.
func (m msgServer) RecordBuilderTee(ctx context.Context, req *types.MsgRecordBuilderTee) (*types.MsgRecordBuilderTeeResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "builder TEE request is required")
	}
	if _, _, err := m.k.canonicalAddress("builder_address", req.BuilderAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	switch req.TeeType {
	case types.TeeTypeV1_TEE_TYPE_V1_NONE, types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX,
		types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP, types.TeeTypeV1_TEE_TYPE_V1_OTHER:
	default:
		return nil, status.Error(codes.InvalidArgument, "tee_type is not registered")
	}
	params, err := m.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	limit := params.Fee.MaxTeeAttestationBytes
	if params.Fee.FeeRuleVersion != types.TaskFeeRuleVersionV4 || limit == 0 {
		return nil, status.Error(codes.FailedPrecondition, "Builder TEE records are not accepted on this chain")
	}
	if uint64(len(req.TeeAttestation)) > uint64(limit) {
		return nil, status.Errorf(codes.InvalidArgument, "tee_attestation exceeds %d bytes", limit)
	}
	if req.TeeType == types.TeeTypeV1_TEE_TYPE_V1_NONE && len(req.TeeAttestation) != 0 {
		return nil, status.Error(codes.InvalidArgument, "tee_attestation must be empty when tee_type is TEE_TYPE_V1_NONE")
	}
	if req.TeeType != types.TeeTypeV1_TEE_TYPE_V1_NONE && len(req.TeeAttestation) == 0 {
		return nil, status.Error(codes.InvalidArgument, "tee_attestation is required for a TEE type")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	authority, err := m.k.dispatchSubmitterAuthority(ctx, req.BuilderAddress, height)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	operator := authority.Binding.OperatorAddress
	if req.TeeType != types.TeeTypeV1_TEE_TYPE_V1_NONE {
		verifier := m.k.getBuilderTeeVerifier()
		if verifier == nil {
			return nil, status.Error(codes.FailedPrecondition, "on-chain hardware attestation verification is not active")
		}
		if err := verifier(ctx, operator, req.TeeType, req.TeeAttestation); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "hardware attestation verification failed: %v", err)
		}
	}
	key, err := m.k.sessionAddressToStore("builder_operator_address", operator)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(req.TeeAttestation)
	if existing, err := m.k.FeeV4.BuilderTee.Get(ctx, key); err == nil {
		if existing.TeeType == req.TeeType && bytes.Equal(existing.TeeAttestationHash, digest[:]) {
			return nil, status.Error(codes.AlreadyExists, "Builder TEE record with identical tee_type and attestation hash is already stored")
		}
	} else if !errIsNotFound(err) {
		return nil, err
	}
	record := types.BuilderTeeAttestationState{
		BuilderAddress: operator, TeeType: req.TeeType,
		TeeAttestation: bytes.Clone(req.TeeAttestation), TeeAttestationHash: digest[:],
		RecordedHeight: height,
	}
	if err := m.k.FeeV4.BuilderTee.Set(ctx, key, record); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventBuilderTeeRecorded{
		BuilderAddress: operator, TeeType: req.TeeType, TeeAttestationHash: digest[:],
		TeeAttestationBytes: uint32(len(req.TeeAttestation)),
	}); err != nil {
		return nil, err
	}
	return &types.MsgRecordBuilderTeeResponse{TeeAttestationHash: digest[:]}, nil
}

// PendingFeeChange serves the fee rule 4 change waiting out its notice.
func (q *queryServer) PendingFeeChange(ctx context.Context, req *types.QueryPendingFeeChangeRequest) (*types.QueryPendingFeeChangeResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	pending, err := q.k.FeeV4.PendingFeeChange.Get(ctx)
	if errIsNotFound(err) {
		return &types.QueryPendingFeeChangeResponse{}, nil
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryPendingFeeChangeResponse{Pending: &pending}, nil
}

// BuilderTee serves one Builder's TEE record, by its operator address.
func (q *queryServer) BuilderTee(ctx context.Context, req *types.QueryBuilderTeeRequest) (*types.QueryBuilderTeeResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	key, err := q.k.sessionAddressToStore("builder_address", req.BuilderAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	record, err := q.k.FeeV4.BuilderTee.Get(ctx, key)
	if errIsNotFound(err) {
		return nil, status.Error(codes.NotFound, "no TEE record for this Builder")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryBuilderTeeResponse{Record: record}, nil
}

// exportFeeRuleV4Genesis returns the fee rule 4 stores, nil when both are
// empty so a chain that never used them exports what it did before.
func (k Keeper) exportFeeRuleV4Genesis(ctx context.Context) (*types.FeeRuleV4GenesisState, error) {
	state := &types.FeeRuleV4GenesisState{}
	pending, err := k.FeeV4.PendingFeeChange.Get(ctx)
	switch {
	case errIsNotFound(err):
	case err != nil:
		return nil, err
	default:
		state.PendingFeeChange = &pending
	}
	if err := k.FeeV4.BuilderTee.Walk(ctx, nil, func(_ types.AddrKey, record types.BuilderTeeAttestationState) (bool, error) {
		state.BuilderTeeAttestations = append(state.BuilderTeeAttestations, record)
		return false, nil
	}); err != nil {
		return nil, err
	}
	if state.PendingFeeChange == nil && len(state.BuilderTeeAttestations) == 0 {
		return nil, nil
	}
	return state, nil
}

// initFeeRuleV4Genesis writes the fee rule 4 stores of a genesis.
func (k Keeper) initFeeRuleV4Genesis(ctx context.Context, state *types.FeeRuleV4GenesisState, params types.TaskParamsV1) error {
	if state == nil {
		return nil
	}
	if (state.PendingFeeChange != nil || len(state.BuilderTeeAttestations) > 0) && params.Fee.FeeRuleVersion != types.TaskFeeRuleVersionV4 {
		return fmt.Errorf("fee rule %d genesis state requires a fee rule %d body", types.TaskFeeRuleVersionV4, types.TaskFeeRuleVersionV4)
	}
	if state.PendingFeeChange != nil {
		if err := k.FeeV4.PendingFeeChange.Set(ctx, *state.PendingFeeChange); err != nil {
			return err
		}
	}
	for _, record := range state.BuilderTeeAttestations {
		if record.TeeType == types.TeeTypeV1_TEE_TYPE_V1_NONE && len(record.TeeAttestation) != 0 {
			return fmt.Errorf("builder TEE record for %s must have empty tee_attestation when tee_type is TEE_TYPE_V1_NONE", record.BuilderAddress)
		}
		digest := sha256.Sum256(record.TeeAttestation)
		if !bytes.Equal(digest[:], record.TeeAttestationHash) ||
			uint64(len(record.TeeAttestation)) > uint64(params.Fee.MaxTeeAttestationBytes) {
			return fmt.Errorf("builder TEE record for %s is inconsistent", record.BuilderAddress)
		}
		key, err := k.sessionAddressToStore("builder TEE builder_address", record.BuilderAddress)
		if err != nil {
			return err
		}
		if has, err := k.FeeV4.BuilderTee.Has(ctx, key); err != nil {
			return err
		} else if has {
			return fmt.Errorf("duplicate Builder TEE record for %s", record.BuilderAddress)
		}
		if err := k.FeeV4.BuilderTee.Set(ctx, key, record); err != nil {
			return err
		}
	}
	return nil
}

// MigrateFeeRuleV4 moves a fee rule 3 chain to fee rule 4 with the
// recommended split (types.TaskParamsV1.WithFeeRuleV4) as a new params
// version, archiving the replaced body. Tasks admitted before it keep the fee
// rule they were admitted under. It is for a future migration only; no
// upgrade plan calls it, and a chain already on fee rule 4 is left unchanged.
func (k Keeper) MigrateFeeRuleV4(ctx context.Context) error {
	current, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if current.Fee.FeeRuleVersion != types.TaskFeeRuleVersionV3 {
		return nil
	}
	meta, err := k.GetTaskParamsMeta(ctx)
	if err != nil {
		return err
	}
	next := current.WithFeeRuleV4()
	if err := next.Validate(); err != nil {
		return err
	}
	return k.writeParamsVersion(ctx, meta, current, next)
}
