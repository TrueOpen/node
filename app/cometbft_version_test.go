package app

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"time"

	"cosmossdk.io/log"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

const (
	cometBFTModulePath = "github.com/cometbft/cometbft"
	minCometBFTVersion = "v0.38.27"
)

func TestCometBFTDependencyVersionAndABCICommit(t *testing.T) {
	goModPath := filepath.Join("..", "go.mod")
	rawGoMod, err := os.ReadFile(goModPath)
	require.NoError(t, err)
	parsedMod, err := modfile.Parse(goModPath, rawGoMod, nil)
	require.NoError(t, err)

	var goModVersion string
	for _, req := range parsedMod.Require {
		if req.Mod.Path == cometBFTModulePath {
			goModVersion = req.Mod.Version
			break
		}
	}
	require.NotEmpty(t, goModVersion, "%s must be an explicit requirement in go.mod", cometBFTModulePath)
	require.GreaterOrEqualf(
		t,
		semver.Compare(goModVersion, minCometBFTVersion),
		0,
		"go.mod %s version %s must be >= %s",
		cometBFTModulePath,
		goModVersion,
		minCometBFTVersion,
	)
	for _, rep := range parsedMod.Replace {
		require.NotEqual(t, cometBFTModulePath, rep.Old.Path, "%s must not be overridden by a replace directive", cometBFTModulePath)
	}

	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range bi.Deps {
			if dep.Path == cometBFTModulePath && dep.Version != "" && dep.Version != "(devel)" {
				require.GreaterOrEqualf(
					t,
					semver.Compare(dep.Version, minCometBFTVersion),
					0,
					"compiled %s dependency %s must be >= %s",
					cometBFTModulePath,
					dep.Version,
					minCometBFTVersion,
				)
			}
		}
	}

	// Verify ABCI InitChain -> multi-block FinalizeBlock -> Commit progression under the upgraded CometBFT dependency.
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	application := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))

	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(t, err)
	delegPriv := secp256k1.GenPrivKey()
	delegAcc := authtypes.NewBaseAccount(delegPriv.PubKey().Address().Bytes(), delegPriv.PubKey(), 0, 0)
	balances := []banktypes.Balance{{
		Address: delegAcc.GetAddress().String(),
		Coins:   sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 100_000_000_000_000)),
	}}
	genesis, err := simtestutil.GenesisStateWithValSet(application.AppCodec(), application.DefaultGenesis(), valSet, []authtypes.GenesisAccount{delegAcc}, balances...)
	require.NoError(t, err)
	stateBytes, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(t, err)

	baseTime := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	_, err = application.InitChain(&abci.RequestInitChain{
		Time:            baseTime,
		ChainId:         SimAppChainID,
		Validators:      []abci.ValidatorUpdate{},
		ConsensusParams: simtestutil.DefaultConsensusParams,
		AppStateBytes:   stateBytes,
	})
	require.NoError(t, err)

	var prevAppHash []byte
	for h := int64(1); h <= 3; h++ {
		res, err := application.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             h,
			Time:               baseTime.Add(time.Duration(h) * 2 * time.Second),
			Hash:               testFinalizeBlockHash(h),
			NextValidatorsHash: valSet.Hash(),
		})
		require.NoError(t, err)
		require.NotEmpty(t, res.AppHash)
		_, err = application.Commit()
		require.NoError(t, err)
		require.Equal(t, h, application.LastBlockHeight())
		prevAppHash = res.AppHash
	}
	require.Equal(t, prevAppHash, application.LastCommitID().Hash)
}
