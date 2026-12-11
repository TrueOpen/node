package app

// Pins the complete split invariant registries so checks cannot be silently dropped.

import (
	"bytes"
	"encoding/binary"
	"sync/atomic"
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/stretchr/testify/require"

	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func TestInvariantRegistryIsCompleteAndUnbypassable(t *testing.T) {
	app := bootAppMinimal(t)
	require.NotNil(t, app.trueopenInvariants)
	require.Len(t, app.trueopenInvariants.routes,
		len(app.HubKeeper.InvariantChecks())+len(app.TaskKeeper.InvariantChecks())+len(app.ShieldKeeper.InvariantChecks()))
	require.Equal(t, len(app.HubKeeper.InvariantChecks()),
		app.trueopenInvariants.countModule("hub"))
	require.Equal(t, len(app.TaskKeeper.InvariantChecks()),
		app.trueopenInvariants.countModule("task"))
	require.Equal(t, len(app.ShieldKeeper.InvariantChecks()),
		app.trueopenInvariants.countModule("shield"))

	hubNames := map[string]bool{}
	for _, check := range app.HubKeeper.InvariantChecks() {
		require.NotNil(t, check.Check)
		require.False(t, hubNames[check.Name])
		hubNames[check.Name] = true
	}
	// Hub no longer registers a store-schema invariant: fresh genesis removed the
	// Hub StateVersion/StoreMigrations collections entirely.
	// The cross-index invariants below are part of the current schema contract.
	for _, name := range []string{
		hubkeeper.InvariantRewardsEarnings,
		hubkeeper.InvariantServiceBond,
		hubkeeper.InvariantSupportAggregates, hubkeeper.InvariantTaskLiabilityIndexes,
		hubkeeper.InvariantCurrentServiceAddressIdx,
	} {
		require.Truef(t, hubNames[name], "missing hub invariant %s", name)
	}

	taskNames := map[string]bool{}
	for _, check := range app.TaskKeeper.InvariantChecks() {
		require.NotNil(t, check.Check)
		require.False(t, taskNames[check.Name])
		taskNames[check.Name] = true
	}
	// The task "store_schema_current" invariant is gone with
	// the StateVersion / StoreMigrations wire (fresh genesis, so there is no
	// schema history to invariant-check). Re-add it here only if a
	// migration surface is ever reintroduced.
	for _, name := range []string{taskkeeper.InvariantEscrowReserved} {
		require.Truef(t, taskNames[name], "missing task invariant %s", name)
	}
}

func TestRetainedDiagnosticsDoNotAddPerBlockScans(t *testing.T) {
	registry := newRuntimeInvariantRegistry()
	var custodyCalls, diagnosticCalls int
	registry.RegisterRoute("hub", hubkeeper.InvariantBuilderCompensation, func(sdk.Context) (string, bool) {
		custodyCalls++
		return "", false
	})
	registry.RegisterRoute("task", taskkeeper.InvariantDispatchIndexes, func(sdk.Context) (string, bool) {
		diagnosticCalls++
		return "broken retained index", true
	})
	require.NoError(t, registry.runChecks(sdk.Context{}, invariantBlockChecks))
	require.Equal(t, 1, custodyCalls)
	require.Zero(t, diagnosticCalls)
	require.ErrorContains(t, registry.runChecks(sdk.Context{}, invariantDiagnosticChecks), "broken retained index")
	require.Equal(t, 1, custodyCalls, "startup/export diagnostics do not repeat the custody scan")
}

func TestInvariantsHoldAfterBlockProductionAndMsgs(t *testing.T) {
	app := bootAppMinimal(t)
	ctx := app.NewContextLegacy(true, cmtproto.Header{Height: app.LastBlockHeight() + 1})
	assertSplitInvariants(t, app, ctx)
}

type iteratorCountingMultiStore struct {
	storetypes.MultiStore
	iterCalls *atomic.Int64
	getCalls  *atomic.Int64
}

func (m iteratorCountingMultiStore) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return iteratorCountingKVStore{
		KVStore:   m.MultiStore.GetKVStore(key),
		iterCalls: m.iterCalls,
		getCalls:  m.getCalls,
	}
}

type iteratorCountingKVStore struct {
	storetypes.KVStore
	iterCalls *atomic.Int64
	getCalls  *atomic.Int64
}

func (s iteratorCountingKVStore) Get(key []byte) []byte {
	s.getCalls.Add(1)
	return s.KVStore.Get(key)
}

func (s iteratorCountingKVStore) Has(key []byte) bool {
	s.getCalls.Add(1)
	return s.KVStore.Has(key)
}

func (s iteratorCountingKVStore) Iterator(start, end []byte) storetypes.Iterator {
	s.iterCalls.Add(1)
	return s.KVStore.Iterator(start, end)
}

func (s iteratorCountingKVStore) ReverseIterator(start, end []byte) storetypes.Iterator {
	s.iterCalls.Add(1)
	return s.KVStore.ReverseIterator(start, end)
}

func bootAppMinimalTB(tb testing.TB) *App {
	tb.Helper()
	db := dbm.NewMemDB()
	tb.Cleanup(func() { _ = db.Close() })

	app := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(),
		baseapp.SetChainID(SimAppChainID))

	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(tb, err)
	delegPriv := secp256k1.GenPrivKey()
	delegAcc := authtypes.NewBaseAccount(delegPriv.PubKey().Address().Bytes(), delegPriv.PubKey(), 0, 0)
	balances := []banktypes.Balance{{
		Address: delegAcc.GetAddress().String(),
		Coins:   sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000))),
	}}
	genesisState, err := simtestutil.GenesisStateWithValSet(app.AppCodec(), app.DefaultGenesis(), valSet,
		[]authtypes.GenesisAccount{delegAcc}, balances...)
	require.NoError(tb, err)
	stateBytes, err := cmtjson.MarshalIndent(genesisState, "", " ")
	require.NoError(tb, err)

	_, err = app.InitChain(&abci.RequestInitChain{
		ChainId:         SimAppChainID,
		ConsensusParams: simtestutil.DefaultConsensusParams,
		AppStateBytes:   stateBytes,
		InitialHeight:   1,
	})
	require.NoError(tb, err)
	_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             1,
		Hash:               testFinalizeBlockHash(1),
		NextValidatorsHash: valSet.Hash(),
	})
	require.NoError(tb, err)
	_, err = app.Commit()
	require.NoError(tb, err)
	return app
}

func populateSyntheticRetainedStateForP01(tb testing.TB, app *App, ctx sdk.Context, n int) {
	tb.Helper()
	denom := hubtypes.DefaultBusinessDenom

	// Fund a source account to back real module custody balances for all n rows.
	funder := sdk.AccAddress(bytes.Repeat([]byte{0x9A}, 20))
	totalFund := uint64(n) * 10_000
	coins := sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(totalFund)))
	require.NoError(tb, app.BankKeeper.MintCoins(ctx, minttypes.ModuleName, coins))
	require.NoError(tb, app.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, funder, coins))

	escrowTotal := uint64(0)
	bondTotal := uint64(0)
	for i := 0; i < n; i++ {
		var sid [32]byte
		sid[0] = 0x51
		binary.BigEndian.PutUint64(sid[24:], uint64(i+1))
		ownerRaw := make([]byte, 20)
		ownerRaw[0] = 0x31
		binary.BigEndian.PutUint64(ownerRaw[12:], uint64(i+1))
		ownerStr := sdk.AccAddress(ownerRaw).String()

		bal := uint64(1_000 + (i % 7))
		escrowTotal += bal
		require.NoError(tb, app.TaskKeeper.WriteStream(ctx, sid[:], tasktypes.StreamState{
			SessionId:             sid[:],
			OwnerUserAddress:      ownerStr,
			BoundBuilder:          ownerStr,
			Balance:               shared.NewAmount(bal),
			FrozenTotal:           shared.NewAmount(0),
			PendingWithdrawKind:   tasktypes.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE,
			PendingWithdrawAmount: shared.NewAmount(0),
			SessionKeySpendCap:    shared.NewAmount(0),
			SessionKeySpent:       shared.NewAmount(0),
			Status:                tasktypes.SessionStatus_SESSION_STATUS_ACTIVE,
			LastActiveHeight:      1,
		}))

		bondAmt := uint64(2_000 + (i % 5))
		bondTotal += bondAmt
		require.NoError(tb, app.HubKeeper.WriteServiceBondValue(ctx, ownerStr, hubtypes.ServiceBondState{
			OperatorAddress:     ownerStr,
			ActiveBond:          bondAmt,
			EffectiveActiveBond: bondAmt,
			BondVersion:         1,
			Status:              hubtypes.ServiceBondStatusRegistered,
			LastStakeHeight:     1,
		}))

		var nf [32]byte
		nf[31] = 0x01
		binary.BigEndian.PutUint64(nf[16:24], uint64(i+1))
		require.NoError(tb, app.ShieldKeeper.Nullifiers.Set(ctx, nf[:], shieldtypes.ShieldNullifierEntryV1{
			Nullifier:   nf[:],
			SpentHeight: 1,
		}))
	}
	require.NoError(tb, app.BankKeeper.SendCoinsFromAccountToModule(
		ctx, funder, shared.TaskEscrowModuleName,
		sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(escrowTotal))),
	))
	require.NoError(tb, app.BankKeeper.SendCoinsFromAccountToModule(
		ctx, funder, hubtypes.ServiceBondModuleName,
		sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(bondTotal))),
	))
}

// TestEndBlockRuntimeInvariantsAreO1WithoutFullTableScans proves P-01:
// per-block EndBlock runtime invariants perform ZERO KVStore Iterator scans
// and O(1) KVStore Gets regardless of retained Stream / ServiceBond / Nullifier
// table sizes, while still halting immediately on any 1-unit custody drift.
func TestEndBlockRuntimeInvariantsAreO1WithoutFullTableScans(t *testing.T) {
	runWithRows := func(n int) (iterCalls, getCalls int64) {
		app := bootAppMinimal(t)
		ctx := app.NewUncachedContext(false, cmtproto.Header{Height: app.LastBlockHeight() + 1, ChainID: SimAppChainID})
		populateSyntheticRetainedStateForP01(t, app, ctx, n)

		// Warm/verify once (matches normal post-InitGenesis state where totals are already tracked).
		require.NoError(t, app.trueopenInvariants.runChecks(ctx, invariantBlockChecks))

		var iters, gets atomic.Int64
		countedCtx := ctx.WithMultiStore(iteratorCountingMultiStore{
			MultiStore: ctx.MultiStore(),
			iterCalls:  &iters,
			getCalls:   &gets,
		})
		require.NoError(t, app.trueopenInvariants.runChecks(countedCtx, invariantBlockChecks))
		return iters.Load(), gets.Load()
	}

	itersSmall, getsSmall := runWithRows(10)
	itersLarge, getsLarge := runWithRows(500)

	require.Zero(t, itersSmall, "EndBlock invariantBlockChecks must perform zero KVStore Iterator scans (N=10)")
	require.Zero(t, itersLarge, "EndBlock invariantBlockChecks must perform zero KVStore Iterator scans (N=500)")
	require.Equal(t, getsSmall, getsLarge, "EndBlock invariantBlockChecks KVStore Get count must be strictly O(1) independent of N")

	// Also prove diagnostic scope performs full-table Iterator scans and passes on clean genesis state,
	// while a 1-unit custody drift in task_escrow fails EndBlock O(1) custody checks immediately!
	cleanApp := bootAppMinimal(t)
	cleanCtx := cleanApp.NewUncachedContext(false, cmtproto.Header{Height: cleanApp.LastBlockHeight() + 1, ChainID: SimAppChainID})
	var diagIters, diagGets atomic.Int64
	diagCountedCtx := cleanCtx.WithMultiStore(iteratorCountingMultiStore{
		MultiStore: cleanCtx.MultiStore(),
		iterCalls:  &diagIters,
		getCalls:   &diagGets,
	})
	require.NoError(t, cleanApp.trueopenInvariants.runChecks(diagCountedCtx, invariantDiagnosticChecks))
	require.Greater(t, diagIters.Load(), int64(0), "invariantDiagnosticChecks must hold the moved O(N) Iterator scans")

	app := bootAppMinimal(t)
	ctx := app.NewUncachedContext(false, cmtproto.Header{Height: app.LastBlockHeight() + 1, ChainID: SimAppChainID})
	populateSyntheticRetainedStateForP01(t, app, ctx, 25)
	require.NoError(t, app.trueopenInvariants.runChecks(ctx, invariantBlockChecks))

	// Corrupt task_escrow bank balance by +1 atomic unit -> O(1) EndBlock custody check fails!
	oneCoin := sdk.NewCoins(sdk.NewCoin(hubtypes.DefaultBusinessDenom, sdkmath.OneInt()))
	require.NoError(t, app.BankKeeper.MintCoins(ctx, minttypes.ModuleName, oneCoin))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(ctx, minttypes.ModuleName, shared.TaskEscrowModuleName, oneCoin))
	require.ErrorContains(t, app.trueopenInvariants.runChecks(ctx, invariantBlockChecks), "runtime invariant task/escrow_reserved failed")
}

func BenchmarkEndBlockRuntimeInvariantsScaleO1(b *testing.B) {
	for _, tc := range []struct {
		name string
		rows int
	}{
		{"Rows_10", 10},
		{"Rows_1000", 1000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			app := bootAppMinimalTB(b)
			ctx := app.NewUncachedContext(false, cmtproto.Header{Height: app.LastBlockHeight() + 1, ChainID: SimAppChainID})
			populateSyntheticRetainedStateForP01(b, app, ctx, tc.rows)
			if err := app.trueopenInvariants.runChecks(ctx, invariantBlockChecks); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := app.trueopenInvariants.runChecks(ctx, invariantBlockChecks); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
