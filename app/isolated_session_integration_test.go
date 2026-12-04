package app

import (
	"bytes"
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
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

	require.Equal(t, funderBefore-adminReserve, application.BankKeeper.GetBalance(ctxAfter, funderAddr, denom).Amount.Uint64())
	require.Equal(t, adminReserve-1_000, application.BankKeeper.GetBalance(ctxAfter, ownerAcc, denom).Amount.Uint64())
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
