package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/keeper"
	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func v1HubServer(f *fixture, windows staticTaskSafetyWindows) types.MsgServer {
	return keeper.NewMsgServerImpl(f.keeper, types.MsgServerDependencies{
		ValidatorSnapshotProvider: deterministicValidatorSnapshots{historicalEntries: 10_000}, TaskSafetyWindowProvider: windows,
	})
}

// While the Task V1 protocol is on, a Hub parameter update cannot switch
// admission without a bond on, cannot shorten the beacon retention below what
// the audit draw waits for, and cannot clear the proposer VRF. With the
// protocol off the same updates are not held to these rules.
func TestHubParamsAreCheckedAgainstTheV1Switch(t *testing.T) {
	authority := authtypes.NewModuleAddress(types.GovModuleName).String()
	for _, v1 := range []bool{true, false} {
		f := initFixture(t)
		genesis := types.DefaultGenesis()
		genesis.Params.Beacon.VrfRequiredFromHeight = 1
		require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))
		ctx := sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(100))
		server := v1HubServer(f, staticTaskSafetyWindows{V1ProtocolEnabled: v1, V1MaxVrfWaitBlocks: 300})
		params, err := f.keeper.Params.Get(ctx)
		require.NoError(t, err)
		require.False(t, params.DispatchWeight.StakelessAdmission)

		stakeless := params
		stakeless.DispatchWeight.WeightRuleVersion = types.WeightRuleVersionV2
		stakeless.DispatchWeight.StakelessAdmission = true
		_, err = server.UpdateHubParams(ctx, &types.MsgUpdateHubParams{Authority: authority, Params: stakeless})
		if v1 {
			require.ErrorIs(t, err, types.ErrV1ParamsConflict)
			require.ErrorContains(t, err, "stakeless_admission")
		} else {
			require.NotErrorIs(t, err, types.ErrV1ParamsConflict)
		}

		f = initFixture(t)
		require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))
		ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(100))
		// The draw waits as long as the Hub keeps beacons: too long.
		server = v1HubServer(f, staticTaskSafetyWindows{V1ProtocolEnabled: v1, V1MaxVrfWaitBlocks: params.Beacon.BeaconRetentionBlocks})
		_, err = server.UpdateHubParams(ctx, &types.MsgUpdateHubParams{Authority: authority, Params: params})
		if v1 {
			require.ErrorIs(t, err, types.ErrV1ParamsConflict)
			require.ErrorContains(t, err, "beacon_retention_blocks")
			after, err := f.keeper.Params.Get(ctx)
			require.NoError(t, err)
			require.Equal(t, params, after, "a refused update writes nothing")
		} else {
			require.NotErrorIs(t, err, types.ErrV1ParamsConflict)
		}
	}
}

// The audit configuration of a model is set by governance for a registered
// model, with an explicit zero floor unless the override is set.
func TestSetModelAuditConfig(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	server := v1HubServer(f, staticTaskSafetyWindows{})
	authority := authtypes.NewModuleAddress(types.GovModuleName).String()
	modelID := bytes.Repeat([]byte{0x6d}, 32)
	config := types.ModelAuditConfigState{ModelId: modelID, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(250_000_000)}

	_, err := server.SetModelAuditConfig(f.ctx, &types.MsgSetModelAuditConfig{Config: config, Authority: sdk.AccAddress(bytes.Repeat([]byte{1}, 20)).String()})
	require.Error(t, err, "only governance sets it")
	_, err = server.SetModelAuditConfig(f.ctx, &types.MsgSetModelAuditConfig{Config: config, Authority: authority})
	require.ErrorContains(t, err, "not registered")
	_, found, err := f.keeper.GetModelAuditConfig(f.ctx, modelID)
	require.NoError(t, err)
	require.False(t, found)

	for name, bad := range map[string]types.ModelAuditConfigState{
		"amount without override": {ModelId: modelID, FloorTierAmount: shared.NewAmount(1)},
		"unset amount":            {ModelId: modelID, OverrideFloorTier: true},
		"short model id":          {ModelId: modelID[:8], FloorTierAmount: shared.NewAmount(0)},
		"panel ratio too high":    {ModelId: modelID, FloorTierAmount: shared.NewAmount(0), PanelVerifyRatioBps: 50_001},
	} {
		require.Error(t, bad.Validate(), name)
		_, err = server.SetModelAuditConfig(f.ctx, &types.MsgSetModelAuditConfig{Config: bad, Authority: authority})
		require.Error(t, err, name)
	}
	require.NoError(t, config.Validate())
	require.NoError(t, (types.ModelAuditConfigState{ModelId: modelID, FloorTierAmount: shared.NewAmount(0)}).Validate())
	require.NoError(t, (types.ModelAuditConfigState{ModelId: modelID, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(0)}).Validate(),
		"an override of zero means no floor tier")
}

// The audit configuration and the security fund survive an export and an
// import; a chain without them exports neither.
func TestV1HubStateGenesisRoundTrip(t *testing.T) {
	empty := initFixture(t)
	require.NoError(t, empty.keeper.InitGenesis(empty.ctx, *types.DefaultGenesis()))
	exported, err := empty.keeper.ExportGenesis(empty.ctx)
	require.NoError(t, err)
	require.Nil(t, exported.SecurityFund)
	require.Empty(t, exported.ModelAuditConfigs)

	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	low, high := bytes.Repeat([]byte{0x11}, 32), bytes.Repeat([]byte{0x22}, 32)
	for _, config := range []types.ModelAuditConfigState{
		{ModelId: high, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(7), PanelVerifyRatioBps: 900},
		{ModelId: low, FloorTierAmount: shared.NewAmount(0)},
	} {
		require.NoError(t, f.keeper.ModelAuditConfig.Set(f.ctx, config.ModelId, config))
	}
	require.NoError(t, f.keeper.CreditSecurityFund(f.ctx, 40))
	require.NoError(t, f.keeper.CreditSecurityFund(f.ctx, 2))
	exported, err = f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(42), exported.SecurityFund.Balance)
	require.Len(t, exported.ModelAuditConfigs, 2)
	require.Equal(t, low, exported.ModelAuditConfigs[0].ModelId, "exported in model-id order")

	restarted := initFixture(t)
	require.NoError(t, restarted.keeper.InitGenesis(restarted.ctx, *exported))
	again, err := restarted.keeper.ExportGenesis(restarted.ctx)
	require.NoError(t, err)
	require.Equal(t, exported.SecurityFund, again.SecurityFund)
	require.Equal(t, exported.ModelAuditConfigs, again.ModelAuditConfigs)
	config, found, err := restarted.keeper.GetModelAuditConfig(restarted.ctx, high)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint32(900), config.PanelVerifyRatioBps)

	unsorted := *exported
	unsorted.ModelAuditConfigs = []types.ModelAuditConfigState{exported.ModelAuditConfigs[1], exported.ModelAuditConfigs[0]}
	fresh := initFixture(t)
	require.ErrorContains(t, fresh.keeper.InitGenesis(fresh.ctx, unsorted), "sorted by model_id")
}

// The Treasury tops the audit pool up by a module transfer that lowers its
// ledger by the same amount, and never by more than it holds.
func TestDebitTreasuryToAuditPool(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	require.NoError(t, f.keeper.CreditTaskMaintenance(f.ctx, bytes.Repeat([]byte{9}, 32), shared.NewAmount(100), 5))
	balance, err := f.keeper.TreasuryLedgerBalance(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(100), balance)
	require.Error(t, f.keeper.DebitTreasuryToAuditPool(f.ctx, 101, 6))
	require.Error(t, f.keeper.DebitTreasuryToAuditPool(f.ctx, 0, 6))
	balance, err = f.keeper.TreasuryLedgerBalance(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(100), balance, "a refused top-up leaves the ledger alone")

	retention, vrfFrom, err := f.keeper.V1BeaconFacts(f.ctx)
	require.NoError(t, err)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, params.Beacon.BeaconRetentionBlocks, retention)
	require.Equal(t, params.Beacon.VrfRequiredFromHeight, vrfFrom)
}

// The declared inference models of one operator, and only its own.
func TestWorkerDeclaredInferenceModels(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	worker := sdk.AccAddress(bytes.Repeat([]byte{0x31}, 20)).String()
	other := sdk.AccAddress(bytes.Repeat([]byte{0x32}, 20)).String()
	a, b, c := bytes.Repeat([]byte{0xa1}, 32), bytes.Repeat([]byte{0xa2}, 32), bytes.Repeat([]byte{0xa3}, 32)
	for _, row := range []types.ModelCapabilityState{
		{OperatorAddress: worker, ModelId: b, InferenceCapability: true, CapabilityVersion: 1},
		{OperatorAddress: worker, ModelId: a, InferenceCapability: true, CapabilityVersion: 1},
		{OperatorAddress: worker, ModelId: c, VerificationCapability: true, CapabilityVersion: 1},
		{OperatorAddress: other, ModelId: c, InferenceCapability: true, CapabilityVersion: 1},
	} {
		require.NoError(t, f.keeper.ModelCapability.Set(f.ctx, types.NewModelCapabilityKey(row.OperatorAddress, row.ModelId), row))
	}
	models, err := f.keeper.WorkerDeclaredInferenceModels(f.ctx, worker)
	require.NoError(t, err)
	require.Equal(t, [][]byte{a, b}, models)
	models, err = f.keeper.WorkerDeclaredInferenceModels(f.ctx, sdk.AccAddress(bytes.Repeat([]byte{0x33}, 20)).String())
	require.NoError(t, err)
	require.Empty(t, models)
}

// Crediting task earnings needs no session or task row: the audit pool pays
// verifier arrears through it after the task has been cleaned up.
func TestTaskEarningsCreditNeedsNoTaskOrSessionRow(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	beneficiary := sdk.AccAddress(bytes.Repeat([]byte{0x41}, 20)).String()
	// Identifiers of a session and a task the Hub has never seen.
	session, task := bytes.Repeat([]byte{0x51}, 32), bytes.Repeat([]byte{0x52}, 32)
	require.NoError(t, f.keeper.CreditTaskSettlementEarnings(f.ctx, session, task,
		[]types.TaskEarningsCredit{{Beneficiary: beneficiary, Amount: shared.NewAmount(29)}}, 77))
	require.NoError(t, f.keeper.CreditTaskMaintenance(f.ctx, task, shared.NewAmount(1), 77))
	// The coins the two ledgers stand for (the audit pool moves them).
	f.bank.seedModule(types.RewardsModuleName, 29)
	f.bank.seedModule(types.TreasuryModuleName, 1)
	exported, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	found := false
	for _, earnings := range exported.Earnings {
		if earnings.Address == beneficiary {
			found = true
			require.Equal(t, shared.NewAmount(29), earnings.ClaimableAmount)
		}
	}
	require.True(t, found)
	require.Equal(t, shared.NewAmount(1), exported.Treasury.Balance)
}
