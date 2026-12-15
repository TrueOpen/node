package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// WithdrawModelSupport ends an operator's support declaration of one model at
// once (CHAINFIX1, package C round 3 R1). The operator signs it, or the
// operator's current Cortex service address, so a node that can no longer
// judge a model withdraws it without the operator key. The row loses its
// declared and active support in this block (DeactivateModelSupport), so the
// operator fails the support check of every later draw; duties already taken
// (panel seats, active tasks) are not touched. Re-declaring needs
// MsgDeclareModelSupport from the operator. It is refused while the V1
// protocol is off.
func (m msgServer) WithdrawModelSupport(ctx context.Context, req *types.MsgWithdrawModelSupport) (*types.MsgWithdrawModelSupportResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidModelCapability, "nil request")
	}
	// A V1 message: with the protocol off the chain stays as it was
	// (CHAINFIX1, round 1 L3).
	if _, err := m.v1C3Windows(ctx); err != nil {
		return nil, err
	}
	_, submitter, err := m.k.requireCanonicalAddress("submitter_address", req.SubmitterAddress)
	if err != nil {
		return nil, err
	}
	_, operator, err := m.k.requireCanonicalAddress("operator_address", req.OperatorAddress)
	if err != nil {
		return nil, err
	}
	if len(req.ModelId) != shared.Hash32KeySize {
		return nil, errorsmod.Wrap(types.ErrInvalidModelCapability, "raw model_id is required")
	}
	if submitter != operator {
		key, err := m.k.GetCurrentServiceKey(ctx, shared.ParticipantTypeCortexNode, operator)
		if err != nil || key.Status != types.ServiceKeyStatusActive || key.ServiceAddress != submitter {
			return nil, errorsmod.Wrap(types.ErrInvalidSigner, "the operator or its current Cortex service address must sign a support withdrawal")
		}
	}
	support, exists, err := m.k.loadModelSupport(ctx, operator, req.ModelId)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, errorsmod.Wrap(types.ErrInvalidModelCapability, "the operator has no support row for the model")
	}
	if !support.DeclaredSupport && !support.SupportActive && support.ActiveSupportStakeSnapshot == 0 {
		return &types.MsgWithdrawModelSupportResponse{
			SupportVersion: support.SupportVersion, Status: shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP,
		}, nil
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	updated, err := m.k.DeactivateModelSupport(sdk.WrapSDKContext(cacheCtx), operator, req.ModelId,
		types.ModelSupportDeactivateWithdrawn, sdkContextHeight(sdkCtx))
	if err != nil {
		return nil, err
	}
	commit()
	return &types.MsgWithdrawModelSupportResponse{
		SupportVersion: updated.SupportVersion, Status: shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED,
	}, nil
}
