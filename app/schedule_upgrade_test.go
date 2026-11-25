package app

import (
	"testing"

	upgradetypes "cosmossdk.io/x/upgrade/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubmodule "github.com/TrueOpen/node/x/hub/module"
	taskmodule "github.com/TrueOpen/node/x/task/module"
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
