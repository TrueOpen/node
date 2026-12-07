package app

import (
	"fmt"
	"testing"

	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubmodule "github.com/TrueOpen/node/x/hub/module"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	taskmodule "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func TestParseScheduledUpgrade(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		value   string
		want    *scheduledUpgrade
		wantErr string
	}{
		{name: "unset", value: ""},
		{name: "blank", value: "   "},
		{name: "name and height", value: "v0.6.0-anchor-audit@1234", want: &scheduledUpgrade{name: "v0.6.0-anchor-audit", height: 1234}},
		{name: "no height", value: "x", wantErr: "<upgrade name>@<height>"},
		{name: "empty name", value: "@5", wantErr: "<upgrade name>@<height>"},
		{name: "empty height", value: "x@", wantErr: "<upgrade name>@<height>"},
		{name: "text height", value: "x@abc", wantErr: "positive integer"},
		{name: "zero height", value: "x@0", wantErr: "positive integer"},
		{name: "negative height", value: "x@-3", wantErr: "positive integer"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := parseScheduledUpgrade(testCase.value)
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, testCase.want, got)
		})
	}
}

func TestScheduledUpgradeRunsTheHandlerOnlyAtThatHeight(t *testing.T) {
	const target = int64(5)
	t.Setenv(ScheduleUpgradeEnv, "hooked@5")
	app, valHash := bootUpgradeApp(t)

	runs := 0
	app.UpgradeKeeper.SetUpgradeHandler("hooked", app.upgradeHandler(upgrade{
		name:            "hooked",
		afterMigrations: func(sdk.Context) error { runs++; return nil },
	}))

	// Before the target height nothing is scheduled, although the binary
	// already carries the handler.
	for app.LastBlockHeight() < target-1 {
		advanceBlock(t, app, valHash)
		_, err := app.UpgradeKeeper.GetUpgradePlan(upgradeCtx(app))
		require.ErrorIs(t, err, upgradetypes.ErrNoUpgradePlanFound)
		require.Zero(t, runs)
	}

	require.Equal(t, target, advanceBlock(t, app, valHash))
	require.Equal(t, 1, runs)
	done, err := app.UpgradeKeeper.GetDoneHeight(upgradeCtx(app), "hooked")
	require.NoError(t, err)
	require.Equal(t, target, done)
	_, err = app.UpgradeKeeper.GetUpgradePlan(upgradeCtx(app))
	require.ErrorIs(t, err, upgradetypes.ErrNoUpgradePlanFound, "an applied plan must be cleared")

	// The chain goes on and the upgrade is never scheduled again.
	for i := 0; i < 3; i++ {
		advanceBlock(t, app, valHash)
	}
	require.Equal(t, 1, runs)
}

func TestScheduledUpgradeIsNotScheduledAgainOnceDone(t *testing.T) {
	// A node restarted after the upgrade still carries the variable, and a
	// replay of the target height finds the upgrade already done.
	t.Setenv(ScheduleUpgradeEnv, "again@3")
	app, valHash := bootUpgradeApp(t)
	const target = int64(3)
	app.UpgradeKeeper.SetUpgradeHandler("again", app.upgradeHandler(upgrade{name: "again"}))
	for app.LastBlockHeight() < target {
		advanceBlock(t, app, valHash)
	}
	done, err := app.UpgradeKeeper.GetDoneHeight(upgradeCtx(app), "again")
	require.NoError(t, err)
	require.Equal(t, target, done)

	spec := &scheduledUpgrade{name: "again", height: target}
	require.NoError(t, app.scheduleUpgradeAtHeight(upgradeCtx(app).WithBlockHeight(target), spec))
	_, err = app.UpgradeKeeper.GetUpgradePlan(upgradeCtx(app))
	require.ErrorIs(t, err, upgradetypes.ErrNoUpgradePlanFound)

	// Any other height is ignored, and so is a different upgrade name.
	other := &scheduledUpgrade{name: "other", height: target + 1}
	require.NoError(t, app.scheduleUpgradeAtHeight(upgradeCtx(app).WithBlockHeight(target), other))
	_, err = app.UpgradeKeeper.GetUpgradePlan(upgradeCtx(app))
	require.ErrorIs(t, err, upgradetypes.ErrNoUpgradePlanFound)
}

func TestScheduledUpgradeWithoutTheVariableDoesNothing(t *testing.T) {
	app, valHash := bootUpgradeApp(t)
	runs := 0
	app.UpgradeKeeper.SetUpgradeHandler("quiet", app.upgradeHandler(upgrade{
		name:            "quiet",
		afterMigrations: func(sdk.Context) error { runs++; return nil },
	}))
	for app.LastBlockHeight() < 8 {
		advanceBlock(t, app, valHash)
	}
	require.Zero(t, runs)
	done, err := app.UpgradeKeeper.GetDoneHeight(upgradeCtx(app), "quiet")
	require.NoError(t, err)
	require.Zero(t, done)
}

// TestScheduledAnchorAuditUpgradeMigratesAtThatHeight is the check that matters
// for a running chain: from the module versions of the previous binary (task 3,
// hub 2) the upgrade the testnet needs migrates exactly at the chosen height
// and not before.
func TestScheduledAnchorAuditUpgradeMigratesAtThatHeight(t *testing.T) {
	const target = int64(6)
	t.Setenv(ScheduleUpgradeEnv, AnchorAuditUpgradeName+"@6")
	app, valHash := bootUpgradeApp(t)

	versions, err := app.UpgradeKeeper.GetModuleVersionMap(upgradeCtx(app))
	require.NoError(t, err)
	wantTask := (taskmodule.AppModule{}).ConsensusVersion()
	wantHub := (hubmodule.AppModule{}).ConsensusVersion()
	require.Equal(t, wantTask, versions["task"])
	require.Equal(t, wantHub, versions["hub"])
	versions["task"] = 3
	versions["hub"] = 2
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(upgradeCtx(app), versions))

	for app.LastBlockHeight() < target-1 {
		advanceBlock(t, app, valHash)
		got, err := app.UpgradeKeeper.GetModuleVersionMap(upgradeCtx(app))
		require.NoError(t, err)
		require.Equal(t, uint64(3), got["task"], "no migration before the chosen height")
		require.Equal(t, uint64(2), got["hub"])
	}

	require.Equal(t, target, advanceBlock(t, app, valHash))
	got, err := app.UpgradeKeeper.GetModuleVersionMap(upgradeCtx(app))
	require.NoError(t, err)
	require.Equal(t, wantTask, got["task"])
	require.Equal(t, wantHub, got["hub"])
	done, err := app.UpgradeKeeper.GetDoneHeight(upgradeCtx(app), AnchorAuditUpgradeName)
	require.NoError(t, err)
	require.Equal(t, target, done)

	advanceBlock(t, app, valHash)
}

// The testnet path: a chain at task 4 and hub 3 carrying a leaked stage duty
// count stops at H-1 and starts the new binary with the hook set to H. No plan
// is stored yet, so the startup checks must take the hook's plan as due: the
// previous-format parameter check applies, and the stage duty count waits for
// the upgrade's recount.
func TestScheduledUpgradeIsDueAtStartupOfThePriorBlock(t *testing.T) {
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	home := t.TempDir()
	source := newStageDutyApp(t, db, home)
	raw, valHash, operator := stageDutyGenesis(t, source, stageDutyOperator{})
	initChainAndCommit(t, source, raw, valHash)
	ctx := upgradeCtx(source)
	body, err := source.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	body.Fee.FeeRuleVersion = tasktypes.TaskFeeRuleVersionV2
	body.Fee.RoutingFeeBps, body.Fee.ModelRevenueBps = 0, 0
	require.NoError(t, source.TaskKeeper.Params.Set(ctx, body))
	require.NoError(t, source.TaskKeeper.ParamsMeta.Set(ctx, tasktypes.TaskParamsMetaState{
		ParamsVersion: 1, UpdatedHeight: 1, ParamsHash: taskParamsHashOfConsensusVersion4(t, SimAppChainID, 1, body),
	}))
	hubParams, err := source.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	hubParams.DispatchWeight = hubtypes.DispatchWeightParamsV1{}
	require.NoError(t, source.HubKeeper.Params.Set(ctx, hubParams))
	versions, err := source.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	versions[tasktypes.ModuleName], versions[hubtypes.ModuleName] = 4, 3
	require.NoError(t, source.UpgradeKeeper.SetModuleVersionMap(ctx, versions))
	setPendingStageDutyCount(t, ctx, source, operator, 2)
	prior := source.LastBlockHeight() + 1
	height := prior + 1
	_, err = source.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: prior, Hash: testFinalizeBlockHash(prior), NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	_, err = source.Commit()
	require.NoError(t, err)

	// Without the hook the same state is refused.
	require.Panics(t, func() { newStageDutyApp(t, db, home) })

	t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@%d", RevenueSplitUpgradeName, height))
	restarted := newStageDutyApp(t, db, home)
	plan, due, err := restarted.upgradeDueAtNextBlock(upgradeCtx(restarted))
	require.NoError(t, err)
	require.True(t, due)
	require.Equal(t, upgradetypes.Plan{Name: RevenueSplitUpgradeName, Height: height}, plan)
	require.Equal(t, height, advanceBlock(t, restarted, valHash))

	ctx = upgradeCtx(restarted)
	after, err := restarted.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, (taskmodule.AppModule{}).ConsensusVersion(), after[tasktypes.ModuleName])
	require.Equal(t, (hubmodule.AppModule{}).ConsensusVersion(), after[hubtypes.ModuleName])
	count, _ := pendingStageDutyCount(t, ctx, restarted, operator)
	require.Zero(t, count)
	_, due, err = restarted.upgradeDueAtNextBlock(ctx)
	require.NoError(t, err)
	require.False(t, due, "a done upgrade is not due again")
	require.NoError(t, newStageDutyApp(t, db, home).EnsureLoadedStoreSchemas())
}
