package app

import (
	"bytes"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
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
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	"github.com/stretchr/testify/require"

	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

type feeExemptKey struct {
	priv *ethsecp256k1.PrivKey
	addr sdk.AccAddress
}

func newFeeExemptKey(seed byte) feeExemptKey {
	priv := &ethsecp256k1.PrivKey{Key: bytes.Repeat([]byte{seed}, 32)}
	return feeExemptKey{priv: priv, addr: sdk.AccAddress(priv.PubKey().Address())}
}

// feeExemptApp boots an app whose genesis has the Recommended fee-bypass list,
// a Verifier and a Worker Cortex operator with live bonds (each its own
// service address), and accounts for them and for an unbonded stranger.
func feeExemptApp(t *testing.T, verifier, worker, stranger, builder feeExemptKey) *App {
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
	accounts := []authtypes.GenesisAccount{authtypes.NewBaseAccount(delegPriv.PubKey().Address().Bytes(), delegPriv.PubKey(), 0, 0)}
	balances := []banktypes.Balance{
		{Address: accounts[0].GetAddress().String(), Coins: sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000)))},
		{Address: authtypes.NewModuleAddress(hubtypes.ServiceBondModuleName).String(), Coins: sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(4*minBond)))},
	}
	for i, key := range []feeExemptKey{verifier, worker, stranger, builder} {
		accounts = append(accounts, authtypes.NewBaseAccount(key.addr, key.priv.PubKey(), uint64(i+1), 0))
		balances = append(balances, banktypes.Balance{Address: key.addr.String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(denom, 100_000_000))})
	}
	genesis, err := simtestutil.GenesisStateWithValSet(application.AppCodec(), application.DefaultGenesis(), valSet, accounts, balances...)
	require.NoError(t, err)
	var hub hubtypes.GenesisState
	application.AppCodec().MustUnmarshalJSON(genesis[hubtypes.ModuleName], &hub)
	hub.Params = hub.Params.WithV1FeeBypassRecommended()
	for _, key := range []feeExemptKey{verifier, worker} {
		address := key.addr.String()
		hub.CortexNodes = append(hub.CortexNodes, hubtypes.CortexNodeState{
			SchemaVersion: 1, OperatorAddress: address,
			CurrentServiceAddress: address, CurrentServicePubkey: key.priv.PubKey().Bytes(),
			ServiceAuthorizationNonce: 1, ServiceKeyStatus: hubtypes.ServiceKeyStatusActive,
			RegisteredHeight: 1, UpdatedHeight: 1,
		})
		hub.ServiceBonds = append(hub.ServiceBonds, hubtypes.ServiceBondState{
			OperatorAddress: address, ActiveBond: 2 * minBond, EffectiveActiveBond: 2 * minBond,
			BondVersion: 1, Status: hubtypes.ServiceBondStatusActive, LastStakeHeight: 1,
		})
	}
	genesis[hubtypes.ModuleName] = application.AppCodec().MustMarshalJSON(&hub)
	raw, err := cmtjson.MarshalIndent(genesis, "", " ")
	require.NoError(t, err)
	initChainAndCommit(t, application, raw, valSet.Hash())
	return application
}

// seedFeeExemptBuilder makes key the service address of the only Builder of
// the BuilderSet in force (seedSessionBuilder with a known key).
func seedFeeExemptBuilder(t *testing.T, application *App, ctx sdk.Context, key feeExemptKey) {
	t.Helper()
	operatorRaw := bytes.Repeat([]byte{0x72}, 20)
	operator := sdk.AccAddress(operatorRaw).String()
	require.NoError(t, application.HubKeeper.StoreBuilder(ctx, operator, hubtypes.BuilderState{SchemaVersion: 1, BuilderAddress: operator, CurrentServiceAddress: key.addr.String(), CurrentServicePubkey: key.priv.PubKey().Bytes(), CurrentServiceKeyStatus: hubtypes.ServiceKeyStatusActive, ServiceAuthorizationNonce: 1, CurrentDescriptorVersion: 1, RegisteredHeight: uint64(ctx.BlockHeight())}))
	admission, err := application.HubKeeper.BuilderAdmission.Get(ctx, operator)
	require.ErrorIs(t, err, collections.ErrNotFound)
	admission.BuilderAddress = operatorRaw
	admission.Status = int32(hubtypes.BuilderStatus_BUILDER_STATUS_ADMITTED)
	admission.CurrentBuilderSetVersion = 1
	admission.UpdatedHeight = uint64(ctx.BlockHeight())
	require.NoError(t, application.HubKeeper.BuilderAdmission.Set(ctx, operator, admission))
	members, err := hubkeeper.BuilderSetMembersHash([][]byte{operatorRaw})
	require.NoError(t, err)
	hash, err := hubkeeper.BuilderSetHash(ctx.ChainID(), 1, "fee-exempt-test", uint64(ctx.BlockHeight()), 1, members)
	require.NoError(t, err)
	set := hubtypes.BuilderSetState{BuilderSetVersion: 1, BuilderSetId: "fee-exempt-test", EffectiveHeight: uint64(ctx.BlockHeight()), ActiveBuilderCount: 1, ActiveBuilders: []string{operator}, BuilderSetHash: hash, BuilderSetMembersHash: members, BodyStatus: shared.StoredBodyStatus_STORED_BODY_STATUS_ACTIVE}
	require.NoError(t, application.HubKeeper.StoreBuilderSet(ctx, set))
	require.NoError(t, application.HubKeeper.BuilderSetByHeightIndex.Set(ctx, hubtypes.NewBuilderSetByHeightKey(set.EffectiveHeight, 1), set.BuilderSetId))
	require.NoError(t, application.HubKeeper.CurrentBuilderSet.Set(ctx, hubtypes.CurrentBuilderSetState{Mode: hubtypes.BuilderSetModeV1_BUILDER_SET_MODE_V1_GOVERNED_FIXED_V1, BuilderSetVersion: 1, BuilderSetId: set.BuilderSetId, BuilderSetHash: hash, BuilderSetMembersHash: members, EffectiveHeight: set.EffectiveHeight}))
}

// signFeeExemptTx signs msgs with key at its current sequence (path A:
// keccak256 over the DIRECT SignDoc), with fee (nil for none) and gas.
func signFeeExemptTx(t *testing.T, application *App, ctx sdk.Context, key feeExemptKey, fee sdk.Coins, gas uint64, msgs ...sdk.Msg) sdk.Tx {
	t.Helper()
	account := application.AuthKeeper.GetAccount(ctx, key.addr)
	require.NotNil(t, account)
	builder := application.TxConfig().NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msgs...))
	builder.SetFeeAmount(fee)
	builder.SetGasLimit(gas)
	pub := key.priv.PubKey()
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{PubKey: pub, Data: &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT}, Sequence: account.GetSequence()}))
	signBytes, err := authsigning.GetSignBytesAdapter(ctx, application.TxConfig().SignModeHandler(), signing.SignMode_SIGN_MODE_DIRECT,
		authsigning.SignerData{Address: key.addr.String(), ChainID: SimAppChainID, AccountNumber: account.GetAccountNumber(), Sequence: account.GetSequence(), PubKey: pub},
		builder.GetTx())
	require.NoError(t, err)
	sig, err := key.priv.Sign(signBytes)
	require.NoError(t, err)
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{PubKey: pub, Data: &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT, Signature: sig[:64]}, Sequence: account.GetSequence()}))
	return builder.GetTx()
}

func TestV1FeeExemptionThroughTheAppAnteHandler(t *testing.T) {
	verifier, worker, stranger, builder := newFeeExemptKey(0x51), newFeeExemptKey(0x52), newFeeExemptKey(0x53), newFeeExemptKey(0x54)
	application := feeExemptApp(t, verifier, worker, stranger, builder)
	checkCtx := application.NewContextLegacy(true, cmtproto.Header{Height: application.LastBlockHeight() + 1, ChainID: SimAppChainID})
	denom := application.HubKeeper.GetHubParams(checkCtx).BusinessDenom

	// Every type of the role table is a message this app registers.
	for url := range v1FeeExemptRoles {
		_, err := application.InterfaceRegistry().Resolve(url)
		require.NoErrorf(t, err, "%s", url)
	}

	// The Verifier's bond is Verifier-locked; the Worker's keeps no role lock.
	bond, err := application.HubKeeper.ReadServiceBondValue(checkCtx, verifier.addr.String())
	require.NoError(t, err)
	bond.RoleLock = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER
	require.NoError(t, application.HubKeeper.WriteServiceBondValue(checkCtx, verifier.addr.String(), bond))
	seedFeeExemptBuilder(t, application, checkCtx, builder)

	role, ok := application.HubKeeper.V1FeeExemptCortexRole(checkCtx, verifier.addr.String())
	require.True(t, ok)
	require.Equal(t, hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER, role)
	_, ok = application.HubKeeper.V1FeeExemptCortexRole(checkCtx, stranger.addr.String())
	require.False(t, ok)
	require.True(t, application.TaskKeeper.IsActiveTaskBuilderService(checkCtx, builder.addr.String()))
	require.False(t, application.TaskKeeper.IsActiveTaskBuilderService(checkCtx, verifier.addr.String()))

	price := sdk.NewDecCoins(sdk.NewDecCoinFromDec(denom, sdkmath.LegacyMustNewDecFromStr("0.005")))
	check := checkCtx.WithMinGasPrices(price)
	ante := application.AnteHandler()
	balance := func(key feeExemptKey) int64 {
		return application.BankKeeper.GetBalance(checkCtx, key.addr, denom).Amount.Int64()
	}
	commit := func(key feeExemptKey) sdk.Msg {
		return &tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: key.addr.String()}
	}
	send := func(key feeExemptKey) sdk.Msg {
		return &banktypes.MsgSend{FromAddress: key.addr.String(), ToAddress: stranger.addr.String(), Amount: sdk.NewCoins(sdk.NewInt64Coin(denom, 1))}
	}
	const gas = 300_000
	paying := sdk.NewCoins(sdk.NewInt64Coin(denom, 1_500))

	// A bonded Verifier's commit carries no fee and pays none.
	before := balance(verifier)
	_, err = ante(check, signFeeExemptTx(t, application, check, verifier, nil, gas, commit(verifier)), false)
	require.NoError(t, err)
	require.Equal(t, before, balance(verifier))

	// A Worker's material receipt and a Builder heartbeat likewise.
	_, err = ante(check, signFeeExemptTx(t, application, check, worker, nil, gas,
		&tasktypes.MsgSubmitSignedMaterialReceipt{SubmitterAddress: worker.addr.String()}), false)
	require.NoError(t, err)
	_, err = ante(check, signFeeExemptTx(t, application, check, builder, nil, gas,
		&tasktypes.MsgBuilderHeartbeat{BuilderAddress: builder.addr.String(), ClientHeight: 1}), false)
	require.NoError(t, err)
	// MsgRecordBuilderTee is an administrative message outside the zero-fee bypass set:
	// zero-fee CheckTx is refused even for an active Builder, while paying succeeds.
	tee := func(key feeExemptKey) sdk.Msg {
		return &tasktypes.MsgRecordBuilderTee{BuilderAddress: key.addr.String(), TeeType: tasktypes.TeeTypeV1_TEE_TYPE_V1_NONE}
	}
	_, err = ante(check, signFeeExemptTx(t, application, check, builder, nil, gas, tee(builder)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	_, err = ante(check, signFeeExemptTx(t, application, check, builder, paying, gas, tee(builder)), false)
	require.NoError(t, err)
	_, err = ante(check, signFeeExemptTx(t, application, check, stranger, nil, gas, tee(stranger)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	_, err = ante(check, signFeeExemptTx(t, application, check, worker, nil, gas, tee(worker)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)

	// A non-bonded account sending the same message type with no fee is refused in CheckTx.
	_, err = ante(check, signFeeExemptTx(t, application, check, stranger, nil, gas, commit(stranger)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	// So is the Worker sending a Verifier message.
	_, err = ante(check, signFeeExemptTx(t, application, check, worker, nil, gas, commit(worker)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	// A mixed transaction (protocol message + transfer) with no fee is refused.
	_, err = ante(check, signFeeExemptTx(t, application, check, verifier, nil, gas, commit(verifier), send(verifier)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	// An ordinary transfer with no fee is refused; paying gas × price it goes through and pays.
	_, err = ante(check, signFeeExemptTx(t, application, check, verifier, nil, gas, send(verifier)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	before = balance(verifier)
	_, err = ante(check, signFeeExemptTx(t, application, check, verifier, paying, gas, commit(verifier), send(verifier)), false)
	require.NoError(t, err)
	require.Equal(t, before-1_500, balance(verifier))

	// Over the Cortex gas cap a protocol transaction needs the fee.
	_, err = ante(check, signFeeExemptTx(t, application, check, verifier, nil, hubtypes.RecommendedV1FeeBypassMaxGasPerCortexTx+1, commit(verifier)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)

	// Block execution reads no minimum gas price: a validator with another
	// local price (here 1 uusdc/gas) runs the same zero-fee transactions.
	deliver := checkCtx.WithIsCheckTx(false).WithMinGasPrices(sdk.NewDecCoins(sdk.NewDecCoinFromDec(denom, sdkmath.LegacyOneDec())))
	_, err = ante(deliver, signFeeExemptTx(t, application, deliver, verifier, nil, gas, commit(verifier)), false)
	require.NoError(t, err)
	_, err = ante(deliver, signFeeExemptTx(t, application, deliver, stranger, nil, gas, commit(stranger)), false)
	require.NoError(t, err, "a zero-fee transaction in a block was never checked against a price")

	// Simulate accepts the zero-fee protocol transaction at any price and the
	// unbonded one too (no fee check in simulate).
	_, err = ante(check, signFeeExemptTx(t, application, check, stranger, nil, gas, commit(stranger)), true)
	require.NoError(t, err)

	// Per-signer cap: the Verifier already used one exempt slot at this height
	// (block execution and simulate take none).
	limit := int(hubtypes.RecommendedV1FeeBypassMaxTxsPerCortexSignerPerBlock)
	for i := 1; i < limit; i++ {
		_, err = ante(check, signFeeExemptTx(t, application, check, verifier, nil, gas, commit(verifier)), false)
		require.NoErrorf(t, err, "exempt %d", i)
	}
	_, err = ante(check, signFeeExemptTx(t, application, check, verifier, nil, gas, commit(verifier)), false)
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee, "over the per-signer cap of %d", limit)
	_, err = ante(check, signFeeExemptTx(t, application, check, verifier, paying, gas, commit(verifier)), false)
	require.NoError(t, err, "paying still goes through")
	next := check.WithBlockHeight(check.BlockHeight() + 1)
	_, err = ante(next, signFeeExemptTx(t, application, next, verifier, nil, gas, commit(verifier)), false)
	require.NoError(t, err, "the next block admits it again")
}
