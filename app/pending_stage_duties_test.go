package app

import (
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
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
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// stageDutyOperator is a bonded Cortex operator written into genesis with a
// pending stage duty count that no Task hand-raise holds.
type stageDutyOperator struct {
	count    uint32
	terminal bool
}

// stageDutyGenesis builds a split genesis that carries operator and returns
// its address.
func stageDutyGenesis(t *testing.T, app *App, operator stageDutyOperator) ([]byte, []byte, string) {
	t.Helper()
	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(t, err)
	priv := secp256k1.GenPrivKey()
	account := authtypes.NewBaseAccount(priv.PubKey().Address().Bytes(), priv.PubKey(), 0, 0)
	balances := []banktypes.Balance{{
		Address: account.GetAddress().String(),
		Coins:   sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000))),
	}}
	params := hubtypes.DefaultHubParams()
	minBond, err := hubtypes.AmountToUint64(params.Service.ServiceBondMinInitial, false)
	require.NoError(t, err)
	if !operator.terminal {
		// The bond module account holds every active bond.
		balances = append(balances, banktypes.Balance{
			Address: authtypes.NewModuleAddress(hubtypes.ServiceBondModuleName).String(),
			Coins:   sdk.NewCoins(sdk.NewCoin(params.Phase0.BusinessDenom, sdkmath.NewIntFromUint64(2*minBond))),
		})
	}
	genesis, err := simtestutil.GenesisStateWithValSet(app.AppCodec(), app.DefaultGenesis(), valSet, []authtypes.GenesisAccount{account}, balances...)
	require.NoError(t, err)

	var hub hubtypes.GenesisState
	app.AppCodec().MustUnmarshalJSON(genesis[hubtypes.ModuleName], &hub)
	require.Equal(t, params.Phase0.BusinessDenom, hub.Params.Phase0.BusinessDenom)
	servicePub := secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey)
	address := sdk.AccAddress(hubtypes.ServicePubKeyAddress(servicePub)).String()
	node := hubtypes.CortexNodeState{
		SchemaVersion: 1, OperatorAddress: address,
		CurrentServiceAddress: address, CurrentServicePubkey: servicePub.Bytes(),
		ServiceAuthorizationNonce: 1, ServiceKeyStatus: hubtypes.ServiceKeyStatusActive,
		RegisteredHeight: 1, UpdatedHeight: 1, PendingStageDutyCount: operator.count,
	}
	bond := hubtypes.ServiceBondState{
		OperatorAddress: address, ActiveBond: 2 * minBond, EffectiveActiveBond: 2 * minBond,
		BondVersion: 1, Status: hubtypes.ServiceBondStatusActive, LastStakeHeight: 1,
	}
	if operator.terminal {
		// A terminal bond keeps only a revoked proof-only identity, and only
		// while something still holds it.
		node.ServiceKeyStatus = hubtypes.ServiceKeyStatusRevoked
		bond.Status = hubtypes.ServiceBondStatusExited
		bond.ActiveBond, bond.EffectiveActiveBond = 0, 0
	}
	hub.CortexNodes = append(hub.CortexNodes, node)
	hub.ServiceBonds = append(hub.ServiceBonds, bond)
	genesis[hubtypes.ModuleName] = app.AppCodec().MustMarshalJSON(&hub)
	raw, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(t, err)
	return raw, valSet.Hash(), address
}

func newStageDutyApp(t *testing.T, db dbm.DB, home string) *App {
	t.Helper()
	opts := smokeAppOptions()
	opts[flags.FlagHome] = home
	return New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
}

func pendingStageDutyCount(t *testing.T, ctx sdk.Context, app *App, operator string) (uint32, bool) {
	t.Helper()
	has, err := app.HubKeeper.CortexNode.Has(ctx, operator)
	require.NoError(t, err)
	if !has {
		return 0, false
	}
	node, err := app.HubKeeper.GetCortexNodeState(ctx, operator)
	require.NoError(t, err)
	return node.PendingStageDutyCount, true
}

func setPendingStageDutyCount(t *testing.T, ctx sdk.Context, app *App, operator string, count uint32) {
	t.Helper()
	node, err := app.HubKeeper.GetCortexNodeState(ctx, operator)
	require.NoError(t, err)
	node.PendingStageDutyCount = count
	require.NoError(t, app.HubKeeper.StoreCortexNode(ctx, operator, node))
}

// The count is derived from Task state, so an imported count that no imported
// hand-raise holds is rebuilt at InitChain. This is how an export taken while a
// panel round collected hand-raises imports: Task drops the round's working
// row, and the duties it held end with it.
func TestInitChainRecountsPendingStageDuties(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		operator    stageDutyOperator
		wantRetired bool
	}{
		{name: "matching count is kept", operator: stageDutyOperator{}},
		{name: "count without hand-raises is cleared", operator: stageDutyOperator{count: 2}},
		{name: "terminal identity retires with its last duty", operator: stageDutyOperator{count: 1, terminal: true}, wantRetired: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := dbm.NewMemDB()
			t.Cleanup(func() { _ = db.Close() })
			home := t.TempDir()
			app := newStageDutyApp(t, db, home)
			raw, valHash, operator := stageDutyGenesis(t, app, testCase.operator)
			initChainAndCommit(t, app, raw, valHash)

			count, has := pendingStageDutyCount(t, upgradeCtx(app), app, operator)
			require.Equal(t, !testCase.wantRetired, has)
			require.Zero(t, count)
			require.NoError(t, newStageDutyApp(t, db, home).EnsureLoadedStoreSchemas())
		})
	}
}

// A node refuses to start on a count that disagrees with Task, unless the
// next block runs an upgrade, which recounts it first.
func TestStartupAndUpgradeHandleALeakedStageDutyCount(t *testing.T) {
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	home := t.TempDir()
	source := newStageDutyApp(t, db, home)
	raw, valHash, operator := stageDutyGenesis(t, source, stageDutyOperator{})
	initChainAndCommit(t, source, raw, valHash)

	// Without a due upgrade the leaked count is refused. Tamper an isolated
	// check-state view so the committed database stays unchanged.
	tampered := newStageDutyApp(t, db, home)
	checkCtx := tampered.NewContextLegacy(true, cmtproto.Header{Height: tampered.LastBlockHeight(), ChainID: SimAppChainID})
	setPendingStageDutyCount(t, checkCtx, tampered, operator, 2)
	require.ErrorContains(t, tampered.EnsureLoadedStoreSchemas(), "does not match the hand-raises Task holds")

	// Commit the leak at H-1 together with a plan for H, as an earlier binary
	// leaves the state, and open it through the new binary's startup path.
	prior := source.LastBlockHeight() + 1
	height := prior + 1
	_, err := source.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: prior, Hash: testFinalizeBlockHash(prior), NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	finalizedCtx := source.NewUncachedContext(false, cmtproto.Header{Height: prior, ChainID: SimAppChainID})
	setPendingStageDutyCount(t, finalizedCtx, source, operator, 2)
	require.NoError(t, source.UpgradeKeeper.ScheduleUpgrade(finalizedCtx, upgradetypes.Plan{Name: TwoStepSamplingUpgradeName, Height: height}))
	_, err = source.Commit()
	require.NoError(t, err)

	restarted := newStageDutyApp(t, db, home)
	count, _ := pendingStageDutyCount(t, upgradeCtx(restarted), restarted, operator)
	require.Equal(t, uint32(2), count, "opening the store does not recount")
	require.Equal(t, height, advanceBlock(t, restarted, valHash))
	count, _ = pendingStageDutyCount(t, upgradeCtx(restarted), restarted, operator)
	require.Zero(t, count, "the upgrade recounts the leaked duties")
	require.NoError(t, newStageDutyApp(t, db, home).EnsureLoadedStoreSchemas())
}
