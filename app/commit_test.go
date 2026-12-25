package app

import (
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/log"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
)

// overrideOptions answers one key itself.
type overrideOptions struct {
	servertypes.AppOptions
	key   string
	value any
}

func (o overrideOptions) Get(key string) any {
	if key == o.key {
		return o.value
	}
	return o.AppOptions.Get(key)
}

func queryHeightApp(tb testing.TB, db dbm.DB, reuse, load bool) *App {
	tb.Helper()
	return New(log.NewNopLogger(), db, nil, load, overrideOptions{smokeAppOptions(), flagQuerySnapshotReuse, reuse}, baseapp.SetChainID(SimAppChainID))
}

// runBlock runs and commits height h and returns its AppHash.
func runBlock(tb testing.TB, app *App, h int64) []byte {
	tb.Helper()
	res, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: h, Hash: testFinalizeBlockHash(h),
		Time: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Add(time.Duration(h) * time.Second)})
	require.NoError(tb, err)
	_, err = app.Commit()
	require.NoError(tb, err)
	return res.AppHash
}

func initQueryHeightApp(tb testing.TB, app *App, state []byte) {
	tb.Helper()
	_, err := app.InitChain(&abci.RequestInitChain{Time: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), ChainId: SimAppChainID,
		ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state})
	require.NoError(tb, err)
}

// The same blocks give the same AppHash and the same query heights with the query
// store on and off, through a restart and a load at an earlier height.
func TestQueryHeightMatchesTheParentsPath(t *testing.T) {
	state := queryHeightGenesis(t)
	dbs := map[bool]dbm.DB{true: dbm.NewMemDB(), false: dbm.NewMemDB()}
	apps := map[bool]*App{}
	for reuse, db := range dbs {
		apps[reuse] = queryHeightApp(t, db, reuse, true)
		initQueryHeightApp(t, apps[reuse], state)
	}
	require.Nil(t, apps[false].queryStore)
	require.NotNil(t, apps[true].queryStore)

	same := func(h int64) {
		t.Helper()
		for reuse, app := range apps {
			for _, height := range []int64{0, h, h - 1, h + 1, -1} {
				for _, check := range []bool{true, false} {
					ctx, err := app.CreateQueryContextWithCheckHeader(height, false, check)
					other, otherErr := apps[!reuse].CreateQueryContextWithCheckHeader(height, false, check)
					require.Equal(t, fmt.Sprint(otherErr), fmt.Sprint(err), "height %d of %d", height, h)
					if err == nil {
						require.Equal(t, other.BlockHeight(), ctx.BlockHeight())
						require.Equal(t, other.HeaderInfo(), ctx.HeaderInfo())
					}
				}
			}
			ctx, err := app.CreateQueryContext(0, false)
			require.NoError(t, err)
			require.Equal(t, h, ctx.BlockHeight())
			require.Equal(t, h, app.LastBlockHeight())
		}
	}
	for h := int64(1); h <= 6; h++ {
		require.Equal(t, runBlock(t, apps[false], h), runBlock(t, apps[true], h), "AppHash at %d", h)
		same(h)
	}
	// Restart.
	for reuse, db := range dbs {
		apps[reuse] = queryHeightApp(t, db, reuse, true)
		require.Equal(t, int64(6), apps[reuse].LastBlockHeight())
	}
	require.Equal(t, int64(6), apps[true].queryStore.LatestVersion())
	require.Equal(t, runBlock(t, apps[false], 7), runBlock(t, apps[true], 7))
	same(7)
	// Load at an earlier height, as export and rollback do.
	for reuse, db := range dbs {
		apps[reuse] = queryHeightApp(t, db, reuse, false)
		require.NoError(t, apps[reuse].LoadHeight(5))
		require.Equal(t, int64(5), apps[reuse].LastBlockHeight())
	}
	require.Equal(t, int64(5), apps[true].queryStore.LatestVersion())
}

func queryHeightGenesis(tb testing.TB) []byte {
	tb.Helper()
	db := dbm.NewMemDB()
	app := queryHeightApp(tb, db, true, true)
	defer func() { _ = app.Close() }()
	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(tb, err)
	key := secp256k1.GenPrivKey()
	account := authtypes.NewBaseAccount(key.PubKey().Address().Bytes(), key.PubKey(), 0, 0)
	genesis, err := simtestutil.GenesisStateWithValSet(app.AppCodec(), app.DefaultGenesis(), valSet, []authtypes.GenesisAccount{account},
		banktypes.Balance{Address: account.GetAddress().String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 100_000_000_000_000))})
	require.NoError(tb, err)
	state, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(tb, err)
	return state
}

// BenchmarkQueryContext is what every gRPC query costs before its handler runs.
func BenchmarkQueryContext(b *testing.B) {
	state := queryHeightGenesis(b)
	for _, name := range []string{"remembered", "parent"} {
		app := queryHeightApp(b, dbm.NewMemDB(), true, true)
		initQueryHeightApp(b, app, state)
		for h := int64(1); h <= 3; h++ {
			runBlock(b, app, h)
		}
		if name == "parent" {
			app.queryStore.CommitStarted() // as before: the parent answers every call
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx, err := app.CreateQueryContext(0, false)
				if err != nil {
					b.Fatal(err)
				}
				_ = ctx.KVStore(app.GetKey(stakingtypes.StoreKey)).Get([]byte{0x01})
			}
		})
	}
}
