package app

import (
	"testing"

	"cosmossdk.io/log"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/stretchr/testify/require"

	hubmodule "github.com/TrueOpen/node/x/hub/module"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	taskmodule "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// The fee rule 3 upgrade on a chain in the state the previous release left:
// task module at consensus version 5, hub at 4 without the dispatch weight
// group, and a fee rule 2 parameter body whose commitment the new framing
// reproduces. The plan runs the 5 -> 6 and hub 4 -> 5 migrations: the body
// moves to fee rule 3 with zero rates as a new params version, the fee rule 2
// body is archived as recorded, the dispatch weight group gets its defaults
// with both switches off, and the chain goes on and exports.
func TestRevenueSplitUpgradeMovesTheParamsToFeeRule3(t *testing.T) {
	app, valHash := bootUpgradeApp(t)
	advanceBlock(t, app, valHash)

	ctx := upgradeCtx(app)
	body, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	body.Fee.FeeRuleVersion = tasktypes.TaskFeeRuleVersionV2
	require.NoError(t, app.TaskKeeper.Params.Set(ctx, body))
	recorded, err := tasktypes.TaskParamsHashV1(SimAppChainID, 1, body)
	require.NoError(t, err)
	require.NoError(t, app.TaskKeeper.ParamsMeta.Set(ctx, tasktypes.TaskParamsMetaState{ParamsVersion: 1, UpdatedHeight: 1, ParamsHash: recorded}))
	require.NoError(t, app.TaskKeeper.EnsureParamsVersionInvariant(ctx), "the previous state is valid under this binary")
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	fromVM := module.VersionMap{}
	for name, version := range versions {
		fromVM[name] = version
	}
	fromVM[tasktypes.ModuleName], fromVM[hubtypes.ModuleName] = 5, 4
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, fromVM))
	hubParams, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	hubParams.DispatchWeight = hubtypes.DispatchWeightParamsV1{}
	require.NoError(t, app.HubKeeper.Params.Set(ctx, hubParams))

	upgradeHeight := app.LastBlockHeight() + 1
	scheduleUpgrade(t, app, RevenueSplitUpgradeName, upgradeHeight)
	require.Equal(t, upgradeHeight, advanceBlock(t, app, valHash))

	ctx = upgradeCtx(app)
	done, err := app.UpgradeKeeper.GetDoneHeight(ctx, RevenueSplitUpgradeName)
	require.NoError(t, err)
	require.Equal(t, upgradeHeight, done)
	after, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(6), (taskmodule.AppModule{}).ConsensusVersion())
	require.Equal(t, uint64(6), after[tasktypes.ModuleName])
	require.Equal(t, (hubmodule.AppModule{}).ConsensusVersion(), after[hubtypes.ModuleName])
	migratedHub, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, hubtypes.DefaultDispatchWeightParams(), migratedHub.DispatchWeight, "the group gets its defaults")
	require.Equal(t, hubtypes.WeightRuleVersionV1, migratedHub.DispatchWeight.WeightRuleVersion)
	require.False(t, migratedHub.DispatchWeight.StakelessAdmission, "both switches start off")

	got, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, body.WithFeeRuleV3(), got)
	require.Zero(t, got.Fee.RoutingFeeBps, "governance raises the rates after the upgrade")
	require.Zero(t, got.Fee.ModelRevenueBps)
	meta, err := app.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), meta.ParamsVersion)
	want, err := tasktypes.TaskParamsHashV1(SimAppChainID, 2, got)
	require.NoError(t, err)
	require.Equal(t, want, meta.ParamsHash)
	archived, err := app.TaskKeeper.ParamsHistory.Get(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, body, archived.Params, "the fee rule 2 body is archived as recorded")
	require.NoError(t, app.TaskKeeper.EnsureParamsVersionInvariant(ctx))

	advanceBlock(t, app, valHash)
	exported, err := app.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	require.NotEmpty(t, exported.AppState)
}

func TestPlannedUpgradesCarryTheRevenueSplitPlan(t *testing.T) {
	app, _ := bootUpgradeApp(t)
	require.NoError(t, validateUpgrades(app.plannedUpgrades()))
	require.True(t, app.UpgradeKeeper.HasHandler(RevenueSplitUpgradeName))
}

// A chain still at task 4 and hub 3, as the anchor audit release left it with
// a fee rule 2 body committed under that release's framing, is upgraded by the
// revenue split plan directly. The new binary opens the committed store at the
// plan height through its real startup path, reading the loaded commitment in
// the previous format, and the one handler runs task 4 -> 5 -> 6 and hub
// 3 -> 4 -> 5: the body ends on fee rule 3 as params version 3.
func TestRevenueSplitUpgradeStartsFromATaskVersion4Chain(t *testing.T) {
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	opts := smokeAppOptions()
	opts[flags.FlagHome] = t.TempDir()
	source := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	raw, valHash := buildSplitGenesis(t, source)
	initChainAndCommit(t, source, raw, valHash)
	ctx := upgradeCtx(source)
	body, err := source.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	body.Fee.FeeRuleVersion = tasktypes.TaskFeeRuleVersionV2
	body.Fee.RoutingFeeBps, body.Fee.ModelRevenueBps = 0, 0
	require.NoError(t, source.TaskKeeper.Params.Set(ctx, body))
	oldHash := taskParamsHashOfConsensusVersion4(t, SimAppChainID, 1, body)
	require.NoError(t, source.TaskKeeper.ParamsMeta.Set(ctx, tasktypes.TaskParamsMetaState{
		ParamsVersion: 1, UpdatedHeight: 1, ParamsHash: oldHash,
	}))
	hubParams, err := source.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	hubParams.DispatchWeight = hubtypes.DispatchWeightParamsV1{}
	require.NoError(t, source.HubKeeper.Params.Set(ctx, hubParams))
	versions, err := source.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	versions[tasktypes.ModuleName], versions[hubtypes.ModuleName] = 4, 3
	require.NoError(t, source.UpgradeKeeper.SetModuleVersionMap(ctx, versions))

	prior := source.LastBlockHeight() + 1
	height := prior + 1
	_, err = source.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: prior, Hash: testFinalizeBlockHash(prior), NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	finalizedCtx := source.NewUncachedContext(false, cmtproto.Header{Height: prior, ChainID: SimAppChainID})
	require.NoError(t, source.UpgradeKeeper.ScheduleUpgrade(finalizedCtx, upgradetypes.Plan{Name: RevenueSplitUpgradeName, Height: height}))
	_, err = source.Commit()
	require.NoError(t, err)

	restarted := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	require.NoError(t, restarted.EnsureLoadedStoreSchemas(), "the loaded previous-format commitment is accepted at the plan boundary")
	require.Equal(t, height, advanceBlock(t, restarted, valHash))
	require.Equal(t, height+1, advanceBlock(t, restarted, valHash))

	ctx = upgradeCtx(restarted)
	after, err := restarted.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, (taskmodule.AppModule{}).ConsensusVersion(), after[tasktypes.ModuleName])
	require.Equal(t, (hubmodule.AppModule{}).ConsensusVersion(), after[hubtypes.ModuleName])
	got, err := restarted.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, tasktypes.TaskFeeRuleVersionV3, got.Fee.FeeRuleVersion)
	meta, err := restarted.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(3), meta.ParamsVersion, "4 -> 5 recommits, 5 -> 6 moves to fee rule 3")
	require.NoError(t, restarted.TaskKeeper.EnsureParamsVersionInvariant(ctx))
	migratedHub, err := restarted.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, hubtypes.DefaultDispatchWeightParams(), migratedHub.DispatchWeight)
	require.NoError(t, New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID)).EnsureLoadedStoreSchemas())
}
