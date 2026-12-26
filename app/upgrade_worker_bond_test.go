package app

import (
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// TestScheduledWorkerBondMultipleUpgrade is the devnet path: a chain at the
// module versions of the running binary (hub 5) whose Hub parameters carry a
// recorded commitment and k = 0. The previous binary halts at H-1 and every
// validator starts this one with TRUEOPEN_SCHEDULE_UPGRADE=
// v0.6.9-worker-bond-multiple@H. Nothing changes before H; at H hub 5 -> 6
// writes worker_bond_order_value_multiple = 400 and commits the parameter
// body as the next params version, and from then on the Hub parameters the
// dispatch record check reads carry the multiple.
func TestScheduledWorkerBondMultipleUpgrade(t *testing.T) {
	const target = int64(6)
	t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@%d", WorkerBondMultipleUpgradeName, target))
	app, valHash := bootUpgradeApp(t)
	ctx := upgradeCtx(app)

	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(9), versions[hubtypes.ModuleName])
	versions[hubtypes.ModuleName] = 5
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, versions))
	params, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Zero(t, params.Service.WorkerBondOrderValueMultiple)
	recorded, err := hubtypes.HubParamsHash(SimAppChainID, 4, params)
	require.NoError(t, err)
	require.NoError(t, app.HubKeeper.ParamsMeta.Set(ctx, hubtypes.HubParamsMetaState{ParamsVersion: 4, ParamsHash: recorded, UpdatedHeight: 1}))

	for app.LastBlockHeight() < target-1 {
		advanceBlock(t, app, valHash)
		got, err := app.UpgradeKeeper.GetModuleVersionMap(upgradeCtx(app))
		require.NoError(t, err)
		require.Equal(t, uint64(5), got[hubtypes.ModuleName], "no migration before the chosen height")
		require.Zero(t, app.HubKeeper.GetHubParams(upgradeCtx(app)).WorkerQuota.BondOrderValueMultiple)
	}
	require.Equal(t, target, advanceBlock(t, app, valHash))

	after := upgradeCtx(app)
	got, err := app.UpgradeKeeper.GetModuleVersionMap(after)
	require.NoError(t, err)
	require.Equal(t, uint64(9), got[hubtypes.ModuleName], "hub 5 -> 6 -> 7 -> 8 -> 9")
	done, err := app.UpgradeKeeper.GetDoneHeight(after, WorkerBondMultipleUpgradeName)
	require.NoError(t, err)
	require.Equal(t, target, done)
	params, err = app.HubKeeper.Params.Get(after)
	require.NoError(t, err)
	require.Equal(t, hubtypes.RecommendedWorkerBondOrderValueMultiple, params.Service.WorkerBondOrderValueMultiple)
	require.Equal(t, hubtypes.RecommendedWorkerBondOrderValueMultiple, app.HubKeeper.GetHubParams(sdk.UnwrapSDKContext(after)).WorkerQuota.BondOrderValueMultiple)
	meta, err := app.HubKeeper.GetHubParamsMeta(after)
	require.NoError(t, err)
	require.Equal(t, uint64(5), meta.ParamsVersion)
	want, err := hubtypes.HubParamsHash(SimAppChainID, 5, params)
	require.NoError(t, err)
	require.Equal(t, want, meta.ParamsHash)
	require.NoError(t, app.EnsureLoadedStoreSchemas())
	advanceBlock(t, app, valHash)
}
