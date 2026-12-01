package app

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/stretchr/testify/require"

	taskmodule "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// The fee rule 3 upgrade on a chain in the state the previous release left:
// task module at consensus version 5 and a fee rule 2 parameter body whose
// commitment the new framing reproduces. The plan runs the 5 -> 6 migration:
// the body moves to fee rule 3 with zero rates as a new params version, the
// fee rule 2 body is archived as recorded, and the chain goes on and exports.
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
	fromVM[tasktypes.ModuleName] = 5
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, fromVM))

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
