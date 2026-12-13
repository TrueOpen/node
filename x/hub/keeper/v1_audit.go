package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C1: what the Task module's audit draw needs from the Hub.

// GetModelAuditConfig returns the audit configuration of a model, if one is set.
func (k Keeper) GetModelAuditConfig(ctx context.Context, modelID []byte) (types.ModelAuditConfigState, bool, error) {
	if len(modelID) != shared.Hash32KeySize {
		return types.ModelAuditConfigState{}, false, fmt.Errorf("model_id must be Hash32")
	}
	config, err := k.ModelAuditConfig.Get(ctx, modelID)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return types.ModelAuditConfigState{}, false, nil
		}
		return types.ModelAuditConfigState{}, false, err
	}
	return config, true, nil
}

// WorkerDeclaredInferenceModels lists the models the operator declares
// inference capability for, in model-id order. The scan is one operator's
// prefix and stops at MaxDeclaredModelsScanV1 rows.
func (k Keeper) WorkerDeclaredInferenceModels(ctx context.Context, operator string) ([][]byte, error) {
	_, operator, err := k.requireCanonicalAddress("operator_address", operator)
	if err != nil {
		return nil, err
	}
	iter, err := k.ModelCapability.Iterate(ctx, collections.NewPrefixedPairRange[string, shared.Hash32Key](operator))
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var models [][]byte
	for visited := 0; iter.Valid() && visited < types.MaxDeclaredModelsScanV1; visited++ {
		state, err := iter.Value()
		if err != nil {
			return nil, err
		}
		if state.InferenceCapability {
			models = append(models, append([]byte(nil), state.ModelId...))
		}
		iter.Next()
	}
	return models, nil
}

// TreasuryLedgerBalance is TreasuryState.balance.
func (k Keeper) TreasuryLedgerBalance(ctx context.Context) (uint64, error) {
	treasury, err := k.Treasury.Get(ctx)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	return shared.ParseAmount(treasury.Balance)
}

// DebitTreasuryToAuditPool moves amount from the Treasury module account to
// the audit pool module account and lowers the Treasury ledger by the same
// amount. The Task module calls it for the automatic audit pool top-up, which
// it has already capped and kept above the Treasury's minimum reserve.
func (k Keeper) DebitTreasuryToAuditPool(ctx context.Context, amount, height uint64) error {
	if amount == 0 || height == 0 {
		return fmt.Errorf("audit pool top-up requires a positive amount and height")
	}
	treasury, err := k.Treasury.Get(ctx)
	if err != nil {
		return err
	}
	balance, err := shared.ParseAmount(treasury.Balance)
	if err != nil {
		return err
	}
	if balance < amount {
		return fmt.Errorf("treasury balance %d is below the audit pool top-up %d", balance, amount)
	}
	if treasury.TreasuryVersion, err = checkedAdd(treasury.TreasuryVersion, 1); err != nil {
		return fmt.Errorf("treasury_version overflow")
	}
	treasury.Balance = shared.NewAmount(balance - amount)
	if err := k.sendModuleToModule(ctx, types.TreasuryModuleName, types.AuditPoolModuleName, amount); err != nil {
		return err
	}
	return k.Treasury.Set(ctx, treasury)
}

// V1BeaconFacts returns the beacon parameters the V1 switch is checked against.
func (k Keeper) V1BeaconFacts(ctx context.Context) (uint64, uint64, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, 0, err
	}
	return params.Beacon.BeaconRetentionBlocks, params.Beacon.VrfRequiredFromHeight, nil
}

// MaxWorkerQuotaPeriod is the highest settlement period any Worker quota row
// carries. It scans the whole table and runs only when the Task module's
// settlement period schedule changes.
func (k Keeper) MaxWorkerQuotaPeriod(ctx context.Context) (uint64, error) {
	iter, err := k.WorkerQuota.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	highest := uint64(0)
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return 0, err
		}
		highest = max(highest, key.K2())
	}
	return highest, nil
}

// CreditSecurityFund books amount, already moved into the security fund
// module account by the caller, on the fund's ledger. It is the entry point
// C2 uses for slashed bonds and forfeited batches.
func (k Keeper) CreditSecurityFund(ctx context.Context, amount uint64) error {
	if amount == 0 {
		return nil
	}
	fund, err := k.SecurityFund.Get(ctx)
	if err != nil {
		if !errors.Is(err, collections.ErrNotFound) {
			return err
		}
		fund = types.SecurityFundState{Balance: shared.NewAmount(0)}
	}
	balance, err := shared.ParseAmount(fund.Balance)
	if err != nil {
		return err
	}
	if balance, err = checkedAdd(balance, amount); err != nil {
		return err
	}
	fund.Balance = shared.NewAmount(balance)
	fund.Version++
	return k.SecurityFund.Set(ctx, fund)
}

// SetModelAuditConfig sets the V1 audit configuration of one registered model.
func (m msgServer) SetModelAuditConfig(ctx context.Context, req *types.MsgSetModelAuditConfig) (*types.MsgSetModelAuditConfigResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidSigner, "nil request")
	}
	if err := m.k.assertAuthority(req.Authority); err != nil {
		return nil, err
	}
	if err := req.Config.Validate(); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidModel, err.Error())
	}
	if _, err := m.k.GetModel(ctx, req.Config.ModelId); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidModel, "model is not registered")
	}
	if err := m.k.ModelAuditConfig.Set(sdk.UnwrapSDKContext(ctx), req.Config.ModelId, req.Config); err != nil {
		return nil, err
	}
	return &types.MsgSetModelAuditConfigResponse{}, nil
}

// validateV1SwitchAgainstHubParams is the Hub half of the two-way check of
// the V1 switch: while the Task parameters have the V1 protocol on, the Hub
// parameters may not switch stakeless admission on, and must keep beacons for
// longer than the audit draw waits.
func validateV1SwitchAgainstHubParams(windows types.TaskSafetyWindows, params types.HubParamsV2) error {
	if !windows.V1ProtocolEnabled {
		return nil
	}
	if params.DispatchWeight.StakelessAdmission {
		return errorsmod.Wrap(types.ErrV1ParamsConflict, "dispatch_weight.stakeless_admission must stay false while the Task V1 protocol is enabled")
	}
	wait, overflow := shared.CheckedHeightAddV1(windows.V1MaxVrfWaitBlocks, 2)
	if overflow || params.Beacon.BeaconRetentionBlocks <= wait {
		return errorsmod.Wrap(types.ErrV1ParamsConflict, "beacon.beacon_retention_blocks must exceed the Task max_vrf_wait_blocks + 2")
	}
	if params.Beacon.VrfRequiredFromHeight == 0 {
		return errorsmod.Wrap(types.ErrV1ParamsConflict, "beacon.vrf_required_from_height cannot be cleared while the Task V1 protocol is enabled")
	}
	return nil
}
