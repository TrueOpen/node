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
