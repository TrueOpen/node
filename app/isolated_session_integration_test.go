package app

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	taskmodule "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func TestIsolatedSessionBankGuardEndToEnd(t *testing.T) {
	funderAddr, funderAcc := makeSigner(t, 1)
	otherAddr, otherAcc := makeSigner(t, 2)

	db := dbm.NewMemDB()
	defer db.Close()
	application := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(),
		baseapp.SetChainID(SimAppChainID))
	stateBytes, valHash := buildMinimalGenesis(t, application, funderAcc, otherAcc)
	initChainAndCommit(t, application, stateBytes, valHash)

	ctx := application.NewContextLegacy(true, cmtproto.Header{Height: application.LastBlockHeight() + 1, ChainID: SimAppChainID})
	initialBuilder := seedSessionBuilder(t, application, ctx)
	builderRaw, err := sdk.AccAddressFromBech32(initialBuilder)
	require.NoError(t, err)

	ms := taskkeeper.NewMsgServerImpl(application.TaskKeeper)
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(1_000_000)

	// Upgrade task params from schema_version 1 to 2 and enable ACCOUNT-funded isolated sessions.
	params, err := application.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	meta, err := application.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	authorityStr, err := application.AuthKeeper.AddressCodec().BytesToString(application.TaskKeeper.GetAuthority())
	require.NoError(t, err)

	params.SchemaVersion = tasktypes.TaskParamsSchemaVersionV2
	params.IsolatedSession = tasktypes.IsolatedSessionParamsV1{
		IsolatedSessionEnabled: true,
		IsolatedSessionFunderTypes: []tasktypes.SessionFunderKindV1{
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		},
		IsolatedSessionAdminReserve: shared.NewAmount(adminReserve),
	}
	_, err = ms.UpdateTaskParams(ctx, &tasktypes.MsgUpdateTaskParams{
		Authority:       authorityStr,
		ExpectedVersion: meta.ParamsVersion,
		Params:          params,
	})
	require.NoError(t, err)

	// Downgrading schema_version back to 1 must be rejected.
	downgrade := params
	downgrade.SchemaVersion = tasktypes.TaskParamsSchemaVersion
	downgrade.IsolatedSession = tasktypes.IsolatedSessionParamsV1{}
	_, err = ms.UpdateTaskParams(ctx, &tasktypes.MsgUpdateTaskParams{
		Authority:       authorityStr,
		ExpectedVersion: meta.ParamsVersion + 1,
		Params:          downgrade,
	})
	require.Error(t, err)

	// Generate one-time isolated owner key and sign owner possession proof.
	ownerPriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x61}, 32))
	ownerPubBytes := ownerPriv.PubKey().SerializeCompressed()
	_, ownerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(ownerPubBytes)
	require.NoError(t, err)

	proofDigest, err := tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
		ChainID:        SimAppChainID,
		OwnerPubkey:    ownerPubBytes,
		OwnerAddress:   ownerAcc,
		FunderKind:     tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		FunderAccount:  funderAddr,
		RefundKind:     tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		RefundTarget:   funderAddr,
		InitialBuilder: builderRaw,
		InitialDeposit: initialDeposit,
		AdminReserve:   adminReserve,
	})
	require.NoError(t, err)
	compact := ecdsa.SignCompact(ownerPriv, proofDigest[:], false)
	proofSig := append([]byte(nil), compact[1:]...)

	denom := application.HubKeeper.GetHubParams(ctx).BusinessDenom
	funderBefore := application.BankKeeper.GetBalance(ctx, funderAddr, denom).Amount.Uint64()

	resp, err := ms.CreateIsolatedSession(ctx, &tasktypes.MsgCreateIsolatedSession{
		FunderAddress:       funderAddr.String(),
		OwnerPubkey:         ownerPubBytes,
		OwnerProofSignature: proofSig,
		RefundTarget: tasktypes.SessionRefundTargetV1{
			Kind:        tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &tasktypes.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr.String()},
		},
		InitialDeposit: shared.NewAmount(initialDeposit),
		AdminReserve:   shared.NewAmount(adminReserve),
		InitialBuilder: initialBuilder,
	})
	require.NoError(t, err)
	require.Equal(t, ownerAcc.String(), resp.OwnerAddress)

	// Balances match atomically: admin_reserve in owner account, initial_deposit in task_escrow.
	require.Equal(t, funderBefore-initialDeposit-adminReserve, application.BankKeeper.GetBalance(ctx, funderAddr, denom).Amount.Uint64())
	require.Equal(t, adminReserve, application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64())
	require.NoError(t, application.TaskKeeper.EnsureEscrowReservedInvariant(ctx))

	smallCoin := sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewInt(1_000)))

	// 1. Isolated owner CANNOT send coins to another account.
	err = application.BankKeeper.SendCoins(ctx, ownerAcc, otherAddr, smallCoin)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)

	// 2. Isolated owner CANNOT send via MultiSend (InputOutputCoins).
	err = application.BankKeeper.InputOutputCoins(ctx,
		banktypes.Input{Address: ownerAcc.String(), Coins: smallCoin},
		[]banktypes.Output{{Address: otherAddr.String(), Coins: smallCoin}},
	)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)

	// 3. Isolated owner CANNOT transfer to non-fee module accounts (e.g. task_escrow).
	err = application.BankKeeper.SendCoinsFromAccountToModule(ctx, ownerAcc, shared.TaskEscrowModuleName, smallCoin)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)

	// 4. Isolated owner CANNOT receive subsequent top-ups from anyone.
	err = application.BankKeeper.SendCoins(ctx, funderAddr, ownerAcc, smallCoin)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)

	// 5. Isolated owner CAN pay transaction fees to fee_collector.
	err = application.BankKeeper.SendCoinsFromAccountToModule(ctx, ownerAcc, authtypes.FeeCollectorName, smallCoin)
	require.NoError(t, err)
	require.Equal(t, adminReserve-1_000, application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64())

	// 6. Owner closes session; payout returns to funder (NOT restricted owner), escrow invariant stays valid.
	closeResp, err := ms.WithdrawSession(ctx, &tasktypes.MsgWithdrawSession{
		SignerAddress: ownerAcc.String(),
		SessionId:     resp.SessionId,
		Action:        &tasktypes.MsgWithdrawSession_Close{Close: &tasktypes.CloseSessionV1{}},
	})
	require.NoError(t, err)
	ctxAfter := ctx.WithBlockHeight(int64(closeResp.EffectiveHeight))
	sweepRes, err := application.TaskKeeper.RunEndBlockDeadlineSweeps(ctxAfter, closeResp.EffectiveHeight, 10)
	require.NoError(t, err)
	require.Equal(t, uint64(1), sweepRes.SessionWithdraw)

	require.Equal(t, funderBefore-1_000, application.BankKeeper.GetBalance(ctxAfter, funderAddr, denom).Amount.Uint64())
	require.Equal(t, uint64(0), application.BankKeeper.GetBalance(ctxAfter, ownerAcc, denom).Amount.Uint64())
	require.NoError(t, application.TaskKeeper.EnsureEscrowReservedInvariant(ctxAfter))

	// Verify MsgCreateIsolatedSession marshals cleanly into a canonical Web3/Amino sign doc.
	txBuilder := application.TxConfig().NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(&tasktypes.MsgCreateIsolatedSession{
		FunderAddress:       funderAddr.String(),
		OwnerPubkey:         ownerPubBytes,
		OwnerProofSignature: proofSig,
		RefundTarget: tasktypes.SessionRefundTargetV1{
			Kind:        tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &tasktypes.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr.String()},
		},
		InitialDeposit: shared.NewAmount(initialDeposit),
		AdminReserve:   shared.NewAmount(adminReserve),
		InitialBuilder: initialBuilder,
	}))
	txBuilder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(denom, 1000)))
	txBuilder.SetGasLimit(200_000)
	signDoc, err := canonicalAminoSignDoc(application.LegacyAmino(), SimAppChainID, 1, 0, txBuilder.GetTx())
	require.NoError(t, err)
	require.Contains(t, string(signDoc), `"trueopen/x/task/MsgCreateIsolatedSession"`)

	// Even after session close, owner remains permanently restricted.
	err = application.BankKeeper.SendCoins(ctxAfter, funderAddr, ownerAcc, smallCoin)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)
	err = application.BankKeeper.SendCoins(ctxAfter, ownerAcc, otherAddr, smallCoin)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)
}

func TestIsolatedSessionSignedTxAnteRoleGuardsAndBurnBondSafety(t *testing.T) {
	funderAddr, funderAcc := makeSigner(t, 1)

	db := dbm.NewMemDB()
	defer db.Close()
	application := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(),
		baseapp.SetChainID(SimAppChainID))
	stateBytes, valHash := buildMinimalGenesis(t, application, funderAcc)
	initChainAndCommit(t, application, stateBytes, valHash)

	ctx := application.NewContextLegacy(true, cmtproto.Header{Height: application.LastBlockHeight() + 1, ChainID: SimAppChainID})
	initialBuilder := seedSessionBuilder(t, application, ctx)
	builderRaw, err := sdk.AccAddressFromBech32(initialBuilder)
	require.NoError(t, err)

	ms := taskkeeper.NewMsgServerImpl(application.TaskKeeper)
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(1_000_000)

	// Enable ACCOUNT-funded isolated sessions.
	params, err := application.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	meta, err := application.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	authorityStr, err := application.AuthKeeper.AddressCodec().BytesToString(application.TaskKeeper.GetAuthority())
	require.NoError(t, err)
	params.SchemaVersion = tasktypes.TaskParamsSchemaVersionV2
	params.IsolatedSession = tasktypes.IsolatedSessionParamsV1{
		IsolatedSessionEnabled: true,
		IsolatedSessionFunderTypes: []tasktypes.SessionFunderKindV1{
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		},
		IsolatedSessionAdminReserve: shared.NewAmount(adminReserve),
	}
	_, err = ms.UpdateTaskParams(ctx, &tasktypes.MsgUpdateTaskParams{
		Authority:       authorityStr,
		ExpectedVersion: meta.ParamsVersion,
		Params:          params,
	})
	require.NoError(t, err)

	// 1. Create an isolated session and verify EnsureCrossModuleReferences passes.
	ownerPrivBytes := bytes.Repeat([]byte{0x62}, 32)
	ownerPriv := secp.PrivKeyFromBytes(ownerPrivBytes)
	ownerPubBytes := ownerPriv.PubKey().SerializeCompressed()
	_, ownerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(ownerPubBytes)
	require.NoError(t, err)

	proofDigest, err := tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
		ChainID:        SimAppChainID,
		OwnerPubkey:    ownerPubBytes,
		OwnerAddress:   ownerAcc,
		FunderKind:     tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		FunderAccount:  funderAddr,
		RefundKind:     tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		RefundTarget:   funderAddr,
		InitialBuilder: builderRaw,
		InitialDeposit: initialDeposit,
		AdminReserve:   adminReserve,
	})
	require.NoError(t, err)
	compact := ecdsa.SignCompact(ownerPriv, proofDigest[:], false)
	proofSig := append([]byte(nil), compact[1:]...)

	resp, err := ms.CreateIsolatedSession(ctx, &tasktypes.MsgCreateIsolatedSession{
		FunderAddress:       funderAddr.String(),
		OwnerPubkey:         ownerPubBytes,
		OwnerProofSignature: proofSig,
		RefundTarget: tasktypes.SessionRefundTargetV1{
			Kind:        tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &tasktypes.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr.String()},
		},
		InitialDeposit: shared.NewAmount(initialDeposit),
		AdminReserve:   shared.NewAmount(adminReserve),
		InitialBuilder: initialBuilder,
	})
	require.NoError(t, err)
	require.NoError(t, application.EnsureCrossModuleReferences(ctx))

	// 2. Real signed DIRECT tx from isolated owner passes the full app AnteHandler
	//    and deducts transaction fee from admin_reserve to fee_collector.
	denom := application.HubKeeper.GetHubParams(ctx).BusinessDenom
	ethPriv := &ethsecp256k1.PrivKey{Key: ownerPrivBytes}
	ethPub := ethPriv.PubKey()
	ownerAuthAcc := application.AuthKeeper.GetAccount(ctx, ownerAcc)
	require.NotNil(t, ownerAuthAcc)

	feeAmt := uint64(2_000)
	txBuilder := application.TxConfig().NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(&tasktypes.MsgWithdrawSession{
		SignerAddress: ownerAcc.String(),
		SessionId:     resp.SessionId,
		Action:        &tasktypes.MsgWithdrawSession_Close{Close: &tasktypes.CloseSessionV1{}},
	}))
	txBuilder.SetFeeAmount(sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(feeAmt))))
	txBuilder.SetGasLimit(200_000)
	require.NoError(t, txBuilder.SetSignatures(signing.SignatureV2{
		PubKey: ethPub,
		Data: &signing.SingleSignatureData{
			SignMode: signing.SignMode_SIGN_MODE_DIRECT,
		},
		Sequence: ownerAuthAcc.GetSequence(),
	}))
	signerData := authsigning.SignerData{
		Address:       ownerAcc.String(),
		ChainID:       SimAppChainID,
		AccountNumber: ownerAuthAcc.GetAccountNumber(),
		Sequence:      ownerAuthAcc.GetSequence(),
		PubKey:        ethPub,
	}
	signBytes, err := authsigning.GetSignBytesAdapter(
		ctx,
		application.TxConfig().SignModeHandler(),
		signing.SignMode_SIGN_MODE_DIRECT,
		signerData,
		txBuilder.GetTx(),
	)
	require.NoError(t, err)
	txSig, err := ethPriv.Sign(signBytes)
	require.NoError(t, err)
	require.Len(t, txSig, 65)
	txSig = txSig[:64]
	require.NoError(t, txBuilder.SetSignatures(signing.SignatureV2{
		PubKey: ethPub,
		Data: &signing.SingleSignatureData{
			SignMode:  signing.SignMode_SIGN_MODE_DIRECT,
			Signature: txSig,
		},
		Sequence: ownerAuthAcc.GetSequence(),
	}))

	anteHandler := application.AnteHandler()
	require.NotNil(t, anteHandler)
	feeCollectorBefore := application.BankKeeper.GetBalance(ctx, application.AuthKeeper.GetModuleAddress(authtypes.FeeCollectorName), denom).Amount.Uint64()
	_, err = anteHandler(ctx, txBuilder.GetTx(), false)
	require.NoError(t, err)
	require.Equal(t, adminReserve-feeAmt, application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64())
	require.Equal(t, feeCollectorBefore+feeAmt, application.BankKeeper.GetBalance(ctx, application.AuthKeeper.GetModuleAddress(authtypes.FeeCollectorName), denom).Amount.Uint64())
	require.Equal(t, uint64(1), application.AuthKeeper.GetAccount(ctx, ownerAcc).GetSequence())

	// 3. Hub MsgServer rejects registering the isolated owner as Builder or Cortex operator.
	hubMS := hubkeeper.NewMsgServerImpl(application.HubKeeper, hubtypes.MsgServerDependencies{
		IsolatedOwnerChecker: application.TaskKeeper,
	})
	_, err = hubMS.RegisterBuilder(ctx, &hubtypes.MsgRegisterBuilder{
		BuilderOperatorAddress: ownerAcc.String(),
		ServicePubkey:          ownerPubBytes,
		ServiceKeyProof:        bytes.Repeat([]byte{1}, 64),
		Descriptor_:            hubtypes.ServiceDescriptorV1{},
	})
	require.ErrorContains(t, err, "isolated session owner")

	_, err = hubMS.StakeService(ctx, &hubtypes.MsgStakeService{
		OperatorAddress: ownerAcc.String(),
		Action: hubtypes.ServiceStakeActionV1{
			Action: &hubtypes.ServiceStakeActionV1_Register{
				Register: &hubtypes.RegisterServiceV1{
					ServicePubkey:   ownerPubBytes,
					ServiceKeyProof: bytes.Repeat([]byte{1}, 64),
					Amount:          shared.NewAmount(1_000_000),
				},
			},
		},
	})
	require.ErrorContains(t, err, "isolated session owner")

	// 4. CreateIsolatedSession rejects adopting an address already bound to a Hub role.
	hubRolePriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x63}, 32))
	hubRolePub := hubRolePriv.PubKey().SerializeCompressed()
	_, hubRoleAcc, err := tasktypes.ParseIsolatedOwnerPubKey(hubRolePub)
	require.NoError(t, err)
	require.NoError(t, application.HubKeeper.StoreBuilder(ctx, hubRoleAcc.String(), hubtypes.BuilderState{
		SchemaVersion:             1,
		BuilderAddress:            hubRoleAcc.String(),
		RegisteredHeight:          1,
		CurrentServiceAddress:     initialBuilder,
		CurrentServicePubkey:      hubRolePub,
		ServiceAuthorizationNonce: 1,
		CurrentServiceKeyStatus:   hubtypes.ServiceKeyStatus_SERVICE_KEY_STATUS_ACTIVE,
	}))
	hubRoleDigest, err := tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
		ChainID:        SimAppChainID,
		OwnerPubkey:    hubRolePub,
		OwnerAddress:   hubRoleAcc,
		FunderKind:     tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		FunderAccount:  funderAddr,
		RefundKind:     tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		RefundTarget:   funderAddr,
		InitialBuilder: builderRaw,
		InitialDeposit: initialDeposit,
		AdminReserve:   adminReserve,
	})
	require.NoError(t, err)
	hubRoleSig := append([]byte(nil), ecdsa.SignCompact(hubRolePriv, hubRoleDigest[:], false)[1:]...)
	_, err = ms.CreateIsolatedSession(ctx, &tasktypes.MsgCreateIsolatedSession{
		FunderAddress:       funderAddr.String(),
		OwnerPubkey:         hubRolePub,
		OwnerProofSignature: hubRoleSig,
		RefundTarget: tasktypes.SessionRefundTargetV1{
			Kind:        tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &tasktypes.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr.String()},
		},
		InitialDeposit: shared.NewAmount(initialDeposit),
		AdminReserve:   shared.NewAmount(adminReserve),
		InitialBuilder: initialBuilder,
	})
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountAlreadyExists)

	// 5. Ante guard rejects MsgSetWithdrawAddress pointing to an isolated owner,
	//    AND rejects multi-message DIRECT txs combining MsgCreateIsolatedSession +
	//    MsgSetWithdrawAddress in either order. Existing withdraw-address collisions
	//    for MsgCreateIsolatedSession are rejected at message-execution time under
	//    full gas metering via TaskKeeper's wired DistributionWithdrawAddrChecker.
	guard := newIsolatedOwnerAnteGuard(application.TaskKeeper)
	noopNext := func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) { return ctx, nil }

	setWithdrawTx := application.TxConfig().NewTxBuilder()
	require.NoError(t, setWithdrawTx.SetMsgs(&distrtypes.MsgSetWithdrawAddress{
		DelegatorAddress: funderAddr.String(),
		WithdrawAddress:  ownerAcc.String(),
	}))
	_, err = guard.AnteHandle(ctx, setWithdrawTx.GetTx(), false, noopNext)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)

	freshPriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x64}, 32))
	freshPub := freshPriv.PubKey().SerializeCompressed()
	_, freshAcc, err := tasktypes.ParseIsolatedOwnerPubKey(freshPub)
	require.NoError(t, err)

	// Same-tx race: [MsgSetWithdrawAddress(funder -> freshAcc), MsgCreateIsolatedSession(freshAcc)]
	raceOrder1 := application.TxConfig().NewTxBuilder()
	require.NoError(t, raceOrder1.SetMsgs(
		&distrtypes.MsgSetWithdrawAddress{
			DelegatorAddress: funderAddr.String(),
			WithdrawAddress:  freshAcc.String(),
		},
		&tasktypes.MsgCreateIsolatedSession{
			FunderAddress: funderAddr.String(),
			OwnerPubkey:   freshPub,
		},
	))
	_, err = guard.AnteHandle(ctx, raceOrder1.GetTx(), false, noopNext)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)

	// Reverse same-tx race: [MsgCreateIsolatedSession(freshAcc), MsgSetWithdrawAddress(funder -> freshAcc)]
	raceOrder2 := application.TxConfig().NewTxBuilder()
	require.NoError(t, raceOrder2.SetMsgs(
		&tasktypes.MsgCreateIsolatedSession{
			FunderAddress: funderAddr.String(),
			OwnerPubkey:   freshPub,
		},
		&distrtypes.MsgSetWithdrawAddress{
			DelegatorAddress: funderAddr.String(),
			WithdrawAddress:  freshAcc.String(),
		},
	))
	_, err = guard.AnteHandle(ctx, raceOrder2.GetTx(), false, noopNext)
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)

	// Existing validator custom withdraw address rejected inside CreateIsolatedSession msg execution.
	vals, err := application.StakingKeeper.GetAllValidators(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, vals)
	genesisValOpBytes, err := application.StakingKeeper.ValidatorAddressCodec().StringToBytes(vals[0].GetOperator())
	require.NoError(t, err)
	genesisValAcc := sdk.AccAddress(genesisValOpBytes)

	require.NoError(t, application.DistrKeeper.SetWithdrawAddr(ctx, genesisValAcc, freshAcc))
	freshDigest, err := tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
		ChainID:        SimAppChainID,
		OwnerPubkey:    freshPub,
		OwnerAddress:   freshAcc,
		FunderKind:     tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		FunderAccount:  funderAddr,
		RefundKind:     tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		RefundTarget:   funderAddr,
		InitialBuilder: builderRaw,
		InitialDeposit: initialDeposit,
		AdminReserve:   adminReserve,
	})
	require.NoError(t, err)
	freshSig := append([]byte(nil), ecdsa.SignCompact(freshPriv, freshDigest[:], false)[1:]...)
	_, err = ms.CreateIsolatedSession(ctx, &tasktypes.MsgCreateIsolatedSession{
		FunderAddress:       funderAddr.String(),
		OwnerPubkey:         freshPub,
		OwnerProofSignature: freshSig,
		RefundTarget: tasktypes.SessionRefundTargetV1{
			Kind:        tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &tasktypes.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr.String()},
		},
		InitialDeposit: shared.NewAmount(initialDeposit),
		AdminReserve:   shared.NewAmount(adminReserve),
		InitialBuilder: initialBuilder,
	})
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountAlreadyExists)
	require.NoError(t, application.DistrKeeper.DeleteDelegatorWithdrawAddr(ctx, genesisValAcc, freshAcc))

	// 6. EnsureCrossModuleReferences rejects a forced validator distribution-withdraw collision
	//    and passes again once cleared.
	require.NoError(t, application.DistrKeeper.SetWithdrawAddr(ctx, genesisValAcc, ownerAcc))
	require.ErrorContains(t, application.EnsureCrossModuleReferences(ctx), "distribution withdraw address")
	require.NoError(t, application.DistrKeeper.DeleteDelegatorWithdrawAddr(ctx, genesisValAcc, ownerAcc))
	require.NoError(t, application.EnsureCrossModuleReferences(ctx))

	// 7. Real ProvideGovernanceContentRuntime wires IsolatedOwnerChecker into Hub:
	//    - executeMintBond rejects isolated owner target;
	//    - ExecuteRotateBridgeSignerV1 on the runtime's hub rejects rotating to an isolated owner;
	//    - executeBurnBond removes a poisoned withdraw address EVEN WHEN WithdrawAddrEnabled == false.
	govRT := ProvideGovernanceContentRuntime(
		application.GovKeeper,
		application.HubKeeper,
		application.TaskKeeper,
		application.DistrKeeper,
		application.StakingKeeper,
		application.SlashingKeeper,
		application.BankKeeper,
		nil,
		application.UpgradeKeeper,
	).(*governanceRuntime)
	err = govRT.executeMintBond(ctx, hubtypes.MintBondV1{
		ProposalId:               1,
		TargetOperator:           ownerAcc.String(),
		ConsensusPubkey:          bytes.Repeat([]byte{2}, 32),
		DisclosureDigest:         bytes.Repeat([]byte{5}, 32),
		BridgeSignerAddressRaw20: bytes.Repeat([]byte{3}, 20),
		BridgeSignerPopSignature: bytes.Repeat([]byte{4}, 65),
	}, false)
	require.ErrorContains(t, err, "isolated session owner")

	// Mint a real self-delegated validator (whose x/auth account has no pubkey and
	// sequence 0 yet), verify CreateIsolatedSession refuses to adopt it, verify
	// RotateBridgeSignerV1 rejects rotating its bridge signer to ownerAcc, then
	// disable WithdrawAddrEnabled and verify executeBurnBond still resets a
	// poisoned withdraw address and exits cleanly.
	valPriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x65}, 32))
	valPub := valPriv.PubKey().SerializeCompressed()
	_, valAcc, err := tasktypes.ParseIsolatedOwnerPubKey(valPub)
	require.NoError(t, err)

	bridgePrivBytes := bytes.Repeat([]byte{0x66}, 32)
	bridgeKey, err := ethcrypto.ToECDSA(bridgePrivBytes)
	require.NoError(t, err)
	bridgeRaw20 := ethcrypto.PubkeyToAddress(bridgeKey.PublicKey).Bytes()
	popDigest, err := hubtypes.BridgeSignerPoPDigest(SimAppChainID, valAcc.String(), bridgeRaw20, 1)
	require.NoError(t, err)
	popSig, err := ethcrypto.Sign(popDigest[:], bridgeKey)
	require.NoError(t, err)
	popSig[64] += 27

	hubParams, err := application.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	hubParams.Phase0.ValidatorBondUnit = "1000000"
	hubParams.Phase0.ConsensusBondDenom, err = application.StakingKeeper.BondDenom(ctx)
	require.NoError(t, err)
	require.NoError(t, application.HubKeeper.Params.Set(ctx, hubParams))

	err = govRT.executeMintBond(ctx, hubtypes.MintBondV1{
		ProposalId:               2,
		TargetOperator:           valAcc.String(),
		ConsensusPubkey:          bytes.Repeat([]byte{7}, 32),
		DisclosureDigest:         bytes.Repeat([]byte{8}, 32),
		BridgeSignerAddressRaw20: bridgeRaw20,
		BridgeSignerPopSignature: popSig,
	}, false)
	require.NoError(t, err)

	// RotateBridgeSignerV1 through the real governance runtime's hub keeper must reject ownerAcc.
	ownerECDSA, err := ethcrypto.ToECDSA(ownerPrivBytes)
	require.NoError(t, err)
	rotPopDigest, err := hubtypes.BridgeSignerPoPDigest(SimAppChainID, valAcc.String(), ownerAcc, 2)
	require.NoError(t, err)
	rotPopSig, err := ethcrypto.Sign(rotPopDigest[:], ownerECDSA)
	require.NoError(t, err)
	rotPopSig[64] += 27
	err = govRT.hub.ExecuteRotateBridgeSignerV1(ctx, hubkeeper.AcceptedGovernanceActionContext{
		AuthorityAddress: application.GovKeeper.GetAuthority(),
		ProposalID:       4,
		ItemIndex:        0,
		Accepted:         true,
	}, hubtypes.RotateBridgeSignerV1{
		ProposalId:                   4,
		TargetOperator:               valAcc.String(),
		ExpectedKeyVersion:           1,
		NextBridgeSignerAddressRaw20: ownerAcc,
		NextBridgeSignerPopSignature: rotPopSig,
	})
	require.ErrorContains(t, err, "isolated session owner")

	// Attempting to adopt the newly minted validator (no pubkey / seq 0) must be rejected.
	valAdoptDigest, err := tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
		ChainID:        SimAppChainID,
		OwnerPubkey:    valPub,
		OwnerAddress:   valAcc,
		FunderKind:     tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		FunderAccount:  funderAddr,
		RefundKind:     tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		RefundTarget:   funderAddr,
		InitialBuilder: builderRaw,
		InitialDeposit: initialDeposit,
		AdminReserve:   adminReserve,
	})
	require.NoError(t, err)
	valAdoptSig := append([]byte(nil), ecdsa.SignCompact(valPriv, valAdoptDigest[:], false)[1:]...)
	_, err = ms.CreateIsolatedSession(ctx, &tasktypes.MsgCreateIsolatedSession{
		FunderAddress:       funderAddr.String(),
		OwnerPubkey:         valPub,
		OwnerProofSignature: valAdoptSig,
		RefundTarget: tasktypes.SessionRefundTargetV1{
			Kind:        tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &tasktypes.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr.String()},
		},
		InitialDeposit: shared.NewAmount(initialDeposit),
		AdminReserve:   shared.NewAmount(adminReserve),
		InitialBuilder: initialBuilder,
	})
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountAlreadyExists)

	// Poison validator's withdraw address to ownerAcc, disable WithdrawAddrEnabled,
	// and prove BurnBondV1 still removes the custom override and recovers cleanly.
	mintedVal, err := application.StakingKeeper.GetValidator(ctx, sdk.ValAddress(valAcc))
	require.NoError(t, err)
	mintedConsAddr, err := mintedVal.GetConsAddr()
	require.NoError(t, err)
	require.NoError(t, application.SlashingKeeper.SetValidatorSigningInfo(
		ctx,
		sdk.ConsAddress(mintedConsAddr),
		slashingtypes.NewValidatorSigningInfo(sdk.ConsAddress(mintedConsAddr), 0, 0, time.Unix(0, 0).UTC(), false, 0),
	))
	require.NoError(t, application.DistrKeeper.SetWithdrawAddr(ctx, valAcc, ownerAcc))
	distrParams, err := application.DistrKeeper.Params.Get(ctx)
	require.NoError(t, err)
	distrParams.WithdrawAddrEnabled = false
	require.NoError(t, application.DistrKeeper.Params.Set(ctx, distrParams))

	err = govRT.executeBurnBond(ctx, hubtypes.BurnBondV1{
		ProposalId:     3,
		TargetOperator: valAcc.String(),
	}, false)
	require.NoError(t, err)
	resetAddr, err := application.DistrKeeper.GetDelegatorWithdrawAddr(ctx, valAcc)
	require.NoError(t, err)
	require.Equal(t, valAcc, resetAddr, "BurnBondV1 must reset isolated withdraw address to validator operator even when WithdrawAddrEnabled is false")

	// 8. Governance proposals containing MsgSetWithdrawAddress are rejected at
	//    submission hook (ValidateSubmittedGovernanceProposal) AND blocked at the
	//    MsgServiceRouter circuit-breaker execution boundary, while pre-existing
	//    queued proposals do NOT brick node startup / upgrade EnsureCrossModuleReferences.
	anySetWithdraw, err := codectypes.NewAnyWithValue(&distrtypes.MsgSetWithdrawAddress{
		DelegatorAddress: application.GovKeeper.GetAuthority(),
		WithdrawAddress:  ownerAcc.String(),
	})
	require.NoError(t, err)
	const badPropID = uint64(99)
	require.NoError(t, application.GovKeeper.Proposals.Set(ctx, badPropID, govv1.Proposal{
		Id:       badPropID,
		Status:   govv1.ProposalStatus_PROPOSAL_STATUS_VOTING_PERIOD,
		Messages: []*codectypes.Any{anySetWithdraw},
	}))
	require.ErrorContains(t, govRT.ValidateSubmittedGovernanceProposal(ctx, badPropID), "MsgSetWithdrawAddress")
	require.NoError(t, application.EnsureCrossModuleReferences(ctx), "pre-upgrade MsgSetWithdrawAddress proposal must not brick startup")
	setWithdrawHandler := application.MsgServiceRouter().Handler(&distrtypes.MsgSetWithdrawAddress{})
	require.NotNil(t, setWithdrawHandler)
	_, err = setWithdrawHandler(ctx, &distrtypes.MsgSetWithdrawAddress{
		DelegatorAddress: application.GovKeeper.GetAuthority(),
		WithdrawAddress:  ownerAcc.String(),
	})
	require.ErrorContains(t, err, "is disabled", "MsgServiceRouter circuit breaker must block MsgSetWithdrawAddress execution")
	require.NoError(t, application.GovKeeper.Proposals.Remove(ctx, badPropID))
	require.NoError(t, application.EnsureCrossModuleReferences(ctx))

	// 9. ModelState.ProposerAddress and OpenChallengeRound isolation:
	//    a registered model proposer cannot be adopted as an isolated owner, and an
	//    isolated owner cannot register a model or open a challenge round.
	proposerAddr, _ := makeSigner(t, 77)
	modelID := bytes.Repeat([]byte{0x91}, 32)
	require.NoError(t, application.HubKeeper.Model.Set(ctx, shared.Hash32Key(modelID), hubtypes.ModelState{
		ModelId:              modelID,
		ProposerAddress:      proposerAddr.String(),
		LatestProfileVersion: 1,
	}))
	used, err := application.HubKeeper.IsRegisteredParticipantOrServiceAddress(ctx, proposerAddr)
	require.NoError(t, err)
	require.True(t, used, "model proposer must be rejected for isolated owner adoption")
	require.NoError(t, application.HubKeeper.Model.Remove(ctx, shared.Hash32Key(modelID)))

	regModelHandler := application.MsgServiceRouter().Handler(&hubtypes.MsgRegisterModelProfile{})
	require.NotNil(t, regModelHandler)
	_, err = regModelHandler(ctx, &hubtypes.MsgRegisterModelProfile{
		ProposerAddress: ownerAcc.String(),
	})
	require.ErrorContains(t, err, "isolated session owner")

	_, err = ms.OpenChallengeRound(ctx, &tasktypes.MsgOpenChallengeRound{
		OpenerAddress: ownerAcc.String(),
		TaskId:        bytes.Repeat([]byte{0x92}, 32),
	})
	require.ErrorIs(t, err, tasktypes.ErrIsolatedOwnerAccountRestricted)
}

func TestIsolatedSessionUpgradeBackfillsGasReimbursementIndex(t *testing.T) {
	// Use a real on-disk PebbleDB so we close the database after committing H-1
	// and reopen it from disk through a brand-new App's EnsureLoadedStoreSchemas().
	homeDir := t.TempDir()
	dataDir := filepath.Join(homeDir, "data")
	db, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	opts := smokeAppOptions()
	opts[flags.FlagHome] = homeDir
	application := New(log.NewNopLogger(), db, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	stateBytes, valHash := buildMinimalGenesis(t, application)
	initChainAndCommit(t, application, stateBytes, valHash)

	// Commit pre-upgrade (task v6) state at H-1 as the old binary would:
	// a retained TaskGasReimbursement row without its derived fee-payer index,
	// task module version 6, and the upgrade scheduled for H (upgradeHeight).
	prior := application.LastBlockHeight() + 1
	upgradeHeight := prior + 1
	_, err = application.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: prior, Hash: testFinalizeBlockHash(prior), NextValidatorsHash: valHash,
	})
	require.NoError(t, err)

	finalizedCtx := application.NewUncachedContext(false, cmtproto.Header{Height: prior, ChainID: SimAppChainID})
	payerPriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x67}, 32))
	payerPub := payerPriv.PubKey().SerializeCompressed()
	_, payerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(payerPub)
	require.NoError(t, err)
	taskID := bytes.Repeat([]byte{0x71}, 32)
	txHash := bytes.Repeat([]byte{0x72}, 32)
	primaryKey := tasktypes.NewTaskGasReimbursementKey(tasktypes.NewTaskKey(taskID), txHash, 0)
	require.NoError(t, application.TaskKeeper.WriteGasReimbursement(finalizedCtx, primaryKey, tasktypes.TaskGasReimbursementV1{
		TaskId:            taskID,
		TxHash:            txHash,
		ItemIndex:         0,
		ReimbursementKind: tasktypes.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_DISPATCH_RECORD,
		FeePayer:          payerAcc.String(),
		GasBasis:          21_000,
		ActualFeePaid:     shared.NewAmount(21_000),
		NecessaryFee:      shared.NewAmount(21_000),
		ReimbursedAmount:  shared.NewAmount(21_000),
		FeePolicyVersion:  1,
		AcceptedHeight:    1,
	}))
	idxKey := tasktypes.NewGasReimbursementByFeePayerKey(payerAcc, taskID, txHash, 0)
	require.NoError(t, application.TaskKeeper.GasReimbursementByFeePayerIndex.Remove(finalizedCtx, idxKey))
	// Without a scheduled upgrade, EnsureCrossModuleReferences detects the missing index.
	require.ErrorContains(t, application.EnsureCrossModuleReferences(finalizedCtx), "missing its fee-payer index entry")

	versions, err := application.UpgradeKeeper.GetModuleVersionMap(finalizedCtx)
	require.NoError(t, err)
	versions[tasktypes.ModuleName] = 6
	require.NoError(t, application.UpgradeKeeper.SetModuleVersionMap(finalizedCtx, versions))
	require.NoError(t, application.UpgradeKeeper.ScheduleUpgrade(finalizedCtx, upgradetypes.Plan{
		Name:   IsolatedSessionBaseUpgradeName,
		Height: upgradeHeight,
	}))
	_, err = application.Commit()
	require.NoError(t, err)
	require.Equal(t, prior, application.LastBlockHeight())
	require.NoError(t, db.Close())

	// Reopen the on-disk PebbleDB in a brand-new App instance and run the REAL
	// startup EnsureLoadedStoreSchemas() boot check before processing upgradeHeight.
	dbReopened, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	defer dbReopened.Close()
	reopened := New(log.NewNopLogger(), dbReopened, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	require.Equal(t, prior, reopened.LastBlockHeight())
	require.NoError(t, reopened.EnsureLoadedStoreSchemas(), "reopened binary at plan.Height-1 must pass startup schema check")

	// Advancing into upgradeHeight executes task 6 -> 7 backfill and afterMigrations.
	require.Equal(t, upgradeHeight, advanceBlock(t, reopened, valHash))

	ctxAfter := upgradeCtx(reopened)
	afterVersions, err := reopened.UpgradeKeeper.GetModuleVersionMap(ctxAfter)
	require.NoError(t, err)
	require.Equal(t, (taskmodule.AppModule{}).ConsensusVersion(), afterVersions[tasktypes.ModuleName])
	hasIdx, err := reopened.TaskKeeper.GasReimbursementByFeePayerIndex.Has(ctxAfter, idxKey)
	require.NoError(t, err)
	require.True(t, hasIdx, "task 6 -> 7 migration must backfill GasReimbursementByFeePayerIndex")
	require.NoError(t, reopened.EnsureLoadedStoreSchemas())

	// Construct two valid TaskGasReimbursement rows for the same fee_payer (both
	// with matching indexes), then swap their stored values while keeping both
	// primary keys and both indexes intact; both EnsureCrossModuleReferences and
	// BackfillGasReimbursementByFeePayerIndex must reject the key/value mismatch.
	taskID2 := bytes.Repeat([]byte{0x73}, 32)
	primaryKey2 := tasktypes.NewTaskGasReimbursementKey(tasktypes.NewTaskKey(taskID2), txHash, 0)
	require.NoError(t, reopened.TaskKeeper.WriteGasReimbursement(ctxAfter, primaryKey2, tasktypes.TaskGasReimbursementV1{
		TaskId:            taskID2,
		TxHash:            txHash,
		ItemIndex:         0,
		ReimbursementKind: tasktypes.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_DISPATCH_RECORD,
		FeePayer:          payerAcc.String(),
		GasBasis:          21_000,
		ActualFeePaid:     shared.NewAmount(21_000),
		NecessaryFee:      shared.NewAmount(21_000),
		ReimbursedAmount:  shared.NewAmount(21_000),
		FeePolicyVersion:  1,
		AcceptedHeight:    1,
	}))
	require.NoError(t, reopened.EnsureCrossModuleReferences(ctxAfter))

	stored1, err := reopened.TaskKeeper.TaskGasReimbursement.Get(ctxAfter, primaryKey)
	require.NoError(t, err)
	stored2, err := reopened.TaskKeeper.TaskGasReimbursement.Get(ctxAfter, primaryKey2)
	require.NoError(t, err)
	require.NoError(t, reopened.TaskKeeper.TaskGasReimbursement.Set(ctxAfter, primaryKey, stored2))
	require.NoError(t, reopened.TaskKeeper.TaskGasReimbursement.Set(ctxAfter, primaryKey2, stored1))
	require.ErrorContains(t, reopened.EnsureCrossModuleReferences(ctxAfter), "key/value mismatch")
	require.ErrorContains(t, reopened.TaskKeeper.BackfillGasReimbursementByFeePayerIndex(ctxAfter), "key/value mismatch")
}
