package app

import (
	"testing"

	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// setPreTuneParams puts the three parameters at the values a testnet started
// from the earlier seed has, so the upgrade has something to change.
func setPreTuneParams(t *testing.T, app *App) {
	t.Helper()
	ctx := upgradeCtx(app)
	hub, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	hub.Service.ObjectiveForgerySlashBps = 300
	require.NoError(t, app.HubKeeper.Params.Set(ctx, hub))
	task, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	task.Challenge.ChallengeOpenBond = shared.NewAmount(0)
	task.Session.MaxOrderSequencesPerActiveSession = 4096
	require.NoError(t, app.TaskKeeper.Params.Set(ctx, task))
}

func TestParamsTuneUpgradeChangesOnlyTheThreeValuesAtThatHeight(t *testing.T) {
	const target = int64(5)
	t.Setenv(ScheduleUpgradeEnv, ParamsTuneUpgradeName+"@5")
	app, valHash := bootUpgradeApp(t)
	setPreTuneParams(t, app)

	ctx := upgradeCtx(app)
	hubBefore, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	hubMetaBefore, err := app.HubKeeper.GetHubParamsMeta(ctx)
	require.NoError(t, err)
	taskBefore, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	taskMetaBefore, err := app.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	versionsBefore, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)

	for app.LastBlockHeight() < target-1 {
		advanceBlock(t, app, valHash)
	}
	hubNow, err := app.HubKeeper.Params.Get(upgradeCtx(app))
	require.NoError(t, err)
	require.Equal(t, hubBefore, hubNow, "nothing changes before the chosen height")

	require.Equal(t, target, advanceBlock(t, app, valHash))

	ctx = upgradeCtx(app)
	hubAfter, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	wantHub := hubBefore
	wantHub.Service.ObjectiveForgerySlashBps = 30
	require.Equal(t, wantHub, hubAfter, "only objective_forgery_slash_bps may change in the Hub params")

	taskAfter, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	wantTask := taskBefore
	wantTask.Challenge.ChallengeOpenBond = shared.NewAmount(100000)
	wantTask.Session.MaxOrderSequencesPerActiveSession = 65536
	require.Equal(t, wantTask, taskAfter, "only the two Task values may change")

	hubMetaAfter, err := app.HubKeeper.GetHubParamsMeta(ctx)
	require.NoError(t, err)
	require.Equal(t, hubMetaBefore.ParamsVersion+1, hubMetaAfter.ParamsVersion)
	taskMetaAfter, err := app.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	require.Equal(t, taskMetaBefore.ParamsVersion+1, taskMetaAfter.ParamsVersion)

	versionsAfter, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, versionsBefore, versionsAfter, "the module versions do not change")

	// The chain keeps going and a second run of the step changes nothing: a
	// parameter set that already holds the values keeps its version.
	advanceBlock(t, app, valHash)
	require.NoError(t, app.tuneParams(upgradeCtx(app)))
	hubMetaAgain, err := app.HubKeeper.GetHubParamsMeta(upgradeCtx(app))
	require.NoError(t, err)
	require.Equal(t, hubMetaAfter.ParamsVersion, hubMetaAgain.ParamsVersion)
	taskMetaAgain, err := app.TaskKeeper.GetTaskParamsMeta(upgradeCtx(app))
	require.NoError(t, err)
	require.Equal(t, taskMetaAfter.ParamsVersion, taskMetaAgain.ParamsVersion)
}

func TestParamsTuneKeepsOtherTunedValues(t *testing.T) {
	// A chain whose operators changed other parameters keeps them: the step
	// rewrites three fields of the live set, not a stored copy of a whole set.
	app, _ := bootUpgradeApp(t)
	setPreTuneParams(t, app)
	ctx := upgradeCtx(app)
	hub, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	hub.Service.MinTaskLiability = shared.NewAmount(20000)
	require.NoError(t, app.HubKeeper.Params.Set(ctx, hub))

	require.NoError(t, app.tuneParams(upgradeCtx(app)))

	after, err := app.HubKeeper.Params.Get(upgradeCtx(app))
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(20000), after.Service.MinTaskLiability)
	require.Equal(t, uint32(30), after.Service.ObjectiveForgerySlashBps)
}

func TestParamsTuneIsRefusedWhenTheMsgServerRefusesTheChange(t *testing.T) {
	// The step must not write what the Msg servers would not accept: a stale
	// version in the meta row is refused by the expected_version check, and the
	// upgrade then fails instead of being skipped.
	app, _ := bootUpgradeApp(t)
	setPreTuneParams(t, app)
	require.NoError(t, app.tuneParams(upgradeCtx(app)))

	// Make the Task params differ again without moving their version row, then
	// ask the servers directly with the wrong expected version.
	ctx := upgradeCtx(app)
	meta, err := app.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	task, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	task.Session.MaxOrderSequencesPerActiveSession = 1
	err = app.execAsAuthority(ctx, &tasktypes.MsgUpdateTaskParams{
		ExpectedVersion: meta.ParamsVersion + 7,
		Params:          task,
		Authority:       authtypes.NewModuleAddress(govtypes.ModuleName).String(),
	})
	require.ErrorContains(t, err, "expected_version")
}
