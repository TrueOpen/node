package app

import (
	"testing"

	errorsmod "cosmossdk.io/errors"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

	// verifier failed again in block 3 -> cooldown window extends 20 blocks from height 3 (heights 4..23).
	check23 := nodeA.NewContextLegacy(true, cmtproto.Header{Height: 23, ChainID: SimAppChainID}).WithMinGasPrices(price)
	_, err = anteA(check23, signFeeExemptTx(t, nodeA, check23, verifier, nil, gas, failMsg), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee, "cooldown remains active through height 23")

	check24 := nodeA.NewContextLegacy(true, cmtproto.Header{Height: 24, ChainID: SimAppChainID}).WithMinGasPrices(price)
	_, err = anteA(check24, signFeeExemptTx(t, nodeA, check24, verifier, nil, gas, failMsg), false)
	require.NoError(t, err, "zero-fee CheckTx automatically recovers once cooldown expires")
}

func TestV1FeeExemptionFinalizeBlockCooldownPreservationAndRoleFiltering(t *testing.T) {
	verifier := newFeeExemptKey(0x65)
	worker := newFeeExemptKey(0x66)
	stranger := newFeeExemptKey(0x67)
	builder := newFeeExemptKey(0x68)
	genesisBytes, valHash := buildFeeExemptGenesis(t, verifier, worker, stranger, builder)

	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	node := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))
	initChainAndCommit(t, node, genesisBytes, valHash)

	// Enable V1 protocol heartbeats and register builder in the active BuilderSet,
	// then commit block 2 so both NewUncachedContext and checkState observe them.
	setupCtx := node.NewUncachedContext(false, cmtproto.Header{Height: 1, ChainID: SimAppChainID})
	seedFeeExemptBuilder(t, node, setupCtx, builder)
	taskParams, err := node.TaskKeeper.Params.Get(setupCtx)
	require.NoError(t, err)
	taskParams = taskParams.WithV1Recommended(1)
	taskParams.Verification.BuilderHeartbeatIntervalBlocks = 6
	require.NoError(t, taskParams.Validate())
	require.NoError(t, node.TaskKeeper.Params.Set(setupCtx, taskParams))

	_, err = node.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             2,
		Hash:               testFinalizeBlockHash(2),
		NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	_, err = node.Commit()
	require.NoError(t, err)

	const gas = uint64(300_000)
	denom := hubtypes.DefaultBusinessDenom
	price := sdk.NewDecCoins(sdk.NewDecCoinFromDec(denom, sdkmath.LegacyMustNewDecFromStr("0.005")))
	paying := sdk.NewCoins(sdk.NewInt64Coin(denom, 1_500))
	ante := node.AnteHandler()

	// Block 3: builder executes 15 failing zero-fee MsgRecordDispatch txs followed
	// in the same block by a 16th zero-fee MsgBuilderHeartbeat that succeeds (Code == 0).
	ctx3 := node.NewUncachedContext(false, cmtproto.Header{Height: 3, ChainID: SimAppChainID})
	failBuilderMsg := &tasktypes.MsgRecordDispatch{SubmitterAddress: builder.addr.String()}
	block3Txs := make([][]byte, 0, 16)
	for seq := uint64(0); seq < 15; seq++ {
		block3Txs = append(block3Txs, encodeSignedTxWithSeq(t, node, ctx3, builder, seq, nil, gas, failBuilderMsg))
	}
	okHeartbeat3 := &tasktypes.MsgBuilderHeartbeat{BuilderAddress: builder.addr.String(), ClientHeight: 3}
	block3Txs = append(block3Txs, encodeSignedTxWithSeq(t, node, ctx3, builder, 15, nil, gas, okHeartbeat3))

	res3, err := node.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             3,
		Hash:               testFinalizeBlockHash(3),
		NextValidatorsHash: valHash,
		Txs:                block3Txs,
	})
	require.NoError(t, err)
	require.Len(t, res3.TxResults, 16)
	for i := 0; i < 15; i++ {
		require.NotEqual(t, abci.CodeTypeOK, res3.TxResults[i].Code)
	}
	require.Equal(t, abci.CodeTypeOK, res3.TxResults[15].Code, "trailing zero-fee heartbeat must succeed in block 3")
	_, err = node.Commit()
	require.NoError(t, err)

	// Height 4: CheckTx and ReCheckTx must keep builder in cooldown despite the trailing Code == 0 tx.
	check4 := node.NewContextLegacy(true, cmtproto.Header{Height: 4, ChainID: SimAppChainID}).WithMinGasPrices(price)
	okHeartbeat4 := &tasktypes.MsgBuilderHeartbeat{BuilderAddress: builder.addr.String(), ClientHeight: 4}
	_, err = ante(check4, signFeeExemptTx(t, node, check4, builder, nil, gas, okHeartbeat4), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	_, err = ante(check4.WithIsReCheckTx(true), signFeeExemptTx(t, node, check4, builder, nil, gas, okHeartbeat4), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)

	// Advance empty blocks 4 and 5 so block 6 satisfies the minimum half-interval
	// spacing (2*(6-3) >= 6) for the next valid MsgBuilderHeartbeat.
	for emptyH := int64(4); emptyH <= 5; emptyH++ {
		_, err = node.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             emptyH,
			Hash:               testFinalizeBlockHash(emptyH),
			NextValidatorsHash: valHash,
		})
		require.NoError(t, err)
		_, err = node.Commit()
		require.NoError(t, err)
	}

	// Block 6: builder executes a paid Code == 0 MsgBuilderHeartbeat while stranger
	// (unbonded non-exempt signer) executes failing zero-fee V1 protocol txs.
	ctx6 := node.NewUncachedContext(false, cmtproto.Header{Height: 6, ChainID: SimAppChainID})
	okHeartbeat6 := &tasktypes.MsgBuilderHeartbeat{BuilderAddress: builder.addr.String(), ClientHeight: 6}
	strangerFailMsg := &tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: stranger.addr.String()}
	block6Txs := [][]byte{
		encodeSignedTxWithSeq(t, node, ctx6, builder, 16, paying, gas, okHeartbeat6),
		encodeSignedTxWithSeq(t, node, ctx6, stranger, 0, nil, gas, strangerFailMsg),
		encodeSignedTxWithSeq(t, node, ctx6, stranger, 1, nil, gas, strangerFailMsg),
	}
	res6, err := node.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             6,
		Hash:               testFinalizeBlockHash(6),
		NextValidatorsHash: valHash,
		Txs:                block6Txs,
	})
	require.NoError(t, err)
	require.Len(t, res6.TxResults, 3)
	require.Equal(t, abci.CodeTypeOK, res6.TxResults[0].Code, "paid heartbeat must succeed in block 6")
	require.NotEqual(t, abci.CodeTypeOK, res6.TxResults[1].Code)
	require.NotEqual(t, abci.CodeTypeOK, res6.TxResults[2].Code)
	_, err = node.Commit()
	require.NoError(t, err)

	// Non-exempt stranger must not enter the cooldown tracker, and builder must
	// remain in active cooldown through height 23 (3 + 20), recovering at 24.
	node.v1FeeExemption.mu.Lock()
	_, strangerTracked := node.v1FeeExemption.failures.bySigner[stranger.addr.String()]
	trackedCount := len(node.v1FeeExemption.failures.bySigner)
	node.v1FeeExemption.mu.Unlock()
	require.False(t, strangerTracked, "non-exempt signer failures must not be tracked")
	require.Equal(t, 1, trackedCount)

	for _, h := range []int64{7, 15, 23} {
		checkH := node.NewContextLegacy(true, cmtproto.Header{Height: h, ChainID: SimAppChainID}).WithMinGasPrices(price)
		hb := &tasktypes.MsgBuilderHeartbeat{BuilderAddress: builder.addr.String(), ClientHeight: uint64(h)}
		_, err = ante(checkH, signFeeExemptTx(t, node, checkH, builder, nil, gas, hb), false)
		require.ErrorIsf(t, err, sdkerrors.ErrInsufficientFee, "height %d", h)
	}
	check24 := node.NewContextLegacy(true, cmtproto.Header{Height: 24, ChainID: SimAppChainID}).WithMinGasPrices(price)
	_, err = ante(check24, signFeeExemptTx(t, node, check24, builder, nil, gas, &tasktypes.MsgBuilderHeartbeat{BuilderAddress: builder.addr.String(), ClientHeight: 24}), false)
	require.NoError(t, err)
}

func TestCountsAsV1MessageFailure(t *testing.T) {
	inHandler := func(err error) error { return errorsmod.Wrapf(err, "failed to execute message; message index: %d", 0) }
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"handler refuses, status error": {inHandler(status.Error(codes.PermissionDenied, "refused")), true},
		"handler refuses, sdk error":    {inHandler(sdkerrors.ErrUnauthorized.Wrap("refused")), true},
		"handler runs out of gas":       {inHandler(sdkerrors.ErrOutOfGas.Wrap("in handler")), false},
		"wrong account sequence":        {sdkerrors.ErrWrongSequence.Wrap("expected 5, got 6"), false},
		"bad signature":                 {sdkerrors.ErrUnauthorized.Wrap("signature verification failed"), false},
		"transaction out of gas":        {sdkerrors.ErrOutOfGas.Wrap("out of gas in location: ReadFlat"), false},
		"no block gas left":             {errorsmod.Wrap(sdkerrors.ErrOutOfGas, "no block gas left to run tx"), false},
	} {
		for _, trace := range []bool{false, true} {
			res := sdkerrors.ResponseExecTxResultWithEvents(tc.err, 1, 1, nil, trace)
			require.Equalf(t, tc.want, countsAsV1MessageFailure(res), "%s, trace %v", name, trace)
		}
	}
	require.False(t, countsAsV1MessageFailure(&abci.ExecTxResult{Code: abci.CodeTypeOK}))
}

// One dropped transaction makes the ones behind it fail on their account
// sequence, several in one block. That must not cost an honest signer its
// exemption, nor may running out of gas.
func TestV1FeeExemptionHonestAnteFailuresDoNotCoolDown(t *testing.T) {
	verifier, worker := newFeeExemptKey(0x69), newFeeExemptKey(0x6a)
	stranger, builder := newFeeExemptKey(0x6b), newFeeExemptKey(0x6c)
	genesisBytes, valHash := buildFeeExemptGenesis(t, verifier, worker, stranger, builder)
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	node := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))
	initChainAndCommit(t, node, genesisBytes, valHash)

	const gas = uint64(300_000)
	ctx2 := node.NewUncachedContext(false, cmtproto.Header{Height: 2, ChainID: SimAppChainID})
	commit := &tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: verifier.addr.String()}
	material := &tasktypes.MsgSubmitSignedMaterialReceipt{SubmitterAddress: worker.addr.String()}
	res, err := node.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: 2, Hash: testFinalizeBlockHash(2), NextValidatorsHash: valHash,
		Txs: [][]byte{
			// Sequence 0 never arrived.
			encodeSignedTxWithSeq(t, node, ctx2, verifier, 1, nil, gas, commit),
			encodeSignedTxWithSeq(t, node, ctx2, verifier, 2, nil, gas, commit),
			encodeSignedTxWithSeq(t, node, ctx2, verifier, 3, nil, gas, commit),
			encodeSignedTxWithSeq(t, node, ctx2, worker, 0, nil, 1_000, material),
			encodeSignedTxWithSeq(t, node, ctx2, worker, 0, nil, 1_000, material),
		},
	})
	require.NoError(t, err)
	require.Len(t, res.TxResults, 5)
	for i, r := range res.TxResults[:3] {
		require.Equalf(t, sdkerrors.ErrWrongSequence.ABCICode(), r.Code, "transaction %d: %s", i, r.Log)
	}
	for i, r := range res.TxResults[3:] {
		require.Equalf(t, sdkerrors.ErrOutOfGas.ABCICode(), r.Code, "transaction %d: %s", i+3, r.Log)
	}
	_, err = node.Commit()
	require.NoError(t, err)

	node.v1FeeExemption.mu.Lock()
	tracked := len(node.v1FeeExemption.failures.bySigner)
	node.v1FeeExemption.mu.Unlock()
	require.Zero(t, tracked)

	price := sdk.NewDecCoins(sdk.NewDecCoinFromDec(hubtypes.DefaultBusinessDenom, sdkmath.LegacyMustNewDecFromStr("0.005")))
	for _, tc := range []struct {
		key feeExemptKey
		msg sdk.Msg
	}{{verifier, commit}, {worker, material}} {
		check := node.NewContextLegacy(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).WithMinGasPrices(price)
		_, err = node.AnteHandler()(check, signFeeExemptTx(t, node, check, tc.key, nil, gas, tc.msg), false)
		require.NoError(t, err)
	}
}
