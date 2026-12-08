package app

import (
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

// TestV069UpgradeWithAJailedVerifier: a chain at hub 5 with
// worker_bond_order_value_multiple unset and a Verifier jailed twice (the
// state the shared devnet was left in on 2026-12-07) runs the
// v0.6.9-worker-bond-multiple plan. The one hub 5 -> 6 migration writes
// k = 400, recommits the Hub parameters and starts the jail episode of every
// jailed operator at the plan height (so the duties it held then cannot jail
// it again); nothing else changes, the stores pass the startup checks and the
// chain keeps producing blocks.
func TestV069UpgradeWithAJailedVerifier(t *testing.T) {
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

	ctx := upgradeCtx(app)
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	versions[hubtypes.ModuleName] = 5
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, versions))
	advanceBlock(t, app, valHash)
	has, err := app.HubKeeper.JailEscalationHeight.Has(upgradeCtx(app), jailed)
	require.NoError(t, err)
	require.False(t, has, "nothing is written before the upgrade")

	target := app.LastBlockHeight() + 1
	scheduleUpgrade(t, app, WorkerBondMultipleUpgradeName, target)
	require.Equal(t, target, advanceBlock(t, app, valHash))

	after := upgradeCtx(app)
	got, err := app.UpgradeKeeper.GetModuleVersionMap(after)
	require.NoError(t, err)
	// This binary also carries hub 6 -> 7 (plan v0.6.10-audit3): a chain at
	// hub 5 upgraded by it runs both migrations.
	require.Equal(t, uint64(7), got[hubtypes.ModuleName])
	params, err := app.HubKeeper.Params.Get(after)
	require.NoError(t, err)
	require.Equal(t, hubtypes.RecommendedWorkerBondOrderValueMultiple, params.Service.WorkerBondOrderValueMultiple)
	start, err := app.HubKeeper.JailEscalationHeight.Get(after, jailed)
	require.NoError(t, err)
	require.Equal(t, uint64(target), start, "the jailed Verifier's episode starts at the upgrade")
	has, err = app.HubKeeper.JailEscalationHeight.Has(after, free)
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
	require.NoError(t, newStageDutyApp(t, db, home).EnsureLoadedStoreSchemas())
}
