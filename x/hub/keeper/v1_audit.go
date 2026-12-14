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
	if m.taskSafetyWindows != nil {
		// C2: with the V1 protocol on, the model's gray values must fit the
		// false-trigger budgets of the Task parameters in force.
		windows, err := m.taskSafetyWindows.GetTaskSafetyWindows(ctx)
		if err != nil {
			return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
		}
		if err := validateModelGrayConfig(windows, req.Config); err != nil {
			return nil, errorsmod.Wrap(types.ErrInvalidModel, err.Error())
		}
		if windows.V1ProtocolEnabled {
			if err := req.Config.ValidateForV1(); err != nil {
				return nil, errorsmod.Wrap(types.ErrInvalidModel, err.Error())
			}
			if err := m.k.ValidateV1AuditMaterialSupport(ctx, req.Config); err != nil {
				return nil, errorsmod.Wrap(types.ErrInvalidModel, err.Error())
			}
		}
	}
	if err := m.k.ModelAuditConfig.Set(sdk.UnwrapSDKContext(ctx), req.Config.ModelId, req.Config); err != nil {
		return nil, err
	}
	return &types.MsgSetModelAuditConfigResponse{}, nil
}

// ValidateV1SwitchAgainstHubParams is validateV1SwitchAgainstHubParams for
// the application's cross-module check of a genesis or a migrated state.
func ValidateV1SwitchAgainstHubParams(windows types.TaskSafetyWindows, params types.HubParamsV2) error {
	return validateV1SwitchAgainstHubParams(windows, params)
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
	if err := validateV1C2ServiceParams(windows, params); err != nil {
		return err
	}
	// C3: schema version 3, the third-party validator separation, a resume
	// cooldown and an entity cap.
	if err := types.ValidateV1C3HubParamsForV1(params); err != nil {
		return errorsmod.Wrap(types.ErrV1ParamsConflict, err.Error())
	}
	return nil
}

// validateV1C2ServiceParams is the Hub half of the C2 calibration (§4.2): a
// penalised bond must not leave before its batch's publication window ends.
func validateV1C2ServiceParams(windows types.TaskSafetyWindows, params types.HubParamsV2) error {
	cover, overflow := shared.CheckedHeightAddV1(windows.V1BatchSettlementPeriodBlocks, windows.V1BatchPublicationWindowBlocks)
	if overflow || params.Service.ServiceUnbondingPeriodBlocks < cover {
		return errorsmod.Wrap(types.ErrV1ParamsConflict, "service.service_unbonding_period_blocks must cover the Task settlement period and publication window while the Task V1 protocol is enabled")
	}
	if !params.Service.StopDispatchOnUnbondRequest || !params.Service.UnbondRequiresNoOpenTasks || !params.Service.MinValidatorSeparation {
		return errorsmod.Wrap(types.ErrV1ParamsConflict, "service.stop_dispatch_on_unbond_request, unbond_requires_no_open_tasks and min_validator_separation must stay true while the Task V1 protocol is enabled")
	}
	return nil
}

// validateModelGrayConfig checks a model audit configuration's gray values
// against the Task parameters in force while the V1 protocol is on (C2
// §3.3); zero values inherit the Task defaults.
func validateModelGrayConfig(windows types.TaskSafetyWindows, config types.ModelAuditConfigState) error {
	if !windows.V1ProtocolEnabled {
		return nil
	}
	pick := func(model, global uint32) uint32 {
		if model != 0 {
			return model
		}
		return global
	}
	return shared.ValidateV1GrayTriggers(windows.V1GrayWindowSize, windows.V1GrayProbeOrders, windows.V1GrayWatchMaxBatches,
		windows.V1MaxGrayFalseTriggerPpm, pick(config.GrayRateHonestBps, windows.V1DefaultGrayRateHonestBps),
		pick(config.GrayWindowTriggerCount, windows.V1DefaultGrayWindowTrigger),
		pick(config.GrayProbeTriggerCount, windows.V1DefaultGrayProbeTrigger),
		pick(config.GrayWatchTriggerCount, windows.V1DefaultGrayWatchTrigger))
}

// requireV1MediaFreeProfile refuses, while the V1 protocol is on, a new
// profile version that accepts a media-input task type for a model whose
// audit configuration sets v1_audit_material_supported (CHAINFIX1, round 1
// H1): any model proposer registers profiles, and such a profile would turn
// the flag into a promise the V1 audit cannot keep. With the protocol off
// nothing is checked; a server without the task safety window provider
// refuses (round 2 N2: a missing wire must not switch the rule off).
func (m msgServer) requireV1MediaFreeProfile(ctx context.Context, modelID []byte, taskTypes []shared.TaskType) error {
	if m.taskSafetyWindows == nil {
		return fmt.Errorf("the task safety window dependency is unavailable")
	}
	windows, err := m.taskSafetyWindows.GetTaskSafetyWindows(ctx)
	if err != nil {
		return err
	}
	if !windows.V1ProtocolEnabled {
		return nil
	}
	config, found, err := m.k.GetModelAuditConfig(ctx, modelID)
	if err != nil || !found || !config.V1AuditMaterialSupported {
		return err
	}
	for _, taskType := range taskTypes {
		if types.V1MediaInputTaskType(taskType) {
			return fmt.Errorf("the model sets v1_audit_material_supported: a new profile may not accept %s, which a V1 Verifier cannot recompute", taskType)
		}
	}
	return nil
}

// v1ProfileScanMax bounds the profile versions ValidateV1AuditMaterialSupport
// reads of one model.
const v1ProfileScanMax = 1024

// ValidateV1AuditMaterialSupport refuses v1_audit_material_supported on a
// model a V1 Verifier cannot judge (CHAINFIX1, package C round 2 N3): one
// whose registered profiles accept a media-input task type (speech
// transcription, multimodal). The dispatch admission refuses such a task
// under the V1 protocol in any case; this keeps the flag from promising
// otherwise. A model with more than v1ProfileScanMax profile versions is
// refused too: the check must read them all.
func (k Keeper) ValidateV1AuditMaterialSupport(ctx context.Context, config types.ModelAuditConfigState) error {
	if !config.V1AuditMaterialSupported {
		return nil
	}
	iter, err := k.Profile.Iterate(ctx, collections.NewPrefixedPairRange[shared.Hash32Key, uint32](shared.Hash32Key(config.ModelId)))
	if err != nil {
		return err
	}
	defer iter.Close()
	for scanned := 0; iter.Valid(); iter.Next() {
		if scanned == v1ProfileScanMax {
			return fmt.Errorf("model %x has more than %d profile versions", config.ModelId, v1ProfileScanMax)
		}
		scanned++
		profile, err := iter.Value()
		if err != nil {
			return err
		}
		for _, taskType := range profile.TaskTypes {
			if types.V1MediaInputTaskType(taskType) {
				return fmt.Errorf("v1_audit_material_supported: profile version %d accepts %s, which a V1 Verifier cannot recompute", profile.ProfileVersion, taskType)
			}
		}
	}
	return nil
}

// V1ModelAuditConfigs lists every model audit configuration, for the Task
// module's re-check when its gray parameters change. One row per registered
// model.
func (k Keeper) V1ModelAuditConfigs(ctx context.Context) ([]types.ModelAuditConfigState, error) {
	var out []types.ModelAuditConfigState
	err := k.ModelAuditConfig.Walk(ctx, nil, func(_ shared.Hash32Key, config types.ModelAuditConfigState) (bool, error) {
		out = append(out, config)
		return false, nil
	})
	return out, err
}
