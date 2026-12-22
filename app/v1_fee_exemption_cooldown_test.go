package app

import (
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func buildFeeExemptGenesis(t *testing.T, verifier, worker, stranger, builder feeExemptKey) ([]byte, []byte) {
	t.Helper()
	probeDB := dbm.NewMemDB()
	defer func() { _ = probeDB.Close() }()
	probe := New(log.NewNopLogger(), probeDB, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))

	valSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(t, err)
	params := hubtypes.DefaultHubParams()
	denom := params.Phase0.BusinessDenom
	minBond, err := hubtypes.AmountToUint64(params.Service.ServiceBondMinInitial, false)
	require.NoError(t, err)
	delegPriv := secp256k1.GenPrivKey()
	accounts := []authtypes.GenesisAccount{
		authtypes.NewBaseAccount(delegPriv.PubKey().Address().Bytes(), delegPriv.PubKey(), 0, 0),
	}
	balances := []banktypes.Balance{
		{Address: accounts[0].GetAddress().String(), Coins: sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000)))},
		{Address: authtypes.NewModuleAddress(hubtypes.ServiceBondModuleName).String(), Coins: sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(4*minBond)))},
	}
	for i, key := range []feeExemptKey{verifier, worker, stranger, builder} {
		accounts = append(accounts, authtypes.NewBaseAccount(key.addr, key.priv.PubKey(), uint64(i+1), 0))
		balances = append(balances, banktypes.Balance{Address: key.addr.String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(denom, 100_000_000))})
	}
	genesis, err := simtestutil.GenesisStateWithValSet(probe.AppCodec(), probe.DefaultGenesis(), valSet, accounts, balances...)
	require.NoError(t, err)

	var hub hubtypes.GenesisState
	probe.AppCodec().MustUnmarshalJSON(genesis[hubtypes.ModuleName], &hub)
	hub.Params = hub.Params.WithV1FeeBypassRecommended()
	for idx, key := range []feeExemptKey{verifier, worker} {
		addr := key.addr.String()
		roleLock := hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_UNSPECIFIED
		if idx == 0 {
			roleLock = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER
		}
		hub.CortexNodes = append(hub.CortexNodes, hubtypes.CortexNodeState{
			SchemaVersion:             1,
			OperatorAddress:           addr,
			CurrentServiceAddress:     addr,
			CurrentServicePubkey:      key.priv.PubKey().Bytes(),
			ServiceAuthorizationNonce: 1,
			ServiceKeyStatus:          hubtypes.ServiceKeyStatusActive,
			RegisteredHeight:          1,
			UpdatedHeight:             1,
		})
		hub.ServiceBonds = append(hub.ServiceBonds, hubtypes.ServiceBondState{
			OperatorAddress:     addr,
			ActiveBond:          2 * minBond,
			EffectiveActiveBond: 2 * minBond,
			BondVersion:         1,
			Status:              hubtypes.ServiceBondStatusActive,
			RoleLock:            roleLock,
			LastStakeHeight:     1,
		})
	}
	genesis[hubtypes.ModuleName] = probe.AppCodec().MustMarshalJSON(&hub)
	raw, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(t, err)
	return raw, valSet.Hash()
}

func encodeSignedTxWithSeq(
	t *testing.T,
	application *App,
	ctx sdk.Context,
	key feeExemptKey,
	seq uint64,
	fee sdk.Coins,
	gas uint64,
	msgs ...sdk.Msg,
) []byte {
	t.Helper()
	account := application.AuthKeeper.GetAccount(ctx, key.addr)
	require.NotNil(t, account)
	builder := application.TxConfig().NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msgs...))
	builder.SetFeeAmount(fee)
	builder.SetGasLimit(gas)
	pub := key.priv.PubKey()
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{
		PubKey:   pub,
		Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
		Sequence: seq,
	}))
	signBytes, err := authsigning.GetSignBytesAdapter(
		ctx,
		application.TxConfig().SignModeHandler(),
		signing.SignMode_SIGN_MODE_DIRECT,
		authsigning.SignerData{
			Address:       key.addr.String(),
			ChainID:       SimAppChainID,
			AccountNumber: account.GetAccountNumber(),
			Sequence:      seq,
			PubKey:        pub,
		},
		builder.GetTx(),
	)
	require.NoError(t, err)
	sig, err := key.priv.Sign(signBytes)
	require.NoError(t, err)
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{
		PubKey:   pub,
		Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT, Signature: sig[:64]},
		Sequence: seq,
	}))
	bz, err := application.TxConfig().TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return bz
}

func TestV1FeeExemptionCheckTxFailureCooldownAndConsensusEquivalence(t *testing.T) {
	verifier := newFeeExemptKey(0x61)
	worker := newFeeExemptKey(0x62)
	stranger := newFeeExemptKey(0x63)
	builder := newFeeExemptKey(0x64)
	genesisBytes, valHash := buildFeeExemptGenesis(t, verifier, worker, stranger, builder)

	dbA := dbm.NewMemDB()
	t.Cleanup(func() { _ = dbA.Close() })
	nodeA := New(log.NewNopLogger(), dbA, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))
	initChainAndCommit(t, nodeA, genesisBytes, valHash)

	dbB := dbm.NewMemDB()
	t.Cleanup(func() { _ = dbB.Close() })
	nodeB := New(log.NewNopLogger(), dbB, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))
	initChainAndCommit(t, nodeB, genesisBytes, valHash)

	const gas = uint64(300_000)
	denom := hubtypes.DefaultBusinessDenom
	price := sdk.NewDecCoins(sdk.NewDecCoinFromDec(denom, sdkmath.LegacyMustNewDecFromStr("0.005")))
	paying := sdk.NewCoins(sdk.NewInt64Coin(denom, 1_500))

	ctxA := nodeA.NewUncachedContext(false, cmtproto.Header{Height: 2, ChainID: SimAppChainID})
	failMsg := &tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: verifier.addr.String()}
	rawFail0 := encodeSignedTxWithSeq(t, nodeA, ctxA, verifier, 0, nil, gas, failMsg)
	rawFail1 := encodeSignedTxWithSeq(t, nodeA, ctxA, verifier, 1, nil, gas, failMsg)

	// Finalize block 2 on both nodes with two failing zero-fee exempt transactions from verifier.
	block2 := &abci.RequestFinalizeBlock{
		Height:             2,
		Hash:               testFinalizeBlockHash(2),
		NextValidatorsHash: valHash,
		Txs:                [][]byte{rawFail0, rawFail1},
	}
	res2A, err := nodeA.FinalizeBlock(block2)
	require.NoError(t, err)
	require.Len(t, res2A.TxResults, 2)
	require.NotEqual(t, abci.CodeTypeOK, res2A.TxResults[0].Code)
	require.NotEqual(t, abci.CodeTypeOK, res2A.TxResults[1].Code)
	_, err = nodeA.Commit()
	require.NoError(t, err)

	res2B, err := nodeB.FinalizeBlock(block2)
	require.NoError(t, err)
	_, err = nodeB.Commit()
	require.NoError(t, err)
	require.Equal(t, res2A.AppHash, res2B.AppHash)

	// On nodeA, verifier reached the failure threshold in block 2:
	// - CheckTx and ReCheckTx must reject verifier's zero-fee exempt tx during cooldown;
	// - verifier's paid tx must still pass CheckTx;
	// - honest worker's zero-fee tx must remain unaffected.
	check3 := nodeA.NewContextLegacy(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).WithMinGasPrices(price)
	anteA := nodeA.AnteHandler()

	_, err = anteA(check3, signFeeExemptTx(t, nodeA, check3, verifier, nil, gas, failMsg), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee, "CheckTx must deny zero-fee bypass while signer is in failure cooldown")

	recheck3 := check3.WithIsReCheckTx(true)
	_, err = anteA(recheck3, signFeeExemptTx(t, nodeA, recheck3, verifier, nil, gas, failMsg), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee, "ReCheckTx must also deny zero-fee bypass while signer is in failure cooldown")

	check3Paid := nodeA.NewContextLegacy(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).WithMinGasPrices(price)
	_, err = anteA(check3Paid, signFeeExemptTx(t, nodeA, check3Paid, verifier, paying, gas, failMsg), false)
	require.NoError(t, err, "paying transactions must continue to pass CheckTx during cooldown")

	check3Worker := nodeA.NewContextLegacy(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).WithMinGasPrices(price)
	workerMsg := &tasktypes.MsgSubmitSignedMaterialReceipt{SubmitterAddress: worker.addr.String()}
	_, err = anteA(check3Worker, signFeeExemptTx(t, nodeA, check3Worker, worker, nil, gas, workerMsg), false)
	require.NoError(t, err, "other honest signers must remain unaffected by verifier's cooldown")

	// Reopen nodeB from dbB so nodeB has an empty in-memory cooldown table while nodeA
	// has verifier in local cooldown. FinalizeBlock at height 3 MUST produce identical
	// TxResults, GasUsed, and AppHash on both nodes (100% consensus-safe).
	nodeBFresh := New(log.NewNopLogger(), dbB, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))
	ctx3 := nodeA.NewUncachedContext(false, cmtproto.Header{Height: 3, ChainID: SimAppChainID})
	rawBlock3VerifierZero := encodeSignedTxWithSeq(t, nodeA, ctx3, verifier, 2, nil, gas, failMsg)
	rawBlock3WorkerZero := encodeSignedTxWithSeq(t, nodeA, ctx3, worker, 0, nil, gas, workerMsg)

	block3 := &abci.RequestFinalizeBlock{
		Height:             3,
		Hash:               testFinalizeBlockHash(3),
		NextValidatorsHash: valHash,
		Txs:                [][]byte{rawBlock3VerifierZero, rawBlock3WorkerZero},
	}
	res3A, err := nodeA.FinalizeBlock(block3)
	require.NoError(t, err)
	_, err = nodeA.Commit()
	require.NoError(t, err)

	res3B, err := nodeBFresh.FinalizeBlock(block3)
	require.NoError(t, err)
	_, err = nodeBFresh.Commit()
	require.NoError(t, err)

	require.Equal(t, res3A.AppHash, res3B.AppHash, "divergent local CheckTx cooldown tables must never alter AppHash")
	require.Equal(t, nodeA.LastCommitID().Hash, nodeBFresh.LastCommitID().Hash)
	require.Len(t, res3A.TxResults, len(res3B.TxResults))
	for i := range res3A.TxResults {
		require.Equal(t, res3A.TxResults[i].Code, res3B.TxResults[i].Code)
		require.Equal(t, res3A.TxResults[i].GasWanted, res3B.TxResults[i].GasWanted)
		require.Equal(t, res3A.TxResults[i].GasUsed, res3B.TxResults[i].GasUsed)
	}

	// verifier failed again in block 3 -> cooldown window extends 100 blocks from height 3 (heights 4..103).
	check103 := nodeA.NewContextLegacy(true, cmtproto.Header{Height: 103, ChainID: SimAppChainID}).WithMinGasPrices(price)
	_, err = anteA(check103, signFeeExemptTx(t, nodeA, check103, verifier, nil, gas, failMsg), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee, "cooldown remains active through height 103")

	check104 := nodeA.NewContextLegacy(true, cmtproto.Header{Height: 104, ChainID: SimAppChainID}).WithMinGasPrices(price)
	_, err = anteA(check104, signFeeExemptTx(t, nodeA, check104, verifier, nil, gas, failMsg), false)
	require.NoError(t, err, "zero-fee CheckTx automatically recovers once cooldown expires")
}
