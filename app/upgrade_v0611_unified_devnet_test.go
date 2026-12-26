package app

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	shieldkeeper "github.com/TrueOpen/node/x/shield/keeper"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	taskmodule "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// stripStoreFromPebbleCommits removes every trace of storeName from a closed
// rootmulti PebbleDB up to latestVersion: its StoreInfo entry in each s/<v>
// CommitInfo record and all s/k:<storeName>/... IAVL keys. This reproduces the
// exact on-disk DB produced by an older binary that never mounted storeName.
func stripStoreFromPebbleCommits(t *testing.T, dataDir string, latestVersion int64, storeName string) {
	t.Helper()
	rawDB, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, rawDB.Close()) }()

	for v := int64(1); v <= latestVersion; v++ {
		cInfoKey := []byte(fmt.Sprintf("s/%d", v))
		bz, err := rawDB.Get(cInfoKey)
		require.NoError(t, err)
		require.NotEmpty(t, bz, "missing CommitInfo at height %d", v)

		var cInfo storetypes.CommitInfo
		require.NoError(t, cInfo.Unmarshal(bz))
		filtered := make([]storetypes.StoreInfo, 0, len(cInfo.StoreInfos))
		removed := false
		for _, si := range cInfo.StoreInfos {
			if si.Name == storeName {
				removed = true
				continue
			}
			filtered = append(filtered, si)
		}
		require.True(t, removed, "expected store %q in CommitInfo at height %d before stripping", storeName, v)
		cInfo.StoreInfos = filtered

		outBz, err := cInfo.Marshal()
		require.NoError(t, err)
		require.NoError(t, rawDB.Set(cInfoKey, outBz))
	}

	prefix := "s/k:" + storeName + "/"
	iter, err := rawDB.Iterator(nil, nil)
	require.NoError(t, err)
	var keysToDelete [][]byte
	for ; iter.Valid(); iter.Next() {
		k := iter.Key()
		if strings.HasPrefix(string(k), prefix) {
			keysToDelete = append(keysToDelete, bytes.Clone(k))
		}
	}
	require.NoError(t, iter.Close())
	for _, k := range keysToDelete {
		require.NoError(t, rawDB.Delete(k))
	}
}

// TestV0611UnifiedUpgradeFromTheDevnetShape tests the exact live
// trueopen-localnet-1 cutover shape from 3ef0dc6-devnet-v0610:
//   - Chain ID: trueopen-localnet-1
//   - Pre-upgrade DB stopped at H-1 without data/upgrade-info.json:
//     hub = 7, task = 6, and x/shield is NOT in module_versions nor in any
//     historical/latest rootmulti CommitInfo or IAVL store commits.
//   - Devnet TaskParams is at schema_version 1 with isolated sessions disabled
//     and customized devnet fields that must be preserved 100%.
//   - A retained TaskGasReimbursement row exists without its derived fee-payer
//     index (waiting for task 6 -> 7 BackfillGasReimbursementByFeePayerIndex).
//   - Re-opening at H-1 with TRUEOPEN_SCHEDULE_UPGRADE=v0.6.11-unified-devnet@H
//     mounts x/shield via UpgradeStoreLoader and passes EnsureLoadedStoreSchemas().
//   - Advancing block H applies v0.6.11-unified-devnet, sets module_versions
//     hub=7, task=7, shield=1, unpauses x/shield with V2 fine denominations and
//     ACTIVE circuit_version=5, upgrades TaskParams in-place to enable isolated
//     sessions for ACCOUNT and SHIELD_POOL funders with valid ParamsMeta commitment,
//     produces 3 further blocks, and passes EnsureLoadedStoreSchemas() on reopen.
func TestV0611UnifiedUpgradeFromTheDevnetShape(t *testing.T) {
	const devnetChainID = "trueopen-localnet-1"
	const prior = int64(4)  // H - 1
	const target = int64(5) // H

	homeDir := t.TempDir()
	dataDir := filepath.Join(homeDir, "data")
	opts := smokeAppOptions()
	opts[flags.FlagHome] = homeDir

	diskDB, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)

	seedApp := New(log.NewNopLogger(), diskDB, nil, true, opts, baseapp.SetChainID(devnetChainID))

	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(t, err)
	valHash := valSet.Hash()

	userPriv := secp256k1.GenPrivKey()
	userAcc := authtypes.NewBaseAccount(userPriv.PubKey().Address().Bytes(), userPriv.PubKey(), 0, 0)
	hubDefault := hubtypes.DefaultHubParams()
	minBond, err := hubtypes.AmountToUint64(hubDefault.Service.ServiceBondMinInitial, false)
	require.NoError(t, err)

	operators := []devnetOperator{
		{status: hubtypes.ServiceBondStatusJailed, jailCount: 2},
		{status: hubtypes.ServiceBondStatusUnbonding, jailCount: 1},
		{status: hubtypes.ServiceBondStatusRegistered, jailCount: 0},
	}
	balances := []banktypes.Balance{
		{
			Address: userAcc.GetAddress().String(),
			Coins: sdk.NewCoins(
				sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000)),
				sdk.NewCoin(hubDefault.Phase0.BusinessDenom, sdkmath.NewInt(50_000_000_000)),
			),
		},
		{
			Address: authtypes.NewModuleAddress(hubtypes.ServiceBondModuleName).String(),
			Coins:   sdk.NewCoins(sdk.NewCoin(hubDefault.Phase0.BusinessDenom, sdkmath.NewIntFromUint64(2*minBond*uint64(len(operators))))),
		},
	}

	genesis, err := simtestutil.GenesisStateWithValSet(
		seedApp.AppCodec(),
		seedApp.DefaultGenesis(),
		valSet,
		[]authtypes.GenesisAccount{userAcc},
		balances...,
	)
	require.NoError(t, err)

	var hubGS hubtypes.GenesisState
	seedApp.AppCodec().MustUnmarshalJSON(genesis[hubtypes.ModuleName], &hubGS)
	hubGS.Params.Service.WorkerBondOrderValueMultiple = hubtypes.RecommendedWorkerBondOrderValueMultiple
	var opAddrs []string
	for _, op := range operators {
		servicePub := secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey)
		addr := sdk.AccAddress(hubtypes.ServicePubKeyAddress(servicePub)).String()
		hubGS.CortexNodes = append(hubGS.CortexNodes, hubtypes.CortexNodeState{
			SchemaVersion:             1,
			OperatorAddress:           addr,
			CurrentServiceAddress:     addr,
			CurrentServicePubkey:      servicePub.Bytes(),
			ServiceAuthorizationNonce: 1,
			ServiceKeyStatus:          hubtypes.ServiceKeyStatusActive,
			RegisteredHeight:          1,
			UpdatedHeight:             1,
		})
		hubGS.ServiceBonds = append(hubGS.ServiceBonds, hubtypes.ServiceBondState{
			OperatorAddress:     addr,
			ActiveBond:          2 * minBond,
			EffectiveActiveBond: 2 * minBond,
			BondVersion:         1,
			Status:              op.status,
			JailCount:           op.jailCount,
			LastStakeHeight:     1,
		})
		opAddrs = append(opAddrs, addr)
	}
	genesis[hubtypes.ModuleName] = seedApp.AppCodec().MustMarshalJSON(&hubGS)

	// Configure devnet TaskParams at schema_version 1 with isolated sessions
	// disabled and distinct non-default devnet tuning so we verify 100%
	// preservation of every existing field across the upgrade.
	var taskGS tasktypes.GenesisState
	seedApp.AppCodec().MustUnmarshalJSON(genesis[tasktypes.ModuleName], &taskGS)
	require.Equal(t, tasktypes.TaskParamsSchemaVersion, taskGS.Params.SchemaVersion)
	require.False(t, taskGS.Params.IsolatedSession.IsolatedSessionEnabled)
	taskGS.Params.Fee.RoutingFeeBps = 250
	taskGS.Params.Fee.ModelRevenueBps = 500
	taskGS.Params.Session.SessionIdleTtlBlocks = 144
	genesis[tasktypes.ModuleName] = seedApp.AppCodec().MustMarshalJSON(&taskGS)

	stateBytes, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(t, err)

	_, err = seedApp.InitChain(&abci.RequestInitChain{
		ChainId:         devnetChainID,
		Validators:      []abci.ValidatorUpdate{},
		ConsensusParams: simtestutil.DefaultConsensusParams,
		AppStateBytes:   stateBytes,
	})
	require.NoError(t, err)

	// Advance blocks 1 .. prior-1 (1..3).
	for seedApp.LastBlockHeight() < prior-1 {
		nextH := seedApp.LastBlockHeight() + 1
		_, err = seedApp.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             nextH,
			Hash:               testFinalizeBlockHash(nextH),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)
		_, err = seedApp.Commit()
		require.NoError(t, err)
	}

	// Finalize block prior (H-1 = 4) and shape state to match 3ef0dc6-devnet-v0610:
	// - hub = 7 (with JailEscalationHeight seeded for jailed & unbonding operators)
	// - task = 6 (with a retained TaskGasReimbursement missing its fee-payer index)
	// - shield absent from module_versions
	// - NO on-chain UpgradePlan and NO upgrade-info.json on disk.
	_, err = seedApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             prior,
		Hash:               testFinalizeBlockHash(prior),
		NextValidatorsHash: valHash,
	})
	require.NoError(t, err)

	preCtx := seedApp.NewUncachedContext(false, cmtproto.Header{Height: prior, ChainID: devnetChainID})
	require.NoError(t, seedApp.HubKeeper.JailEscalationHeight.Set(preCtx, opAddrs[0], 2))
	require.NoError(t, seedApp.HubKeeper.JailEscalationHeight.Set(preCtx, opAddrs[1], 3))

	preTaskParams, err := seedApp.TaskKeeper.Params.Get(preCtx)
	require.NoError(t, err)
	preTaskMeta, err := seedApp.TaskKeeper.GetTaskParamsMeta(preCtx)
	require.NoError(t, err)

	payerPriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x67}, 32))
	_, payerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(payerPriv.PubKey().SerializeCompressed())
	require.NoError(t, err)
	reimbTaskID := bytes.Repeat([]byte{0x71}, 32)
	reimbTxHash := bytes.Repeat([]byte{0x72}, 32)
	reimbKey := tasktypes.NewTaskGasReimbursementKey(tasktypes.NewTaskKey(reimbTaskID), reimbTxHash, 0)
	require.NoError(t, seedApp.TaskKeeper.WriteGasReimbursement(preCtx, reimbKey, tasktypes.TaskGasReimbursementV1{
		TaskId:            reimbTaskID,
		TxHash:            reimbTxHash,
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
	reimbIdxKey := tasktypes.NewGasReimbursementByFeePayerKey(payerAcc, reimbTaskID, reimbTxHash, 0)
	require.NoError(t, seedApp.TaskKeeper.GasReimbursementByFeePayerIndex.Remove(preCtx, reimbIdxKey))

	versions, err := seedApp.UpgradeKeeper.GetModuleVersionMap(preCtx)
	require.NoError(t, err)
	versions[hubtypes.ModuleName] = 7
	versions[tasktypes.ModuleName] = 6
	delete(versions, shieldtypes.ModuleName)
	require.NoError(t, seedApp.UpgradeKeeper.SetModuleVersionMap(preCtx, versions))
	// Explicitly delete x/shield from x/upgrade's VersionMap store so that
	// _, exists := fromVM["shield"] is false, matching trueopen-localnet-1.
	upgradeStore := preCtx.KVStore(seedApp.GetKey(upgradetypes.StoreKey))
	upgradeStore.Delete(append([]byte{upgradetypes.VersionMapByte}, []byte(shieldtypes.ModuleName)...))

	checkVM, err := seedApp.UpgradeKeeper.GetModuleVersionMap(preCtx)
	require.NoError(t, err)
	_, shieldInVM := checkVM[shieldtypes.ModuleName]
	require.False(t, shieldInVM, "shield must be completely absent from pre-upgrade module_versions")
	require.Equal(t, uint64(7), checkVM[hubtypes.ModuleName])
	require.Equal(t, uint64(6), checkVM[tasktypes.ModuleName])

	_, err = seedApp.Commit()
	require.NoError(t, err)
	require.Equal(t, prior, seedApp.LastBlockHeight())
	require.NoError(t, diskDB.Close())

	// Strip x/shield from every rootmulti CommitInfo (s/1..s/4) and remove all
	// s/k:shield/... IAVL keys so PebbleDB matches a pre-shield binary DB.
	stripStoreFromPebbleCommits(t, dataDir, prior, shieldtypes.StoreKey)

	// Without TRUEOPEN_SCHEDULE_UPGRADE, opening the new binary on a pre-shield
	// DB fails inside LoadLatestVersion because x/shield is missing from CommitInfo.
	unscheduledDB, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	require.Panics(t, func() {
		_ = New(log.NewNopLogger(), unscheduledDB, nil, true, opts, baseapp.SetChainID(devnetChainID))
	}, "opening pre-shield DB without TRUEOPEN_SCHEDULE_UPGRADE must fail store loading")
	require.NoError(t, unscheduledDB.Close())

	// Re-open App at H-1 with TRUEOPEN_SCHEDULE_UPGRADE=v0.6.11-unified-devnet@H.
	t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@%d", UnifiedDevnetV0611UpgradeName, target))
	reopenedDB, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)

	reopened := New(log.NewNopLogger(), reopenedDB, nil, true, opts, baseapp.SetChainID(devnetChainID))
	require.Equal(t, prior, reopened.LastBlockHeight())
	require.NoError(t, reopened.EnsureLoadedStoreSchemas(), "EnsureLoadedStoreSchemas at H-1 must pass with TRUEOPEN_SCHEDULE_UPGRADE")

	// Advance block H (target = 5) and verify the unified devnet upgrade executes.
	_, err = reopened.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             target,
		Hash:               testFinalizeBlockHash(target),
		NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	_, err = reopened.Commit()
	require.NoError(t, err)
	require.Equal(t, target, reopened.LastBlockHeight())

	afterCtx := upgradeCtxForChain(reopened, devnetChainID)

	// 1. Verify applied upgrade height and final module_versions.
	doneHeight, err := reopened.UpgradeKeeper.GetDoneHeight(afterCtx, UnifiedDevnetV0611UpgradeName)
	require.NoError(t, err)
	require.Equal(t, target, doneHeight)

	afterVM, err := reopened.UpgradeKeeper.GetModuleVersionMap(afterCtx)
	require.NoError(t, err)
	require.Equal(t, uint64(9), afterVM[hubtypes.ModuleName])
	require.Equal(t, (taskmodule.AppModule{}).ConsensusVersion(), afterVM[tasktypes.ModuleName])
	require.Equal(t, uint64(1), afterVM[shieldtypes.ModuleName])

	// 2. Verify task 6 -> 7 backfilled GasReimbursementByFeePayerIndex.
	hasReimbIdx, err := reopened.TaskKeeper.GasReimbursementByFeePayerIndex.Has(afterCtx, reimbIdxKey)
	require.NoError(t, err)
	require.True(t, hasReimbIdx, "task 6 -> 7 must backfill GasReimbursementByFeePayerIndex")

	// 3. Verify x/shield state: unpaused, V2 fine denominations, circuit_version=5 ACTIVE, invariants passing.
	shieldParams, err := reopened.ShieldKeeper.Params.Get(afterCtx)
	require.NoError(t, err)
	require.False(t, shieldParams.ShieldPaused, "devnet unified upgrade must leave shield_paused == false")
	require.Equal(t, shieldtypes.DefaultParams().ShieldDenominations, shieldParams.ShieldDenominations)
	require.True(t, shieldParams.HasDenomination(100_000))
	require.True(t, shieldParams.HasDenomination(100_000_000))

	circuit5, err := reopened.ShieldKeeper.Circuits.Get(afterCtx, shieldtypes.ShieldJoinSplitV2CircuitVersion)
	require.NoError(t, err)
	require.Equal(t, uint32(5), circuit5.CircuitVersion)
	require.Equal(t, shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, circuit5.Kind)
	require.Equal(t, shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE, circuit5.Status)
	require.Equal(t, uint64(target), circuit5.ActivatedHeight)

	invMsg, invBroken := shieldkeeper.AllInvariants(reopened.ShieldKeeper)(afterCtx)
	require.False(t, invBroken, "shield AllInvariants failed after upgrade: %s", invMsg)

	// 4. Verify TaskParams upgraded in-place to schema_version 2 with isolated sessions
	// enabled for both ACCOUNT and SHIELD_POOL funders, preserving 100% of every other field.
	afterTaskParams, err := reopened.TaskKeeper.Params.Get(afterCtx)
	require.NoError(t, err)
	require.Equal(t, tasktypes.TaskParamsSchemaVersionV2, afterTaskParams.SchemaVersion)
	require.True(t, afterTaskParams.IsolatedSession.IsolatedSessionEnabled)
	require.True(t, afterTaskParams.IsolatedSession.HasFunderKind(tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT))
	require.True(t, afterTaskParams.IsolatedSession.HasFunderKind(tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL))
	require.Equal(t, shared.NewAmount(taskkeeper.DefaultDevnetIsolatedSessionAdminReserve), afterTaskParams.IsolatedSession.IsolatedSessionAdminReserve)

	expectedPreserved := preTaskParams
	expectedPreserved.SchemaVersion = afterTaskParams.SchemaVersion
	expectedPreserved.IsolatedSession = afterTaskParams.IsolatedSession
	require.Equal(t, expectedPreserved, afterTaskParams, "every non-isolated-session devnet TaskParams field must be preserved 100%")

	afterTaskMeta, err := reopened.TaskKeeper.GetTaskParamsMeta(afterCtx)
	require.NoError(t, err)
	require.Equal(t, preTaskMeta.ParamsVersion+1, afterTaskMeta.ParamsVersion)
	wantTaskHash, err := tasktypes.TaskParamsHashV1(devnetChainID, afterTaskMeta.ParamsVersion, afterTaskParams)
	require.NoError(t, err)
	require.Equal(t, wantTaskHash, afterTaskMeta.ParamsHash)
	require.Equal(t, uint64(target), afterTaskMeta.UpdatedHeight)

	archivedHistory, err := reopened.TaskKeeper.ParamsHistory.Get(afterCtx, preTaskMeta.ParamsVersion)
	require.NoError(t, err)
	require.Equal(t, preTaskParams, archivedHistory.Params)

	require.NoError(t, reopened.TaskKeeper.EnsureParamsVersionInvariant(afterCtx))
	require.NoError(t, reopened.EnsureCrossModuleReferences(afterCtx))

	// Exercise a fine-denomination (100_000 uUSDC) shield deposit on the newly mounted x/shield store.
	noteSecret := make([]byte, 32)
	noteSecret[31] = 0x55
	depResp, err := shieldkeeper.NewMsgServerImpl(reopened.ShieldKeeper).DepositShield(afterCtx, &shieldtypes.MsgDepositShield{
		DepositorAddress:     userAcc.GetAddress().String(),
		Amount:               shared.NewAmount(100_000),
		NoteSecretCommitment: noteSecret,
		EncryptedMemo:        []byte("post-v0611-unified-fine-denom"),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(0), depResp.LeafIndex)

	// 5. Advance 3 more blocks (H+1 .. H+3), committing the post-upgrade shield deposit as well.
	for i := int64(1); i <= 3; i++ {
		nextH := target + i
		_, err = reopened.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             nextH,
			Hash:               testFinalizeBlockHash(nextH),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)
		_, err = reopened.Commit()
		require.NoError(t, err)
	}
	require.Equal(t, target+3, reopened.LastBlockHeight())
	require.NoError(t, reopened.EnsureLoadedStoreSchemas())
	require.NoError(t, reopenedDB.Close())

	// 6. Re-open App from disk after H+3 (first with TRUEOPEN_SCHEDULE_UPGRADE
	// still set in the environment as systemd leaves it, then cleared) and verify
	// DefaultStoreLoader + EnsureLoadedStoreSchemas pass cleanly both ways.
	postDB1, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	postApp1 := New(log.NewNopLogger(), postDB1, nil, true, opts, baseapp.SetChainID(devnetChainID))
	require.Equal(t, target+3, postApp1.LastBlockHeight())
	require.NoError(t, postApp1.EnsureLoadedStoreSchemas())
	require.NoError(t, postDB1.Close())

	t.Setenv(ScheduleUpgradeEnv, "")
	postDB2, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, postDB2.Close()) }()
	postApp2 := New(log.NewNopLogger(), postDB2, nil, true, opts, baseapp.SetChainID(devnetChainID))
	require.Equal(t, target+3, postApp2.LastBlockHeight())
	require.NoError(t, postApp2.EnsureLoadedStoreSchemas())
}

func TestV0611UnifiedUpgrade_MainnetDevVKGuard(t *testing.T) {
	const mainnetChainID = "trueopen-1"
	app, valHash, _ := bootUpgradeAppWithChainID(t, mainnetChainID, nil)
	beforeHeight := app.LastBlockHeight()
	scheduleUpgradeOnChain(t, app, mainnetChainID, UnifiedDevnetV0611UpgradeName, beforeHeight+1)

	err := finalizeNext(app, valHash)
	require.Error(t, err)
	require.ErrorContains(t, err, "requires an audited V2 verifying key")
	require.Equal(t, beforeHeight, app.LastBlockHeight())
}

// TestCumulativeAndIdempotentShieldUpgradePaths verifies F-09, B2-1, F-3(zk), and F-05:
//  1. Sequential execution of v0.6.7-shielded-pool -> v0.6.10-shield-v2 ->
//     v0.6.11-unified-devnet -> v0.6.12-multimodal-asr on an on-disk PebbleDB
//     where x/shield store and circuit 5 already exist succeeds idempotently
//     without double-add IAVL panics or duplicate circuit-5 errors.
//  2. Jumping straight from a pre-shield DB (no x/shield in CommitInfo or VersionMap)
//     to v0.6.8-speech-generation dynamically mounts x/shield and enforces shield_paused=true.
func TestCumulativeAndIdempotentShieldUpgradePaths(t *testing.T) {
	const devnetChainID = "trueopen-localnet-1"

	t.Run("sequential v0.6.7 -> v0.6.10-shield-v2 -> v0.6.11-unified-devnet -> v0.6.12-multimodal-asr is idempotent", func(t *testing.T) {
		homeDir := t.TempDir()
		dataDir := filepath.Join(homeDir, "data")
		opts := smokeAppOptions()
		opts[flags.FlagHome] = homeDir

		diskDB, err := dbm.NewPebbleDB("application", dataDir, nil)
		require.NoError(t, err)
		seedApp := New(log.NewNopLogger(), diskDB, nil, true, opts, baseapp.SetChainID(devnetChainID))
		rawGenesis, valHash := buildMinimalGenesis(t, seedApp)

		_, err = seedApp.InitChain(&abci.RequestInitChain{
			ChainId:         devnetChainID,
			Validators:      []abci.ValidatorUpdate{},
			ConsensusParams: simtestutil.DefaultConsensusParams,
			AppStateBytes:   rawGenesis,
		})
		require.NoError(t, err)
		_, err = seedApp.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             1,
			Hash:               testFinalizeBlockHash(1),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)
		_, err = seedApp.Commit()
		require.NoError(t, err)
		require.NoError(t, diskDB.Close())

		runPlannedUpgradeOnDisk := func(planName string, targetHeight int64) {
			t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@%d", planName, targetHeight))
			db, oErr := dbm.NewPebbleDB("application", dataDir, nil)
			require.NoError(t, oErr)
			reopened := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(devnetChainID))
			require.NoError(t, reopened.EnsureLoadedStoreSchemas())
			_, fErr := reopened.FinalizeBlock(&abci.RequestFinalizeBlock{
				Height:             targetHeight,
				Hash:               testFinalizeBlockHash(targetHeight),
				NextValidatorsHash: valHash,
			})
			require.NoError(t, fErr, "upgrade %s at height %d failed", planName, targetHeight)
			_, cErr := reopened.Commit()
			require.NoError(t, cErr)
			done, dErr := reopened.UpgradeKeeper.GetDoneHeight(upgradeCtxForChain(reopened, devnetChainID), planName)
			require.NoError(t, dErr)
			require.Equal(t, targetHeight, done)
			require.NoError(t, reopened.EnsureLoadedStoreSchemas())
			require.NoError(t, db.Close())
		}

		// Height 2: v0.6.7-shielded-pool (x/shield already exists from genesis -> dynamic loader skips double-add!).
		runPlannedUpgradeOnDisk(ShieldedPoolUpgradeName, 2)
		// Height 3: v0.6.10-shield-v2 (installs circuit_version = 5).
		runPlannedUpgradeOnDisk(ShieldedPoolV2UpgradeName, 3)
		// Height 4: v0.6.11-unified-devnet (x/shield store AND circuit_version = 5 already exist -> idempotent!).
		runPlannedUpgradeOnDisk(UnifiedDevnetV0611UpgradeName, 4)
		// Height 5: v0.6.12-multimodal-asr (cumulative multimodal ASR cutover plan).
		runPlannedUpgradeOnDisk(MultimodalASRUpgradeName, 5)
	})

	t.Run("jumping straight from pre-shield DB to v0.6.8-speech-generation mounts shield paused", func(t *testing.T) {
		homeDir := t.TempDir()
		dataDir := filepath.Join(homeDir, "data")
		opts := smokeAppOptions()
		opts[flags.FlagHome] = homeDir

		diskDB, err := dbm.NewPebbleDB("application", dataDir, nil)
		require.NoError(t, err)
		seedApp := New(log.NewNopLogger(), diskDB, nil, true, opts, baseapp.SetChainID(devnetChainID))
		rawGenesis, valHash := buildMinimalGenesis(t, seedApp)

		_, err = seedApp.InitChain(&abci.RequestInitChain{
			ChainId:         devnetChainID,
			Validators:      []abci.ValidatorUpdate{},
			ConsensusParams: simtestutil.DefaultConsensusParams,
			AppStateBytes:   rawGenesis,
		})
		require.NoError(t, err)
		_, err = seedApp.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             1,
			Hash:               testFinalizeBlockHash(1),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)
		preCtx := seedApp.NewUncachedContext(false, cmtproto.Header{Height: 1, ChainID: devnetChainID})
		upgradeStore := preCtx.KVStore(seedApp.GetKey(upgradetypes.StoreKey))
		upgradeStore.Delete(append([]byte{upgradetypes.VersionMapByte}, []byte(shieldtypes.ModuleName)...))
		_, err = seedApp.Commit()
		require.NoError(t, err)
		require.NoError(t, diskDB.Close())

		stripStoreFromPebbleCommits(t, dataDir, 1, shieldtypes.StoreKey)

		t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@2", SpeechGenerationUpgradeName))
		reopenedDB, err := dbm.NewPebbleDB("application", dataDir, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, reopenedDB.Close()) }()

		reopened := New(log.NewNopLogger(), reopenedDB, nil, true, opts, baseapp.SetChainID(devnetChainID))
		require.NoError(t, reopened.EnsureLoadedStoreSchemas())
		_, err = reopened.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             2,
			Hash:               testFinalizeBlockHash(2),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)
		_, err = reopened.Commit()
		require.NoError(t, err)

		afterCtx := upgradeCtxForChain(reopened, devnetChainID)
		params, err := reopened.ShieldKeeper.Params.Get(afterCtx)
		require.NoError(t, err)
		require.True(t, params.ShieldPaused, "jumping from pre-shield directly to v0.6.8 must mount x/shield with shield_paused=true")
		require.NoError(t, reopened.EnsureLoadedStoreSchemas())
	})

	t.Run("v0.6.12-multimodal-asr aligns 3-tier v0.6.7 shield denoms, resets ADR-0047 work units, and explicitly populates read-only custody counters (F-11, R2-node-03, R2-node-06)", func(t *testing.T) {
		homeDir := t.TempDir()
		dataDir := filepath.Join(homeDir, "data")
		opts := smokeAppOptions()
		opts[flags.FlagHome] = homeDir

		diskDB, err := dbm.NewPebbleDB("application", dataDir, nil)
		require.NoError(t, err)
		seedApp := New(log.NewNopLogger(), diskDB, nil, true, opts, baseapp.SetChainID(devnetChainID))
		rawGenesis, valHash := buildMinimalGenesis(t, seedApp)

		_, err = seedApp.InitChain(&abci.RequestInitChain{
			ChainId:         devnetChainID,
			Validators:      []abci.ValidatorUpdate{},
			ConsensusParams: simtestutil.DefaultConsensusParams,
			AppStateBytes:   rawGenesis,
		})
		require.NoError(t, err)
		_, err = seedApp.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             1,
			Hash:               testFinalizeBlockHash(1),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)

		preCtx := seedApp.NewUncachedContext(false, cmtproto.Header{Height: 1, ChainID: devnetChainID})

		// 1. Downgrade ShieldDenominations to legacy 3-tier v0.6.7 denominations (F-11).
		legacyShieldParams, err := seedApp.ShieldKeeper.Params.Get(preCtx)
		require.NoError(t, err)
		legacyShieldParams.ShieldDenominations = []shared.Amount{
			shared.NewAmount(1_000_000),
			shared.NewAmount(10_000_000),
			shared.NewAmount(100_000_000),
		}
		require.NoError(t, seedApp.ShieldKeeper.Params.Set(preCtx, legacyShieldParams))

		// 2. Seed funded rewards custody in hub_rewards and remove all 3 running custody
		//    counters to simulate a pre-P-01 database upgrading directly to v0.6.12-multimodal-asr (R2-node-06).
		denom := hubtypes.DefaultBusinessDenom
		sessionID := bytes.Repeat([]byte{0x61}, tasktypes.Hash32Len)
		taskID := bytes.Repeat([]byte{0x63}, tasktypes.Hash32Len)
		ownerAddr := sdk.AccAddress(bytes.Repeat([]byte{0x62}, 20)).String()
		rewardCoins := sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(5_000)))
		require.NoError(t, seedApp.BankKeeper.MintCoins(preCtx, "mint", rewardCoins))
		require.NoError(t, seedApp.BankKeeper.SendCoinsFromModuleToModule(preCtx, "mint", hubtypes.RewardsModuleName, rewardCoins))
		require.NoError(t, seedApp.HubKeeper.CreditTaskSettlementEarnings(
			preCtx,
			sessionID,
			taskID,
			[]hubtypes.TaskEarningsCredit{{Beneficiary: ownerAddr, Amount: shared.NewAmount(5_000)}},
			1,
		))
		require.NoError(t, seedApp.TaskKeeper.EscrowBalanceTotal.Remove(preCtx))
		require.NoError(t, seedApp.HubKeeper.RewardsEarningsBalance.Remove(preCtx))
		require.NoError(t, seedApp.HubKeeper.ServiceBondCustodyBalance.Remove(preCtx))

		// 3. Seed stale ADR-0047 InFlightVerifyWorkUnits on HubKeeper (R2-node-03).
		require.NoError(t, seedApp.HubKeeper.SetOperatorADR0047Capability(preCtx, hubtypes.OperatorADR0047Capability{
			OperatorAddress:             ownerAddr,
			EnvClassID:                  "sm90-h100-cuda12.6",
			SupportedTracks:             []string{shared.TrackSLP9VL},
			SupportedQuantSpheres:       []string{shared.QuantSphereW8A8G128},
			MaxEpochVerifyCapacityUnits: 100_000,
			InFlightVerifyWorkUnits:     42_000,
		}))

		_, err = seedApp.Commit()
		require.NoError(t, err)
		require.NoError(t, diskDB.Close())

		// 4. Schedule and execute v0.6.12-multimodal-asr at height 2!
		t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@2", MultimodalASRUpgradeName))
		reopenedDB, err := dbm.NewPebbleDB("application", dataDir, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, reopenedDB.Close()) }()

		reopened := New(log.NewNopLogger(), reopenedDB, nil, true, opts, baseapp.SetChainID(devnetChainID))
		require.NoError(t, reopened.EnsureLoadedStoreSchemas())
		_, err = reopened.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             2,
			Hash:               testFinalizeBlockHash(2),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)
		_, err = reopened.Commit()
		require.NoError(t, err)

		afterCtx := upgradeCtxForChain(reopened, devnetChainID)

		// F-11: ShieldDenominations upgraded from 3 tiers to all 7 V2 denominations!
		afterShieldParams, err := reopened.ShieldKeeper.Params.Get(afterCtx)
		require.NoError(t, err)
		require.Len(t, afterShieldParams.ShieldDenominations, 7)
		require.True(t, afterShieldParams.HasDenomination(100_000))

		// R2-node-03: InFlightVerifyWorkUnits reset to 0!
		capAfter, found, err := reopened.HubKeeper.GetOperatorADR0047Capability(afterCtx, ownerAddr)
		require.NoError(t, err)
		require.True(t, found)
		require.Zero(t, capAfter.InFlightVerifyWorkUnits)

		// R2-node-06: All 3 running custody counters populated in store during PreBlock upgrade,
		// and deleting a counter key while custody holds funds fails closed instead of silently rebuilding!
		hasEscrowCounter, err := reopened.TaskKeeper.EscrowBalanceTotal.Has(afterCtx)
		require.NoError(t, err)
		require.True(t, hasEscrowCounter)
		escrowTracked, err := reopened.TaskKeeper.EscrowBalanceTotal.Get(afterCtx)
		require.NoError(t, err)
		require.Zero(t, escrowTracked)

		rewardsTracked, err := reopened.HubKeeper.RewardsEarningsBalance.Get(afterCtx)
		require.NoError(t, err)
		require.Equal(t, uint64(5_000), rewardsTracked)

		hasBondCounter, err := reopened.HubKeeper.ServiceBondCustodyBalance.Has(afterCtx)
		require.NoError(t, err)
		require.True(t, hasBondCounter)

		require.NoError(t, reopened.HubKeeper.RewardsEarningsBalance.Remove(afterCtx))
		require.ErrorIs(t, reopened.HubKeeper.EnsureRewardsEarningsCustodyInvariant(afterCtx), hubtypes.ErrInvariantBroken,
			"read-only rewards custody invariant must detect deleted counter key instead of lazily rebuilding")

		escrowCoin := sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(1)))
		require.NoError(t, reopened.BankKeeper.MintCoins(afterCtx, "mint", escrowCoin))
		require.NoError(t, reopened.BankKeeper.SendCoinsFromModuleToModule(afterCtx, "mint", shared.TaskEscrowModuleName, escrowCoin))
		require.NoError(t, reopened.TaskKeeper.EscrowBalanceTotal.Remove(afterCtx))
		require.ErrorIs(t, reopened.TaskKeeper.EnsureEscrowReservedCustodyInvariant(afterCtx), tasktypes.ErrInvariantBroken,
			"read-only escrow custody invariant must detect deleted counter key instead of lazily rebuilding")
	})
}
