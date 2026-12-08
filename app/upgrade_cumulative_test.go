package app

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"

	"cosmossdk.io/log"
	storetypes "cosmossdk.io/store/types"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	hubmodule "github.com/TrueOpen/node/x/hub/module"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	shieldmodule "github.com/TrueOpen/node/x/shield/module"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	taskmodule "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// TestUpgrade_CumulativeFromPreShieldedPool runs a plan of this binary on a
// chain that never applied v0.6.6-isolated-session-base or
// v0.6.7-shielded-pool: task at version 6 with a gas reimbursement row whose
// fee-payer index is missing, no x/shield store in the last commit and no
// x/shield entry in the module version map. That is the state of a chain
// built before v0.6.6 (hub 5, task 6). The previous binary halts at the plan
// height and writes upgrade-info.json; this binary must open the store, run
// every skipped step and keep producing blocks.
//
// With dropShield false the chain already holds the x/shield store, as after
// v0.6.7; the plan must leave that store and its state alone.
func TestUpgrade_CumulativeFromPreShieldedPool(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		plan       string
		dropShield bool
	}{
		{name: "speech plan on a chain without x/shield", plan: SpeechGenerationUpgradeName, dropShield: true},
		{name: "shielded pool plan on a chain without x/shield", plan: ShieldedPoolUpgradeName, dropShield: true},
		{name: "speech plan on a chain with x/shield", plan: SpeechGenerationUpgradeName, dropShield: false},
		{name: "worker bond plan on a chain without x/shield", plan: WorkerBondMultipleUpgradeName, dropShield: true},
		{name: "worker bond plan on a chain with x/shield", plan: WorkerBondMultipleUpgradeName, dropShield: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			runCumulativeUpgrade(t, testCase.plan, testCase.dropShield)
		})
	}
}

func runCumulativeUpgrade(t *testing.T, planName string, dropShield bool) {
	homeDir := t.TempDir()
	dataDir := filepath.Join(homeDir, "data")
	opts := smokeAppOptions()
	opts[flags.FlagHome] = homeDir
	openDB := func() dbm.DB {
		db, err := dbm.NewPebbleDB("application", dataDir, nil)
		require.NoError(t, err)
		return db
	}

	db := openDB()
	source := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	stateBytes, valHash := buildMinimalGenesis(t, source)
	initChainAndCommit(t, source, stateBytes, valHash)

	prior := source.LastBlockHeight() + 1
	_, err := source.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: prior, Hash: testFinalizeBlockHash(prior), NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	ctx := source.NewUncachedContext(false, cmtproto.Header{Height: prior, ChainID: SimAppChainID})

	// Task 6: a retained reimbursement row whose derived index v0.6.6 backfills.
	payerPriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x68}, 32))
	_, payerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(payerPriv.PubKey().SerializeCompressed())
	require.NoError(t, err)
	taskID := bytes.Repeat([]byte{0x74}, 32)
	txHash := bytes.Repeat([]byte{0x75}, 32)
	primaryKey := tasktypes.NewTaskGasReimbursementKey(tasktypes.NewTaskKey(taskID), txHash, 0)
	require.NoError(t, source.TaskKeeper.WriteGasReimbursement(ctx, primaryKey, tasktypes.TaskGasReimbursementV1{
		TaskId:            taskID,
		TxHash:            txHash,
		ItemIndex:         0,
		ReimbursementKind: tasktypes.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_DISPATCH_RECORD,
		FeePayer:          payerAcc.String(),
		GasBasis:          21_000,
		ActualFeePaid:     shared.NewAmount(21_000),
		NecessaryFee:      shared.NewAmount(21_000),
		ReimbursedAmount:  shared.NewAmount(21_000),
		FeePolicyVersion:  1,
		AcceptedHeight:    1,
	}))
	idxKey := tasktypes.NewGasReimbursementByFeePayerKey(payerAcc, taskID, txHash, 0)
	require.NoError(t, source.TaskKeeper.GasReimbursementByFeePayerIndex.Remove(ctx, idxKey))

	versions, err := source.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	versions[tasktypes.ModuleName] = 6
	// Hub 5: before the worker bond multiple (hub 5 -> 6).
	versions[hubtypes.ModuleName] = 5
	require.NoError(t, source.UpgradeKeeper.SetModuleVersionMap(ctx, versions))
	hubParamsBefore, err := source.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Zero(t, hubParamsBefore.Service.WorkerBondOrderValueMultiple)
	if dropShield {
		// A chain built before v0.6.7 has no x/shield entry at all, which is
		// not the same as an entry at version 0: RunMigrations initializes a
		// module that is absent from the map with its DefaultGenesis.
		upgradeStore := ctx.KVStore(source.UnsafeFindStoreKey(upgradetypes.StoreKey))
		upgradeStore.Delete(append([]byte{upgradetypes.VersionMapByte}, []byte(shieldtypes.ModuleName)...))
	}
	shieldParamsBefore, err := source.ShieldKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.False(t, shieldParamsBefore.ShieldPaused, "genesis x/shield starts unpaused; the upgrade must not overwrite it")

	_, err = source.Commit()
	require.NoError(t, err)

	// Height prior+1 is the last block of the previous binary, and the plan is
	// stored in it (a binary that registers the handler refuses a plan whose
	// height has not been reached).
	upgradeHeight := prior + 2
	plan := upgradetypes.Plan{Name: planName, Height: upgradeHeight}
	_, err = source.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: prior + 1, Hash: testFinalizeBlockHash(prior + 1), NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	planCtx := source.NewUncachedContext(false, cmtproto.Header{Height: prior + 1, ChainID: SimAppChainID})
	require.NoError(t, source.UpgradeKeeper.ScheduleUpgrade(planCtx, plan))
	_, err = source.Commit()
	require.NoError(t, err)
	require.Equal(t, upgradeHeight-1, source.LastBlockHeight())
	if dropShield {
		// A chain built before v0.6.7 has neither an x/shield entry in the
		// commit info of its last block nor any data under the x/shield store
		// prefix.
		dropStoreFromLastCommit(t, db, upgradeHeight-1, shieldtypes.StoreKey)
	}
	require.NoError(t, db.Close())

	if dropShield {
		// Without the plan's store upgrade this binary cannot open that store:
		// this is the halt a non-cumulative plan causes.
		db = openDB()
		plain := New(log.NewNopLogger(), db, nil, false, opts, baseapp.SetChainID(SimAppChainID))
		require.ErrorContains(t, plain.LoadLatestVersion(), "version of store shield mismatch")
		require.NoError(t, db.Close())
	}

	// The previous binary halts at the plan height and writes the plan to disk.
	db = openDB()
	halted := New(log.NewNopLogger(), db, nil, false, opts, baseapp.SetChainID(SimAppChainID))
	require.NoError(t, halted.UpgradeKeeper.DumpUpgradeInfoToDisk(upgradeHeight, plan))
	require.NoError(t, db.Close())

	db = openDB()
	upgraded := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	require.Equal(t, upgradeHeight-1, upgraded.LastBlockHeight())
	require.NoError(t, upgraded.EnsureLoadedStoreSchemas(), "the new binary must pass the startup checks at plan.Height-1")
	require.Equal(t, upgradeHeight, advanceBlock(t, upgraded, valHash))

	after := upgradeCtx(upgraded)
	done, err := upgraded.UpgradeKeeper.GetDoneHeight(after, planName)
	require.NoError(t, err)
	require.Equal(t, upgradeHeight, done)
	afterVersions, err := upgraded.UpgradeKeeper.GetModuleVersionMap(after)
	require.NoError(t, err)
	require.Equal(t, (taskmodule.AppModule{}).ConsensusVersion(), afterVersions[tasktypes.ModuleName])
	require.Equal(t, (hubmodule.AppModule{}).ConsensusVersion(), afterVersions[hubtypes.ModuleName])
	require.Equal(t, (shieldmodule.AppModule{}).ConsensusVersion(), afterVersions[shieldtypes.ModuleName])
	hasIdx, err := upgraded.TaskKeeper.GasReimbursementByFeePayerIndex.Has(after, idxKey)
	require.NoError(t, err)
	require.True(t, hasIdx, "task 6 -> 7 must run in the same handler")
	hubParamsAfter, err := upgraded.HubKeeper.Params.Get(after)
	require.NoError(t, err)
	require.Equal(t, hubtypes.RecommendedWorkerBondOrderValueMultiple, hubParamsAfter.Service.WorkerBondOrderValueMultiple,
		"hub 5 -> 6 must run in the same handler")

	shieldParams, err := upgraded.ShieldKeeper.Params.Get(after)
	require.NoError(t, err)
	if dropShield {
		require.True(t, shieldParams.ShieldPaused, "x/shield added by the upgrade must start paused, as under v0.6.7")
	} else {
		require.Equal(t, shieldParamsBefore, shieldParams, "an existing x/shield store must be kept as it was")
	}
	require.NoError(t, upgraded.EnsureLoadedStoreSchemas())
	advanceBlock(t, upgraded, valHash)
	last := upgraded.LastBlockHeight()
	require.NoError(t, db.Close())

	// A restart after the upgrade loads the store with the default loader,
	// although upgrade-info.json is still on disk.
	db = openDB()
	defer db.Close()
	restarted := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	require.Equal(t, last, restarted.LastBlockHeight())
	advanceBlock(t, restarted, valHash)
}

func dropStoreFromLastCommit(t *testing.T, db dbm.DB, version int64, name string) {
	t.Helper()
	infoKey := []byte(fmt.Sprintf("s/%d", version))
	bz, err := db.Get(infoKey)
	require.NoError(t, err)
	require.NotNil(t, bz)
	var info storetypes.CommitInfo
	require.NoError(t, info.Unmarshal(bz))
	kept := info.StoreInfos[:0]
	for _, store := range info.StoreInfos {
		if store.Name != name {
			kept = append(kept, store)
		}
	}
	require.Len(t, kept, len(info.StoreInfos)-1)
	info.StoreInfos = kept
	bz, err = info.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(infoKey, bz))

	prefix := []byte("s/k:" + name + "/")
	it, err := db.Iterator(prefix, storetypes.PrefixEndBytes(prefix))
	require.NoError(t, err)
	var keys [][]byte
	for ; it.Valid(); it.Next() {
		keys = append(keys, bytes.Clone(it.Key()))
	}
	require.NoError(t, it.Close())
	require.NotEmpty(t, keys)
	for _, key := range keys {
		require.NoError(t, db.Delete(key))
	}
}
