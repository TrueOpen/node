package app

import (
	"bytes"
	"reflect"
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

	shared "github.com/TrueOpen/node/x/shared/types"
	taskmodule "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func TestVerifierPanelUpgradeStartsFromCommittedPrePanelState(t *testing.T) {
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
	oldHash := taskParamsHashOfConsensusVersion4(t, SimAppChainID, 1, body)
	require.NoError(t, source.TaskKeeper.ParamsMeta.Set(ctx, tasktypes.TaskParamsMetaState{
		ParamsVersion: 1, UpdatedHeight: 1, ParamsHash: oldHash,
	}))
	versions, err := source.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	versions[tasktypes.ModuleName], versions["hub"] = 4, 3
	require.NoError(t, source.UpgradeKeeper.SetModuleVersionMap(ctx, versions))

	// Commit at H-1 as the old binary would, then open the committed store
	// through the new binary's real startup path before processing H.
	prior := source.LastBlockHeight() + 1
	height := prior + 1
	_, err = source.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: prior, Hash: testFinalizeBlockHash(prior), NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	// Seed the accepted plan after PreBlock. FinalizeBlock has already
	// flushed its cache, so write to the store that Commit will persist.
	finalizedCtx := source.NewUncachedContext(false, cmtproto.Header{Height: prior, ChainID: SimAppChainID})
	require.NoError(t, source.UpgradeKeeper.ScheduleUpgrade(finalizedCtx, upgradetypes.Plan{Name: TwoStepSamplingUpgradeName, Height: height}))
	_, err = source.Commit()
	require.NoError(t, err)
	require.Equal(t, prior, source.LastBlockHeight())

	// A known plan is not enough to accept a corrupted commitment. Use an
	// isolated check-state view so the committed database stays unchanged.
	tampered := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	checkCtx := tampered.NewContextLegacy(true, cmtproto.Header{Height: height - 1, ChainID: SimAppChainID})
	require.NoError(t, tampered.TaskKeeper.ParamsMeta.Set(checkCtx, tasktypes.TaskParamsMetaState{
		ParamsVersion: 1, UpdatedHeight: 1, ParamsHash: bytes.Repeat([]byte{0x7a}, 32),
	}))
	require.ErrorContains(t, tampered.EnsureLoadedStoreSchemas(), "current parameter metadata hash disagrees with its body")

	restarted := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	meta, err := restarted.TaskKeeper.GetTaskParamsMeta(upgradeCtx(restarted))
	require.NoError(t, err)
	require.Equal(t, oldHash, meta.ParamsHash, "opening the store does not migrate it")
	require.Equal(t, height, advanceBlock(t, restarted, valHash))
	require.Equal(t, height+1, advanceBlock(t, restarted, valHash))
	meta, err = restarted.TaskKeeper.GetTaskParamsMeta(upgradeCtx(restarted))
	require.NoError(t, err)
	require.Equal(t, uint64(2), meta.ParamsVersion)
	require.False(t, bytes.Equal(oldHash, meta.ParamsHash))
	require.NoError(t, New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID)).EnsureLoadedStoreSchemas())
}

// taskParamsHashOfConsensusVersion4 is the params commitment as the anchor
// audit release (task consensus version 4) computed it: the verification
// section ended at field 17, anchor_timeout_slash_bps.
func taskParamsHashOfConsensusVersion4(t *testing.T, chainID string, version uint64, p tasktypes.TaskParamsV1) []byte {
	t.Helper()
	fields := tasktypes.CanonicalTaskParamsTypedFields(p)
	other := p
	other.Verification.AnchorTimeoutSlashBps++
	changed := tasktypes.CanonicalTaskParamsTypedFields(other)
	section := -1
	for i := range fields {
		if !reflect.DeepEqual(fields[i], changed[i]) {
			require.Equal(t, -1, section)
			section = i
		}
	}
	require.NotEqual(t, -1, section)
	v := p.Verification
	fields[section] = shared.NestedCanonicalFieldV1(shared.NewCanonicalFrameBuilderV1().Field(shared.RawCanonicalFieldsV1(
		shared.Uint32BE(v.WorkerInferTimeoutSlashBps),
		shared.Uint32BE(v.ResultRevealMissingSlashBps),
		shared.Uint32BE(v.BuilderFaultSlashBps),
		shared.Uint32BE(v.AnchorRejectSlashBps),
		shared.Uint64BE(v.AnchorVerdictWindowBlocks),
		shared.Uint32BE(v.AnchorAuditMinRateBps),
		shared.Uint32BE(v.AnchorAuditRiskMarginBps),
		shared.Uint64BE(v.AnchorOpenWindowBlocks),
		shared.Uint64BE(v.AnchorProofWindowBlocks),
		shared.Uint32BE(v.AnchorTimeoutSlashBps),
	)...).Build())
	hash, err := shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainTaskParamsV1)).
		Raw([]byte(chainID), shared.Uint64BE(version)).
		Nested(shared.NewCanonicalFrameBuilderV1().Field(fields...).Build()).
		Sum()
	require.NoError(t, err)
	return hash
}

// The two-step sampling upgrade, run as a governance plan on a chain in the
// state the anchor audit release left: task module at consensus version 4 and
// a params commitment under that release's framing. Before the upgrade the
// parameter invariant fails; the plan runs the 4 -> 5 migration, after which
// the invariant holds, the module is at the binary's version, the chain keeps
// producing blocks and the application state exports.
func TestTwoStepSamplingUpgradeRecommitsTheTaskParams(t *testing.T) {
	app, valHash := bootUpgradeApp(t)
	advanceBlock(t, app, valHash)
	require.Equal(t, uint64(6), (taskmodule.AppModule{}).ConsensusVersion())

	ctx := upgradeCtx(app)
	body, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	stale := tasktypes.TaskParamsMetaState{
		ParamsVersion: 1, UpdatedHeight: 1,
		ParamsHash: taskParamsHashOfConsensusVersion4(t, SimAppChainID, 1, body),
	}
	require.NoError(t, app.TaskKeeper.ParamsMeta.Set(ctx, stale))
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	fromVM := module.VersionMap{}
	for name, version := range versions {
		fromVM[name] = version
	}
	fromVM[tasktypes.ModuleName] = 4
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, fromVM))
	require.ErrorContains(t, app.TaskKeeper.EnsureParamsVersionInvariant(ctx), "metadata hash disagrees",
		"the state the previous version left fails the invariant under this binary")

	upgradeHeight := app.LastBlockHeight() + 1
	scheduleUpgrade(t, app, TwoStepSamplingUpgradeName, upgradeHeight)
	require.Equal(t, upgradeHeight, advanceBlock(t, app, valHash))

	ctx = upgradeCtx(app)
	done, err := app.UpgradeKeeper.GetDoneHeight(ctx, TwoStepSamplingUpgradeName)
	require.NoError(t, err)
	require.Equal(t, upgradeHeight, done)
	after, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(6), after[tasktypes.ModuleName])

	require.NoError(t, app.TaskKeeper.EnsureParamsVersionInvariant(ctx))
	got, err := app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, body, got, "a valid body is not changed by the upgrade")
	meta, err := app.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), meta.ParamsVersion)
	require.Equal(t, uint64(upgradeHeight), meta.UpdatedHeight)
	want, err := tasktypes.TaskParamsHashV1(SimAppChainID, 2, got)
	require.NoError(t, err)
	require.Equal(t, want, meta.ParamsHash)
	archived, err := app.TaskKeeper.ParamsHistory.Get(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, body, archived.Params)

	// The chain keeps producing blocks and the state exports.
	advanceBlock(t, app, valHash)
	exported, err := app.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	require.NotEmpty(t, exported.AppState)
}

func TestPlannedUpgradesCarryTheTwoStepSamplingPlan(t *testing.T) {
	app, _ := bootUpgradeApp(t)
	names := map[string]bool{}
	for _, u := range app.plannedUpgrades() {
		names[u.name] = true
	}
	require.True(t, names[AnchorAuditUpgradeName])
	require.True(t, names[TwoStepSamplingUpgradeName])
	require.NoError(t, validateUpgrades(app.plannedUpgrades()))
	require.True(t, app.UpgradeKeeper.HasHandler(TwoStepSamplingUpgradeName))
}
