package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"cosmossdk.io/log"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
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
	t.Setenv(ScheduleUpgradeEnv, SpeechGenerationUpgradeName+"@5")
	app, valHash := bootUpgradeApp(t)

	runs := 0
	app.UpgradeKeeper.SetUpgradeHandler(SpeechGenerationUpgradeName, app.upgradeHandler(upgrade{
		name:            SpeechGenerationUpgradeName,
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
	done, err := app.UpgradeKeeper.GetDoneHeight(upgradeCtx(app), SpeechGenerationUpgradeName)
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
	t.Setenv(ScheduleUpgradeEnv, FirstTaskSettlementUpgradeName+"@3")
	app, valHash := bootUpgradeApp(t)
	const target = int64(3)
	for app.LastBlockHeight() < target {
		advanceBlock(t, app, valHash)
	}
	done, err := app.UpgradeKeeper.GetDoneHeight(upgradeCtx(app), FirstTaskSettlementUpgradeName)
	require.NoError(t, err)
	require.Equal(t, target, done)

	spec := &scheduledUpgrade{name: FirstTaskSettlementUpgradeName, height: target}
	require.NoError(t, app.scheduleUpgradeAtHeight(upgradeCtx(app).WithBlockHeight(target), spec))
	_, err = app.UpgradeKeeper.GetUpgradePlan(upgradeCtx(app))
	require.ErrorIs(t, err, upgradetypes.ErrNoUpgradePlanFound)

	// Any other height is ignored, and so is a different upgrade name.
	other := &scheduledUpgrade{name: SpeechGenerationUpgradeName, height: target + 1}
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

// TestScheduledUpgradeHardening_S05AndF10 verifies:
//  1. S-05.1: TRUEOPEN_SCHEDULE_UPGRADE refuses to start on mainnet chain IDs.
//  2. S-05.2: TRUEOPEN_SCHEDULE_UPGRADE refuses unregistered upgrade plan names at startup.
//  3. S-05.3: TRUEOPEN_SCHEDULE_UPGRADE refuses to overwrite an existing different scheduled governance plan.
//  4. F-10:   Conflicting on-disk data/upgrade-info.json refuses startup instead of silently selecting the wrong store loader.
func TestScheduledUpgradeHardening_S05AndF10(t *testing.T) {
	t.Run("S-05.1 refuses mainnet chain IDs at startup", func(t *testing.T) {
		t.Setenv(ScheduleUpgradeEnv, SpeechGenerationUpgradeName+"@5")
		for _, mainnetID := range []string{"trueopen-1", "cosmos-1", "trueopen_1", "mainnet"} {
			db := dbm.NewMemDB()
			t.Cleanup(func() { _ = db.Close() })
			opts := smokeAppOptions()
			opts[flags.FlagHome] = t.TempDir()
			require.PanicsWithError(t,
				fmt.Sprintf("%s is forbidden on mainnet chain %q (all mainnet upgrades require on-chain governance)", ScheduleUpgradeEnv, mainnetID),
				func() {
					_ = New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(mainnetID))
				},
			)
		}
	})

	t.Run("S-05.2 refuses unregistered upgrade plan name at startup", func(t *testing.T) {
		t.Setenv(ScheduleUpgradeEnv, "v0.6.99-unregistered-typo@5")
		db := dbm.NewMemDB()
		t.Cleanup(func() { _ = db.Close() })
		opts := smokeAppOptions()
		opts[flags.FlagHome] = t.TempDir()
		require.Panics(t, func() {
			_ = New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID("trueopen-localnet-1"))
		})
	})

	t.Run("S-05.3 refuses to overwrite existing different scheduled governance plan", func(t *testing.T) {
		app, _ := bootUpgradeApp(t)
		scheduleUpgrade(t, app, FirstTaskSettlementUpgradeName, app.LastBlockHeight()+5)

		// Startup validation on loaded state rejects conflicting TRUEOPEN_SCHEDULE_UPGRADE.
		app.scheduledUpgrade = &scheduledUpgrade{name: SpeechGenerationUpgradeName, height: app.LastBlockHeight() + 2}
		err := app.EnsureLoadedStoreSchemas()
		require.Error(t, err)
		require.ErrorContains(t, err, "refuses to overwrite existing scheduled governance upgrade plan")

		// PreBlocker scheduleUpgradeAtHeight also refuses to overwrite an existing governance plan.
		targetH := app.LastBlockHeight() + 2
		err = app.scheduleUpgradeAtHeight(
			upgradeCtx(app).WithBlockHeight(targetH),
			&scheduledUpgrade{name: SpeechGenerationUpgradeName, height: targetH},
		)
		require.Error(t, err)
		require.ErrorContains(t, err, "refuses to overwrite existing scheduled governance upgrade plan")
	})

	t.Run("F-10 refuses conflicting on-disk upgrade-info.json at startup", func(t *testing.T) {
		homeDir := t.TempDir()
		dataDir := filepath.Join(homeDir, "data")
		require.NoError(t, os.MkdirAll(dataDir, 0o755))

		staleInfo, err := json.Marshal(upgradetypes.Plan{
			Name:   Audit3UpgradeName,
			Height: 42,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, upgradetypes.UpgradeInfoFilename), staleInfo, 0o600))

		t.Setenv(ScheduleUpgradeEnv, UnifiedDevnetV0611UpgradeName+"@100")
		db := dbm.NewMemDB()
		t.Cleanup(func() { _ = db.Close() })
		opts := smokeAppOptions()
		opts[flags.FlagHome] = homeDir

		require.Panics(t, func() {
			_ = New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID("trueopen-localnet-1"))
		}, "conflicting on-disk upgrade-info.json must refuse startup rather than silently bypassing store loader")
	})
}
