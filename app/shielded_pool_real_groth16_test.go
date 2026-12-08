package app

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"cosmossdk.io/log"
	"cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	shieldkeeper "github.com/TrueOpen/node/x/shield/keeper"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

type realShieldAppFixture struct {
	Schema               string   `json:"schema"`
	ChainID              string   `json:"chain_id"`
	Denominations        []string `json:"denominations"`
	AdminReserve         string   `json:"admin_reserve"`
	RelayFee             string   `json:"relay_fee"`
	DepositorAddressHex  string   `json:"depositor_address_hex"`
	RelayerAddressHex    string   `json:"relayer_address_hex"`
	InitialBuilderHex    string   `json:"initial_builder_hex"`
	OwnerPrivkeyHex      string   `json:"owner_privkey_hex"`
	OwnerPubkeyHex       string   `json:"owner_pubkey_hex"`
	OwnerAddressHex      string   `json:"owner_address_hex"`
	ExpectedSessionIDHex string   `json:"expected_session_id_hex"`
	Circuits             []struct {
		Name                string `json:"name"`
		CircuitVersion      uint32 `json:"circuit_version"`
		Kind                string `json:"kind"`
		InputCount          uint32 `json:"input_count"`
		OutputCount         uint32 `json:"output_count"`
		PublicInputCount    uint32 `json:"public_input_count"`
		VerifyingKeyHex     string `json:"verifying_key_hex"`
		VerifyingKeyHashHex string `json:"verifying_key_hash_hex"`
	} `json:"circuits"`
	Deposits []struct {
		LeafIndex                 uint64 `json:"leaf_index"`
		Amount                    string `json:"amount"`
		NoteSecretCommitmentHex   string `json:"note_secret_commitment_hex"`
		ExpectedNoteCommitmentHex string `json:"expected_note_commitment_hex"`
	} `json:"deposits"`
	RootAfterDepositsHex string `json:"root_after_deposits_hex"`
	MergeSplit           struct {
		CircuitVersion       uint32   `json:"circuit_version"`
		MerkleRootHex        string   `json:"merkle_root_hex"`
		NullifiersHex        []string `json:"nullifiers_hex"`
		OutputCommitmentsHex []string `json:"output_commitments_hex"`
		EncryptedMemosHex    []string `json:"encrypted_memos_hex"`
		RelayFee             string   `json:"relay_fee"`
		ProofHex             string   `json:"proof_hex"`
		ExpectedLeafIndices  []uint64 `json:"expected_leaf_indices"`
		ExpectedNewRootHex   string   `json:"expected_new_root_hex"`
	} `json:"merge_split"`
	CreateSession struct {
		CircuitVersion          uint32   `json:"circuit_version"`
		MerkleRootHex           string   `json:"merkle_root_hex"`
		NullifiersHex           []string `json:"nullifiers_hex"`
		InitialDeposit          string   `json:"initial_deposit"`
		AdminReserve            string   `json:"admin_reserve"`
		RelayFee                string   `json:"relay_fee"`
		ChangeCommitmentHex     string   `json:"change_commitment_hex"`
		ChangeEncryptedMemoHex  string   `json:"change_encrypted_memo_hex"`
		RefundOwnerBindingHex   string   `json:"refund_owner_binding_hex"`
		RefundEncryptedMemoHex  string   `json:"refund_encrypted_memo_hex"`
		ProofHex                string   `json:"proof_hex"`
		ExpectedChangeLeafIndex uint64   `json:"expected_change_leaf_index"`
		ExpectedNewRootHex      string   `json:"expected_new_root_hex"`
	} `json:"create_session"`
	DepositSession struct {
		CircuitVersion          uint32   `json:"circuit_version"`
		MerkleRootHex           string   `json:"merkle_root_hex"`
		NullifiersHex           []string `json:"nullifiers_hex"`
		DepositAmount           string   `json:"deposit_amount"`
		RelayFee                string   `json:"relay_fee"`
		ChangeCommitmentHex     string   `json:"change_commitment_hex"`
		ChangeEncryptedMemoHex  string   `json:"change_encrypted_memo_hex"`
		ProofHex                string   `json:"proof_hex"`
		ExpectedChangeLeafIndex uint64   `json:"expected_change_leaf_index"`
		ExpectedNewRootHex      string   `json:"expected_new_root_hex"`
	} `json:"deposit_session"`
	DummySplit struct {
		CircuitVersion       uint32   `json:"circuit_version"`
		MerkleRootHex        string   `json:"merkle_root_hex"`
		NullifiersHex        []string `json:"nullifiers_hex"`
		OutputCommitmentsHex []string `json:"output_commitments_hex"`
		EncryptedMemosHex    []string `json:"encrypted_memos_hex"`
		RelayFee             string   `json:"relay_fee"`
		ProofHex             string   `json:"proof_hex"`
		ExpectedLeafIndices  []uint64 `json:"expected_leaf_indices"`
	} `json:"dummy_split"`
	SessionRefund struct {
		PayoutSeq                 uint64 `json:"payout_seq"`
		Amount                    string `json:"amount"`
		RefundSaltFrHex           string `json:"refund_salt_fr_hex"`
		ExpectedNoteCommitmentHex string `json:"expected_note_commitment_hex"`
		ExpectedLeafIndex         uint64 `json:"expected_leaf_index"`
		ExpectedNewRootHex        string `json:"expected_new_root_hex"`
	} `json:"session_refund"`
	WithdrawRefund struct {
		CircuitVersion          uint32   `json:"circuit_version"`
		MerkleRootHex           string   `json:"merkle_root_hex"`
		NullifiersHex           []string `json:"nullifiers_hex"`
		WithdrawAmount          string   `json:"withdraw_amount"`
		RelayFee                string   `json:"relay_fee"`
		ChangeCommitmentHex     string   `json:"change_commitment_hex"`
		ChangeEncryptedMemoHex  string   `json:"change_encrypted_memo_hex"`
		ProofHex                string   `json:"proof_hex"`
		ExpectedChangeLeafIndex uint64   `json:"expected_change_leaf_index"`
		ExpectedNewRootHex      string   `json:"expected_new_root_hex"`
	} `json:"withdraw_refund"`
}

func mustHexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func mustHexSlice(t *testing.T, list []string) [][]byte {
	t.Helper()
	out := make([][]byte, len(list))
	for i, s := range list {
		out[i] = mustHexBytes(t, s)
	}
	return out
}

func mustAmount(t *testing.T, s string) shared.Amount {
	t.Helper()
	return shared.Amount{AtomicUnits: s}
}

func TestShieldedPoolRealCircomGroth16EndToEnd(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "x", "shield", "types", "testdata", "real_groth16_vectors.json"))
	require.NoError(t, err)
	var fx realShieldAppFixture
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.Equal(t, SimAppChainID, fx.ChainID)

	depositorRaw := mustHexBytes(t, fx.DepositorAddressHex)
	depositorAddr := sdk.AccAddress(depositorRaw)
	depositorAcc := authtypes.NewBaseAccountWithAddress(depositorAddr)
	_, otherAcc := makeSigner(t, 99)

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
	require.Equal(t, mustHexBytes(t, fx.RelayerAddressHex), []byte(builderRaw))
	require.Equal(t, mustHexBytes(t, fx.InitialBuilderHex), []byte(builderRaw))

	denom := application.HubKeeper.GetHubParams(ctx).BusinessDenom
	authorityStr := application.ShieldKeeper.GetAuthority()

	// Enable isolated sessions with SHIELD_POOL funder in x/task.
	taskMS := taskkeeper.NewMsgServerImpl(application.TaskKeeper)
	tParams, err := application.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	tMeta, err := application.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	tParams.SchemaVersion = tasktypes.TaskParamsSchemaVersionV2
	withdrawDelay := int64(tParams.Session.SessionWithdrawDelayBlocks)
	tParams.IsolatedSession = tasktypes.IsolatedSessionParamsV1{
		IsolatedSessionEnabled: true,
		IsolatedSessionFunderTypes: []tasktypes.SessionFunderKindV1{
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		},
		IsolatedSessionAdminReserve: mustAmount(t, fx.AdminReserve),
	}
	_, err = taskMS.UpdateTaskParams(ctx, &tasktypes.MsgUpdateTaskParams{
		Authority:       authorityStr,
		ExpectedVersion: tMeta.ParamsVersion,
		Params:          tParams,
	})
	require.NoError(t, err)

	// Register ALL 4 REAL Circom/snarkjs verifying keys.
	kindMap := map[string]shieldtypes.ShieldCircuitKindV1{
		"CREATE_SESSION":  shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION,
		"DEPOSIT_SESSION": shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION,
		"MERGE_SPLIT":     shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT,
		"WITHDRAW":        shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
	}
	for _, c := range fx.Circuits {
		rec := shieldtypes.ShieldCircuitRecordV1{
			CircuitVersion:   c.CircuitVersion,
			Kind:             kindMap[c.Kind],
			ProofSystem:      shieldtypes.ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
			InputCount:       c.InputCount,
			OutputCount:      c.OutputCount,
			PublicInputCount: c.PublicInputCount,
			Status:           shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
			VerifyingKey:     mustHexBytes(t, c.VerifyingKeyHex),
			VerifyingKeyHash: mustHexBytes(t, c.VerifyingKeyHashHex),
			ActivatedHeight:  uint64(height),
		}
		require.NoError(t, application.ShieldKeeper.RegisterCircuit(ctx, rec), "register real VK %s", c.Name)
	}

	// Configure x/shield params with exact denominations and fast min_note_age = 1.
	shieldMS := shieldkeeper.NewMsgServerImpl(application.ShieldKeeper)
	sParams, err := application.ShieldKeeper.Params.Get(ctx)
	require.NoError(t, err)
	sMeta, err := application.ShieldKeeper.ParamsMeta.Get(ctx)
	require.NoError(t, err)
	sParams.ShieldDenominations = make([]shared.Amount, len(fx.Denominations))
	for i, d := range fx.Denominations {
		sParams.ShieldDenominations[i] = mustAmount(t, d)
	}
	sParams.ShieldMinNoteAgeBlocks = 1
	sParams.ShieldRootHistoryBlocks = 256
	sParams.ShieldPoolCap = shared.NewAmount(100_000_000)
	sParams.ShieldDepositCapPerAddress = shared.NewAmount(50_000_000)
	sParams.ShieldRelayFeeMax = shared.NewAmount(10_000)
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       authorityStr,
		ExpectedVersion: sMeta.ParamsVersion,
		Params:          sParams,
	})
	require.NoError(t, err)

	advance := func(delta int64) {
		height += delta
		ctx = ctx.WithBlockHeight(height)
	}

	// 1. Two real MsgDepositShield deposits.
	var lastRoot []byte
	for _, dep := range fx.Deposits {
		resp, err := shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
			DepositorAddress:     depositorAddr.String(),
			Amount:               mustAmount(t, dep.Amount),
			NoteSecretCommitment: mustHexBytes(t, dep.NoteSecretCommitmentHex),
		})
		require.NoError(t, err)
		require.Equal(t, dep.LeafIndex, resp.LeafIndex)
		require.Equal(t, mustHexBytes(t, dep.ExpectedNoteCommitmentHex), resp.NoteCommitment)
		lastRoot = resp.NewRoot
	}
	require.Equal(t, mustHexBytes(t, fx.RootAfterDepositsHex), lastRoot, "on-chain Poseidon Merkle root must match SDK/Circom tree bit-for-bit")
	advance(1)

	// 2. Real Circom/snarkjs MergeSplit (2-in, 2-out).
	msResp, err := shieldMS.MergeSplitShield(ctx, &shieldtypes.MsgMergeSplitShield{
		RelayerAddress:    builderAddr,
		CircuitVersion:    fx.MergeSplit.CircuitVersion,
		Proof:             mustHexBytes(t, fx.MergeSplit.ProofHex),
		MerkleRoot:        mustHexBytes(t, fx.MergeSplit.MerkleRootHex),
		Nullifiers:        mustHexSlice(t, fx.MergeSplit.NullifiersHex),
		OutputCommitments: mustHexSlice(t, fx.MergeSplit.OutputCommitmentsHex),
		RelayFee:          mustAmount(t, fx.MergeSplit.RelayFee),
		EncryptedMemos:    mustHexSlice(t, fx.MergeSplit.EncryptedMemosHex),
	})
	require.NoError(t, err, "real Circom/snarkjs MergeSplitShield proof must verify on-chain")
	require.Len(t, msResp.InsertedLeaves, 2)
	require.Equal(t, fx.MergeSplit.ExpectedLeafIndices[0], msResp.InsertedLeaves[0].LeafIndex)
	require.Equal(t, fx.MergeSplit.ExpectedLeafIndices[1], msResp.InsertedLeaves[1].LeafIndex)
	require.Equal(t, mustHexBytes(t, fx.MergeSplit.ExpectedNewRootHex), msResp.NewRoot)
	advance(1)

	// 3. Real Circom/snarkjs CreateShieldedSession (1-in, 1-change) with real low-S secp256k1 owner proof.
	ownerPriv := secp.PrivKeyFromBytes(mustHexBytes(t, fx.OwnerPrivkeyHex))
	ownerPub := mustHexBytes(t, fx.OwnerPubkeyHex)
	_, ownerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(ownerPub)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.OwnerAddressHex), []byte(ownerAcc))
	initialDepositVal, err := shared.ParseAmount(mustAmount(t, fx.CreateSession.InitialDeposit))
	require.NoError(t, err)
	adminReserveVal, err := shared.ParseAmount(mustAmount(t, fx.CreateSession.AdminReserve))
	require.NoError(t, err)
	ownerProofDigest, err := tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
		ChainID:        SimAppChainID,
		OwnerPubkey:    ownerPub,
		OwnerAddress:   ownerAcc,
		FunderKind:     tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		FunderAccount:  nil,
		RefundKind:     tasktypes.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
		RefundTarget:   mustHexBytes(t, fx.CreateSession.RefundOwnerBindingHex),
		InitialBuilder: builderRaw,
		InitialDeposit: initialDepositVal,
		AdminReserve:   adminReserveVal,
	})
	require.NoError(t, err)
	sig := ecdsa.SignCompact(ownerPriv, ownerProofDigest[:], false)[1:] // 64-byte compact R||S (low-S canonical in dcrd/ecdsa)

	// Negative check: tampering change_encrypted_memo on the real CreateShieldedSession proof must fail pairing!
	_, err = shieldMS.CreateShieldedSession(ctx, &shieldtypes.MsgCreateShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      fx.CreateSession.CircuitVersion,
		Proof:               mustHexBytes(t, fx.CreateSession.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.CreateSession.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.CreateSession.NullifiersHex),
		OwnerPubkey:         ownerPub,
		OwnerProofSignature: sig,
		InitialBuilder:      builderAddr,
		InitialDeposit:      mustAmount(t, fx.CreateSession.InitialDeposit),
		AdminReserve:        mustAmount(t, fx.CreateSession.AdminReserve),
		RelayFee:            mustAmount(t, fx.CreateSession.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.CreateSession.ChangeCommitmentHex),
		ChangeEncryptedMemo: []byte{0xff}, // tampered memo -> binding_hash_fr changes -> real proof fails!
		RefundOwnerBinding:  mustHexBytes(t, fx.CreateSession.RefundOwnerBindingHex),
		RefundEncryptedMemo: mustHexBytes(t, fx.CreateSession.RefundEncryptedMemoHex),
	})
	require.ErrorIs(t, err, shieldtypes.ErrInvalidProof, "tampered memo must break real Groth16 binding check")

	createResp, err := shieldMS.CreateShieldedSession(ctx, &shieldtypes.MsgCreateShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      fx.CreateSession.CircuitVersion,
		Proof:               mustHexBytes(t, fx.CreateSession.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.CreateSession.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.CreateSession.NullifiersHex),
		OwnerPubkey:         ownerPub,
		OwnerProofSignature: sig,
		InitialBuilder:      builderAddr,
		InitialDeposit:      mustAmount(t, fx.CreateSession.InitialDeposit),
		AdminReserve:        mustAmount(t, fx.CreateSession.AdminReserve),
		RelayFee:            mustAmount(t, fx.CreateSession.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.CreateSession.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.CreateSession.ChangeEncryptedMemoHex),
		RefundOwnerBinding:  mustHexBytes(t, fx.CreateSession.RefundOwnerBindingHex),
		RefundEncryptedMemo: mustHexBytes(t, fx.CreateSession.RefundEncryptedMemoHex),
	})
	require.NoError(t, err, "real Circom/snarkjs CreateShieldedSession proof must verify on-chain")
	require.Equal(t, mustHexBytes(t, fx.ExpectedSessionIDHex), createResp.SessionId)
	require.NotNil(t, createResp.XChangeLeafIndex)
	require.Equal(t, fx.CreateSession.ExpectedChangeLeafIndex, createResp.GetChangeLeafIndex())
	require.Equal(t, mustHexBytes(t, fx.CreateSession.ExpectedNewRootHex), createResp.NewRoot)
	advance(1)

	// 4. Real Circom/snarkjs DepositShieldedSession (1-in, 1-change).
	depSessResp, err := shieldMS.DepositShieldedSession(ctx, &shieldtypes.MsgDepositShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      fx.DepositSession.CircuitVersion,
		Proof:               mustHexBytes(t, fx.DepositSession.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.DepositSession.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.DepositSession.NullifiersHex),
		SessionId:           createResp.SessionId,
		DepositAmount:       mustAmount(t, fx.DepositSession.DepositAmount),
		RelayFee:            mustAmount(t, fx.DepositSession.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.DepositSession.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.DepositSession.ChangeEncryptedMemoHex),
	})
	require.NoError(t, err, "real Circom/snarkjs DepositShieldedSession proof must verify on-chain")
	require.Equal(t, "1500000", depSessResp.Balance.AtomicUnits)
	require.Equal(t, fx.DepositSession.ExpectedChangeLeafIndex, depSessResp.GetChangeLeafIndex())
	require.Equal(t, mustHexBytes(t, fx.DepositSession.ExpectedNewRootHex), depSessResp.NewRoot)
	advance(1)

	// 5. Real Circom/snarkjs MergeSplit (1-real + 1-dummy split).
	dummyResp, err := shieldMS.MergeSplitShield(ctx, &shieldtypes.MsgMergeSplitShield{
		RelayerAddress:    builderAddr,
		CircuitVersion:    fx.DummySplit.CircuitVersion,
		Proof:             mustHexBytes(t, fx.DummySplit.ProofHex),
		MerkleRoot:        mustHexBytes(t, fx.DummySplit.MerkleRootHex),
		Nullifiers:        mustHexSlice(t, fx.DummySplit.NullifiersHex),
		OutputCommitments: mustHexSlice(t, fx.DummySplit.OutputCommitmentsHex),
		RelayFee:          mustAmount(t, fx.DummySplit.RelayFee),
		EncryptedMemos:    mustHexSlice(t, fx.DummySplit.EncryptedMemosHex),
	})
	require.NoError(t, err, "real Circom/snarkjs 1-real + 1-dummy split proof must verify on-chain")
	require.Len(t, dummyResp.InsertedLeaves, 2)
	require.Equal(t, fx.DummySplit.ExpectedLeafIndices[0], dummyResp.InsertedLeaves[0].LeafIndex)
	require.Equal(t, fx.DummySplit.ExpectedLeafIndices[1], dummyResp.InsertedLeaves[1].LeafIndex)

	// 6. Simulate one-time owner consuming its admin_reserve on tx fees to fee_collector,
	//    then close isolated session -> x/task refunds 1,500,000 -> x/shield EndBlocker inserts leaf 8 with nonzero refund_salt!
	require.NoError(t, application.BankKeeper.SendCoinsFromAccountToModule(
		ctx,
		ownerAcc,
		authtypes.FeeCollectorName,
		sdk.NewCoins(sdk.NewCoin(denom, math.NewIntFromUint64(adminReserveVal))),
	))
	_, err = taskMS.WithdrawSession(ctx, &tasktypes.MsgWithdrawSession{
		SignerAddress: createResp.OwnerAddress,
		SessionId:     createResp.SessionId,
		Action: &tasktypes.MsgWithdrawSession_Close{
			Close: &tasktypes.CloseSessionV1{},
		},
	})
	require.NoError(t, err)
	advance(withdrawDelay + 1)
	_, err = application.TaskKeeper.RunEndBlockDeadlineSweeps(ctx, uint64(height), 10)
	require.NoError(t, err)
	require.NoError(t, application.ShieldKeeper.EndBlocker(ctx))

	refundLeaf, err := application.ShieldKeeper.Notes.Get(ctx, fx.SessionRefund.ExpectedLeafIndex)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.SessionRefund.ExpectedNoteCommitmentHex), refundLeaf.NoteCommitment,
		"on-chain refund note commitment with ShieldRefundSaltV1 must match SDK/Circom bit-for-bit")
	treeState, err := application.ShieldKeeper.Tree.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.SessionRefund.ExpectedNewRootHex), treeState.CurrentRoot)
	advance(1)

	// 7. Real Circom/snarkjs WithdrawShield spending REAL on-chain refund note (leaf 8, nonzero refund_salt!).
	balBefore := application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount
	wdResp, err := shieldMS.WithdrawShield(ctx, &shieldtypes.MsgWithdrawShield{
		SignerAddress:       builderAddr,
		RecipientAddress:    depositorAddr.String(),
		CircuitVersion:      fx.WithdrawRefund.CircuitVersion,
		Proof:               mustHexBytes(t, fx.WithdrawRefund.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.WithdrawRefund.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.WithdrawRefund.NullifiersHex),
		WithdrawAmount:      mustAmount(t, fx.WithdrawRefund.WithdrawAmount),
		RelayFee:            mustAmount(t, fx.WithdrawRefund.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.WithdrawRefund.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.WithdrawRefund.ChangeEncryptedMemoHex),
	})
	require.NoError(t, err, "real Circom/snarkjs WithdrawShield proof spending refund note must verify on-chain")
	require.Equal(t, fx.WithdrawRefund.ExpectedChangeLeafIndex, wdResp.GetChangeLeafIndex())
	require.Equal(t, mustHexBytes(t, fx.WithdrawRefund.ExpectedNewRootHex), wdResp.NewRoot)
	balAfter := application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount
	require.True(t, balAfter.Sub(balBefore).Equal(math.NewInt(1_000_000)))

	// Replaying the spent refund nullifier must fail with ErrNullifierAlreadySpent.
	_, err = shieldMS.WithdrawShield(ctx, &shieldtypes.MsgWithdrawShield{
		SignerAddress:       builderAddr,
		RecipientAddress:    depositorAddr.String(),
		CircuitVersion:      fx.WithdrawRefund.CircuitVersion,
		Proof:               mustHexBytes(t, fx.WithdrawRefund.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.WithdrawRefund.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.WithdrawRefund.NullifiersHex),
		WithdrawAmount:      mustAmount(t, fx.WithdrawRefund.WithdrawAmount),
		RelayFee:            mustAmount(t, fx.WithdrawRefund.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.WithdrawRefund.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.WithdrawRefund.ChangeEncryptedMemoHex),
	})
	require.ErrorIs(t, err, shieldtypes.ErrNullifierAlreadySpent)

	// Verify all x/shield runtime invariants hold cleanly after the full real Groth16 lifecycle.
	for _, check := range application.ShieldKeeper.InvariantChecks() {
		require.NoError(t, check.Check(ctx), "shield invariant %s failed", check.Name)
	}
	require.True(t, bytes.Equal(wdResp.NewRoot, mustHexBytes(t, fx.WithdrawRefund.ExpectedNewRootHex)))
}

type realShieldV2AppFixture struct {
	Schema                  string   `json:"schema"`
	ChainID                 string   `json:"chain_id"`
	Denominations           []string `json:"denominations"`
	MinDenomination         string   `json:"min_denomination"`
	AdminReserve            string   `json:"admin_reserve"`
	ShieldRelayFeeMax       string   `json:"shield_relay_fee_max"`
	DustSweepMaxRelayFee    string   `json:"dust_sweep_max_relay_fee"`
	DepositorAddressHex     string   `json:"depositor_address_hex"`
	RelayerAddressHex       string   `json:"relayer_address_hex"`
	InitialBuilderHex       string   `json:"initial_builder_hex"`
	OwnerPrivkeyHex         string   `json:"owner_privkey_hex"`
	OwnerPubkeyHex          string   `json:"owner_pubkey_hex"`
	OwnerAddressHex         string   `json:"owner_address_hex"`
	OwnerProofSignatureHex  string   `json:"owner_proof_signature_hex"`
	ExpectedSessionIDHex    string   `json:"expected_session_id_hex"`
	RootAfterDepositsHex    string   `json:"root_after_deposits_hex"`
	Circuit                 struct {
		Name                string `json:"name"`
		CircuitVersion      uint32 `json:"circuit_version"`
		Kind                string `json:"kind"`
		KindEnumNumber      int32  `json:"kind_enum_number"`
		InputCount          uint32 `json:"input_count"`
		OutputCount         uint32 `json:"output_count"`
		PublicInputCount    uint32 `json:"public_input_count"`
		VerifyingKeyHex     string `json:"verifying_key_hex"`
		VerifyingKeyHashHex string `json:"verifying_key_hash_hex"`
	} `json:"circuit"`
	Deposits []struct {
		LeafIndex                 uint64 `json:"leaf_index"`
		Amount                    string `json:"amount"`
		NoteSecretCommitmentHex   string `json:"note_secret_commitment_hex"`
		EncryptedMemoHex          string `json:"encrypted_memo_hex"`
		ExpectedNoteCommitmentHex string `json:"expected_note_commitment_hex"`
	} `json:"deposits"`
	CreateSession2In struct {
		CircuitVersion          uint32   `json:"circuit_version"`
		MerkleRootHex           string   `json:"merkle_root_hex"`
		NullifiersHex           []string `json:"nullifiers_hex"`
		InitialDeposit          string   `json:"initial_deposit"`
		AdminReserve            string   `json:"admin_reserve"`
		RelayFee                string   `json:"relay_fee"`
		ChangeCommitmentHex     string   `json:"change_commitment_hex"`
		ChangeEncryptedMemoHex  string   `json:"change_encrypted_memo_hex"`
		RefundOwnerBindingHex   string   `json:"refund_owner_binding_hex"`
		RefundEncryptedMemoHex  string   `json:"refund_encrypted_memo_hex"`
		OwnerProofSignatureHex  string   `json:"owner_proof_signature_hex"`
		ProofHex                string   `json:"proof_hex"`
		ExpectedChangeLeafIndex uint64   `json:"expected_change_leaf_index"`
		ExpectedNewRootHex      string   `json:"expected_new_root_hex"`
	} `json:"create_session_2in"`
	SessionRefund1 struct {
		PayoutSeq                 uint64 `json:"payout_seq"`
		Amount                    string `json:"amount"`
		RefundSaltFrHex           string `json:"refund_salt_fr_hex"`
		ExpectedNoteCommitmentHex string `json:"expected_note_commitment_hex"`
		ExpectedLeafIndex         uint64 `json:"expected_leaf_index"`
		ExpectedNewRootHex        string `json:"expected_new_root_hex"`
	} `json:"session_refund_1"`
	DepositSession2In struct {
		CircuitVersion          uint32   `json:"circuit_version"`
		MerkleRootHex           string   `json:"merkle_root_hex"`
		NullifiersHex           []string `json:"nullifiers_hex"`
		SessionIDHex            string   `json:"session_id_hex"`
		DepositAmount           string   `json:"deposit_amount"`
		RelayFee                string   `json:"relay_fee"`
		ChangeCommitmentHex     string   `json:"change_commitment_hex"`
		ChangeEncryptedMemoHex  string   `json:"change_encrypted_memo_hex"`
		ProofHex                string   `json:"proof_hex"`
		ExpectedChangeLeafIndex uint64   `json:"expected_change_leaf_index"`
		ExpectedNewRootHex      string   `json:"expected_new_root_hex"`
	} `json:"deposit_session_2in"`
	SessionRefund2 struct {
		PayoutSeq                 uint64 `json:"payout_seq"`
		Amount                    string `json:"amount"`
		RefundSaltFrHex           string `json:"refund_salt_fr_hex"`
		ExpectedNoteCommitmentHex string `json:"expected_note_commitment_hex"`
		ExpectedLeafIndex         uint64 `json:"expected_leaf_index"`
		ExpectedNewRootHex        string `json:"expected_new_root_hex"`
	} `json:"session_refund_2"`
	MergeSplit2In2Out struct {
		CircuitVersion       uint32   `json:"circuit_version"`
		MerkleRootHex        string   `json:"merkle_root_hex"`
		NullifiersHex        []string `json:"nullifiers_hex"`
		OutputCommitmentsHex []string `json:"output_commitments_hex"`
		EncryptedMemosHex    []string `json:"encrypted_memos_hex"`
		RelayFee             string   `json:"relay_fee"`
		ProofHex             string   `json:"proof_hex"`
		ExpectedLeafIndices  []uint64 `json:"expected_leaf_indices"`
		ExpectedNewRootHex   string   `json:"expected_new_root_hex"`
	} `json:"merge_split_2in_2out"`
	MergeSplit1In2OutDummy struct {
		CircuitVersion       uint32   `json:"circuit_version"`
		MerkleRootHex        string   `json:"merkle_root_hex"`
		NullifiersHex        []string `json:"nullifiers_hex"`
		OutputCommitmentsHex []string `json:"output_commitments_hex"`
		EncryptedMemosHex    []string `json:"encrypted_memos_hex"`
		RelayFee             string   `json:"relay_fee"`
		ProofHex             string   `json:"proof_hex"`
		ExpectedLeafIndices  []uint64 `json:"expected_leaf_indices"`
		ExpectedNewRootHex   string   `json:"expected_new_root_hex"`
	} `json:"merge_split_1in_2out_dummy"`
	WithdrawDustSweep2In struct {
		CircuitVersion         uint32   `json:"circuit_version"`
		MerkleRootHex          string   `json:"merkle_root_hex"`
		NullifiersHex          []string `json:"nullifiers_hex"`
		WithdrawAmount         string   `json:"withdraw_amount"`
		RelayFee               string   `json:"relay_fee"`
		ChangeCommitmentHex    string   `json:"change_commitment_hex"`
		ChangeEncryptedMemoHex string   `json:"change_encrypted_memo_hex"`
		ProofHex               string   `json:"proof_hex"`
		ExpectedNewRootHex     string   `json:"expected_new_root_hex"`
	} `json:"withdraw_dust_sweep_2in"`
	WithdrawDustSweepBoundary1InDummy struct {
		CircuitVersion         uint32   `json:"circuit_version"`
		MerkleRootHex          string   `json:"merkle_root_hex"`
		NullifiersHex          []string `json:"nullifiers_hex"`
		WithdrawAmount         string   `json:"withdraw_amount"`
		RelayFee               string   `json:"relay_fee"`
		ChangeCommitmentHex    string   `json:"change_commitment_hex"`
		ChangeEncryptedMemoHex string   `json:"change_encrypted_memo_hex"`
		ProofHex               string   `json:"proof_hex"`
		ExpectedNewRootHex     string   `json:"expected_new_root_hex"`
	} `json:"withdraw_dust_sweep_boundary_1in_dummy"`
}

func TestShieldedPoolUniversalJoinSplitV2RealGroth16EndToEnd(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "x", "shield", "types", "testdata", "real_groth16_v2_vectors.json"))
	require.NoError(t, err)
	var fx realShieldV2AppFixture
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.Equal(t, "trueopen.shield.real_groth16_v2_vectors.v1", fx.Schema)
	require.Equal(t, SimAppChainID, fx.ChainID)

	depositorRaw := mustHexBytes(t, fx.DepositorAddressHex)
	depositorAddr := sdk.AccAddress(depositorRaw)
	depositorAcc := authtypes.NewBaseAccountWithAddress(depositorAddr)
	_, otherAcc := makeSigner(t, 98)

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
	require.Equal(t, mustHexBytes(t, fx.RelayerAddressHex), []byte(builderRaw))
	require.Equal(t, mustHexBytes(t, fx.InitialBuilderHex), []byte(builderRaw))

	denom := application.HubKeeper.GetHubParams(ctx).BusinessDenom
	authorityStr := application.ShieldKeeper.GetAuthority()

	// Enable isolated sessions with canonical IsolatedSessionAdminReserve = 100_000 (0.1 USDC).
	taskMS := taskkeeper.NewMsgServerImpl(application.TaskKeeper)
	tParams, err := application.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	tMeta, err := application.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	tParams.SchemaVersion = tasktypes.TaskParamsSchemaVersionV2
	withdrawDelay := int64(tParams.Session.SessionWithdrawDelayBlocks)
	tParams.IsolatedSession = tasktypes.IsolatedSessionParamsV1{
		IsolatedSessionEnabled: true,
		IsolatedSessionFunderTypes: []tasktypes.SessionFunderKindV1{
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
			tasktypes.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		},
		IsolatedSessionAdminReserve: mustAmount(t, fx.AdminReserve),
	}
	_, err = taskMS.UpdateTaskParams(ctx, &tasktypes.MsgUpdateTaskParams{
		Authority:       authorityStr,
		ExpectedVersion: tMeta.ParamsVersion,
		Params:          tParams,
	})
	require.NoError(t, err)

	// Register the single UNIVERSAL_JOIN_SPLIT (= 5) Circom 2.2.3 / snarkjs verifying key at circuit_version = 5.
	require.Equal(t, int32(shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT), fx.Circuit.KindEnumNumber)
	uRec := shieldtypes.ShieldCircuitRecordV1{
		CircuitVersion:   fx.Circuit.CircuitVersion,
		Kind:             shieldtypes.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT,
		ProofSystem:      shieldtypes.ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
		InputCount:       fx.Circuit.InputCount,
		OutputCount:      fx.Circuit.OutputCount,
		PublicInputCount: fx.Circuit.PublicInputCount,
		Status:           shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
		VerifyingKey:     mustHexBytes(t, fx.Circuit.VerifyingKeyHex),
		VerifyingKeyHash: mustHexBytes(t, fx.Circuit.VerifyingKeyHashHex),
		ActivatedHeight:  uint64(height),
	}
	require.NoError(t, application.ShieldKeeper.RegisterCircuit(ctx, uRec))

	// Verify DefaultParams() already matches the 7 fine geometric denominations in fx.Denominations,
	// then configure min_note_age = 1 and shield_relay_fee_max = 50_000 (so dust_sweep_max = 149_999).
	shieldMS := shieldkeeper.NewMsgServerImpl(application.ShieldKeeper)
	sParams, err := application.ShieldKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.Len(t, sParams.ShieldDenominations, len(fx.Denominations))
	for i, d := range fx.Denominations {
		require.Equal(t, d, sParams.ShieldDenominations[i].AtomicUnits)
	}
	minDenom, err := sParams.MinDenomination()
	require.NoError(t, err)
	require.Equal(t, mustAmount(t, fx.MinDenomination), shared.NewAmount(minDenom))

	sMeta, err := application.ShieldKeeper.ParamsMeta.Get(ctx)
	require.NoError(t, err)
	sParams.ShieldMinNoteAgeBlocks = 1
	sParams.ShieldRootHistoryBlocks = 256
	sParams.ShieldPoolCap = shared.NewAmount(200_000_000)
	sParams.ShieldDepositCapPerAddress = shared.NewAmount(100_000_000)
	sParams.ShieldRelayFeeMax = mustAmount(t, fx.ShieldRelayFeeMax)
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       authorityStr,
		ExpectedVersion: sMeta.ParamsVersion,
		Params:          sParams,
	})
	require.NoError(t, err)

	advance := func(delta int64) {
		height += delta
		ctx = ctx.WithBlockHeight(height)
	}

	// 1. Two real deposits: 10 USDC (10,000,000, leaf 0) + 1 USDC (1,000,000, leaf 1) with 72B ViewTag encrypted memos.
	var lastRoot []byte
	for _, dep := range fx.Deposits {
		resp, err := shieldMS.DepositShield(ctx, &shieldtypes.MsgDepositShield{
			DepositorAddress:     depositorAddr.String(),
			Amount:               mustAmount(t, dep.Amount),
			NoteSecretCommitment: mustHexBytes(t, dep.NoteSecretCommitmentHex),
			EncryptedMemo:        mustHexBytes(t, dep.EncryptedMemoHex),
		})
		require.NoError(t, err)
		require.Equal(t, dep.LeafIndex, resp.LeafIndex)
		require.Equal(t, mustHexBytes(t, dep.ExpectedNoteCommitmentHex), resp.NoteCommitment)
		lastRoot = resp.NewRoot
	}
	require.Equal(t, mustHexBytes(t, fx.RootAfterDepositsHex), lastRoot)
	advance(1)

	// 2. Real V2 CreateShieldedSession (2-in: 10 + 1 USDC -> 10 USDC session + 0.10 reserve + 0.05 fee + 0.85 change),
	//    eliminating the V1 1-input same-tier denomination deadlock without any prior MergeSplit!
	ownerPub := mustHexBytes(t, fx.OwnerPubkeyHex)
	_, ownerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(ownerPub)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.OwnerAddressHex), []byte(ownerAcc))
	ownerSig := mustHexBytes(t, fx.CreateSession2In.OwnerProofSignatureHex)

	// Negative check 2a: non-canonical admin_reserve (100_001 != 100_000) rejected by anti-fingerprinting rule!
	_, err = shieldMS.CreateShieldedSession(ctx, &shieldtypes.MsgCreateShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      fx.CreateSession2In.CircuitVersion,
		Proof:               mustHexBytes(t, fx.CreateSession2In.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.CreateSession2In.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.CreateSession2In.NullifiersHex),
		OwnerPubkey:         ownerPub,
		OwnerProofSignature: ownerSig,
		InitialBuilder:      builderAddr,
		InitialDeposit:      mustAmount(t, fx.CreateSession2In.InitialDeposit),
		AdminReserve:        shared.NewAmount(100_001),
		RelayFee:            mustAmount(t, fx.CreateSession2In.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.CreateSession2In.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.CreateSession2In.ChangeEncryptedMemoHex),
		RefundOwnerBinding:  mustHexBytes(t, fx.CreateSession2In.RefundOwnerBindingHex),
		RefundEncryptedMemo: mustHexBytes(t, fx.CreateSession2In.RefundEncryptedMemoHex),
	})
	require.ErrorIs(t, err, tasktypes.ErrInvalidAdminReserve)

	// Negative check 2b: tampered memo breaks binding_hash_fr and fails real Groth16 V2 pairing!
	_, err = shieldMS.CreateShieldedSession(ctx, &shieldtypes.MsgCreateShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      fx.CreateSession2In.CircuitVersion,
		Proof:               mustHexBytes(t, fx.CreateSession2In.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.CreateSession2In.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.CreateSession2In.NullifiersHex),
		OwnerPubkey:         ownerPub,
		OwnerProofSignature: ownerSig,
		InitialBuilder:      builderAddr,
		InitialDeposit:      mustAmount(t, fx.CreateSession2In.InitialDeposit),
		AdminReserve:        mustAmount(t, fx.CreateSession2In.AdminReserve),
		RelayFee:            mustAmount(t, fx.CreateSession2In.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.CreateSession2In.ChangeCommitmentHex),
		ChangeEncryptedMemo: []byte{0xaa},
		RefundOwnerBinding:  mustHexBytes(t, fx.CreateSession2In.RefundOwnerBindingHex),
		RefundEncryptedMemo: mustHexBytes(t, fx.CreateSession2In.RefundEncryptedMemoHex),
	})
	require.ErrorIs(t, err, shieldtypes.ErrInvalidProof)

	createResp, err := shieldMS.CreateShieldedSession(ctx, &shieldtypes.MsgCreateShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      fx.CreateSession2In.CircuitVersion,
		Proof:               mustHexBytes(t, fx.CreateSession2In.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.CreateSession2In.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.CreateSession2In.NullifiersHex),
		OwnerPubkey:         ownerPub,
		OwnerProofSignature: ownerSig,
		InitialBuilder:      builderAddr,
		InitialDeposit:      mustAmount(t, fx.CreateSession2In.InitialDeposit),
		AdminReserve:        mustAmount(t, fx.CreateSession2In.AdminReserve),
		RelayFee:            mustAmount(t, fx.CreateSession2In.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.CreateSession2In.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.CreateSession2In.ChangeEncryptedMemoHex),
		RefundOwnerBinding:  mustHexBytes(t, fx.CreateSession2In.RefundOwnerBindingHex),
		RefundEncryptedMemo: mustHexBytes(t, fx.CreateSession2In.RefundEncryptedMemoHex),
	})
	require.NoError(t, err, "real Circom/snarkjs V2 create_session_2in proof must verify on-chain")
	require.Equal(t, mustHexBytes(t, fx.ExpectedSessionIDHex), createResp.SessionId)
	require.Equal(t, fx.CreateSession2In.ExpectedChangeLeafIndex, createResp.GetChangeLeafIndex())
	require.Equal(t, mustHexBytes(t, fx.CreateSession2In.ExpectedNewRootHex), createResp.NewRoot)
	require.Equal(t, uint64(100_000), application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64())

	// 3. Partial withdrawal (payout_seq = 1, non-denomination amount = 423,500) -> inserts leaf 3 via ProcessPendingShieldRefunds!
	_, err = taskMS.WithdrawSession(ctx, &tasktypes.MsgWithdrawSession{
		SignerAddress: createResp.OwnerAddress,
		SessionId:     createResp.SessionId,
		Action: &tasktypes.MsgWithdrawSession_Amount{
			Amount: &tasktypes.WithdrawAmountV1{Amount: mustAmount(t, fx.SessionRefund1.Amount)},
		},
	})
	require.NoError(t, err)
	advance(withdrawDelay + 1)
	_, err = application.TaskKeeper.RunEndBlockDeadlineSweeps(ctx, uint64(height), 10)
	require.NoError(t, err)
	require.NoError(t, application.ShieldKeeper.EndBlocker(ctx))

	refund1Leaf, err := application.ShieldKeeper.Notes.Get(ctx, fx.SessionRefund1.ExpectedLeafIndex)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.SessionRefund1.ExpectedNoteCommitmentHex), refund1Leaf.NoteCommitment)
	treeState, err := application.ShieldKeeper.Tree.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.SessionRefund1.ExpectedNewRootHex), treeState.CurrentRoot)
	advance(1)

	// 4. Real V2 DepositShieldedSession (2-in: spending change leaf 2 [850,000] + refund leaf 3 [423,500] -> 1 USDC top-up + 223,500 change leaf 4).
	depSessResp, err := shieldMS.DepositShieldedSession(ctx, &shieldtypes.MsgDepositShieldedSession{
		RelayerAddress:      builderAddr,
		CircuitVersion:      fx.DepositSession2In.CircuitVersion,
		Proof:               mustHexBytes(t, fx.DepositSession2In.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.DepositSession2In.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.DepositSession2In.NullifiersHex),
		SessionId:           createResp.SessionId,
		DepositAmount:       mustAmount(t, fx.DepositSession2In.DepositAmount),
		RelayFee:            mustAmount(t, fx.DepositSession2In.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.DepositSession2In.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.DepositSession2In.ChangeEncryptedMemoHex),
	})
	require.NoError(t, err, "real Circom/snarkjs V2 deposit_session_2in proof must verify on-chain")
	require.Equal(t, fx.DepositSession2In.ExpectedChangeLeafIndex, depSessResp.GetChangeLeafIndex())
	require.Equal(t, mustHexBytes(t, fx.DepositSession2In.ExpectedNewRootHex), depSessResp.NewRoot)
	require.Equal(t, "10576500", depSessResp.Balance.AtomicUnits)
	advance(1)

	// 5. Simulate inference task settlement consuming 9,446,501 from session escrow (leaving 1,129,999 in stream.Balance)
	//    AND owner spending 20,000 of its 100,000 admin_reserve on tx fees to fee_collector (leaving 80,000 unused admin_reserve!).
	//    When the session closes, x/task MUST auto-sweep the 80,000 unused admin_reserve out of ownerAcc into the final refund:
	//    1,129,999 + 80,000 = 1,209,999 == fx.SessionRefund2.Amount (leaf 5, payout_seq = 2)!
	const settledTaskSpend = uint64(9_446_501)
	const ownerFeeSpent = uint64(20_000)
	streamBeforeClose, err := application.TaskKeeper.ReadStream(ctx, createResp.SessionId)
	require.NoError(t, err)
	streamBeforeClose.Balance = shared.NewAmount(10_576_500 - settledTaskSpend) // 1,129,999
	require.NoError(t, application.TaskKeeper.WriteStream(ctx, createResp.SessionId, streamBeforeClose))
	require.NoError(t, application.BankKeeper.SendCoinsFromModuleToAccount(
		ctx,
		shared.TaskEscrowModuleName,
		builderRaw,
		sdk.NewCoins(sdk.NewCoin(denom, math.NewIntFromUint64(settledTaskSpend))),
	))
	require.NoError(t, application.TaskKeeper.EnsureEscrowReservedInvariant(ctx))

	require.NoError(t, application.BankKeeper.SendCoinsFromAccountToModule(
		ctx,
		ownerAcc,
		authtypes.FeeCollectorName,
		sdk.NewCoins(sdk.NewCoin(denom, math.NewIntFromUint64(ownerFeeSpent))),
	))
	require.Equal(t, uint64(80_000), application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64())

	_, err = taskMS.WithdrawSession(ctx, &tasktypes.MsgWithdrawSession{
		SignerAddress: createResp.OwnerAddress,
		SessionId:     createResp.SessionId,
		Action: &tasktypes.MsgWithdrawSession_Close{
			Close: &tasktypes.CloseSessionV1{},
		},
	})
	require.NoError(t, err)
	advance(withdrawDelay + 1)
	_, err = application.TaskKeeper.RunEndBlockDeadlineSweeps(ctx, uint64(height), 10)
	require.NoError(t, err)
	require.NoError(t, application.ShieldKeeper.EndBlocker(ctx))

	require.Equal(t, uint64(0), application.BankKeeper.GetBalance(ctx, ownerAcc, denom).Amount.Uint64(),
		"unused 80,000 admin_reserve must be auto-swept from isolated owner into shielded session final refund")
	refund2Leaf, err := application.ShieldKeeper.Notes.Get(ctx, fx.SessionRefund2.ExpectedLeafIndex)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.SessionRefund2.ExpectedNoteCommitmentHex), refund2Leaf.NoteCommitment,
		"leaf 5 commitment (1,129,999 balance + 80,000 swept admin_reserve = 1,209,999) must match V2 vector bit-for-bit")
	treeState, err = application.ShieldKeeper.Tree.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, mustHexBytes(t, fx.SessionRefund2.ExpectedNewRootHex), treeState.CurrentRoot)
	require.Equal(t, uint64(0), treeState.ReservedCloseLeafSlots)
	advance(1)

	// 6. Real V2 MergeSplit (2-in-2-out: spending leaf 4 [223,500] + leaf 5 [1,209,999] -> leaves 6 & 7 via insertLeavesBatch).
	ms2Resp, err := shieldMS.MergeSplitShield(ctx, &shieldtypes.MsgMergeSplitShield{
		RelayerAddress:    builderAddr,
		CircuitVersion:    fx.MergeSplit2In2Out.CircuitVersion,
		Proof:             mustHexBytes(t, fx.MergeSplit2In2Out.ProofHex),
		MerkleRoot:        mustHexBytes(t, fx.MergeSplit2In2Out.MerkleRootHex),
		Nullifiers:        mustHexSlice(t, fx.MergeSplit2In2Out.NullifiersHex),
		OutputCommitments: mustHexSlice(t, fx.MergeSplit2In2Out.OutputCommitmentsHex),
		RelayFee:          mustAmount(t, fx.MergeSplit2In2Out.RelayFee),
		EncryptedMemos:    mustHexSlice(t, fx.MergeSplit2In2Out.EncryptedMemosHex),
	})
	require.NoError(t, err, "real Circom/snarkjs V2 merge_split_2in_2out proof must verify on-chain")
	require.Len(t, ms2Resp.InsertedLeaves, 2)
	require.Equal(t, fx.MergeSplit2In2Out.ExpectedLeafIndices[0], ms2Resp.InsertedLeaves[0].LeafIndex)
	require.Equal(t, fx.MergeSplit2In2Out.ExpectedLeafIndices[1], ms2Resp.InsertedLeaves[1].LeafIndex)
	require.Equal(t, mustHexBytes(t, fx.MergeSplit2In2Out.ExpectedNewRootHex), ms2Resp.NewRoot)
	advance(1)

	// 7. Real V2 MergeSplit (1-real + 1-dummy zero-amount input -> leaves 8 & 9 via insertLeavesBatch).
	msDummyResp, err := shieldMS.MergeSplitShield(ctx, &shieldtypes.MsgMergeSplitShield{
		RelayerAddress:    builderAddr,
		CircuitVersion:    fx.MergeSplit1In2OutDummy.CircuitVersion,
		Proof:             mustHexBytes(t, fx.MergeSplit1In2OutDummy.ProofHex),
		MerkleRoot:        mustHexBytes(t, fx.MergeSplit1In2OutDummy.MerkleRootHex),
		Nullifiers:        mustHexSlice(t, fx.MergeSplit1In2OutDummy.NullifiersHex),
		OutputCommitments: mustHexSlice(t, fx.MergeSplit1In2OutDummy.OutputCommitmentsHex),
		RelayFee:          mustAmount(t, fx.MergeSplit1In2OutDummy.RelayFee),
		EncryptedMemos:    mustHexSlice(t, fx.MergeSplit1In2OutDummy.EncryptedMemosHex),
	})
	require.NoError(t, err, "real Circom/snarkjs V2 merge_split_1in_2out_dummy proof must verify on-chain")
	require.Len(t, msDummyResp.InsertedLeaves, 2)
	require.Equal(t, fx.MergeSplit1In2OutDummy.ExpectedLeafIndices[0], msDummyResp.InsertedLeaves[0].LeafIndex)
	require.Equal(t, fx.MergeSplit1In2OutDummy.ExpectedLeafIndices[1], msDummyResp.InsertedLeaves[1].LeafIndex)
	require.Equal(t, mustHexBytes(t, fx.MergeSplit1In2OutDummy.ExpectedNewRootHex), msDummyResp.NewRoot)
	advance(1)

	// 8. Real V2 WithdrawShield Zero-Change Dust-Sweep Full Exit #1 (2-in: withdraw 1,000,000 + dust-sweep relay_fee = 83,500 > 50,000 relay_max).
	//    Negative check: nonzero change_commitment with relay_fee = 83,500 > 50,000 MUST be rejected with ErrRelayFeeExceeded!
	_, err = shieldMS.WithdrawShield(ctx, &shieldtypes.MsgWithdrawShield{
		SignerAddress:    builderAddr,
		RecipientAddress: depositorAddr.String(),
		CircuitVersion:   fx.WithdrawDustSweep2In.CircuitVersion,
		Proof:            mustHexBytes(t, fx.WithdrawDustSweep2In.ProofHex),
		MerkleRoot:       mustHexBytes(t, fx.WithdrawDustSweep2In.MerkleRootHex),
		Nullifiers:       mustHexSlice(t, fx.WithdrawDustSweep2In.NullifiersHex),
		WithdrawAmount:   mustAmount(t, fx.WithdrawDustSweep2In.WithdrawAmount),
		RelayFee:         mustAmount(t, fx.WithdrawDustSweep2In.RelayFee),
		ChangeCommitment: makeTestFr(0x77),
	})
	require.ErrorIs(t, err, shieldtypes.ErrRelayFeeExceeded)

	depBeforeW1 := application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount.Uint64()
	relayerBeforeW1 := application.BankKeeper.GetBalance(ctx, builderRaw, denom).Amount.Uint64()
	w1Resp, err := shieldMS.WithdrawShield(ctx, &shieldtypes.MsgWithdrawShield{
		SignerAddress:       builderAddr,
		RecipientAddress:    depositorAddr.String(),
		CircuitVersion:      fx.WithdrawDustSweep2In.CircuitVersion,
		Proof:               mustHexBytes(t, fx.WithdrawDustSweep2In.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.WithdrawDustSweep2In.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.WithdrawDustSweep2In.NullifiersHex),
		WithdrawAmount:      mustAmount(t, fx.WithdrawDustSweep2In.WithdrawAmount),
		RelayFee:            mustAmount(t, fx.WithdrawDustSweep2In.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.WithdrawDustSweep2In.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.WithdrawDustSweep2In.ChangeEncryptedMemoHex),
	})
	require.NoError(t, err, "real Circom/snarkjs V2 withdraw_dust_sweep_2in proof must verify on-chain")
	require.Nil(t, w1Resp.XChangeLeafIndex, "zero-change dust-sweep exit must insert no change leaf")
	require.Equal(t, mustHexBytes(t, fx.WithdrawDustSweep2In.ExpectedNewRootHex), w1Resp.NewRoot)
	require.Equal(t, depBeforeW1+1_000_000, application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount.Uint64())
	require.Equal(t, relayerBeforeW1+83_500, application.BankKeeper.GetBalance(ctx, builderRaw, denom).Amount.Uint64())

	// 9. Transition UNIVERSAL_JOIN_SPLIT circuit 5 to WITHDRAW_ONLY:
	//    non-withdraw actions must be rejected, while boundary dust-sweep withdrawal (relay_fee = 149,999 == relay_max + minDenom - 1) succeeds!
	_, err = shieldMS.UpdateShieldCircuitStatus(ctx, &shieldtypes.MsgUpdateShieldCircuitStatus{
		Authority:      authorityStr,
		CircuitVersion: fx.Circuit.CircuitVersion,
		Status:         shieldtypes.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
	})
	require.NoError(t, err)

	_, err = shieldMS.MergeSplitShield(ctx, &shieldtypes.MsgMergeSplitShield{
		RelayerAddress:    builderAddr,
		CircuitVersion:    fx.MergeSplit1In2OutDummy.CircuitVersion,
		Proof:             mustHexBytes(t, fx.MergeSplit1In2OutDummy.ProofHex),
		MerkleRoot:        mustHexBytes(t, fx.MergeSplit1In2OutDummy.MerkleRootHex),
		Nullifiers:        [][]byte{makeTestFr(0x81), makeTestFr(0x82)},
		OutputCommitments: mustHexSlice(t, fx.MergeSplit1In2OutDummy.OutputCommitmentsHex),
		RelayFee:          mustAmount(t, fx.MergeSplit1In2OutDummy.RelayFee),
	})
	require.ErrorIs(t, err, shieldtypes.ErrCircuitNotActive)

	// Negative check: relay_fee = 150,000 (1 above dust_sweep_max_relay_fee = 149,999) is rejected!
	_, err = shieldMS.WithdrawShield(ctx, &shieldtypes.MsgWithdrawShield{
		SignerAddress:    builderAddr,
		RecipientAddress: depositorAddr.String(),
		CircuitVersion:   fx.WithdrawDustSweepBoundary1InDummy.CircuitVersion,
		Proof:            mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.ProofHex),
		MerkleRoot:       mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.MerkleRootHex),
		Nullifiers:       mustHexSlice(t, fx.WithdrawDustSweepBoundary1InDummy.NullifiersHex),
		WithdrawAmount:   mustAmount(t, fx.WithdrawDustSweepBoundary1InDummy.WithdrawAmount),
		RelayFee:         shared.NewAmount(150_000),
		ChangeCommitment: mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.ChangeCommitmentHex),
	})
	require.ErrorIs(t, err, shieldtypes.ErrRelayFeeExceeded)

	depBeforeW2 := application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount.Uint64()
	relayerBeforeW2 := application.BankKeeper.GetBalance(ctx, builderRaw, denom).Amount.Uint64()
	w2Resp, err := shieldMS.WithdrawShield(ctx, &shieldtypes.MsgWithdrawShield{
		SignerAddress:       builderAddr,
		RecipientAddress:    depositorAddr.String(),
		CircuitVersion:      fx.WithdrawDustSweepBoundary1InDummy.CircuitVersion,
		Proof:               mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.ProofHex),
		MerkleRoot:          mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.MerkleRootHex),
		Nullifiers:          mustHexSlice(t, fx.WithdrawDustSweepBoundary1InDummy.NullifiersHex),
		WithdrawAmount:      mustAmount(t, fx.WithdrawDustSweepBoundary1InDummy.WithdrawAmount),
		RelayFee:            mustAmount(t, fx.WithdrawDustSweepBoundary1InDummy.RelayFee),
		ChangeCommitment:    mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.ChangeCommitmentHex),
		ChangeEncryptedMemo: mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.ChangeEncryptedMemoHex),
	})
	require.NoError(t, err, "real Circom/snarkjs V2 withdraw_dust_sweep_boundary_1in_dummy proof must verify on-chain under WITHDRAW_ONLY")
	require.Nil(t, w2Resp.XChangeLeafIndex)
	require.Equal(t, mustHexBytes(t, fx.WithdrawDustSweepBoundary1InDummy.ExpectedNewRootHex), w2Resp.NewRoot)
	require.Equal(t, depBeforeW2+100_000, application.BankKeeper.GetBalance(ctx, depositorAddr, denom).Amount.Uint64())
	require.Equal(t, relayerBeforeW2+149_999, application.BankKeeper.GetBalance(ctx, builderRaw, denom).Amount.Uint64())

	// Pool balance must now be 100% drained to 0 (zero trapped dust anywhere in pool or isolated owner!).
	poolBalFinal := application.BankKeeper.GetBalance(ctx, application.AuthKeeper.GetModuleAddress(shieldtypes.PoolModuleName), denom).Amount.Uint64()
	require.Equal(t, uint64(0), poolBalFinal, "100%% of deposited funds must exit cleanly with zero trapped dust")

	// 10. All cross-module, task escrow, shield runtime invariants, and Genesis export/validate MUST pass!
	require.NoError(t, application.EnsureCrossModuleReferences(ctx))
	require.NoError(t, application.TaskKeeper.EnsureEscrowReservedInvariant(ctx))
	for _, check := range application.ShieldKeeper.InvariantChecks() {
		require.NoError(t, check.Check(ctx), "shield invariant %s failed", check.Name)
	}
	exported, err := application.ShieldKeeper.ExportGenesis(ctx)
	require.NoError(t, err)
	require.NoError(t, application.ShieldKeeper.ValidateGenesis(*exported))
}
