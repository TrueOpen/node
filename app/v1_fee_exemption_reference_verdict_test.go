package app

import (
	"bytes"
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
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func bootDualAddressReferenceApp(
	t *testing.T,
	refOp, refSvc feeExemptKey,
	refUnlockedOp, refUnlockedSvc feeExemptKey,
	worker, stranger feeExemptKey,
) (*App, []byte) {
	t.Helper()
	db := dbm.NewMemDB()
	t.Cleanup(func() { _ = db.Close() })
	application := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(), baseapp.SetChainID(SimAppChainID))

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
		{Address: authtypes.NewModuleAddress(hubtypes.ServiceBondModuleName).String(), Coins: sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(6*minBond)))},
	}

	// Dual-address reference operator & service accounts intentionally hold 0 liquid uusdc,
	// relying exclusively on zero-fee V1 protocol admission.
	for i, key := range []feeExemptKey{refOp, refSvc, refUnlockedOp, refUnlockedSvc, worker, stranger} {
		accounts = append(accounts, authtypes.NewBaseAccount(key.addr, key.priv.PubKey(), uint64(i+1), 0))
	}
	// Fund worker and stranger only for paid-tx comparison.
	balances = append(balances,
		banktypes.Balance{Address: worker.addr.String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(denom, 50_000_000))},
		banktypes.Balance{Address: stranger.addr.String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(denom, 50_000_000))},
	)

	genesis, err := simtestutil.GenesisStateWithValSet(application.AppCodec(), application.DefaultGenesis(), valSet, accounts, balances...)
	require.NoError(t, err)

	var hub hubtypes.GenesisState
	application.AppCodec().MustUnmarshalJSON(genesis[hubtypes.ModuleName], &hub)
	hub.Params = hub.Params.WithV1FeeBypassRecommended()

	// 1. refOp != refSvc with VERIFIER role lock.
	hub.CortexNodes = append(hub.CortexNodes, hubtypes.CortexNodeState{
		SchemaVersion:             1,
		OperatorAddress:           refOp.addr.String(),
		CurrentServiceAddress:     refSvc.addr.String(),
		CurrentServicePubkey:      refSvc.priv.PubKey().Bytes(),
		ServiceAuthorizationNonce: 1,
		ServiceKeyStatus:          hubtypes.ServiceKeyStatusActive,
		RegisteredHeight:          1,
		UpdatedHeight:             1,
	})
	hub.ServiceBonds = append(hub.ServiceBonds, hubtypes.ServiceBondState{
		OperatorAddress:     refOp.addr.String(),
		ActiveBond:          2 * minBond,
		EffectiveActiveBond: 2 * minBond,
		BondVersion:         1,
		Status:              hubtypes.ServiceBondStatusActive,
		RoleLock:            hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER,
		LastStakeHeight:     1,
	})

	// 2. refUnlockedOp != refUnlockedSvc with UNSPECIFIED role lock (permitted for reference verifiers).
	hub.CortexNodes = append(hub.CortexNodes, hubtypes.CortexNodeState{
		SchemaVersion:             1,
		OperatorAddress:           refUnlockedOp.addr.String(),
		CurrentServiceAddress:     refUnlockedSvc.addr.String(),
		CurrentServicePubkey:      refUnlockedSvc.priv.PubKey().Bytes(),
		ServiceAuthorizationNonce: 1,
		ServiceKeyStatus:          hubtypes.ServiceKeyStatusActive,
		RegisteredHeight:          1,
		UpdatedHeight:             1,
	})
	hub.ServiceBonds = append(hub.ServiceBonds, hubtypes.ServiceBondState{
		OperatorAddress:     refUnlockedOp.addr.String(),
		ActiveBond:          2 * minBond,
		EffectiveActiveBond: 2 * minBond,
		BondVersion:         1,
		Status:              hubtypes.ServiceBondStatusActive,
		RoleLock:            hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_UNSPECIFIED,
		LastStakeHeight:     1,
	})

	// 3. worker with WORKER role lock.
	hub.CortexNodes = append(hub.CortexNodes, hubtypes.CortexNodeState{
		SchemaVersion:             1,
		OperatorAddress:           worker.addr.String(),
		CurrentServiceAddress:     worker.addr.String(),
		CurrentServicePubkey:      worker.priv.PubKey().Bytes(),
		ServiceAuthorizationNonce: 1,
		ServiceKeyStatus:          hubtypes.ServiceKeyStatusActive,
		RegisteredHeight:          1,
		UpdatedHeight:             1,
	})
	hub.ServiceBonds = append(hub.ServiceBonds, hubtypes.ServiceBondState{
		OperatorAddress:     worker.addr.String(),
		ActiveBond:          2 * minBond,
		EffectiveActiveBond: 2 * minBond,
		BondVersion:         1,
		Status:              hubtypes.ServiceBondStatusActive,
		RoleLock:            hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER,
		LastStakeHeight:     1,
	})

	genesis[hubtypes.ModuleName] = application.AppCodec().MustMarshalJSON(&hub)

	raw, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(t, err)
	initChainAndCommit(t, application, raw, valSet.Hash())
	return application, valSet.Hash()
}

func TestReferenceVerdictDualAddressFeeExemptionAndFinalizeBlockResolution(t *testing.T) {
	refOp, refSvc := newFeeExemptKey(0x71), newFeeExemptKey(0x72)
	refUnlockedOp, refUnlockedSvc := newFeeExemptKey(0x73), newFeeExemptKey(0x74)
	worker, stranger := newFeeExemptKey(0x75), newFeeExemptKey(0x76)
	require.NotEqual(t, refOp.addr.String(), refSvc.addr.String())
	require.NotEqual(t, refUnlockedOp.addr.String(), refUnlockedSvc.addr.String())

	application, valHash := bootDualAddressReferenceApp(t, refOp, refSvc, refUnlockedOp, refUnlockedSvc, worker, stranger)

	modelID := bytes.Repeat([]byte{0xa1}, 32)
	const envClassID = "gpu.h100-sxm.vllm-031"

	// Register refOp and refUnlockedOp in V1C3.Reference and commit block 2 so checkState sees them.
	setupCtx := application.NewUncachedContext(false, cmtproto.Header{Height: 2, ChainID: SimAppChainID})
	require.NoError(t, application.TaskKeeper.V1C3.Reference.Set(setupCtx, refOp.addr.Bytes(), tasktypes.ReferenceVerifierState{
		OperatorAddress: refOp.addr.String(),
		Active:          true,
		ModelIds:        [][]byte{modelID},
		EnvClassIds:     []string{envClassID},
	}))
	require.NoError(t, application.TaskKeeper.V1C3.Reference.Set(setupCtx, refUnlockedOp.addr.Bytes(), tasktypes.ReferenceVerifierState{
		OperatorAddress: refUnlockedOp.addr.String(),
		Active:          true,
		ModelIds:        [][]byte{modelID},
		EnvClassIds:     []string{envClassID},
	}))

	// Stage a reference-stage panel on TaskKeeper so FinalizeBlock exercises end-to-end Hub -> Task signer resolution.
	taskID := bytes.Repeat([]byte{0xb2}, 32)
	taskKey := tasktypes.NewTaskKey(taskID)
	require.NoError(t, application.TaskKeeper.V1C3.Panel.Set(setupCtx, taskKey, tasktypes.V1PanelAssignmentState{
		TaskId:                     taskID,
		ModelId:                    modelID,
		RequiredEnvClassId:         envClassID,
		Worker:                     worker.addr.String(),
		Stage:                      tasktypes.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE,
		SampledHeight:              1,
		MaterialLockedHeight:       1,
		ReferenceArbDeadlineHeight: 500,
	}))
	_, err := application.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             2,
		Hash:               testFinalizeBlockHash(2),
		NextValidatorsHash: valHash,
	})
	require.NoError(t, err)
	_, err = application.Commit()
	require.NoError(t, err)

	denom := hubtypes.DefaultBusinessDenom
	price := sdk.NewDecCoins(sdk.NewDecCoinFromDec(denom, sdkmath.LegacyMustNewDecFromStr("0.005")))
	check := application.NewContextLegacy(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).WithMinGasPrices(price)
	ante := application.AnteHandler()
	const gas = uint64(300_000)

	verdictMsg := func(signer feeExemptKey) sdk.Msg {
		return &tasktypes.MsgSubmitReferenceVerdict{
			TaskId:              taskID,
			ReferenceOperator:   signer.addr.String(),
			MetricSummary:       tasktypes.MetricSummaryV1{FiniteCount: 16},
			BillingCheckVerdict: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB,
		}
	}

	// 1. CheckTx 0-fee admission succeeds for BOTH OperatorAddress AND CurrentServiceAddress
	// across both VERIFIER-locked and UNSPECIFIED-role reference verifiers (all with 0 uusdc balance).
	for _, authorized := range []feeExemptKey{refOp, refSvc, refUnlockedOp, refUnlockedSvc} {
		require.True(t, application.BankKeeper.GetBalance(check, authorized.addr, denom).IsZero())
		_, err = ante(check, signFeeExemptTx(t, application, check, authorized, nil, gas, verdictMsg(authorized)), false)
		require.NoErrorf(t, err, "expected 0-fee CheckTx admission for reference signer %s", authorized.addr.String())
	}

	// 2. Cold OperatorAddress must NOT receive zero-fee admission for hot panel seat commits.
	_, err = ante(check, signFeeExemptTx(t, application, check, refOp, nil, gas,
		&tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: refOp.addr.String()}), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)

	// 3. Worker and unbonded stranger are denied zero-fee admission for MsgSubmitReferenceVerdict.
	for _, unauthorized := range []feeExemptKey{worker, stranger} {
		_, err = ante(check, signFeeExemptTx(t, application, check, unauthorized, nil, gas, verdictMsg(unauthorized)), false)
		require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	}

	// 4. AnteHandler gas consumption for MsgSubmitReferenceVerdict is mode-independent.
	gasUsed := func(c sdk.Context, tx sdk.Tx, sim bool) uint64 {
		metered := c.WithGasMeter(storetypes.NewGasMeter(10_000_000))
		outCtx, anteErr := ante(metered, tx, sim)
		require.NoError(t, anteErr)
		return outCtx.GasMeter().GasConsumed()
	}
	baseCheck, _ := application.NewUncachedContext(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).CacheContext()
	checkFresh := baseCheck.WithMinGasPrices(price)
	txSample := signFeeExemptTx(t, application, checkFresh, refOp, nil, gas, verdictMsg(refOp))
	gCheck := gasUsed(checkFresh, txSample, false)

	baseDeliver, _ := application.NewUncachedContext(false, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).CacheContext()
	deliverFresh := baseDeliver.WithMinGasPrices(price)
	gDeliver := gasUsed(deliverFresh, txSample, false)
	require.Equal(t, gCheck, gDeliver, "CheckTx and FinalizeBlock ante gas must match")

	baseSimCheck, _ := application.NewUncachedContext(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).CacheContext()
	baseSimDeliver, _ := application.NewUncachedContext(false, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).CacheContext()
	baseSim, _ := application.NewUncachedContext(true, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).CacheContext()
	decGas := func(c sdk.Context, sim bool) uint64 {
		metered := c.WithMinGasPrices(price).WithGasMeter(storetypes.NewGasMeter(10_000_000))
		outCtx, decErr := application.v1FeeExemption.AnteHandle(metered, txSample, sim, func(nextCtx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
			return nextCtx, nil
		})
		require.NoError(t, decErr)
		return outCtx.GasMeter().GasConsumed()
	}
	decCheckGas := decGas(baseSimCheck, false)
	require.NotZero(t, decCheckGas)
	require.Equal(t, decCheckGas, decGas(baseSimDeliver, false), "decorator CheckTx and FinalizeBlock gas must match")
	require.Equal(t, decCheckGas, decGas(baseSim, true), "decorator CheckTx and simulate gas must match")

	// 5. FinalizeBlock end-to-end execution resolves both OperatorAddress and CurrentServiceAddress
	// through the real HubKeeper -> TaskKeeper reference operator lookup (passing reference authorization
	// and reaching the post-auth judge config check), whereas stranger fails with PermissionDenied.
	blockCtx, _ := application.NewUncachedContext(false, cmtproto.Header{Height: 3, ChainID: SimAppChainID}).CacheContext()
	rawOp := encodeDualAddrTx(t, application, blockCtx, refOp, 0, nil, gas, verdictMsg(refOp))
	rawSvc := encodeDualAddrTx(t, application, blockCtx, refSvc, 0, nil, gas, verdictMsg(refSvc))
	rawUnlockedSvc := encodeDualAddrTx(t, application, blockCtx, refUnlockedSvc, 0, nil, gas, verdictMsg(refUnlockedSvc))
	rawStranger := encodeDualAddrTx(t, application, blockCtx, stranger, 0, nil, gas, verdictMsg(stranger))

	res3, err := application.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             3,
		Hash:               testFinalizeBlockHash(3),
		NextValidatorsHash: valHash,
		Txs:                [][]byte{rawOp, rawSvc, rawUnlockedSvc, rawStranger},
	})
	require.NoError(t, err)
	require.Len(t, res3.TxResults, 4)
	for idx, label := range []string{"refOp", "refSvc", "refUnlockedSvc"} {
		require.NotContainsf(t, res3.TxResults[idx].Log, "not an active reference Verifier", "%s must pass reference operator authorization", label)
		require.Containsf(t, res3.TxResults[idx].Log, "V1 panel without a frozen judge configuration", "%s must reach post-authorization judge config lookup", label)
	}
	require.Contains(t, res3.TxResults[3].Log, "not an active reference Verifier")
}

func encodeDualAddrTx(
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
	acc := application.AuthKeeper.GetAccount(ctx, key.addr)
	require.NotNil(t, acc)
	require.NoError(t, acc.SetSequence(seq))
	application.AuthKeeper.SetAccount(ctx, acc)
	tx := signFeeExemptTx(t, application, ctx, key, fee, gas, msgs...)
	bz, err := application.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	return bz
}
