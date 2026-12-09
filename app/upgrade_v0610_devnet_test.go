package app

import (
	"fmt"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// TestV0610UpgradeFromTheDevnetShape is the devnet upgrade after the third
// audit (plan v0.6.10-audit3). The running binary is devnet/v0.6.9-candidate
// at hub 6 with worker_bond_order_value_multiple = 400 (Hub parameters
// version 5), imgV1 jailed with jail_count 2 and the episode start plan
// v0.6.9 seeded at its upgrade height, an UNBONDING operator with a jail
// that plan v0.6.9 skipped, and an operator that was never jailed. Every
// validator stops the old binary at H-1 and starts this one with
// TRUEOPEN_SCHEDULE_UPGRADE=v0.6.10-audit3@H. At H the one hub 6 -> 7
// migration gives the UNBONDING operator its episode start (H: none of its
// jails has a surviving fault row) and keeps imgV1's; k, the parameter
// version and every jail count are unchanged, the stores pass the startup
// checks before and after a restart and the chain keeps producing blocks.
func TestV0610UpgradeFromTheDevnetShape(t *testing.T) {
	const target = int64(5)
	const seeded = uint64(2) // plan v0.6.9's upgrade height, in this chain's terms
	t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@%d", Audit3UpgradeName, target))
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	home := t.TempDir()
	app := newStageDutyApp(t, db, home)
	raw, valHash, operators := devnetShapeGenesis(t, app, []devnetOperator{
		{status: hubtypes.ServiceBondStatusJailed, jailCount: 2},
		{status: hubtypes.ServiceBondStatusUnbonding, jailCount: 1},
		{status: hubtypes.ServiceBondStatusRegistered},
	})
	initChainAndCommit(t, app, raw, valHash)
	imgV1, unbonding, free := operators[0], operators[1], operators[2]

	// The running binary's state: hub at 6, k = 400 committed as Hub
	// parameters version 5, imgV1's episode start seeded by plan v0.6.9.
	ctx := upgradeCtx(app)
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	versions[hubtypes.ModuleName] = 6
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, versions))
	params, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	params.Service.WorkerBondOrderValueMultiple = hubtypes.RecommendedWorkerBondOrderValueMultiple
	require.NoError(t, app.HubKeeper.Params.Set(ctx, params))
	recorded, err := hubtypes.HubParamsHash(SimAppChainID, 5, params)
	require.NoError(t, err)
	require.NoError(t, app.HubKeeper.ParamsMeta.Set(ctx, hubtypes.HubParamsMetaState{ParamsVersion: 5, ParamsHash: recorded, UpdatedHeight: 1}))
	for _, operator := range []string{unbonding, free} {
		require.NoError(t, app.HubKeeper.JailEscalationHeight.Remove(ctx, operator))
	}
	require.NoError(t, app.HubKeeper.JailEscalationHeight.Set(ctx, imgV1, seeded))

	for app.LastBlockHeight() < target-1 {
		advanceBlock(t, app, valHash)
		has, err := app.HubKeeper.JailEscalationHeight.Has(upgradeCtx(app), unbonding)
		require.NoError(t, err)
		require.False(t, has, "nothing is written before the upgrade height")
	}
	require.Equal(t, target, advanceBlock(t, app, valHash))

	after := upgradeCtx(app)
	got, err := app.UpgradeKeeper.GetModuleVersionMap(after)
	require.NoError(t, err)
	require.Equal(t, uint64(7), got[hubtypes.ModuleName])
	done, err := app.UpgradeKeeper.GetDoneHeight(after, Audit3UpgradeName)
	require.NoError(t, err)
	require.Equal(t, target, done)
	params, err = app.HubKeeper.Params.Get(after)
	require.NoError(t, err)
	require.Equal(t, hubtypes.RecommendedWorkerBondOrderValueMultiple, params.Service.WorkerBondOrderValueMultiple, "k is unchanged")
	meta, err := app.HubKeeper.GetHubParamsMeta(after)
	require.NoError(t, err)
	require.Equal(t, uint64(5), meta.ParamsVersion, "no parameter change")

	start, err := app.HubKeeper.JailEscalationHeight.Get(after, imgV1)
	require.NoError(t, err)
	require.Equal(t, seeded, start, "imgV1's episode start from plan v0.6.9 is kept")
	start, err = app.HubKeeper.JailEscalationHeight.Get(after, unbonding)
	require.NoError(t, err)
	require.Equal(t, uint64(target), start, "an UNBONDING operator with a jail gets its episode start")
	has, err := app.HubKeeper.JailEscalationHeight.Has(after, free)
	require.NoError(t, err)
	require.False(t, has, "an operator never jailed gets no row")
	for operator, count := range map[string]uint32{imgV1: 2, unbonding: 1, free: 0} {
		bond, err := app.HubKeeper.GetServiceBondState(after, operator)
		require.NoError(t, err)
		require.Equal(t, count, bond.JailCount, "the upgrade changes no jail count")
	}

	require.NoError(t, app.EnsureLoadedStoreSchemas())
	for i := 0; i < 3; i++ {
		advanceBlock(t, app, valHash)
	}
	require.NoError(t, newStageDutyApp(t, db, home).EnsureLoadedStoreSchemas())
}
