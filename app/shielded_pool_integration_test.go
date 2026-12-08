package app

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"cosmossdk.io/log"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/consensys/gnark-crypto/ecc/bn254"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	sdk "github.com/cosmos/cosmos-sdk/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	shieldkeeper "github.com/TrueOpen/node/x/shield/keeper"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// makeTestGroth16Circuit builds a deterministic BN254 Groth16 verifying key and
// helper prover function whose proofs satisfy the real pairing equation
// e(A, B) == e(alpha, beta) * e(vk_x, gamma) * e(C, delta) for any statement.
func makeTestGroth16Circuit(
	t *testing.T,
	version uint32,
	kind shieldtypes.ShieldCircuitKindV1,
	inCount, outCount uint32,
	activatedHeight uint64,
) (shieldtypes.ShieldCircuitRecordV1, func([]fr.Element) []byte) {
	t.Helper()
	pubCount, err := shieldtypes.ExpectedPublicInputCount(kind, inCount, outCount)
	require.NoError(t, err)

	_, _, g1Gen, g2Gen := bn254.Generators()
	alphaS := big.NewInt(int64(100 + version*7 + 1))
	betaS := big.NewInt(int64(100 + version*7 + 2))
	gammaS := big.NewInt(int64(100 + version*7 + 3))
	deltaS := big.NewInt(int64(100 + version*7 + 5))

	vk := &shieldtypes.VerifyingKey{
		IC: make([]bn254.G1Affine, pubCount+1),
	}
	vk.Alpha.ScalarMultiplication(&g1Gen, alphaS)
	vk.Beta.ScalarMultiplication(&g2Gen, betaS)
	vk.Gamma.ScalarMultiplication(&g2Gen, gammaS)
	vk.Delta.ScalarMultiplication(&g2Gen, deltaS)

	icScalars := make([]uint64, pubCount+1)
	for i := range icScalars {
		icScalars[i] = uint64(300 + int(version)*31 + i)
		vk.IC[i].ScalarMultiplication(&g1Gen, big.NewInt(int64(icScalars[i])))
	}
	vkBytes := shieldtypes.MarshalVK(vk)
	vkHash := sha256.Sum256(vkBytes)

	rec := shieldtypes.ShieldCircuitRecordV1{
		CircuitVersion:   version,
		Kind:             kind,
		ProofSystem:      shieldtypes.ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
		InputCount:       inCount,
		OutputCount:      outCount,
		PublicInputCount: pubCount,
		Status:           shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
		VerifyingKey:     vkBytes,
		VerifyingKeyHash: vkHash[:],
		ActivatedHeight:  activatedHeight,
	}

	prove := func(inputs []fr.Element) []byte {
		require.Len(t, inputs, int(pubCount))
		var vkXScalar fr.Element
		vkXScalar.SetUint64(icScalars[0])
		for i, inp := range inputs {
			var c, term fr.Element
			c.SetUint64(icScalars[i+1])
			term.Mul(&c, &inp)
			vkXScalar.Add(&vkXScalar, &term)
		}
		aFr := fr.NewElement(73)
		bFr := fr.NewElement(79)
		var ab, alphaFr, betaFr, gammaFr, deltaFr, alphaBeta, vkXGamma, num, cFr fr.Element
		alphaFr.SetBigInt(alphaS)
		betaFr.SetBigInt(betaS)
		gammaFr.SetBigInt(gammaS)
		deltaFr.SetBigInt(deltaS)

		ab.Mul(&aFr, &bFr)
		alphaBeta.Mul(&alphaFr, &betaFr)
		vkXGamma.Mul(&vkXScalar, &gammaFr)
		num.Sub(&ab, &alphaBeta)
		num.Sub(&num, &vkXGamma)
		cFr.Div(&num, &deltaFr)

		var aBig, bBig, cBig big.Int
		aFr.BigInt(&aBig)
		bFr.BigInt(&bBig)
		cFr.BigInt(&cBig)

		var proof shieldtypes.Proof
		proof.A.ScalarMultiplication(&g1Gen, &aBig)
		proof.B.ScalarMultiplication(&g2Gen, &bBig)
		proof.C.ScalarMultiplication(&g1Gen, &cBig)
		return shieldtypes.EncodeProof(proof)
	}
	return rec, prove
}

func mustFr(t *testing.T, b []byte) fr.Element {
	t.Helper()
	el, err := shieldtypes.ValidateCanonicalFrBytes(b)
	require.NoError(t, err)
	return el
}

func makeTestFr(tag byte) []byte {
	out := bytes.Repeat([]byte{tag}, 32)
	out[0] &= 0x1f
	return out
}

func TestShieldedPoolEndToEndLifecycle(t *testing.T) {
	depositorAddr, depositorAcc := makeSigner(t, 11)
	_, otherAcc := makeSigner(t, 12)

	db := dbm.NewMemDB()
	defer db.Close()
	application := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(),
		baseapp.SetChainID(SimAppChainID))
	stateBytes, valHash := buildMinimalGenesis(t, application, depositorAcc, otherAcc)
	initChainAndCommit(t, application, stateBytes, valHash)

	height := application.LastBlockHeight() + 1
	ctx := application.NewContextLegacy(true, cmtproto.Header{Height: height, ChainID: SimAppChainID})
	builderAddr := seedSessionBuilder(t, application, ctx)
	builderRaw, err := sdk.AccAddressFromBech32(builderAddr)
	require.NoError(t, err)

	denom := application.HubKeeper.GetHubParams(ctx).BusinessDenom
	authorityStr := application.ShieldKeeper.GetAuthority()

	// Enable isolated sessions with SHIELD_POOL funder in x/task.
	taskMS := taskkeeper.NewMsgServerImpl(application.TaskKeeper)
	tParams, err := application.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	tMeta, err := application.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	const adminReserve = uint64(50_000)
	tParams.SchemaVersion = tasktypes.TaskParamsSchemaVersionV2
	withdrawDelay := int64(tParams.Session.SessionWithdrawDelayBlocks)
	tParams.IsolatedSession = tasktypes.IsolatedSessionParamsV1{
		IsolatedSessionEnabled: true,
		IsolatedSessionFunderTypes: []tasktypes.SessionFunderKindV1{
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		},
		IsolatedSessionAdminReserve: shared.NewAmount(adminReserve),
	}
	_, err = taskMS.UpdateTaskParams(ctx, &tasktypes.MsgUpdateTaskParams{
		Authority:       authorityStr,
		ExpectedVersion: tMeta.ParamsVersion,
		Params:          tParams,
	})
	require.NoError(t, err)

	// Register Groth16 BN254 circuits for all 4 kinds.
	cCreate, proveCreate := makeTestGroth16Circuit(t, 1, shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION, 1, 1, uint64(height))
	cDeposit, proveDeposit := makeTestGroth16Circuit(t, 2, shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION, 1, 1, uint64(height))
	cMerge, proveMerge := makeTestGroth16Circuit(t, 3, shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT, 2, 2, uint64(height))
	cWithdraw, proveWithdraw := makeTestGroth16Circuit(t, 4, shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW, 1, 1, uint64(height))
	for _, rec := range []shieldtypes.ShieldCircuitRecordV1{cCreate, cDeposit, cMerge, cWithdraw} {
		require.NoError(t, application.ShieldKeeper.RegisterCircuit(ctx, rec))
	}

	shieldMS := shieldkeeper.NewMsgServerImpl(application.ShieldKeeper)
	shieldQS := shieldkeeper.NewQueryServerImpl(application.ShieldKeeper)

	// Configure shield params with caps and min note age = 1 to test root window rules.
	sParamsResp, err := shieldQS.Params(ctx, &shieldtypes.QueryShieldParamsRequest{})
	require.NoError(t, err)
	sParams := sParamsResp.Params
	sParams.ShieldMinNoteAgeBlocks = 1
	sParams.ShieldRootHistoryBlocks = 10
	sParams.ShieldPoolCap = shared.NewAmount(200_000_000)
	sParams.ShieldDepositCapPerAddress = shared.NewAmount(150_000_000)
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       authorityStr,
		ExpectedVersion: sParamsResp.Meta.ParamsVersion,
		Params:          sParams,
	})
	require.NoError(t, err)

	// Derive depositor shielded keys.
	sk := bytes.Repeat([]byte{0x07}, 32)
	pk, err := shieldtypes.DeriveSpendPK(sk)
	require.NoError(t, err)
	nk, err := shieldtypes.DeriveNullifierKey(sk)
	require.NoError(t, err)

	rho0 := bytes.Repeat([]byte{0x11}, 32)
	noteSecret0, err := shieldtypes.DeriveNoteSecret(pk, rho0)
	require.NoError(t, err)

	// 1. Deposit invalid denomination -> rejected.
	_, err = shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
		DepositorAddress:     depositorAddr.String(),
		Amount:               shared.NewAmount(3_000_000),
		NoteSecretCommitment: noteSecret0,
	})
	require.ErrorIs(t, err, shieldtypes.ErrInvalidDenomination)

	// 2. Deposit 10_000_000 (leaf 0) and 10_000_000 (leaf 1).
	dep0Resp, err := shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
		DepositorAddress:     depositorAddr.String(),
		Amount:               shared.NewAmount(10_000_000),
		NoteSecretCommitment: noteSecret0,
		EncryptedMemo:        []byte("memo-dep-0"),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(0), dep0Resp.LeafIndex)

	rho1 := bytes.Repeat([]byte{0x12}, 32)
	noteSecret1, err := shieldtypes.DeriveNoteSecret(pk, rho1)
	require.NoError(t, err)
	dep1Resp, err := shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
		DepositorAddress:     depositorAddr.String(),
		Amount:               shared.NewAmount(10_000_000),
		NoteSecretCommitment: noteSecret1,
		EncryptedMemo:        []byte("memo-dep-1"),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), dep1Resp.LeafIndex)

	// Check Query.Notes pagination & Query.MerkleProof (current + historical prefix at_leaf_count=1).
	page1, err := shieldQS.Notes(ctx, &shieldtypes.QueryShieldNotesRequest{
		FromLeafIndex: 0,
		Page:          shared.QueryPageRequestV1{Limit: 1},
	})
	require.NoError(t, err)
	require.Len(t, page1.Notes, 1)
	require.NotEmpty(t, page1.Page.NextPageToken)

	page2, err := shieldQS.Notes(ctx, &shieldtypes.QueryShieldNotesRequest{
		FromLeafIndex: 0,
		Page:          shared.QueryPageRequestV1{Limit: 10, PageToken: page1.Page.NextPageToken},
	})
	require.NoError(t, err)
	require.Len(t, page2.Notes, 1)
	require.Equal(t, uint64(1), page2.Notes[0].LeafIndex)
	require.Empty(t, page2.Page.NextPageToken)

	histProof, err := shieldQS.MerkleProof(ctx, &shieldtypes.QueryShieldMerkleProofRequest{
		LeafIndex:    0,
		XAtLeafCount: &shieldtypes.QueryShieldMerkleProofRequest_AtLeafCount{AtLeafCount: 1},
	})
	require.NoError(t, err)
	require.Equal(t, dep0Resp.NewRoot, histProof.Root)
	require.Len(t, histProof.PathElements, 32)

	// Root is too young at the same block height (min_note_age_blocks == 1).
	rootHist, err := shieldQS.RootHistory(ctx, &shieldtypes.QueryShieldRootHistoryRequest{Root: dep1Resp.NewRoot})
	require.NoError(t, err)
	require.True(t, rootHist.Known)
	require.False(t, rootHist.Spendable)

	// Advance by 1 block -> root becomes spendable!
	ctx = ctx.WithBlockHeight(height + 1)
	rootHist, err = shieldQS.RootHistory(ctx, &shieldtypes.QueryShieldRootHistoryRequest{Root: dep1Resp.NewRoot})
	require.NoError(t, err)
	require.True(t, rootHist.Spendable)

	// 3. CreateShieldedSession spending leaf 0 (10_000_000 = 1_000_000 initial_deposit + 50_000 admin_reserve + 10_000 relay_fee + 8_940_000 change).
	ownerPriv := secp.PrivKeyFromBytes(bytes.Repeat([]byte{0x61}, 32))
	ownerPubBytes := ownerPriv.PubKey().SerializeCompressed()
	_, ownerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(ownerPubBytes)
	require.NoError(t, err)

	rhoRefund := bytes.Repeat([]byte{0x21}, 32)
	refundNoteSecret, err := shieldtypes.DeriveNoteSecret(pk, rhoRefund)
	require.NoError(t, err)
	refundOwnerBinding, err := shieldtypes.DeriveOwnerBinding(depositorAddr, refundNoteSecret)
	require.NoError(t, err)

	rhoChange0 := makeTestFr(0x31)
	changeSecret0, err := shieldtypes.DeriveNoteSecret(pk, rhoChange0)
	require.NoError(t, err)
	changeOwnerBinding0, err := shieldtypes.DeriveOwnerBinding(depositorAddr, changeSecret0)
	require.NoError(t, err)
	changeCm0, err := shieldtypes.DeriveNoteCommitment(8_940_000, changeOwnerBinding0, nil)
	require.NoError(t, err)

	ownerDigest, err := tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
		ChainID:        SimAppChainID,
		OwnerPubkey:    ownerPubBytes,
		OwnerAddress:   ownerAcc,
		FunderKind:     tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		FunderAccount:  nil,
		RefundKind:     tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
		RefundTarget:   refundOwnerBinding,
		InitialBuilder: builderRaw,
		InitialDeposit: 1_000_000,
		AdminReserve:   adminReserve,
	})
	require.NoError(t, err)
	ownerSig := append([]byte(nil), ecdsa.SignCompact(ownerPriv, ownerDigest[:], false)[1:]...)

	nf0, err := shieldtypes.DeriveNullifier(nk, rho0, 0)
	require.NoError(t, err)
	_, bindCreateFr, err := shieldtypes.ShieldCreateSessionBindingV1(shieldtypes.ShieldCreateSessionBindingInput{
		ChainID:             SimAppChainID,
		CircuitVersion:      1,
		RelayerAddress:      builderRaw,
		OwnerPubkey:         ownerPubBytes,
		InitialBuilder:      builderRaw,
		RefundOwnerBinding:  refundOwnerBinding,
		InitialDeposit:      1_000_000,
		AdminReserve:        adminReserve,
		RelayFee:            10_000,
		ChangeCommitment:    changeCm0,
		ChangeEncryptedMemo: []byte("memo-change-0"),
		RefundEncryptedMemo: []byte("memo-refund-session"),
	})
	require.NoError(t, err)

	createProof := proveCreate([]fr.Element{
		mustFr(t, dep1Resp.NewRoot),
		mustFr(t, nf0),
		shieldtypes.Uint64ToFr(1_000_000),
		shieldtypes.Uint64ToFr(adminReserve),
		shieldtypes.Uint64ToFr(10_000),
		mustFr(t, changeCm0),
		mustFr(t, refundOwnerBinding),
		mustFr(t, bindCreateFr),
	})

	createResp, err := shieldMS.CreateShieldedSession(ctx, &shieldtypes.MsgCreateShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      1,
		Proof:               createProof,
		MerkleRoot:          dep1Resp.NewRoot,
		Nullifiers:          [][]byte{nf0},
		ChangeCommitment:    changeCm0,
		RefundOwnerBinding:  refundOwnerBinding,
		OwnerPubkey:         ownerPubBytes,
		OwnerProofSignature: ownerSig,
		InitialDeposit:      shared.NewAmount(1_000_000),
		AdminReserve:        shared.NewAmount(adminReserve),
		RelayFee:            shared.NewAmount(10_000),
		InitialBuilder:      builderAddr,
		ChangeEncryptedMemo: []byte("memo-change-0"),
		RefundEncryptedMemo: []byte("memo-refund-session"),
	})
	require.NoError(t, err)
	require.Equal(t, ownerAcc.String(), createResp.OwnerAddress)
	require.Equal(t, uint64(2), createResp.GetChangeLeafIndex())
	require.Equal(t, adminReserve, application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64())

	// Double-spending nf0 must be rejected.
	_, err = shieldMS.CreateShieldedSession(ctx, &shieldtypes.MsgCreateShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      1,
		Proof:               createProof,
		MerkleRoot:          dep1Resp.NewRoot,
		Nullifiers:          [][]byte{nf0},
		ChangeCommitment:    changeCm0,
		RefundOwnerBinding:  refundOwnerBinding,
		OwnerPubkey:         ownerPubBytes,
		OwnerProofSignature: ownerSig,
		InitialDeposit:      shared.NewAmount(1_000_000),
		AdminReserve:        shared.NewAmount(adminReserve),
		RelayFee:            shared.NewAmount(10_000),
		InitialBuilder:      builderAddr,
		ChangeEncryptedMemo: []byte("memo-change-0"),
		RefundEncryptedMemo: []byte("memo-refund-session"),
	})
	require.ErrorIs(t, err, shieldtypes.ErrNullifierAlreadySpent)

	// Ordinary MsgDepositSession MUST reject SHIELD_POOL session.
	_, err = taskMS.DepositSession(ctx, &tasktypes.MsgDepositSession{
		SignerAddress: ownerAcc.String(),
		SessionId:     createResp.SessionId,
		Amount:        shared.NewAmount(1_000_000),
	})
	require.ErrorIs(t, err, tasktypes.ErrIsolatedSessionFunderNotAllowed)

	// 4. DepositShieldedSession spending leaf 1 (10_000_000 = 1_000_000 top-up + 10_000 relay_fee + 8_990_000 change -> leaf 3).
	ctx = ctx.WithBlockHeight(height + 2)
	nf1, err := shieldtypes.DeriveNullifier(nk, rho1, 1)
	require.NoError(t, err)
	rhoChange1 := makeTestFr(0x32)
	changeSecret1, err := shieldtypes.DeriveNoteSecret(pk, rhoChange1)
	require.NoError(t, err)
	changeOwnerBinding1, err := shieldtypes.DeriveOwnerBinding(depositorAddr, changeSecret1)
	require.NoError(t, err)
	changeCm1, err := shieldtypes.DeriveNoteCommitment(8_990_000, changeOwnerBinding1, nil)
	require.NoError(t, err)

	_, bindDepFr, err := shieldtypes.ShieldDepositSessionBindingV1(shieldtypes.ShieldDepositSessionBindingInput{
		ChainID:             SimAppChainID,
		CircuitVersion:      2,
		RelayerAddress:      builderRaw,
		SessionID:           createResp.SessionId,
		RefundOwnerBinding:  refundOwnerBinding,
		DepositAmount:       1_000_000,
		RelayFee:            10_000,
		ChangeCommitment:    changeCm1,
		ChangeEncryptedMemo: []byte("memo-change-1"),
	})
	require.NoError(t, err)
	depSessProof := proveDeposit([]fr.Element{
		mustFr(t, createResp.NewRoot),
		mustFr(t, nf1),
		shieldtypes.Uint64ToFr(1_000_000),
		shieldtypes.Uint64ToFr(10_000),
		mustFr(t, changeCm1),
		mustFr(t, refundOwnerBinding),
		mustFr(t, bindDepFr),
	})
	depSessResp, err := shieldMS.DepositShieldedSession(ctx, &shieldtypes.MsgDepositShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      2,
		Proof:               depSessProof,
		MerkleRoot:          createResp.NewRoot,
		Nullifiers:          [][]byte{nf1},
		ChangeCommitment:    changeCm1,
		SessionId:           createResp.SessionId,
		DepositAmount:       shared.NewAmount(1_000_000),
		RelayFee:            shared.NewAmount(10_000),
		ChangeEncryptedMemo: []byte("memo-change-1"),
	})
	require.NoError(t, err)
	require.Equal(t, "2000000", depSessResp.Balance.AtomicUnits)
	require.Equal(t, uint64(3), depSessResp.GetChangeLeafIndex())

	// 5. Partial withdrawal (AMOUNT = 500_000) through REAL MsgServiceRouter (verifying
	//    AppModule's TaskKeeper sees the wired ShieldRefundHook) -> reserves 1 partial
	//    withdraw leaf slot and returns to shield pool even while shield_paused == true!
	withdrawHandler := application.MsgServiceRouter().Handler(&tasktypes.MsgWithdrawSession{})
	require.NotNil(t, withdrawHandler)
	_, err = withdrawHandler(ctx, &tasktypes.MsgWithdrawSession{
		SignerAddress: ownerAcc.String(),
		SessionId:     createResp.SessionId,
		Action: &tasktypes.MsgWithdrawSession_Amount{
			Amount: &tasktypes.WithdrawAmountV1{Amount: shared.NewAmount(500_000)},
		},
	})
	require.NoError(t, err)
	reservedPartial, err := application.ShieldKeeper.ReservedPartialWithdrawSlots.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), reservedPartial, "partial SHIELD_NOTE withdraw must reserve a leaf slot")
	require.NoError(t, application.EnsureCrossModuleReferences(ctx))

	// Pause shielded pool and verify new deposits are rejected while returning refunds still succeed!
	sParams.ShieldPaused = true
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       authorityStr,
		ExpectedVersion: 2,
		Params:          sParams,
	})
	require.NoError(t, err)
	_, err = shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
		DepositorAddress:     depositorAddr.String(),
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: noteSecret0,
	})
	require.ErrorIs(t, err, shieldtypes.ErrShieldPaused)

	// Advance to withdrawal effective height and run task + shield EndBlockers!
	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + withdrawDelay)
	_, err = application.TaskKeeper.RunEndBlockDeadlineSweeps(ctx, uint64(ctx.BlockHeight()), 10)
	require.NoError(t, err)
	require.NoError(t, application.ShieldKeeper.EndBlocker(ctx))

	// Verify refund leaf 4 was inserted with deterministic salt(payout_seq=1), refund_provenance, and refund_encrypted_memo!
	leaf4Resp, err := shieldQS.Note(ctx, &shieldtypes.QueryShieldNoteRequest{LeafIndex: 4})
	require.NoError(t, err)
	_, salt1, err := shieldtypes.ShieldRefundSaltV1(SimAppChainID, createResp.SessionId, 1)
	require.NoError(t, err)
	wantRefundCm1, err := shieldtypes.DeriveNoteCommitment(500_000, refundOwnerBinding, salt1)
	require.NoError(t, err)
	require.Equal(t, wantRefundCm1, leaf4Resp.Note.NoteCommitment)
	require.Equal(t, []byte("memo-refund-session"), leaf4Resp.Note.EncryptedMemo)
	require.NotNil(t, leaf4Resp.Note.GetRefundProvenance())
	require.Equal(t, uint64(1), leaf4Resp.Note.GetRefundProvenance().PayoutSeq)

	// reserved_close_leaf_slots MUST remain 1 and reserved_partial_withdraw_slots MUST return to 0!
	treeAfterPartial, err := application.ShieldKeeper.Tree.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), treeAfterPartial.ReservedCloseLeafSlots)
	reservedPartialAfter, err := application.ShieldKeeper.ReservedPartialWithdrawSlots.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(0), reservedPartialAfter)

	// 6. Final close (CLOSE) on SHIELD_POOL session -> sweeps unused adminReserve (50_000) into remaining 1_500_000
	//    (total refund = 1_550_000, payout_seq=2) and releases reserved_close_leaf_slots to 0!
	_, err = taskMS.WithdrawSession(ctx, &tasktypes.MsgWithdrawSession{
		SignerAddress: ownerAcc.String(),
		SessionId:     createResp.SessionId,
		Action: &tasktypes.MsgWithdrawSession_Close{
			Close: &tasktypes.CloseSessionV1{},
		},
	})
	require.NoError(t, err)

	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + withdrawDelay)
	_, err = application.TaskKeeper.RunEndBlockDeadlineSweeps(ctx, uint64(ctx.BlockHeight()), 10)
	require.NoError(t, err)
	require.NoError(t, application.ShieldKeeper.EndBlocker(ctx))
	require.Equal(t, uint64(0), application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64(),
		"unused admin_reserve must be swept from isolated owner into shielded session final refund")

	leaf5Resp, err := shieldQS.Note(ctx, &shieldtypes.QueryShieldNoteRequest{LeafIndex: 5})
	require.NoError(t, err)
	_, salt2, err := shieldtypes.ShieldRefundSaltV1(SimAppChainID, createResp.SessionId, 2)
	require.NoError(t, err)
	wantRefundCm2, err := shieldtypes.DeriveNoteCommitment(1_500_000+adminReserve, refundOwnerBinding, salt2)
	require.NoError(t, err)
	require.Equal(t, wantRefundCm2, leaf5Resp.Note.NoteCommitment)
	require.Equal(t, uint64(2), leaf5Resp.Note.GetRefundProvenance().PayoutSeq)

	treeAfterClose, err := application.ShieldKeeper.Tree.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(0), treeAfterClose.ReservedCloseLeafSlots)

	// Unpause shielded pool for MergeSplit and Withdraw tests.
	sParams.ShieldPaused = false
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       authorityStr,
		ExpectedVersion: 3,
		Params:          sParams,
	})
	require.NoError(t, err)

	// 7. MergeSplitShield merging refund leaves 4 (500_000) + 5 (1_550_000) into one nonzero output (2_040_000) + one zero slot + 10_000 relay_fee.
	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1)
	nf4, err := shieldtypes.DeriveNullifier(nk, rhoRefund, 4)
	require.NoError(t, err)
	nf5, err := shieldtypes.DeriveNullifier(nk, rhoRefund, 5)
	require.NoError(t, err)
	require.NotEqual(t, nf4, nf5)

	rhoMerged := makeTestFr(0x41)
	mergedSecret, err := shieldtypes.DeriveNoteSecret(pk, rhoMerged)
	require.NoError(t, err)
	mergedOwnerBinding, err := shieldtypes.DeriveOwnerBinding(depositorAddr, mergedSecret)
	require.NoError(t, err)
	mergedCm, err := shieldtypes.DeriveNoteCommitment(2_040_000, mergedOwnerBinding, nil)
	require.NoError(t, err)
	zero32 := make([]byte, 32)

	_, bindMergeFr, err := shieldtypes.ShieldMergeSplitBindingV1(shieldtypes.ShieldMergeSplitBindingInput{
		ChainID:           SimAppChainID,
		CircuitVersion:    3,
		RelayerAddress:    builderRaw,
		OutputCommitments: [][]byte{mergedCm, zero32},
		RelayFee:          10_000,
		EncryptedMemos:    [][]byte{[]byte("memo-merged"), nil},
	})
	require.NoError(t, err)
	mergeProof := proveMerge([]fr.Element{
		mustFr(t, treeAfterClose.CurrentRoot),
		mustFr(t, nf4),
		mustFr(t, nf5),
		mustFr(t, mergedCm),
		mustFr(t, zero32),
		shieldtypes.Uint64ToFr(10_000),
		mustFr(t, bindMergeFr),
	})
	mergeResp, err := shieldMS.MergeSplitShield(ctx, &shieldtypes.MsgMergeSplitShield{
		RelayerAddress:    builderAddr,
		CircuitVersion:    3,
		Proof:             mergeProof,
		MerkleRoot:        treeAfterClose.CurrentRoot,
		Nullifiers:        [][]byte{nf4, nf5},
		OutputCommitments: [][]byte{mergedCm, zero32},
		RelayFee:          shared.NewAmount(10_000),
		EncryptedMemos:    [][]byte{[]byte("memo-merged"), nil},
	})
	require.NoError(t, err)
	require.Len(t, mergeResp.InsertedLeaves, 1, "zero commitment slot must not be inserted")
	require.Equal(t, uint32(0), mergeResp.InsertedLeaves[0].OutputSlot)
	require.Equal(t, uint64(6), mergeResp.InsertedLeaves[0].LeafIndex)

	// 8. Governance transitions WITHDRAW circuit 4 to WITHDRAW_ONLY (must still allow WithdrawShield!)
	// and rejects WITHDRAW_ONLY on non-WITHDRAW circuit 3.
	_, err = shieldMS.UpdateShieldCircuitStatus(ctx, &shieldtypes.MsgUpdateShieldCircuitStatus{
		Authority:      authorityStr,
		CircuitVersion: 3,
		Status:         shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
	})
	require.ErrorIs(t, err, shieldtypes.ErrInvalidCircuit)

	_, err = shieldMS.UpdateShieldCircuitStatus(ctx, &shieldtypes.MsgUpdateShieldCircuitStatus{
		Authority:      authorityStr,
		CircuitVersion: 4,
		Status:         shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
	})
	require.NoError(t, err)

	// Advance 20 blocks past ShieldRootHistoryBlocks (10): current_root MUST NOT expire during idle periods!
	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 20)
	curRootHist, err := shieldQS.RootHistory(ctx, &shieldtypes.QueryShieldRootHistoryRequest{Root: mergeResp.NewRoot})
	require.NoError(t, err)
	require.True(t, curRootHist.Spendable, "current_root must never expire during idle periods")
	oldRootHist, err := shieldQS.RootHistory(ctx, &shieldtypes.QueryShieldRootHistoryRequest{Root: dep0Resp.NewRoot})
	require.NoError(t, err)
	require.False(t, oldRootHist.Spendable, "superseded historical root beyond root_history_blocks must expire")

	// 9. WithdrawShield (direct recipient-signed, relay_fee = 0) spending merged leaf 6 (2_040_000 -> withdraw 1_000_000 + change 1_040_000).
	nf6, err := shieldtypes.DeriveNullifier(nk, rhoMerged, 6)
	require.NoError(t, err)
	rhoChangeW := makeTestFr(0x51)
	changeSecretW, err := shieldtypes.DeriveNoteSecret(pk, rhoChangeW)
	require.NoError(t, err)
	changeOwnerBindingW, err := shieldtypes.DeriveOwnerBinding(depositorAddr, changeSecretW)
	require.NoError(t, err)
	changeCmW, err := shieldtypes.DeriveNoteCommitment(1_040_000, changeOwnerBindingW, nil)
	require.NoError(t, err)

	recipFrBytes, err := shieldtypes.AddressToFr(depositorAddr)
	require.NoError(t, err)
	_, bindWithdrawFr, err := shieldtypes.ShieldWithdrawBindingV1(shieldtypes.ShieldWithdrawBindingInput{
		ChainID:             SimAppChainID,
		CircuitVersion:      4,
		SignerAddress:       depositorAddr,
		RecipientAddress:    depositorAddr,
		WithdrawAmount:      1_000_000,
		RelayFee:            0,
		ChangeCommitment:    changeCmW,
		ChangeEncryptedMemo: []byte("memo-withdraw-change"),
	})
	require.NoError(t, err)
	withdrawProof := proveWithdraw([]fr.Element{
		mustFr(t, mergeResp.NewRoot),
		mustFr(t, nf6),
		mustFr(t, recipFrBytes),
		shieldtypes.Uint64ToFr(1_000_000),
		shieldtypes.Uint64ToFr(0),
		mustFr(t, changeCmW),
		mustFr(t, bindWithdrawFr),
	})

	depBalBefore := application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount.Uint64()
	wResp, err := shieldMS.WithdrawShield(ctx, &shieldtypes.MsgWithdrawShield{
		SignerAddress:       depositorAddr.String(),
		RecipientAddress:    depositorAddr.String(),
		CircuitVersion:      4,
		Proof:               withdrawProof,
		MerkleRoot:          mergeResp.NewRoot,
		Nullifiers:          [][]byte{nf6},
		ChangeCommitment:    changeCmW,
		WithdrawAmount:      shared.NewAmount(1_000_000),
		RelayFee:            shared.NewAmount(0),
		ChangeEncryptedMemo: []byte("memo-withdraw-change"),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(7), wResp.GetChangeLeafIndex())
	require.Equal(t, depBalBefore+1_000_000, application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount.Uint64())

	// 10. All runtime & cross-module invariants AND Genesis Export/Import round-trip MUST pass!
	require.NoError(t, application.EnsureCrossModuleReferences(ctx))
	for _, check := range application.ShieldKeeper.InvariantChecks() {
		require.NoError(t, check.Check(ctx), "shield invariant %s failed", check.Name)
	}
	exported, err := application.ShieldKeeper.ExportGenesis(ctx)
	require.NoError(t, err)
	require.NoError(t, application.ShieldKeeper.ValidateGenesis(*exported))
	require.Len(t, exported.Notes, 8)
	require.Len(t, exported.Nullifiers, 5)
	require.Len(t, exported.Circuits, 4)
	require.Equal(t, uint64(0), exported.Tree.ReservedCloseLeafSlots)

	// 11. O(depth) ComputeMerkleProof matches both current root (8 leaves) and historical
	//     prefixes (at_leaf_count = 1, 2, 5, 7) AND survives ValidateGenesis edge cases.
	for _, atCount := range []uint64{1, 2, 5, 7, 8} {
		for leafIdx := uint64(0); leafIdx < atCount; leafIdx++ {
			c := atCount
			proofResp, err := shieldQS.MerkleProof(ctx, &shieldtypes.QueryShieldMerkleProofRequest{
				LeafIndex:    leafIdx,
				XAtLeafCount: &shieldtypes.QueryShieldMerkleProofRequest_AtLeafCount{AtLeafCount: c},
			})
			require.NoError(t, err)
			require.Equal(t, atCount, proofResp.LeafCount)
			require.Len(t, proofResp.PathElements, int(shieldtypes.MerkleTreeDepth))
			// Verify recomputed path equals returned root.
			cur := append([]byte(nil), proofResp.NoteCommitment...)
			idx := leafIdx
			for d := 0; d < int(shieldtypes.MerkleTreeDepth); d++ {
				if idx&1 == 0 {
					cur, err = shieldtypes.Poseidon2Bytes(cur, proofResp.PathElements[d])
				} else {
					cur, err = shieldtypes.Poseidon2Bytes(proofResp.PathElements[d], cur)
				}
				require.NoError(t, err)
				idx >>= 1
			}
			require.Equal(t, proofResp.Root, cur, "O(depth) Merkle proof failed for leaf=%d at_leaf_count=%d", leafIdx, atCount)
		}
	}

	// Lowering max_encrypted_memo_bytes below existing historical memos must NOT break ValidateGenesis,
	// while a ParamsHistory entry disagreeing with active Params must be rejected.
	lowered := *exported
	lowered.Params.MaxEncryptedMemoBytes = 1
	require.ErrorContains(t, application.ShieldKeeper.ValidateGenesis(lowered), "disagrees with active params")
	lowered.ParamsHistory = nil
	require.NoError(t, application.ShieldKeeper.ValidateGenesis(lowered))

	// NextPendingRefundId == 0 with non-empty PendingRefunds must fail ValidateGenesis.
	badPending := *exported
	badPending.NextPendingRefundId = 0
	badPending.PendingRefunds = []shieldtypes.ShieldPendingRefundV1{{
		QueueId:            1,
		SessionId:          createResp.SessionId,
		PayoutSeq:          3,
		RefundOwnerBinding: refundOwnerBinding,
		Amount:             shared.NewAmount(1),
	}}
	require.ErrorContains(t, application.ShieldKeeper.ValidateGenesis(badPending), "next_pending_refund_id")

	// RootHistory with out-of-range LeafCount or forged root hash must fail ValidateGenesis.
	badRoot := *exported
	badRoot.RootHistory = append([]shieldtypes.ShieldRootHistoryEntryV1(nil), exported.RootHistory...)
	badRoot.RootHistory[0].LeafCount = 999
	require.ErrorContains(t, application.ShieldKeeper.ValidateGenesis(badRoot), "leaf_count")

	forgedRoot := *exported
	forgedRoot.RootHistory = append([]shieldtypes.ShieldRootHistoryEntryV1(nil), exported.RootHistory...)
	forgedRoot.RootHistory[0].Root = makeTestFr(0x99)
	require.ErrorContains(t, application.ShieldKeeper.ValidateGenesis(forgedRoot), "disagrees with recomputed prefix root")
}

func TestShieldedPoolPartialWithdrawSlotReservationAndUpgradeGuard(t *testing.T) {
	// 1. Partial withdrawal slot reservation prevents EndBlock ErrTreeFull halt.
	db := dbm.NewMemDB()
	defer db.Close()
	application := New(log.NewNopLogger(), db, nil, true, smokeAppOptions(),
		baseapp.SetChainID(SimAppChainID))
	stateBytes, valHash := buildMinimalGenesis(t, application)
	initChainAndCommit(t, application, stateBytes, valHash)

	ctx := application.NewContextLegacy(true, cmtproto.Header{Height: application.LastBlockHeight() + 1, ChainID: SimAppChainID})
	tree, err := application.ShieldKeeper.Tree.Get(ctx)
	require.NoError(t, err)
	// Leave exactly 2 free leaf slots: 1 reserved for an open session close + 1 for a partial withdrawal.
	tree.NextLeafIndex = shieldtypes.MaxTreeLeaves - 2
	tree.ReservedCloseLeafSlots = 1
	require.NoError(t, application.ShieldKeeper.Tree.Set(ctx, tree))

	require.NoError(t, application.ShieldKeeper.ReserveShieldPartialWithdrawSlot(ctx))
	// Now tree is completely full (NextLeafIndex + ReservedCloseLeafSlots + ReservedPartialWithdrawSlots == 2^32):
	// a second reservation MUST fail with ErrTreeFull.
	require.ErrorIs(t, application.ShieldKeeper.ReserveShieldPartialWithdrawSlot(ctx), shieldtypes.ErrTreeFull)
	// Releasing the partial withdrawal slot restores the 1 available slot.
	require.NoError(t, application.ShieldKeeper.ReleaseShieldPartialWithdrawSlot(ctx))
	require.NoError(t, application.ShieldKeeper.ReserveShieldPartialWithdrawSlot(ctx))

	// 2. Pre-upgrade startup guard for v0.6.7-shielded-pool: when x/shield is absent
	//    from ModuleVersionMap and the upgrade is scheduled for plan.Height, startup
	//    EnsureLoadedStoreSchemas at plan.Height-1 succeeds and advancing to plan.Height
	//    initializes x/shield cleanly.
	homeDir := t.TempDir()
	dataDir := filepath.Join(homeDir, "data")
	diskDB, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	opts := smokeAppOptions()
	opts[flags.FlagHome] = homeDir
	upApp := New(log.NewNopLogger(), diskDB, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	upGenesis, upValHash := buildMinimalGenesis(t, upApp)
	initChainAndCommit(t, upApp, upGenesis, upValHash)

	prior := upApp.LastBlockHeight() + 1
	upgradeHeight := prior + 1
	_, err = upApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             prior,
		Hash:               bytes.Repeat([]byte{0x22}, 32),
		Time:               time.Unix(1_700_000_000+prior*5, 0).UTC(),
		NextValidatorsHash: upValHash,
	})
	require.NoError(t, err)
	finalizedCtx := upApp.NewUncachedContext(false, cmtproto.Header{Height: prior, ChainID: SimAppChainID})
	// Simulate pre-shield chain state: remove x/shield from ModuleVersionMap & Params,
	// and schedule v0.6.7-shielded-pool for upgradeHeight.
	require.NoError(t, upApp.ShieldKeeper.Params.Remove(finalizedCtx))
	require.NoError(t, upApp.ShieldKeeper.Tree.Remove(finalizedCtx))
	versions, err := upApp.UpgradeKeeper.GetModuleVersionMap(finalizedCtx)
	require.NoError(t, err)
	versions[shieldtypes.ModuleName] = 0
	require.NoError(t, upApp.UpgradeKeeper.SetModuleVersionMap(finalizedCtx, versions))
	require.NoError(t, upApp.UpgradeKeeper.ScheduleUpgrade(finalizedCtx, upgradetypes.Plan{
		Name:   ShieldedPoolUpgradeName,
		Height: upgradeHeight,
	}))
	_, err = upApp.Commit()
	require.NoError(t, err)
	require.NoError(t, diskDB.Close())

	reopenedDB, err := dbm.NewPebbleDB("application", dataDir, nil)
	require.NoError(t, err)
	defer reopenedDB.Close()
	reopened := New(log.NewNopLogger(), reopenedDB, nil, true, opts, baseapp.SetChainID(SimAppChainID))
	require.NoError(t, reopened.EnsureLoadedStoreSchemas(), "reopened binary at plan.Height-1 must pass pre-upgrade startup guard")

	require.Equal(t, upgradeHeight, advanceBlock(t, reopened, upValHash))
	ctxAfter := upgradeCtx(reopened)
	paramsAfter, err := reopened.ShieldKeeper.Params.Get(ctxAfter)
	require.NoError(t, err)
	require.True(t, paramsAfter.ShieldPaused, "v0.6.7-shielded-pool upgrade must start with shield_paused=true until circuits are registered")
	require.NoError(t, reopened.EnsureLoadedStoreSchemas())
}
