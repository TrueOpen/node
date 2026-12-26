package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/consensys/gnark-crypto/ecc/bn254"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shieldkeeper "github.com/TrueOpen/node/x/shield/keeper"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
)

func bootUpgradeAppWithChainID(
	t *testing.T,
	chainID string,
	mutateOpts func(opts simtestutil.AppOptionsMap),
) (*App, []byte, sdk.AccAddress) {
	t.Helper()
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })

	opts := smokeAppOptions()
	opts[flags.FlagHome] = t.TempDir()
	if mutateOpts != nil {
		mutateOpts(opts)
	}
	app := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(chainID))

	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(t, err)
	delegPriv := secp256k1.GenPrivKey()
	delegAcc := authtypes.NewBaseAccount(delegPriv.PubKey().Address().Bytes(), delegPriv.PubKey(), 0, 0)
	balances := []banktypes.Balance{{
		Address: delegAcc.GetAddress().String(),
		Coins: sdk.NewCoins(
			sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000)),
			sdk.NewCoin(hubtypes.DefaultBusinessDenom, sdkmath.NewInt(100_000_000_000)),
		),
	}}
	genesisState, err := simtestutil.GenesisStateWithValSet(
		app.AppCodec(),
		app.DefaultGenesis(),
		valSet,
		[]authtypes.GenesisAccount{delegAcc},
		balances...,
	)
	require.NoError(t, err)
	stateBytes, err := cmtjson.MarshalIndent(genesisState, "", " ")
	require.NoError(t, err)

	_, err = app.InitChain(&abci.RequestInitChain{
		ChainId:         chainID,
		Validators:      []abci.ValidatorUpdate{},
		ConsensusParams: simtestutil.DefaultConsensusParams,
		AppStateBytes:   stateBytes,
	})
	require.NoError(t, err)

	height := app.LastBlockHeight() + 1
	_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             height,
		Hash:               testFinalizeBlockHash(height),
		NextValidatorsHash: valSet.Hash(),
	})
	require.NoError(t, err)
	_, err = app.Commit()
	require.NoError(t, err)

	return app, valSet.Hash(), delegAcc.GetAddress()
}

func upgradeCtxForChain(app *App, chainID string) sdk.Context {
	return app.NewUncachedContext(false, cmtproto.Header{
		Height:  app.LastBlockHeight(),
		ChainID: chainID,
	})
}

func scheduleUpgradePlanOnChain(t *testing.T, app *App, chainID string, plan upgradetypes.Plan) {
	t.Helper()
	require.NoError(t, app.UpgradeKeeper.ScheduleUpgrade(
		upgradeCtxForChain(app, chainID),
		plan,
	))
}

func scheduleUpgradeOnChain(t *testing.T, app *App, chainID, name string, height int64) {
	t.Helper()
	scheduleUpgradePlanOnChain(t, app, chainID, upgradetypes.Plan{Name: name, Height: height})
}

// buildSyntheticNonDevShieldV2VK constructs a distinct, valid uncompressed BN254
// Groth16 VerifyingKey for SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT
// (10 public inputs -> 11 IC G1 points) whose SHA-256 is guaranteed not to match
// any deterministic dev VK in KnownDevShieldVKHashes.
func buildSyntheticNonDevShieldV2VK(t *testing.T, seed uint64) []byte {
	t.Helper()
	_, _, g1Gen, g2Gen := bn254.Generators()
	scaleG1 := func(s uint64) bn254.G1Affine {
		var p bn254.G1Affine
		p.ScalarMultiplication(&g1Gen, new(big.Int).SetUint64(s))
		return p
	}
	scaleG2 := func(s uint64) bn254.G2Affine {
		var p bn254.G2Affine
		p.ScalarMultiplication(&g2Gen, new(big.Int).SetUint64(s))
		return p
	}
	vk := &shieldtypes.VerifyingKey{
		Alpha: scaleG1(1000 + seed),
		Beta:  scaleG2(2000 + seed),
		Gamma: scaleG2(3000 + seed),
		Delta: scaleG2(4000 + seed),
		IC:    make([]bn254.G1Affine, 11),
	}
	for i := range vk.IC {
		vk.IC[i] = scaleG1(5000 + seed*31 + uint64(i+1))
	}
	bz := shieldtypes.MarshalVK(vk)
	_, _, isDev := shieldtypes.IsKnownDevShieldVK(bz)
	require.False(t, isDev, "synthetic non-dev VK must not collide with KnownDevShieldVKHashes")
	decoded, err := shieldtypes.UnmarshalVK(bz)
	require.NoError(t, err)
	require.NoError(t, decoded.Precompute())
	return bz
}

func TestIsMainnetChainIDAndKnownDevShieldVKHashes(t *testing.T) {
	// Mainnet / fail-closed cases (every chain ID outside the strict allowlist).
	for _, mainnetID := range []string{
		"",
		" ",
		"   ",
		" localnet",
		"localnet ",
		"trueopen-localnet-1 ",
		"trueopen-1",
		"trueopen-2",
		"trueopen-01",
		"trueopen",
		"trueopen_1",
		"trueopen_9000-1",
		"trueopen-mainnet",
		"trueopen-mainnet-1",
		"trueopen-main-1",
		"trueopen-prod-1",
		"trueopen-testnet-1",
		"trueopen-golden-1",
		"cosmos-1",
		"mainnet",
		"custom-chain",
		"trueopen-devnet-",
		"trueopen-localnet-",
		"trueopen-e2e-",
		"trueopen-test-",
		"trueopen-devnet-UPPER",
		"LOCALNET",
	} {
		require.True(t, IsMainnetChainID(mainnetID), "expected IsMainnetChainID(%q) == true", mainnetID)
	}

	// Strictly allowlisted non-mainnet devnet/localnet/test chain IDs.
	for _, nonMainnetID := range []string{
		"trueopen-localnet-1",
		"trueopen-devnet-1",
		"trueopen-devnet-alpha_2",
		"trueopen-e2e-1",
		"trueopen-test-1",
		"testing",
		"localnet",
		"devnet",
		SimAppChainID,
	} {
		require.False(t, IsMainnetChainID(nonMainnetID), "expected IsMainnetChainID(%q) == false", nonMainnetID)
	}

	// Verify embedded dev V2 VK matches testdata/real_groth16_v2_vectors.json and KnownDevShieldVKHashes.
	rawV2, err := os.ReadFile(filepath.Join("..", "x", "shield", "types", "testdata", "real_groth16_v2_vectors.json"))
	require.NoError(t, err)
	var fxV2 realShieldV2AppFixture
	require.NoError(t, json.Unmarshal(rawV2, &fxV2))
	v2VK := shieldtypes.DevShieldJoinSplitV2VKBytes()
	require.Equal(t, mustHexBytes(t, fxV2.Circuit.VerifyingKeyHex), v2VK)
	sumV2 := sha256.Sum256(v2VK)
	require.Equal(t, fxV2.Circuit.VerifyingKeyHashHex, hex.EncodeToString(sumV2[:]))
	_, _, isDevV2 := shieldtypes.IsKnownDevShieldVK(v2VK)
	require.True(t, isDevV2)

	// Verify all 4 V1 dev VKs in testdata/real_groth16_vectors.json are in KnownDevShieldVKHashes.
	rawV1, err := os.ReadFile(filepath.Join("..", "x", "shield", "types", "testdata", "real_groth16_vectors.json"))
	require.NoError(t, err)
	var fxV1 realShieldAppFixture
	require.NoError(t, json.Unmarshal(rawV1, &fxV1))
	require.Len(t, fxV1.Circuits, 4)
	for _, c := range fxV1.Circuits {
		vkBz, decErr := hex.DecodeString(c.VerifyingKeyHex)
		require.NoError(t, decErr)
		_, hashHex, isDev := shieldtypes.IsKnownDevShieldVK(vkBz)
		require.True(t, isDev, "V1 dev circuit %s (%s) must be in KnownDevShieldVKHashes", c.Name, hashHex)
	}
}

func TestShieldedPoolV2UpgradeHandler_DevnetInstallsAndPassesInvariants(t *testing.T) {
	const devnetChainID = "trueopen-localnet-1"
	app, valHash, depositor := bootUpgradeAppWithChainID(t, devnetChainID, nil)
	require.True(t, app.UpgradeKeeper.HasHandler(ShieldedPoolV2UpgradeName))

	// Unpause x/shield and perform a real deposit before the upgrade so that
	// pool-balance-conservation, merkle-tree-consistency, and root_history are
	// non-trivially populated across the consensus upgrade boundary.
	ctx := upgradeCtxForChain(app, devnetChainID)
	authority := app.ShieldKeeper.GetAuthority()
	shieldMS := shieldkeeper.NewMsgServerImpl(app.ShieldKeeper)
	params, err := app.ShieldKeeper.Params.Get(ctx)
	require.NoError(t, err)
	meta, err := app.ShieldKeeper.ParamsMeta.Get(ctx)
	require.NoError(t, err)
	params.ShieldPaused = false
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       authority,
		ExpectedVersion: meta.ParamsVersion,
		Params:          params,
	})
	require.NoError(t, err)

	noteSecret := make([]byte, 32)
	noteSecret[31] = 0x42
	_, err = shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
		DepositorAddress:     depositor.String(),
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: noteSecret,
		EncryptedMemo:        []byte("pre-v2-upgrade-note"),
	})
	require.ErrorIs(t, err, shieldtypes.ErrCircuitNotActive)

	preV2WithdrawRec, _ := makeTestGroth16Circuit(t, 4, shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW, 1, 1, 1)
	require.NoError(t, app.ShieldKeeper.RegisterCircuit(ctx, preV2WithdrawRec))

	depResp, err := shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
		DepositorAddress:     depositor.String(),
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: noteSecret,
		EncryptedMemo:        []byte("pre-v2-upgrade-note"),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(0), depResp.LeafIndex)

	// Schedule and execute v0.6.10-shield-v2 at the next block height.
	upgradeHeight := app.LastBlockHeight() + 1
	scheduleUpgradeOnChain(t, app, devnetChainID, ShieldedPoolV2UpgradeName, upgradeHeight)
	require.Equal(t, upgradeHeight, advanceBlock(t, app, valHash))

	postCtx := upgradeCtxForChain(app, devnetChainID)
	doneHeight, err := app.UpgradeKeeper.GetDoneHeight(postCtx, ShieldedPoolV2UpgradeName)
	require.NoError(t, err)
	require.Equal(t, upgradeHeight, doneHeight)

	// Verify shield_joinsplit_v2_bn254 (circuit_version = 5) is installed, ACTIVE,
	// deserializes & precomputes cleanly in gnark, and preserves pre-upgrade pool state.
	rec, err := app.ShieldKeeper.Circuits.Get(postCtx, shieldtypes.ShieldJoinSplitV2CircuitVersion)
	require.NoError(t, err)
	require.Equal(t, shieldtypes.ShieldJoinSplitV2CircuitVersion, rec.CircuitVersion)
	require.Equal(t, shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, rec.Kind)
	require.Equal(t, shieldtypes.ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254, rec.ProofSystem)
	require.Equal(t, uint32(2), rec.InputCount)
	require.Equal(t, uint32(2), rec.OutputCount)
	require.Equal(t, uint32(10), rec.PublicInputCount)
	require.Equal(t, shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE, rec.Status)
	require.Equal(t, uint64(upgradeHeight), rec.ActivatedHeight)
	require.Equal(t, shieldtypes.DevShieldJoinSplitV2VKBytes(), rec.VerifyingKey)

	vk, err := shieldtypes.UnmarshalVK(rec.VerifyingKey)
	require.NoError(t, err)
	require.Len(t, vk.IC, 11)
	require.NoError(t, vk.Precompute())

	msg, broken := shieldkeeper.AllInvariants(app.ShieldKeeper)(postCtx)
	require.False(t, broken, "AllInvariants broke after upgrade: %s", msg)
	require.NoError(t, app.EnsureCrossModuleReferences(postCtx))

	// Chain continues producing blocks and exports genesis cleanly.
	require.Equal(t, upgradeHeight+1, advanceBlock(t, app, valHash))
	exported, err := app.ShieldKeeper.ExportGenesis(upgradeCtxForChain(app, devnetChainID))
	require.NoError(t, err)
	require.NoError(t, app.ShieldKeeper.ValidateGenesis(*exported))
	require.Len(t, exported.Notes, 1)
}

func TestShieldedPoolV2UpgradeHandler_MainnetRejectsDevVKAndAcceptsAuditedVK(t *testing.T) {
	const mainnetChainID = "trueopen-1"

	t.Run("mainnet rejects unconfigured fallback fail-closed", func(t *testing.T) {
		app, valHash, _ := bootUpgradeAppWithChainID(t, mainnetChainID, nil)
		beforeHeight := app.LastBlockHeight()
		scheduleUpgradeOnChain(t, app, mainnetChainID, ShieldedPoolV2UpgradeName, beforeHeight+1)

		err := finalizeNext(app, valHash)
		require.Error(t, err)
		require.ErrorContains(t, err, "requires an audited V2 verifying key")
		require.Equal(t, beforeHeight, app.LastBlockHeight(), "failed mainnet upgrade block must not commit")
	})

	t.Run("mainnet rejects known dev V2 and V1 verifying keys fail-closed", func(t *testing.T) {
		devVKPath := filepath.Join(t.TempDir(), "shield_joinsplit_v2.vk.bin")
		require.NoError(t, os.WriteFile(devVKPath, shieldtypes.DevShieldJoinSplitV2VKBytes(), 0o600))

		app, valHash, _ := bootUpgradeAppWithChainID(t, mainnetChainID, func(opts simtestutil.AppOptionsMap) {
			opts[ShieldV2VKPathOption] = devVKPath
		})
		ctx := upgradeCtxForChain(app, mainnetChainID)

		// Direct keeper registration of dev V2 VK on mainnet must also fail closed.
		devRec, err := shieldtypes.BuildShieldV2CircuitRecord(uint64(ctx.BlockHeight()), shieldtypes.DevShieldJoinSplitV2VKBytes())
		require.NoError(t, err)
		err = app.ShieldKeeper.RegisterCircuit(ctx, devRec)
		require.ErrorIs(t, err, shieldtypes.ErrInvalidVerifyingKey)
		require.ErrorContains(t, err, "mainnet dev-VK guard")

		// Direct keeper registration of V1 dev VK on mainnet must also fail closed.
		rawV1, err := os.ReadFile(filepath.Join("..", "x", "shield", "types", "testdata", "real_groth16_vectors.json"))
		require.NoError(t, err)
		var fxV1 realShieldAppFixture
		require.NoError(t, json.Unmarshal(rawV1, &fxV1))
		v1Bytes, err := hex.DecodeString(fxV1.Circuits[0].VerifyingKeyHex)
		require.NoError(t, err)
		v1Sum := sha256.Sum256(v1Bytes)
		err = app.ShieldKeeper.RegisterCircuit(ctx, shieldtypes.ShieldCircuitRecordV1{
			CircuitVersion:   1,
			Kind:             shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION,
			ProofSystem:      shieldtypes.ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
			InputCount:       1,
			OutputCount:      1,
			PublicInputCount: 8,
			Status:           shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
			VerifyingKey:     v1Bytes,
			VerifyingKeyHash: v1Sum[:],
			ActivatedHeight:  1,
		})
		require.ErrorIs(t, err, shieldtypes.ErrInvalidVerifyingKey)
		require.ErrorContains(t, err, "mainnet dev-VK guard")

		// Consensus upgrade handler with dev V2 VK on mainnet must fail closed.
		beforeHeight := app.LastBlockHeight()
		scheduleUpgradeOnChain(t, app, mainnetChainID, ShieldedPoolV2UpgradeName, beforeHeight+1)
		err = finalizeNext(app, valHash)
		require.Error(t, err)
		require.ErrorContains(t, err, "mainnet dev-VK guard")
		require.Equal(t, beforeHeight, app.LastBlockHeight())
	})

	t.Run("mainnet rejects unpinned local VK fail-closed", func(t *testing.T) {
		auditedVKBytes := buildSyntheticNonDevShieldV2VK(t, 71)
		auditedVKPath := filepath.Join(t.TempDir(), "unpinned_shield_joinsplit_v2.vk.bin")
		require.NoError(t, os.WriteFile(auditedVKPath, auditedVKBytes, 0o600))

		app, valHash, _ := bootUpgradeAppWithChainID(t, mainnetChainID, func(opts simtestutil.AppOptionsMap) {
			opts[ShieldV2VKPathOption] = auditedVKPath
		})
		beforeHeight := app.LastBlockHeight()
		// No shield_v2_vk_sha256 in plan.Info and PinnedMainnetShieldV2VKSHA256Hex is empty -> must fail closed!
		scheduleUpgradeOnChain(t, app, mainnetChainID, ShieldedPoolV2UpgradeName, beforeHeight+1)
		err := finalizeNext(app, valHash)
		require.Error(t, err)
		require.ErrorContains(t, err, "canonical pinned V2 VK SHA-256")
		require.Equal(t, beforeHeight, app.LastBlockHeight())
	})

	t.Run("mainnet rejects divergent validator local VK file against pinned SHA-256", func(t *testing.T) {
		canonicalVKBytes := buildSyntheticNonDevShieldV2VK(t, 77)
		canonicalSum := sha256.Sum256(canonicalVKBytes)
		canonicalHashHex := hex.EncodeToString(canonicalSum[:])

		divergentVKBytes := buildSyntheticNonDevShieldV2VK(t, 78)
		divergentVKPath := filepath.Join(t.TempDir(), "divergent_shield_joinsplit_v2.vk.bin")
		require.NoError(t, os.WriteFile(divergentVKPath, divergentVKBytes, 0o600))

		app, valHash, _ := bootUpgradeAppWithChainID(t, mainnetChainID, func(opts simtestutil.AppOptionsMap) {
			opts[ShieldV2VKPathOption] = divergentVKPath
		})
		beforeHeight := app.LastBlockHeight()
		scheduleUpgradePlanOnChain(t, app, mainnetChainID, upgradetypes.Plan{
			Name:   ShieldedPoolV2UpgradeName,
			Height: beforeHeight + 1,
			Info:   `{"shield_v2_vk_sha256":"` + canonicalHashHex + `"}`,
		})
		err := finalizeNext(app, valHash)
		require.Error(t, err)
		require.ErrorContains(t, err, "SHA-256 mismatch")
		require.Equal(t, beforeHeight, app.LastBlockHeight())
	})

	t.Run("mainnet accepts distinct valid non-dev gnark VerifyingKey matching canonical SHA-256 pin", func(t *testing.T) {
		auditedVKBytes := buildSyntheticNonDevShieldV2VK(t, 77)
		auditedSum := sha256.Sum256(auditedVKBytes)
		auditedHashHex := hex.EncodeToString(auditedSum[:])
		auditedVKPath := filepath.Join(t.TempDir(), "audited_shield_joinsplit_v2.vk.bin")
		require.NoError(t, os.WriteFile(auditedVKPath, auditedVKBytes, 0o600))

		app, valHash, _ := bootUpgradeAppWithChainID(t, mainnetChainID, func(opts simtestutil.AppOptionsMap) {
			opts[ShieldV2VKPathOption] = auditedVKPath
		})
		upgradeHeight := app.LastBlockHeight() + 1
		scheduleUpgradePlanOnChain(t, app, mainnetChainID, upgradetypes.Plan{
			Name:   ShieldedPoolV2UpgradeName,
			Height: upgradeHeight,
			Info:   `{"shield_v2_vk_sha256":"` + auditedHashHex + `"}`,
		})
		require.Equal(t, upgradeHeight, advanceBlock(t, app, valHash))

		postCtx := upgradeCtxForChain(app, mainnetChainID)
		rec, err := app.ShieldKeeper.Circuits.Get(postCtx, shieldtypes.ShieldJoinSplitV2CircuitVersion)
		require.NoError(t, err)
		require.True(t, bytes.Equal(auditedVKBytes, rec.VerifyingKey))
		require.Equal(t, shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE, rec.Status)
		require.Equal(t, auditedSum[:], rec.VerifyingKeyHash)

		msg, broken := shieldkeeper.AllInvariants(app.ShieldKeeper)(postCtx)
		require.False(t, broken, "AllInvariants broke on mainnet upgrade: %s", msg)
	})

	t.Run("upgrade fails closed when shield invariant is broken", func(t *testing.T) {
		auditedVKBytes := buildSyntheticNonDevShieldV2VK(t, 99)
		app, _, _ := bootUpgradeAppWithChainID(t, "trueopen-localnet-1", nil)
		ctx := upgradeCtxForChain(app, "trueopen-localnet-1")

		// Corrupt pool_balance_total relative to shield_pool bank account balance.
		require.NoError(t, app.ShieldKeeper.PoolBalanceTotal.Set(ctx, shared.NewAmount(999_999)))
		err := InstallShieldV2Circuit(ctx, app.ShieldKeeper, auditedVKBytes)
		require.ErrorIs(t, err, shieldtypes.ErrInvariantBroken)
		require.ErrorContains(t, err, "pool-balance-conservation")
	})
}

// TestPostMigrationShieldPausedWhenAbsentFromVersionMap reproduces F-08:
// when "shield" is completely absent from x/upgrade's VersionMap (not merely set
// to 0), Cosmos SDK ModuleManager.RunMigrations runs DefaultGenesis() with
// ShieldPaused=false before afterMigrations runs. The post-migration guard must
// inspect fromVM before RunMigrations mutates it and enforce shield_paused=true!
func TestPostMigrationShieldPausedWhenAbsentFromVersionMap(t *testing.T) {
	t.Run("v0.6.7-shielded-pool enforces shield_paused=true after RunMigrations", func(t *testing.T) {
		app, valHash, _ := bootUpgradeAppWithChainID(t, "trueopen-localnet-1", nil)
		ctx := upgradeCtxForChain(app, "trueopen-localnet-1")

		// Completely delete "shield" from x/upgrade VersionMap store + clear Params
		// so RunMigrations sees _, exists := fromVM["shield"]; !exists and runs DefaultGenesis().
		require.NoError(t, app.ShieldKeeper.Params.Remove(ctx))
		upgradeStore := ctx.KVStore(app.GetKey(upgradetypes.StoreKey))
		upgradeStore.Delete(append([]byte{upgradetypes.VersionMapByte}, []byte(shieldtypes.ModuleName)...))

		vmBefore, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
		require.NoError(t, err)
		_, exists := vmBefore[shieldtypes.ModuleName]
		require.False(t, exists, "shield must be absent from pre-upgrade VersionMap")

		upgradeHeight := app.LastBlockHeight() + 1
		scheduleUpgradeOnChain(t, app, "trueopen-localnet-1", ShieldedPoolUpgradeName, upgradeHeight)
		require.Equal(t, upgradeHeight, advanceBlock(t, app, valHash))

		postCtx := upgradeCtxForChain(app, "trueopen-localnet-1")
		paramsAfter, err := app.ShieldKeeper.Params.Get(postCtx)
		require.NoError(t, err)
		require.True(t, paramsAfter.ShieldPaused, "shield_paused must be true after RunMigrations initializes x/shield")

		msg, broken := shieldkeeper.AllInvariants(app.ShieldKeeper)(postCtx)
		require.False(t, broken, msg)
	})

	t.Run("mainnet v0.6.11-unified-devnet enforces shield_paused=true after RunMigrations", func(t *testing.T) {
		const mainnetChainID = "trueopen-1"
		auditedVKBytes := buildSyntheticNonDevShieldV2VK(t, 88)
		auditedSum := sha256.Sum256(auditedVKBytes)
		auditedHashHex := hex.EncodeToString(auditedSum[:])
		auditedVKPath := filepath.Join(t.TempDir(), "mainnet_unified_v2.vk.bin")
		require.NoError(t, os.WriteFile(auditedVKPath, auditedVKBytes, 0o600))

		app, valHash, _ := bootUpgradeAppWithChainID(t, mainnetChainID, func(opts simtestutil.AppOptionsMap) {
			opts[ShieldV2VKPathOption] = auditedVKPath
		})
		ctx := upgradeCtxForChain(app, mainnetChainID)
		require.NoError(t, app.ShieldKeeper.Params.Remove(ctx))
		upgradeStore := ctx.KVStore(app.GetKey(upgradetypes.StoreKey))
		upgradeStore.Delete(append([]byte{upgradetypes.VersionMapByte}, []byte(shieldtypes.ModuleName)...))

		upgradeHeight := app.LastBlockHeight() + 1
		scheduleUpgradePlanOnChain(t, app, mainnetChainID, upgradetypes.Plan{
			Name:   UnifiedDevnetV0611UpgradeName,
			Height: upgradeHeight,
			Info:   `{"shield_v2_vk_sha256":"` + auditedHashHex + `"}`,
		})
		require.Equal(t, upgradeHeight, advanceBlock(t, app, valHash))

		postCtx := upgradeCtxForChain(app, mainnetChainID)
		paramsAfter, err := app.ShieldKeeper.Params.Get(postCtx)
		require.NoError(t, err)
		require.True(t, paramsAfter.ShieldPaused, "mainnet unified upgrade must leave shield_paused == true")

		msg, broken := shieldkeeper.AllInvariants(app.ShieldKeeper)(postCtx)
		require.False(t, broken, msg)
	})
}
