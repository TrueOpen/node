package app

import (
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// devnetOperator is one bonded Cortex operator of the devnet state shape.
type devnetOperator struct {
	status    hubtypes.ServiceBondStatus
	jailCount uint32
}

// devnetShapeGenesis is a genesis carrying the operators of the shared devnet
// as the 2026-12-07 overload left them: a Verifier jailed twice (imgV1) next
// to an active one (imgV4). It returns the genesis, the validator hash and the
// operators' addresses in order.
func devnetShapeGenesis(t *testing.T, app *App, operators []devnetOperator) ([]byte, []byte, []string) {
	t.Helper()
	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(t, err)
	priv := secp256k1.GenPrivKey()
	account := authtypes.NewBaseAccount(priv.PubKey().Address().Bytes(), priv.PubKey(), 0, 0)
	params := hubtypes.DefaultHubParams()
	minBond, err := hubtypes.AmountToUint64(params.Service.ServiceBondMinInitial, false)
	require.NoError(t, err)
	balances := []banktypes.Balance{
		{
			Address: account.GetAddress().String(),
			Coins:   sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000))),
		},
		{
			// The bond module account holds every active bond.
			Address: authtypes.NewModuleAddress(hubtypes.ServiceBondModuleName).String(),
			Coins:   sdk.NewCoins(sdk.NewCoin(params.Phase0.BusinessDenom, sdkmath.NewIntFromUint64(2*minBond*uint64(len(operators))))),
		},
	}
	genesis, err := simtestutil.GenesisStateWithValSet(app.AppCodec(), app.DefaultGenesis(), valSet, []authtypes.GenesisAccount{account}, balances...)
	require.NoError(t, err)
	var hub hubtypes.GenesisState
	app.AppCodec().MustUnmarshalJSON(genesis[hubtypes.ModuleName], &hub)
	var addresses []string
	for _, operator := range operators {
		servicePub := secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey)
		address := sdk.AccAddress(hubtypes.ServicePubKeyAddress(servicePub)).String()
		hub.CortexNodes = append(hub.CortexNodes, hubtypes.CortexNodeState{
			SchemaVersion: 1, OperatorAddress: address,
			CurrentServiceAddress: address, CurrentServicePubkey: servicePub.Bytes(),
			ServiceAuthorizationNonce: 1, ServiceKeyStatus: hubtypes.ServiceKeyStatusActive,
			RegisteredHeight: 1, UpdatedHeight: 1,
		})
		hub.ServiceBonds = append(hub.ServiceBonds, hubtypes.ServiceBondState{
			OperatorAddress: address, ActiveBond: 2 * minBond, EffectiveActiveBond: 2 * minBond,
			BondVersion: 1, Status: operator.status, JailCount: operator.jailCount, LastStakeHeight: 1,
		})
		addresses = append(addresses, address)
	}
	genesis[hubtypes.ModuleName] = app.AppCodec().MustMarshalJSON(&hub)
	raw, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(t, err)
	return raw, valSet.Hash(), addresses
}

// TestV069UpgradeFromTheDevnetShape is the devnet upgrade of 2026-12-08: the
// running binary is ab40004 plus the invariant fix 8838516, at hub 5 with
// worker_bond_order_value_multiple unset, and imgV1 is jailed with
// jail_count 2. Every validator stops it at H-1 and starts this binary with
// TRUEOPEN_SCHEDULE_UPGRADE=v0.6.9-worker-bond-multiple@H. At H the one hub
// 5 -> 6 migration writes k = 400, recommits the Hub parameters and starts the
// jail episode of every jailed operator at H (so imgV1's duties from before
// the upgrade cannot jail it a third time); nothing else changes, the stores
// pass the startup checks and the chain keeps producing blocks.
func TestV069UpgradeFromTheDevnetShape(t *testing.T) {
	const target = int64(5)
	t.Setenv(ScheduleUpgradeEnv, fmt.Sprintf("%s@%d", WorkerBondMultipleUpgradeName, target))
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	home := t.TempDir()
	app := newStageDutyApp(t, db, home)
	raw, valHash, operators := devnetShapeGenesis(t, app, []devnetOperator{
		{status: hubtypes.ServiceBondStatusJailed, jailCount: 2},
		{status: hubtypes.ServiceBondStatusRegistered},
	})
	initChainAndCommit(t, app, raw, valHash)
	jailed, free := operators[0], operators[1]

	// The running binary's state: hub at 5, k unset, parameters committed.
	ctx := upgradeCtx(app)
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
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
		has, err := app.HubKeeper.JailEscalationHeight.Has(upgradeCtx(app), jailed)
		require.NoError(t, err)
		require.False(t, has, "nothing is written before the upgrade height")
	}
	require.Equal(t, target, advanceBlock(t, app, valHash))

	after := upgradeCtx(app)
	got, err := app.UpgradeKeeper.GetModuleVersionMap(after)
	require.NoError(t, err)
	// This binary also carries hub 6 -> 7 (plan v0.6.10-audit3): a chain at
	// hub 5 upgraded by it runs both migrations.
	require.Equal(t, uint64(7), got[hubtypes.ModuleName])
	done, err := app.UpgradeKeeper.GetDoneHeight(after, WorkerBondMultipleUpgradeName)
	require.NoError(t, err)
	require.Equal(t, target, done)
	params, err = app.HubKeeper.Params.Get(after)
	require.NoError(t, err)
	require.Equal(t, hubtypes.RecommendedWorkerBondOrderValueMultiple, params.Service.WorkerBondOrderValueMultiple)
	meta, err := app.HubKeeper.GetHubParamsMeta(after)
	require.NoError(t, err)
	require.Equal(t, uint64(5), meta.ParamsVersion)

	start, err := app.HubKeeper.JailEscalationHeight.Get(after, jailed)
	require.NoError(t, err)
	require.Equal(t, uint64(target), start, "the jailed Verifier's episode starts at the upgrade")
	has, err := app.HubKeeper.JailEscalationHeight.Has(after, free)
	require.NoError(t, err)
	require.False(t, has, "an operator that is not jailed gets no row")
	bond, err := app.HubKeeper.GetServiceBondState(after, jailed)
	require.NoError(t, err)
	require.Equal(t, uint32(2), bond.JailCount, "the upgrade changes no jail count")
	require.Equal(t, hubtypes.ServiceBondStatusJailed, bond.Status)

	require.NoError(t, app.EnsureLoadedStoreSchemas())
	for i := 0; i < 3; i++ {
		advanceBlock(t, app, valHash)
	}
	// A restart of the upgraded binary opens the same stores.
	require.NoError(t, newStageDutyApp(t, db, home).EnsureLoadedStoreSchemas())
}
