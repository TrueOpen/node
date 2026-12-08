package keeper

import (
	"context"
	"crypto/sha256"
	"testing"

	"cosmossdk.io/collections"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

type isolatedAuthStore struct {
	accounts map[string]sdk.AccountI
	nextNum  uint64
}

func newIsolatedAuthStore() *isolatedAuthStore {
	return &isolatedAuthStore{accounts: map[string]sdk.AccountI{}, nextNum: 1}
}

func (a *isolatedAuthStore) GetAccount(_ context.Context, addr sdk.AccAddress) sdk.AccountI {
	return a.accounts[string(addr)]
}

func (a *isolatedAuthStore) NewAccountWithAddress(_ context.Context, addr sdk.AccAddress) sdk.AccountI {
	acc := authtypes.NewBaseAccountWithAddress(addr)
	_ = acc.SetAccountNumber(a.nextNum)
	a.nextNum++
	return acc
}

func (a *isolatedAuthStore) SetAccount(_ context.Context, acc sdk.AccountI) {
	a.accounts[string(acc.GetAddress())] = acc
}

type isolatedBankMock struct {
	dispatchTestBank
	blocked map[string]bool
}

func (b isolatedBankMock) BlockedAddr(addr sdk.AccAddress) bool {
	return b.blocked[string(addr)]
}

func signIsolatedOwnerProof(t *testing.T, ownerPriv *secp.PrivateKey, in types.IsolatedSessionOwnerProofInput) []byte {
	t.Helper()
	digest, err := types.IsolatedSessionOwnerProofDigest(in)
	require.NoError(t, err)
	compact := ecdsa.SignCompact(ownerPriv, digest[:], false)
	// SignCompact returns [recoveryByte, R(32), S(32)] with canonical low-S.
	return append([]byte(nil), compact[1:]...)
}

func newIsolatedSessionFixture(t *testing.T, adminReserve uint64) (*dispatchFixture, *isolatedAuthStore, *isolatedBankMock) {
	t.Helper()
	f := newDispatchFixture(t)
	auth := newIsolatedAuthStore()
	auth.SetAccount(f.ctx, authtypes.NewBaseAccount(f.ownerRaw, &ethsecp256k1.PubKey{Key: f.ownerKey.PubKey().SerializeCompressed()}, 1, 0))
	auth.nextNum = 2
	f.keeper.authKeeper = auth

	bank := &isolatedBankMock{
		dispatchTestBank: f.bank,
		blocked:          map[string]bool{},
	}
	f.keeper.bankKeeper = bank

	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.SchemaVersion = types.TaskParamsSchemaVersionV2
	params.IsolatedSession = types.IsolatedSessionParamsV1{
		IsolatedSessionEnabled: true,
		IsolatedSessionFunderTypes: []types.SessionFunderKindV1{
			types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		},
		IsolatedSessionAdminReserve: shared.NewAmount(adminReserve),
	}
	require.NoError(t, params.Validate())
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	return f, auth, bank
}

func buildIsolatedCreateRequest(
	t *testing.T,
	f *dispatchFixture,
	funderAddr string,
	funderRaw []byte,
	ownerPriv *secp.PrivateKey,
	deposit, reserve uint64,
	sessionKey *types.SessionKeyGrantV1,
) (*types.MsgCreateIsolatedSession, sdk.AccAddress) {
	t.Helper()
	pubBytes := ownerPriv.PubKey().SerializeCompressed()
	_, ownerAcc, err := types.ParseIsolatedOwnerPubKey(pubBytes)
	require.NoError(t, err)
	builderRaw, err := f.keeper.addressCodec.StringToBytes(f.hub.builders[0])
	require.NoError(t, err)
	proof := signIsolatedOwnerProof(t, ownerPriv, types.IsolatedSessionOwnerProofInput{
		ChainID:        sdk.UnwrapSDKContext(f.ctx).ChainID(),
		OwnerPubkey:    pubBytes,
		OwnerAddress:   ownerAcc,
		FunderKind:     types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		FunderAccount:  funderRaw,
		RefundKind:     types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		RefundTarget:   funderRaw,
		InitialBuilder: builderRaw,
		InitialDeposit: deposit,
		AdminReserve:   reserve,
		SessionKey:     sessionKey,
	})
	return &types.MsgCreateIsolatedSession{
		FunderAddress:       funderAddr,
		OwnerPubkey:         pubBytes,
		OwnerProofSignature: proof,
		RefundTarget: types.SessionRefundTargetV1{
			Kind:        types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &types.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr},
		},
		SessionKey:     sessionKey,
		InitialDeposit: shared.NewAmount(deposit),
		AdminReserve:   shared.NewAmount(reserve),
		InitialBuilder: f.hub.builders[0],
	}, ownerAcc
}

func TestCreateIsolatedSessionLifecycleAndRouting(t *testing.T) {
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(1_000_000)
	const topUp = uint64(400_000)
	const partialWithdraw = uint64(300_000)

	f, auth, bank := newIsolatedSessionFixture(t, adminReserve)
	ms := NewMsgServerImpl(f.keeper)

	isoOwnerPriv := secp.PrivKeyFromBytes(bytes32(0x31))
	isoDelegatePriv := secp.PrivKeyFromBytes(bytes32(0x32))
	isoDelegateAddr := shared.EVMAddressFromSecp256k1PublicKey(isoDelegatePriv.PubKey())
	grant := &types.SessionKeyGrantV1{
		SessionKey:   isoDelegateAddr[:],
		ExpiryHeight: 600,
		SpendCap:     shared.NewAmount(500_000),
	}

	funderBefore := bank.balance(f.ctx, sdk.AccAddress(f.ownerRaw))
	escrowBefore := bank.balance(f.ctx, authtypes.NewModuleAddress(shared.TaskEscrowModuleName))

	req, isoOwnerAcc := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoOwnerPriv, initialDeposit, adminReserve, grant)
	resp, err := ms.CreateIsolatedSession(f.ctx, req)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, resp.Status)
	require.Equal(t, uint64(0), resp.SessionNonce)

	isoOwnerStr, err := f.keeper.addressCodec.BytesToString(isoOwnerAcc)
	require.NoError(t, err)
	require.Equal(t, isoOwnerStr, resp.OwnerAddress)

	// Verify fund movements: admin_reserve goes to owner, initial_deposit goes to escrow.
	require.Equal(t, funderBefore-initialDeposit-adminReserve, bank.balance(f.ctx, sdk.AccAddress(f.ownerRaw)))
	require.Equal(t, adminReserve, bank.balance(f.ctx, isoOwnerAcc))
	require.Equal(t, escrowBefore+initialDeposit, bank.balance(f.ctx, authtypes.NewModuleAddress(shared.TaskEscrowModuleName)))
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))

	// Verify owner account initialized with ethsecp256k1 pubkey and marked in IsolatedOwnerAccounts.
	acc := auth.GetAccount(f.ctx, isoOwnerAcc)
	require.NotNil(t, acc)
	require.IsType(t, &ethsecp256k1.PubKey{}, acc.GetPubKey())
	isIso, err := f.keeper.IsIsolatedOwnerAccount(f.ctx, isoOwnerAcc)
	require.NoError(t, err)
	require.True(t, isIso)

	// Verify persisted StreamState carries funder and refund_target.
	stream, err := f.keeper.ReadStream(f.ctx, resp.SessionId)
	require.NoError(t, err)
	require.Equal(t, isoOwnerStr, stream.OwnerUserAddress)
	require.NotNil(t, stream.GetFunder())
	require.Equal(t, types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT, stream.GetFunder().Kind)
	require.Equal(t, f.owner, stream.GetFunder().AccountAddress)
	require.NotNil(t, stream.GetRefundTarget())
	require.Equal(t, types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT, stream.GetRefundTarget().Kind)
	require.Equal(t, f.owner, stream.GetRefundTarget().GetAccountAddress())

	// Isolated owner cannot create a public session or another isolated session.
	_, err = ms.CreateSession(f.ctx, &types.MsgCreateSession{
		SignerAddress:  isoOwnerStr,
		InitialBuilder: f.hub.builders[0],
		InitialDeposit: shared.NewAmount(initialDeposit),
	})
	require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountRestricted)

	// DepositSession: owner rejected, session key rejected, third party rejected, funder accepted.
	_, err = ms.DepositSession(f.ctx, &types.MsgDepositSession{
		SignerAddress: isoOwnerStr,
		SessionId:     resp.SessionId,
		Amount:        shared.NewAmount(topUp),
	})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)

	isoDelegateStr, err := f.keeper.addressCodec.BytesToString(isoDelegateAddr[:])
	require.NoError(t, err)
	_, err = ms.DepositSession(f.ctx, &types.MsgDepositSession{
		SignerAddress: isoDelegateStr,
		SessionId:     resp.SessionId,
		Amount:        shared.NewAmount(topUp),
	})
	require.ErrorIs(t, err, types.ErrSessionKeyCannotFund)

	depResp, err := ms.DepositSession(f.ctx, &types.MsgDepositSession{
		SignerAddress: f.owner,
		SessionId:     resp.SessionId,
		Amount:        shared.NewAmount(topUp),
	})
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(initialDeposit+topUp), depResp.Balance)
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))

	// WithdrawSession: funder cannot initiate withdrawal; owner can.
	_, err = ms.WithdrawSession(f.ctx, &types.MsgWithdrawSession{
		SignerAddress: f.owner,
		SessionId:     resp.SessionId,
		Action:        &types.MsgWithdrawSession_Amount{Amount: &types.WithdrawAmountV1{Amount: shared.NewAmount(partialWithdraw)}},
	})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)

	wResp, err := ms.WithdrawSession(f.ctx, &types.MsgWithdrawSession{
		SignerAddress: isoOwnerStr,
		SessionId:     resp.SessionId,
		Action:        &types.MsgWithdrawSession_Amount{Amount: &types.WithdrawAmountV1{Amount: shared.NewAmount(partialWithdraw)}},
	})
	require.NoError(t, err)

	// Advance to effective height and apply pending withdrawal: payout MUST go to funder, NOT owner.
	funderBeforeWithdraw := bank.balance(f.ctx, sdk.AccAddress(f.ownerRaw))
	ownerBeforeWithdraw := bank.balance(f.ctx, isoOwnerAcc)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(wResp.EffectiveHeight)))
	sweepRes, err := f.keeper.RunEndBlockDeadlineSweeps(f.ctx, wResp.EffectiveHeight, 10)
	require.NoError(t, err)
	require.Equal(t, uint64(1), sweepRes.SessionWithdraw)
	require.Equal(t, funderBeforeWithdraw+partialWithdraw, bank.balance(f.ctx, sdk.AccAddress(f.ownerRaw)))
	require.Equal(t, ownerBeforeWithdraw, bank.balance(f.ctx, isoOwnerAcc))
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))

	// Close session: remaining balance goes to funder; SessionByFunderIndex cleared; IsolatedOwnerAccounts retained.
	closeResp, err := ms.WithdrawSession(f.ctx, &types.MsgWithdrawSession{
		SignerAddress: isoOwnerStr,
		SessionId:     resp.SessionId,
		Action:        &types.MsgWithdrawSession_Close{Close: &types.CloseSessionV1{}},
	})
	require.NoError(t, err)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(closeResp.EffectiveHeight)))
	sweepRes, err = f.keeper.RunEndBlockDeadlineSweeps(f.ctx, closeResp.EffectiveHeight, 10)
	require.NoError(t, err)
	require.Equal(t, uint64(1), sweepRes.SessionWithdraw)

	remainingExpected := initialDeposit + topUp - partialWithdraw
	require.Equal(t, funderBeforeWithdraw+partialWithdraw+remainingExpected+adminReserve, bank.balance(f.ctx, sdk.AccAddress(f.ownerRaw)))
	require.Equal(t, uint64(0), bank.balance(f.ctx, isoOwnerAcc), "unused admin_reserve must be swept from one-time owner on terminal close")
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))

	hasFunderIdx, err := f.keeper.SessionByFunderIndex.Has(f.ctx, types.NewSessionByFunderKey(f.ownerRaw, resp.SessionId))
	require.NoError(t, err)
	require.False(t, hasFunderIdx, "closing isolated session must release funder active-session slot")

	isIsoAfterClose, err := f.keeper.IsIsolatedOwnerAccount(f.ctx, isoOwnerAcc)
	require.NoError(t, err)
	require.True(t, isIsoAfterClose, "IsolatedOwnerAccounts must remain permanently after close")

	// Replaying CreateIsolatedSession with the same owner_pubkey is rejected.
	_, err = ms.CreateIsolatedSession(f.ctx, req)
	require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountAlreadyExists)

	// Even after session history pruning deletes StreamState, IsolatedOwnerAccounts
	// remains and blocks same-chain replay.
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	pruneHeight := closeResp.EffectiveHeight + params.Session.SessionOrderRetentionBlocks
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(pruneHeight)))
	pruneRes, err := f.keeper.SweepSessionHistoryPrune(f.ctx, pruneHeight, 10)
	require.NoError(t, err)
	require.Equal(t, uint64(1), pruneRes.CompactedCount)
	_, err = f.keeper.ReadStream(f.ctx, resp.SessionId)
	require.Error(t, err, "StreamState should be compacted after history pruning")
	_, err = ms.CreateIsolatedSession(f.ctx, req)
	require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountAlreadyExists)
}

func TestIsolatedSessionDispatchWithOwnerAndSessionKey(t *testing.T) {
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(2_000_000)

	f, _, _ := newIsolatedSessionFixture(t, adminReserve)
	ms := NewMsgServerImpl(f.keeper)

	isoOwnerPriv := secp.PrivKeyFromBytes(bytes32(0x33))
	isoDelegatePriv := secp.PrivKeyFromBytes(bytes32(0x34))
	isoDelegateAddr := shared.EVMAddressFromSecp256k1PublicKey(isoDelegatePriv.PubKey())
	grant := &types.SessionKeyGrantV1{
		SessionKey:   isoDelegateAddr[:],
		ExpiryHeight: 600,
		SpendCap:     shared.NewAmount(4_000_000),
	}

	req, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoOwnerPriv, initialDeposit, adminReserve, grant)
	resp, err := ms.CreateIsolatedSession(f.ctx, req)
	require.NoError(t, err)

	// Record order 0 signed by the isolated owner's key and order 1 signed by its delegated session key.
	f.owner = resp.OwnerAddress
	f.sessionID = resp.SessionId
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(sdk.UnwrapSDKContext(f.ctx).BlockHeight() + 2))

	order0 := f.signedOrder(t, 0, isoOwnerPriv)
	f.record(t, f.entry(t, order0, f.hub.builders[0]))

	order1 := f.signedOrder(t, 1, isoDelegatePriv)
	f.record(t, f.entry(t, order1, f.hub.builders[0]))

	stream, err := f.keeper.ReadStream(f.ctx, resp.SessionId)
	require.NoError(t, err)
	require.Equal(t, uint64(2), stream.NextExpectedSequence)
	require.Equal(t, uint32(2), stream.OpenPendingCount)
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))
}

func TestCreateIsolatedSessionGuardsAndAdoption(t *testing.T) {
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(1_000_000)

	t.Run("disabled_and_funder_type_gates", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x41))
		req, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)

		// Disabled flag rejects.
		params, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		params.IsolatedSession.IsolatedSessionEnabled = false
		require.NoError(t, f.keeper.Params.Set(f.ctx, params))
		_, err = ms.CreateIsolatedSession(f.ctx, req)
		require.ErrorIs(t, err, types.ErrIsolatedSessionDisabled)

		// Enabled with only SHIELD_POOL rejects ACCOUNT funder.
		params.IsolatedSession.IsolatedSessionEnabled = true
		params.IsolatedSession.IsolatedSessionFunderTypes = []types.SessionFunderKindV1{
			types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		}
		require.NoError(t, f.keeper.Params.Set(f.ctx, params))
		_, err = ms.CreateIsolatedSession(f.ctx, req)
		require.ErrorIs(t, err, types.ErrIsolatedSessionFunderNotAllowed)
	})

	t.Run("dust_funded_account_adopted_while_used_account_rejected", func(t *testing.T) {
		f, auth, bank := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)

		// Dust-funded BaseAccount (no pubkey, sequence 0) is safely adopted preserving AccountNumber.
		dustPriv := secp.PrivKeyFromBytes(bytes32(0x42))
		req, dustAcc := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, dustPriv, initialDeposit, adminReserve, nil)
		dustBase := authtypes.NewBaseAccount(dustAcc, nil, 77, 0)
		auth.SetAccount(f.ctx, dustBase)
		require.NoError(t, bank.setBalance(f.ctx, dustAcc, 123))

		_, err := ms.CreateIsolatedSession(f.ctx, req)
		require.NoError(t, err)
		adopted := auth.GetAccount(f.ctx, dustAcc)
		require.Equal(t, uint64(77), adopted.GetAccountNumber(), "existing account number must be preserved")
		require.NotNil(t, adopted.GetPubKey())
		require.Equal(t, uint64(123+adminReserve), bank.balance(f.ctx, dustAcc))

		// Existing account with pubkey set is rejected.
		usedPriv := secp.PrivKeyFromBytes(bytes32(0x43))
		reqUsed, usedAcc := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, usedPriv, initialDeposit, adminReserve, nil)
		auth.SetAccount(f.ctx, authtypes.NewBaseAccount(usedAcc, &ethsecp256k1.PubKey{Key: usedPriv.PubKey().SerializeCompressed()}, 88, 0))
		_, err = ms.CreateIsolatedSession(f.ctx, reqUsed)
		require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountAlreadyExists)

		// Existing account with nonzero sequence is rejected.
		seqPriv := secp.PrivKeyFromBytes(bytes32(0x44))
		reqSeq, seqAcc := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, seqPriv, initialDeposit, adminReserve, nil)
		auth.SetAccount(f.ctx, authtypes.NewBaseAccount(seqAcc, nil, 89, 1))
		_, err = ms.CreateIsolatedSession(f.ctx, reqSeq)
		require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountAlreadyExists)
	})

	t.Run("quota_shared_between_public_and_isolated_sessions", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		params, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		// Fixture already created 1 public session for f.owner; cap at 2.
		params.Session.MaxActiveSessionsPerAccount = 2
		require.NoError(t, f.keeper.Params.Set(f.ctx, params))

		isoPriv1 := secp.PrivKeyFromBytes(bytes32(0x45))
		req1, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv1, initialDeposit, adminReserve, nil)
		_, err = ms.CreateIsolatedSession(f.ctx, req1)
		require.NoError(t, err)

		// Third session (isolated or public) must hit ErrActiveSessionLimit.
		isoPriv2 := secp.PrivKeyFromBytes(bytes32(0x46))
		req2, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv2, initialDeposit, adminReserve, nil)
		_, err = ms.CreateIsolatedSession(f.ctx, req2)
		require.ErrorIs(t, err, types.ErrActiveSessionLimit)

		_, err = ms.CreateSession(f.ctx, &types.MsgCreateSession{
			SignerAddress:  f.owner,
			InitialBuilder: f.hub.builders[0],
			InitialDeposit: shared.NewAmount(initialDeposit),
		})
		require.ErrorIs(t, err, types.ErrActiveSessionLimit)
	})

	t.Run("rejects_bad_proof_wrong_reserve_and_wrong_refund", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x47))
		req, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)

		badSig := *req
		badSig.OwnerProofSignature = append([]byte(nil), req.OwnerProofSignature...)
		badSig.OwnerProofSignature[0] ^= 0x01
		_, err := ms.CreateIsolatedSession(f.ctx, &badSig)
		require.ErrorIs(t, err, types.ErrInvalidIsolatedOwnerProof)

		badReserve := *req
		badReserve.AdminReserve = shared.NewAmount(adminReserve + 1)
		_, err = ms.CreateIsolatedSession(f.ctx, &badReserve)
		require.ErrorIs(t, err, types.ErrInvalidAdminReserve)

		badRefund := *req
		badRefund.RefundTarget = types.SessionRefundTargetV1{
			Kind:        types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &types.SessionRefundTargetV1_AccountAddress{AccountAddress: f.hub.builders[0]},
		}
		_, err = ms.CreateIsolatedSession(f.ctx, &badRefund)
		require.ErrorIs(t, err, types.ErrInvalidRefundTarget)
	})
}

func TestIsolatedSessionGenesisRoundTrip(t *testing.T) {
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(1_000_000)

	f, _, _ := newIsolatedSessionFixture(t, adminReserve)
	ms := NewMsgServerImpl(f.keeper)
	isoPriv := secp.PrivKeyFromBytes(bytes32(0x51))
	req, isoOwnerAcc := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
	resp, err := ms.CreateIsolatedSession(f.ctx, req)
	require.NoError(t, err)

	exported, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Contains(t, exported.IsolatedOwnerAccounts, resp.OwnerAddress)

	// Missing isolated owner from IsolatedOwnerAccounts must fail genesis validation.
	broken := *exported
	broken.IsolatedOwnerAccounts = nil
	require.ErrorContains(t, broken.Validate(), "isolated_owner_accounts")

	// Import into a fresh keeper and verify state & indexes are restored.
	fresh := initInternalFixture(t)
	require.NoError(t, fresh.keeper.Params.Remove(fresh.ctx))
	fresh.keeper.hubKeeper = f.hub
	fresh.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(fresh.ctx).WithChainID("dispatch-test").WithBlockHeight(sdk.UnwrapSDKContext(f.ctx).BlockHeight() + 1))
	require.NoError(t, fresh.keeper.InitGenesis(fresh.ctx, *exported))

	isIso, err := fresh.keeper.IsIsolatedOwnerAccount(fresh.ctx, isoOwnerAcc)
	require.NoError(t, err)
	require.True(t, isIso)

	hasFunderIdx, err := fresh.keeper.SessionByFunderIndex.Has(fresh.ctx, types.NewSessionByFunderKey(f.ownerRaw, resp.SessionId))
	require.NoError(t, err)
	require.True(t, hasFunderIdx)

	stream, err := fresh.keeper.ReadStream(fresh.ctx, resp.SessionId)
	require.NoError(t, err)
	require.NotNil(t, stream.GetFunder())
	require.Equal(t, f.owner, stream.GetFunder().AccountAddress)
	require.NotNil(t, stream.GetRefundTarget())
	require.Equal(t, f.owner, stream.GetRefundTarget().GetAccountAddress())
}

func TestIsolatedSessionAuditRegressions(t *testing.T) {
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(1_000_000)

	t.Run("genesis_rejects_shield_streams_cross_isolated_refunds_public_owner_and_blocked_addrs", func(t *testing.T) {
		f, auth, bank := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x52))
		req, isoOwnerAcc := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
		resp, err := ms.CreateIsolatedSession(f.ctx, req)
		require.NoError(t, err)

		exported, err := f.keeper.ExportGenesis(f.ctx)
		require.NoError(t, err)

		// 1. SHIELD_POOL/SHIELD_NOTE stream rejected in Genesis.Validate().
		shieldGen := *exported
		shieldGen.Streams = append([]types.StreamState(nil), exported.Streams...)
		for i := range shieldGen.Streams {
			if shieldGen.Streams[i].OwnerUserAddress == resp.OwnerAddress {
				shieldGen.Streams[i].XFunder = &types.StreamState_Funder{
					Funder: &types.SessionFunderV1{Kind: types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL},
				}
				shieldGen.Streams[i].XRefundTarget = &types.StreamState_RefundTarget{
					RefundTarget: &types.SessionRefundTargetV1{
						Kind:        types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
						Destination: &types.SessionRefundTargetV1_NoteCommitment{NoteCommitment: bytes32(0xcc)},
					},
				}
			}
		}
		require.ErrorContains(t, shieldGen.Validate(), "unsupported funder kind")

		// 2. ACCOUNT isolated stream whose funder/refund_target is another isolated owner rejected.
		crossIso := *exported
		crossIso.IsolatedOwnerAccounts = append(append([]string(nil), exported.IsolatedOwnerAccounts...), f.owner)
		require.Error(t, crossIso.Validate())

		// 3. Public stream whose owner is in IsolatedOwnerAccounts rejected.
		pubIso := *exported
		pubIso.Streams = []types.StreamState{exported.Streams[0]} // public fixture stream owned by f.owner
		pubIso.IsolatedOwnerAccounts = []string{f.owner}
		require.ErrorContains(t, pubIso.Validate(), "public stream")

		// 4. BlockedAddr (e.g. fee_collector) in IsolatedOwnerAccounts rejected by InitGenesis.
		fresh := initInternalFixture(t)
		require.NoError(t, fresh.keeper.Params.Remove(fresh.ctx))
		fresh.keeper.hubKeeper = f.hub
		freshBank := &isolatedBankMock{
			dispatchTestBank: f.bank,
			blocked:          map[string]bool{string(isoOwnerAcc): true},
		}
		fresh.keeper.bankKeeper = freshBank
		fresh.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(fresh.ctx).WithChainID("dispatch-test").WithBlockHeight(sdk.UnwrapSDKContext(f.ctx).BlockHeight() + 1))
		require.ErrorContains(t, fresh.keeper.InitGenesis(fresh.ctx, *exported), "blocked")

		// 5. Non-BaseAccount or missing pubkey in authKeeper rejected by InitGenesis.
		fresh2 := initInternalFixture(t)
		require.NoError(t, fresh2.keeper.Params.Remove(fresh2.ctx))
		fresh2.keeper.hubKeeper = f.hub
		freshAuth := newIsolatedAuthStore()
		freshAuth.SetAccount(fresh2.ctx, authtypes.NewBaseAccount(isoOwnerAcc, nil, 9, 0))
		fresh2.keeper.authKeeper = freshAuth
		fresh2.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(fresh2.ctx).WithChainID("dispatch-test").WithBlockHeight(sdk.UnwrapSDKContext(f.ctx).BlockHeight() + 1))
		require.ErrorContains(t, fresh2.keeper.InitGenesis(fresh2.ctx, *exported), "ethsecp256k1")
		_ = auth
		_ = bank
	})

	t.Run("write_stream_enforces_immutable_isolation_fields", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x53))
		req, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
		resp, err := ms.CreateIsolatedSession(f.ctx, req)
		require.NoError(t, err)

		stream, err := f.keeper.ReadStream(f.ctx, resp.SessionId)
		require.NoError(t, err)
		mutated := stream
		mutated.XFunder = nil
		mutated.XRefundTarget = nil
		require.ErrorIs(t, f.keeper.WriteStream(f.ctx, resp.SessionId, mutated), types.ErrInvariantBroken)
	})

	t.Run("session_key_cannot_equal_funder_address", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x54))

		// CreateIsolatedSession rejects session_key == funder_address.
		badGrant := &types.SessionKeyGrantV1{
			SessionKey:   append([]byte(nil), f.ownerRaw...),
			ExpiryHeight: 600,
			SpendCap:     shared.NewAmount(500_000),
		}
		badReq, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, badGrant)
		_, err := ms.CreateIsolatedSession(f.ctx, badReq)
		require.ErrorIs(t, err, types.ErrSessionKeyInvalid)

		// Valid creation without session key succeeds, then UpdateSessionKey to funder_address is rejected.
		goodReq, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
		resp, err := ms.CreateIsolatedSession(f.ctx, goodReq)
		require.NoError(t, err)

		_, err = ms.UpdateSessionKey(f.ctx, &types.MsgUpdateSessionKey{
			SignerAddress: resp.OwnerAddress,
			SessionId:     resp.SessionId,
			Action:        &types.MsgUpdateSessionKey_Set{Set: badGrant},
		})
		require.ErrorIs(t, err, types.ErrSessionKeyInvalid)

		// Stream validation rejects both active and pending session_key == funder_address.
		stream, err := f.keeper.ReadStream(f.ctx, resp.SessionId)
		require.NoError(t, err)
		withActive := stream
		withActive.XSessionKey = &types.StreamState_SessionKey{SessionKey: append([]byte(nil), f.ownerRaw...)}
		withActive.SessionKeyExpiryHeight = 600
		withActive.SessionKeySetHeight = 1
		require.ErrorContains(t, types.ValidateStreamIsolatedFields(withActive), "funder_address")

		withPending := stream
		withPending.XPendingSessionKeyChange = &types.StreamState_PendingSessionKeyChange{
			PendingSessionKeyChange: &types.PendingSessionKeyChangeV1{
				Kind:            types.SessionKeyChangeKindV1_SESSION_KEY_CHANGE_KIND_V1_SET,
				EffectiveHeight: 100,
				XGrant:          &types.PendingSessionKeyChangeV1_Grant{Grant: badGrant},
			},
		}
		require.ErrorContains(t, types.ValidateStreamIsolatedFields(withPending), "funder_address")
	})

	t.Run("gas_reimbursement_skipped_for_isolated_owner_fee_payer", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x55))
		req, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
		resp, err := ms.CreateIsolatedSession(f.ctx, req)
		require.NoError(t, err)

		taskID := bytes32(0x77)
		txBytes := []byte("isolated-owner-paid-tx")
		sdkCtx := sdk.UnwrapSDKContext(f.ctx).WithTxBytes(txBytes)
		wctx := sdk.WrapSDKContext(sdkCtx)

		require.NoError(t, f.keeper.TaskBudget.Set(wctx, types.NewTaskKey(taskID), types.TaskBudgetState{
			TaskId:                           taskID,
			BudgetStatus:                     types.TaskBudgetStatus_TASK_BUDGET_STATUS_RESERVED,
			ReservedAmount:                   shared.NewAmount(500_000),
			OriginalReservedAmount:           shared.NewAmount(500_000),
			TxFeeReserveRemaining:            shared.NewAmount(100_000),
			GasReimbursedTotal:               shared.NewAmount(0),
			MaxReimbursementPerTxSnapshot:    shared.NewAmount(50_000),
			MaxReimbursementPerTaskSnapshot:  shared.NewAmount(100_000),
			MaxReimbursableFeePerGasSnapshot: types.FeePerGasRateV1{Numerator: 1, Denominator: 1},
			FeePolicyVersionSnapshot:         1,
		}))
		require.NoError(t, f.keeper.recordTaskGasReimbursementIntent(wctx, taskID, 0, types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_DISPATCH_RECORD))

		txHash := sha256Sum32(txBytes)
		require.NoError(t, f.keeper.ApplyTaskGasReimbursementIntents(wctx, txHash, resp.OwnerAddress, 21_000, 21_000))

		// Task reserve and reimbursed total must remain untouched; no receipt written.
		budget, err := f.keeper.TaskBudget.Get(wctx, types.NewTaskKey(taskID))
		require.NoError(t, err)
		require.Equal(t, shared.NewAmount(100_000), budget.TxFeeReserveRemaining)
		require.Equal(t, shared.NewAmount(0), budget.GasReimbursedTotal)
		require.Equal(t, uint32(0), budget.GasReimbursementCount)
	})

	t.Run("isolated_owner_cannot_collide_with_anchor_vote_key", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)

		// Pre-existing AnchorVoteKey vote_address cannot be adopted as an isolated owner.
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x56))
		req, isoOwnerAcc := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
		isoOwnerStr, err := f.keeper.addressCodec.BytesToString(isoOwnerAcc)
		require.NoError(t, err)
		require.NoError(t, f.keeper.AnchorVoteKey.Set(f.ctx, bytes20(0x99), types.AnchorVoteKeyState{
			ValidatorOperatorAddress: "trueopenvaloper1test",
			VoteAddress:              isoOwnerStr,
			Height:                   1,
		}))
		_, err = ms.CreateIsolatedSession(f.ctx, req)
		require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountAlreadyExists)
	})

	t.Run("genesis_funder_without_prior_tx_cannot_be_adopted_as_isolated_owner", func(t *testing.T) {
		f, auth, bank := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)

		// Unsigned funder key (no pubkey, seq 0, no SessionNonce) funded an isolated session via Genesis.
		unsignedFunderPriv := secp.PrivKeyFromBytes(bytes32(0x57))
		unsignedFunderPub := unsignedFunderPriv.PubKey().SerializeCompressed()
		_, unsignedFunderAcc, err := types.ParseIsolatedOwnerPubKey(unsignedFunderPub)
		require.NoError(t, err)
		unsignedFunderStr, err := f.keeper.addressCodec.BytesToString(unsignedFunderAcc)
		require.NoError(t, err)
		require.NoError(t, bank.setBalance(f.ctx, unsignedFunderAcc, 5_000_000))

		// Create an isolated session funded by unsignedFunderAcc, then simulate a genesis export/import
		// where unsignedFunderAcc has no auth pubkey, seq 0, and no SessionNonce.
		firstIsoPriv := secp.PrivKeyFromBytes(bytes32(0x58))
		firstReq, _ := buildIsolatedCreateRequest(t, f, unsignedFunderStr, unsignedFunderAcc, firstIsoPriv, initialDeposit, adminReserve, nil)
		_, err = ms.CreateIsolatedSession(f.ctx, firstReq)
		require.NoError(t, err)

		exported, err := f.keeper.ExportGenesis(f.ctx)
		require.NoError(t, err)
		fresh := initInternalFixture(t)
		require.NoError(t, fresh.keeper.Params.Remove(fresh.ctx))
		fresh.keeper.hubKeeper = f.hub
		fresh.keeper.authKeeper = newIsolatedAuthStore()
		freshBank := &isolatedBankMock{
			dispatchTestBank: dispatchTestBank{store: fresh.keeper.storeService},
			blocked:          map[string]bool{},
		}
		fresh.keeper.bankKeeper = freshBank
		fresh.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(fresh.ctx).WithChainID("dispatch-test").WithBlockHeight(sdk.UnwrapSDKContext(f.ctx).BlockHeight() + 1))
		require.NoError(t, fresh.keeper.InitGenesis(fresh.ctx, *exported))
		require.NoError(t, freshBank.setBalance(fresh.ctx, authtypes.NewModuleAddress(shared.TaskEscrowModuleName), 5_000_000))
		require.NoError(t, freshBank.setBalance(fresh.ctx, sdk.AccAddress(f.ownerRaw), 5_000_000))

		// Now another funder tries to adopt unsignedFunderAcc as a new isolated owner:
		// SessionByFunderIndex must block it so the original session's refund can never break EndBlock.
		freshMS := NewMsgServerImpl(fresh.keeper)
		adoptReq, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, unsignedFunderPriv, initialDeposit, adminReserve, nil)
		_, err = freshMS.CreateIsolatedSession(fresh.ctx, adoptReq)
		require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountAlreadyExists)

		// Once the original isolated session closes (balance=0, SessionByFunderIndex cleared),
		// adopting unsignedFunderAcc succeeds AND Genesis export/validate/re-import remains valid
		// during the closed stream's history retention window.
		var isoSessionID []byte
		var isoOwnerStr string
		for _, st := range exported.Streams {
			if st.GetFunder() != nil {
				isoSessionID = st.SessionId
				isoOwnerStr = st.OwnerUserAddress
				break
			}
		}
		require.NotEmpty(t, isoSessionID)
		closeResp, err := freshMS.WithdrawSession(fresh.ctx, &types.MsgWithdrawSession{
			SignerAddress: isoOwnerStr,
			SessionId:     isoSessionID,
			Action:        &types.MsgWithdrawSession_Close{Close: &types.CloseSessionV1{}},
		})
		require.NoError(t, err)
		fresh.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(fresh.ctx).WithBlockHeight(int64(closeResp.EffectiveHeight)))
		_, err = fresh.keeper.RunEndBlockDeadlineSweeps(fresh.ctx, closeResp.EffectiveHeight, 10)
		require.NoError(t, err)

		// Refresh balances for funder in fresh fixture and adopt unsignedFunderPriv now that stream is CLOSED.
		require.NoError(t, freshBank.setBalance(fresh.ctx, sdk.AccAddress(f.ownerRaw), 5_000_000))
		adoptReq2, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, unsignedFunderPriv, initialDeposit, adminReserve, nil)
		_, err = freshMS.CreateIsolatedSession(fresh.ctx, adoptReq2)
		require.NoError(t, err)
		exportedAfterClose, err := fresh.keeper.ExportGenesis(fresh.ctx)
		require.NoError(t, err)
		require.NoError(t, exportedAfterClose.Validate())
		_ = auth
	})

	t.Run("genesis_gas_reimbursement_fee_payer_cannot_be_isolated_or_adopted", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x59))
		req, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
		resp, err := ms.CreateIsolatedSession(f.ctx, req)
		require.NoError(t, err)

		exported, err := f.keeper.ExportGenesis(f.ctx)
		require.NoError(t, err)
		bad := *exported
		bad.TaskGasReimbursements = []types.TaskGasReimbursementV1{{
			TaskId:            bytes32(0x88),
			TxHash:            bytes32(0x89),
			ItemIndex:         0,
			ReimbursementKind: types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_DISPATCH_RECORD,
			FeePayer:          resp.OwnerAddress,
			GasBasis:          21_000,
			ActualFeePaid:     shared.NewAmount(21_000),
			NecessaryFee:      shared.NewAmount(21_000),
			ReimbursedAmount:  shared.NewAmount(21_000),
			FeePolicyVersion:  1,
			AcceptedHeight:    1,
		}}
		require.ErrorContains(t, bad.Validate(), "gas reimbursement fee_payer")

		// An unsigned address referenced by a retained TaskGasReimbursement cannot be adopted as an isolated owner.
		payerPriv := secp.PrivKeyFromBytes(bytes32(0x5a))
		payerPub := payerPriv.PubKey().SerializeCompressed()
		_, payerAcc, err := types.ParseIsolatedOwnerPubKey(payerPub)
		require.NoError(t, err)
		payerStr, err := f.keeper.addressCodec.BytesToString(payerAcc)
		require.NoError(t, err)
		taskKey := types.NewTaskKey(bytes32(0x8a))
		txHash := bytes32(0x8b)
		require.NoError(t, f.keeper.WriteGasReimbursement(f.ctx, types.NewTaskGasReimbursementKey(taskKey, txHash, 0), types.TaskGasReimbursementV1{
			TaskId:            bytes32(0x8a),
			TxHash:            txHash,
			ItemIndex:         0,
			ReimbursementKind: types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_DISPATCH_RECORD,
			FeePayer:          payerStr,
			GasBasis:          21_000,
			ActualFeePaid:     shared.NewAmount(21_000),
			NecessaryFee:      shared.NewAmount(21_000),
			ReimbursedAmount:  shared.NewAmount(21_000),
			FeePolicyVersion:  1,
			AcceptedHeight:    1,
		}))
		adoptPayerReq, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, payerPriv, initialDeposit, adminReserve, nil)
		_, err = ms.CreateIsolatedSession(f.ctx, adoptPayerReq)
		require.ErrorIs(t, err, types.ErrIsolatedOwnerAccountAlreadyExists)
	})

	t.Run("iterator_open_guard_panics_before_opening_when_gas_too_low", func(t *testing.T) {
		f, _, _ := newIsolatedSessionFixture(t, adminReserve)
		ms := NewMsgServerImpl(f.keeper)
		lowGasCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewGasMeter(100))
		require.Panics(t, func() {
			requireGasForIteratorOpen(sdk.WrapSDKContext(lowGasCtx), isolatedIteratorOpenMinGas)
		})
		okGasCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewGasMeter(10_000))
		require.NotPanics(t, func() {
			requireGasForIteratorOpen(sdk.WrapSDKContext(okGasCtx), isolatedIteratorOpenMinGas)
		})
		require.Equal(t, uint64(0), okGasCtx.GasMeter().GasConsumed())

		// Exercise the real CreateIsolatedSession -> ensureActiveSessionQuota path under
		// tight gas meters using independent fresh owner keys.
		isoPriv := secp.PrivKeyFromBytes(bytes32(0x5b))
		req, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv, initialDeposit, adminReserve, nil)
		measureCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewGasMeter(10_000_000))
		cacheCtx, _ := measureCtx.CacheContext()
		_, err := ms.CreateIsolatedSession(sdk.WrapSDKContext(cacheCtx), req)
		require.NoError(t, err)
		fullGas := cacheCtx.GasMeter().GasConsumed()
		require.Greater(t, fullGas, isolatedIteratorOpenMinGas)

		// 1. ownerIter guard trips iterator_open_guard when gas < 1024.
		require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "iterator_open_guard"}, func() {
			tightOwnerCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewGasMeter(isolatedIteratorOpenMinGas - 1))
			_ = f.keeper.ensureActiveSessionQuota(sdk.WrapSDKContext(tightOwnerCtx), f.ownerRaw, 4)
		})

		// 2. Pass through ownerIter cleanly and trip funderIter's iterator_open_guard
		//    precisely before opening SessionByFunderIndex.
		ownerScanCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewGasMeter(100_000))
		ownerIter, err := f.keeper.SessionByOwnerIndex.Iterate(sdk.WrapSDKContext(ownerScanCtx), collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](f.ownerRaw))
		require.NoError(t, err)
		for ; ownerIter.Valid(); ownerIter.Next() {
		}
		require.NoError(t, ownerIter.Close())
		ownerScanGas := ownerScanCtx.GasMeter().GasConsumed()
		require.Greater(t, ownerScanGas, uint64(0))

		// Set budget to ownerScanGas + (isolatedIteratorOpenMinGas - 1):
		// enough to pass ownerIter open guard (>= 1024) and finish ownerIter,
		// leaving strictly < 1024 remaining so funderIter trips iterator_open_guard.
		funderGuardBudget := ownerScanGas + isolatedIteratorOpenMinGas - 1
		tightFunderCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewGasMeter(funderGuardBudget))
		require.PanicsWithValue(t, storetypes.ErrorOutOfGas{Descriptor: "iterator_open_guard"}, func() {
			_ = f.keeper.ensureActiveSessionQuota(sdk.WrapSDKContext(tightFunderCtx), f.ownerRaw, 4)
		})
		require.GreaterOrEqual(t, tightFunderCtx.GasMeter().GasConsumed(), ownerScanGas,
			"ownerIter scan must complete before funderIter trips iterator_open_guard")

		isoPriv2 := secp.PrivKeyFromBytes(bytes32(0x5c))
		req2, _ := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, isoPriv2, initialDeposit, adminReserve, nil)
		tightCtx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewGasMeter(fullGas / 2))
		require.Panics(t, func() {
			_, _ = ms.CreateIsolatedSession(sdk.WrapSDKContext(tightCtx), req2)
		})
	})
}

func sha256Sum32(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func bytes20(b byte) []byte {
	out := make([]byte, 20)
	for i := range out {
		out[i] = b
	}
	return out
}

type mockShieldRefundCall struct {
	sessionID          []byte
	refundOwnerBinding []byte
	amount             uint64
	isFinalClose       bool
}

type mockShieldRefundHook struct {
	reservedPartial int
	calls           []mockShieldRefundCall
}

func (m *mockShieldRefundHook) ReserveShieldPartialWithdrawSlot(_ context.Context) error {
	m.reservedPartial++
	return nil
}

func (m *mockShieldRefundHook) ReleaseShieldPartialWithdrawSlot(_ context.Context) error {
	m.reservedPartial--
	return nil
}

func (m *mockShieldRefundHook) OnShieldSessionRefund(_ context.Context, sessionID []byte, refundOwnerBinding []byte, amount uint64, isFinalClose bool) error {
	m.calls = append(m.calls, mockShieldRefundCall{
		sessionID:          append([]byte(nil), sessionID...),
		refundOwnerBinding: append([]byte(nil), refundOwnerBinding...),
		amount:             amount,
		isFinalClose:       isFinalClose,
	})
	return nil
}

func buildShieldedIsolatedCreateRequest(
	t *testing.T,
	f *dispatchFixture,
	ownerPriv *secp.PrivateKey,
	deposit, reserve uint64,
	refundBinding []byte,
) (types.ShieldedSessionCreateRequest, sdk.AccAddress) {
	t.Helper()
	pubBytes := ownerPriv.PubKey().SerializeCompressed()
	_, ownerAcc, err := types.ParseIsolatedOwnerPubKey(pubBytes)
	require.NoError(t, err)
	builderRaw, err := f.keeper.addressCodec.StringToBytes(f.hub.builders[0])
	require.NoError(t, err)
	proof := signIsolatedOwnerProof(t, ownerPriv, types.IsolatedSessionOwnerProofInput{
		ChainID:        sdk.UnwrapSDKContext(f.ctx).ChainID(),
		OwnerPubkey:    pubBytes,
		OwnerAddress:   ownerAcc,
		FunderKind:     types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		FunderAccount:  nil,
		RefundKind:     types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
		RefundTarget:   refundBinding,
		InitialBuilder: builderRaw,
		InitialDeposit: deposit,
		AdminReserve:   reserve,
	})
	return types.ShieldedSessionCreateRequest{
		OwnerPubkey:         pubBytes,
		OwnerProofSignature: proof,
		InitialBuilder:      f.hub.builders[0],
		InitialDeposit:      shared.NewAmount(deposit),
		AdminReserve:        shared.NewAmount(reserve),
		RefundOwnerBinding:  refundBinding,
	}, ownerAcc
}

func TestShieldedIsolatedSessionCanonicalReserveAndTerminalSweep(t *testing.T) {
	const adminReserve = uint64(50_000)
	const initialDeposit = uint64(1_000_000)

	f, _, bank := newIsolatedSessionFixture(t, adminReserve)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.IsolatedSession.IsolatedSessionFunderTypes = []types.SessionFunderKindV1{
		types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
	}
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))

	hook := &mockShieldRefundHook{}
	f.keeper.SetShieldRefundHook(hook)
	shieldPoolMod := authtypes.NewModuleAddress(shared.ShieldPoolModuleName)
	taskEscrowMod := authtypes.NewModuleAddress(shared.TaskEscrowModuleName)
	feeCollectorMod := authtypes.NewModuleAddress(authtypes.FeeCollectorName)
	require.NoError(t, bank.setBalance(f.ctx, shieldPoolMod, 10_000_000))

	// 1. Canonical admin_reserve anti-fingerprinting: > min, < min, and 0 are rejected even with valid owner signatures.
	refundBinding := bytes32(0xa1)
	for _, badReserve := range []uint64{0, adminReserve - 1, adminReserve + 1, adminReserve * 2} {
		priv := secp.PrivKeyFromBytes(bytes32(byte(0x70 + badReserve%7)))
		badReq, _ := buildShieldedIsolatedCreateRequest(t, f, priv, initialDeposit, badReserve, refundBinding)
		_, _, err := f.keeper.ValidateCreateShieldedIsolatedSession(f.ctx, badReq)
		require.ErrorIs(t, err, types.ErrInvalidAdminReserve, "admin_reserve=%d must be rejected", badReserve)
		_, err = f.keeper.CreateShieldedIsolatedSession(f.ctx, badReq)
		require.ErrorIs(t, err, types.ErrInvalidAdminReserve, "admin_reserve=%d must be rejected", badReserve)
	}

	// 2. Scoped context bypass IsIsolatedReserveSweepAllowed checks exact (fromAddr == allowedOwner && toAddr == taskEscrow).
	sampleOwner := sdk.AccAddress(bytes20(0x31))
	otherOwner := sdk.AccAddress(bytes20(0x32))
	require.False(t, IsIsolatedReserveSweepAllowed(f.ctx, sampleOwner, taskEscrowMod, taskEscrowMod))
	scopedCtx := withIsolatedReserveSweepAllowance(f.ctx, sampleOwner)
	require.True(t, IsIsolatedReserveSweepAllowed(scopedCtx, sampleOwner, taskEscrowMod, taskEscrowMod))
	require.False(t, IsIsolatedReserveSweepAllowed(scopedCtx, otherOwner, taskEscrowMod, taskEscrowMod))
	require.False(t, IsIsolatedReserveSweepAllowed(scopedCtx, sampleOwner, feeCollectorMod, taskEscrowMod))
	require.False(t, IsIsolatedReserveSweepAllowed(sdk.UnwrapSDKContext(scopedCtx), otherOwner, taskEscrowMod, taskEscrowMod))
	require.True(t, IsIsolatedReserveSweepAllowed(sdk.UnwrapSDKContext(scopedCtx), sampleOwner, taskEscrowMod, taskEscrowMod))

	// 3. Shielded session WithdrawSession(CLOSE) sweeps partial unused admin_reserve into OnShieldSessionRefund.
	ms := NewMsgServerImpl(f.keeper)
	shieldPriv1 := secp.PrivKeyFromBytes(bytes32(0x81))
	req1, ownerAcc1 := buildShieldedIsolatedCreateRequest(t, f, shieldPriv1, initialDeposit, adminReserve, refundBinding)
	_, _, err = f.keeper.ValidateCreateShieldedIsolatedSession(f.ctx, req1)
	require.NoError(t, err)
	created1, err := f.keeper.CreateShieldedIsolatedSession(f.ctx, req1)
	require.NoError(t, err)
	require.Equal(t, adminReserve, bank.balance(f.ctx, ownerAcc1))
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))

	// Simulate 12,000 spent on tx fees -> 38,000 remaining in ownerAcc1.
	const feeSpent = uint64(12_000)
	const remainingReserve = adminReserve - feeSpent
	require.NoError(t, bank.SendCoinsFromAccountToModule(
		f.ctx,
		ownerAcc1,
		authtypes.FeeCollectorName,
		sdk.NewCoins(sdk.NewInt64Coin(dispatchTestDenom, int64(feeSpent))),
	))
	require.Equal(t, remainingReserve, bank.balance(f.ctx, ownerAcc1))

	poolBeforeClose := bank.balance(f.ctx, shieldPoolMod)
	closeResp, err := ms.WithdrawSession(f.ctx, &types.MsgWithdrawSession{
		SignerAddress: created1.OwnerAddress,
		SessionId:     created1.SessionID,
		Action:        &types.MsgWithdrawSession_Close{Close: &types.CloseSessionV1{}},
	})
	require.NoError(t, err)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(closeResp.EffectiveHeight)))
	_, err = f.keeper.RunEndBlockDeadlineSweeps(f.ctx, closeResp.EffectiveHeight, 10)
	require.NoError(t, err)

	require.Equal(t, uint64(0), bank.balance(f.ctx, ownerAcc1))
	require.Equal(t, poolBeforeClose+initialDeposit+remainingReserve, bank.balance(f.ctx, shieldPoolMod))
	require.Len(t, hook.calls, 1)
	require.Equal(t, initialDeposit+remainingReserve, hook.calls[0].amount)
	require.True(t, hook.calls[0].isFinalClose)
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))

	// 4. IDLE -> CLOSED lifecycle TTL sweep when stream.Balance == 0 ALSO sweeps unused admin_reserve
	//    for both ACCOUNT-funded and SHIELD_POOL-funded isolated sessions!
	shieldPriv2 := secp.PrivKeyFromBytes(bytes32(0x82))
	req2, ownerAcc2 := buildShieldedIsolatedCreateRequest(t, f, shieldPriv2, initialDeposit, adminReserve, refundBinding)
	created2, err := f.keeper.CreateShieldedIsolatedSession(f.ctx, req2)
	require.NoError(t, err)

	accPriv2 := secp.PrivKeyFromBytes(bytes32(0x83))
	accReq2, accOwner2 := buildIsolatedCreateRequest(t, f, f.owner, f.ownerRaw, accPriv2, initialDeposit, adminReserve, nil)
	accCreated2, err := ms.CreateIsolatedSession(f.ctx, accReq2)
	require.NoError(t, err)

	// Drain session balances via partial AMOUNT withdrawal while leaving admin_reserve untouched in owner accounts.
	w1, err := ms.WithdrawSession(f.ctx, &types.MsgWithdrawSession{
		SignerAddress: created2.OwnerAddress,
		SessionId:     created2.SessionID,
		Action:        &types.MsgWithdrawSession_Amount{Amount: &types.WithdrawAmountV1{Amount: shared.NewAmount(initialDeposit)}},
	})
	require.NoError(t, err)
	w2, err := ms.WithdrawSession(f.ctx, &types.MsgWithdrawSession{
		SignerAddress: accCreated2.OwnerAddress,
		SessionId:     accCreated2.SessionId,
		Action:        &types.MsgWithdrawSession_Amount{Amount: &types.WithdrawAmountV1{Amount: shared.NewAmount(initialDeposit)}},
	})
	require.NoError(t, err)
	effH := max(w1.EffectiveHeight, w2.EffectiveHeight)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(effH)))
	_, err = f.keeper.RunEndBlockDeadlineSweeps(f.ctx, effH, 10)
	require.NoError(t, err)
	require.Len(t, hook.calls, 2) // partial withdraw recorded on hook.calls[1]
	require.False(t, hook.calls[1].isFinalClose)
	require.Equal(t, initialDeposit, hook.calls[1].amount)

	// Advance to IDLE due height, mark both IDLE, then advance to CLOSE due height (with Balance == 0!).
	idleH := effH + params.Session.SessionIdleTtlBlocks + 1
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(idleH)))
	_, err = f.keeper.SweepExpiredSessionLifecycle(f.ctx, idleH, 10)
	require.NoError(t, err)

	poolBeforeTTLClose := bank.balance(f.ctx, shieldPoolMod)
	funderBeforeTTLClose := bank.balance(f.ctx, sdk.AccAddress(f.ownerRaw))
	closeH := effH + params.Session.SessionCloseTtlBlocks + 1
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(closeH)))
	lifeRes, err := f.keeper.SweepExpiredSessionLifecycle(f.ctx, closeH, 10)
	require.NoError(t, err)
	require.GreaterOrEqual(t, lifeRes.ClosedCount, uint64(2))

	require.Equal(t, uint64(0), bank.balance(f.ctx, ownerAcc2))
	require.Equal(t, uint64(0), bank.balance(f.ctx, accOwner2))
	require.Equal(t, poolBeforeTTLClose+adminReserve, bank.balance(f.ctx, shieldPoolMod))
	require.Equal(t, funderBeforeTTLClose+adminReserve, bank.balance(f.ctx, sdk.AccAddress(f.ownerRaw)))
	require.Len(t, hook.calls, 3)
	require.Equal(t, adminReserve, hook.calls[2].amount)
	require.True(t, hook.calls[2].isFinalClose)
	require.NoError(t, f.keeper.EnsureEscrowReservedInvariant(f.ctx))
}
