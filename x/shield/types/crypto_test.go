package types

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/consensys/gnark-crypto/ecc/bn254"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

type shieldPoolFixture struct {
	BN254FrModulusDecimal string           `json:"bn254_fr_modulus_decimal"`
	BN254FrModulusHex     string           `json:"bn254_fr_modulus_hex"`
	FrBoundaryCases       []frBoundaryCase `json:"fr_boundary_cases"`
	PoseidonVectors       struct {
		Keys struct {
			DepositAddrHex  string `json:"deposit_addr_hex"`
			SKHex           string `json:"sk_hex"`
			PKHex           string `json:"pk_hex"`
			NKHex           string `json:"nk_hex"`
			RhoHex          string `json:"rho_hex"`
			NoteSecretHex   string `json:"note_secret_hex"`
			OwnerBindingHex string `json:"owner_binding_hex"`
		} `json:"keys"`
		MerkleDepth32 struct {
			ZeroLevel1Hex     string `json:"zero_level_1_hex"`
			EmptyTreeRootHex  string `json:"empty_tree_root_hex"`
			RootAfterLeaf0Hex string `json:"root_after_leaf0_hex"`
			RootAfterLeaf1Hex string `json:"root_after_leaf1_hex"`
			Leaf0             struct {
				Amount            string `json:"amount"`
				LeafIndex         uint64 `json:"leaf_index"`
				SaltHex           string `json:"salt_hex"`
				NoteCommitmentHex string `json:"note_commitment_hex"`
				NullifierHex      string `json:"nullifier_hex"`
			} `json:"leaf_0"`
			Leaf1RefundSameRho struct {
				Amount            string `json:"amount"`
				LeafIndex         uint64 `json:"leaf_index"`
				SaltHex           string `json:"salt_hex"`
				NoteCommitmentHex string `json:"note_commitment_hex"`
				NullifierHex      string `json:"nullifier_hex"`
			} `json:"leaf_1_refund_same_rho"`
		} `json:"merkle_depth_32"`
	} `json:"poseidon_vectors"`
	Vectors []shieldDomainVector `json:"vectors"`
}

type frBoundaryCase struct {
	Name   string `json:"name"`
	Hex    string `json:"hex"`
	Expect string `json:"expect"`
}

type shieldDomainField struct {
	Name   string              `json:"name"`
	Type   string              `json:"type"`
	UTF8   *string             `json:"utf8,omitempty"`
	Hex    *string             `json:"hex,omitempty"`
	Value  *uint64             `json:"value,omitempty"`
	Bool   *bool               `json:"bool,omitempty"`
	Fields []shieldDomainField `json:"fields,omitempty"`
}

type shieldDomainVector struct {
	Name        string              `json:"name"`
	Domain      string              `json:"domain"`
	Producer    string              `json:"producer"`
	Fields      []shieldDomainField `json:"fields"`
	DigestHex   string              `json:"digest_hex"`
	Fr253Hex    string              `json:"fr_253_hex"`
	Fr253Dec    string              `json:"fr_253_decimal"`
	PreimageHex string              `json:"preimage_hex"`
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func fieldByName(t *testing.T, fields []shieldDomainField, name string) shieldDomainField {
	t.Helper()
	for _, f := range fields {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("missing field %q", name)
	return shieldDomainField{}
}

func TestShieldPoolFixtureVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/shield_pool_v1.json")
	require.NoError(t, err)
	var fx shieldPoolFixture
	require.NoError(t, json.Unmarshal(raw, &fx))

	// 1. Fr modulus & boundary cases.
	require.Equal(t, fx.BN254FrModulusDecimal, fr.Modulus().String())
	for _, tc := range fx.FrBoundaryCases {
		t.Run("fr_"+tc.Name, func(t *testing.T) {
			b := mustHex(t, tc.Hex)
			_, err := ValidateCanonicalFrBytes(b)
			if tc.Expect == "accept" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}

	// 2. Poseidon two-stage commitment, nullifier, and depth-32 Merkle roots.
	keys := fx.PoseidonVectors.Keys
	sk := mustHex(t, keys.SKHex)
	rho := mustHex(t, keys.RhoHex)
	depAddr := mustHex(t, keys.DepositAddrHex)

	pk, err := DeriveSpendPK(sk)
	require.NoError(t, err)
	require.Equal(t, keys.PKHex, hex.EncodeToString(pk))

	nk, err := DeriveNullifierKey(sk)
	require.NoError(t, err)
	require.Equal(t, keys.NKHex, hex.EncodeToString(nk))

	noteSecret, err := DeriveNoteSecret(pk, rho)
	require.NoError(t, err)
	require.Equal(t, keys.NoteSecretHex, hex.EncodeToString(noteSecret))

	ownerBinding, err := DeriveOwnerBinding(depAddr, noteSecret)
	require.NoError(t, err)
	require.Equal(t, keys.OwnerBindingHex, hex.EncodeToString(ownerBinding))

	zeros := ZeroHashes()
	mk := fx.PoseidonVectors.MerkleDepth32
	require.Equal(t, mk.ZeroLevel1Hex, hex.EncodeToString(zeros[1][:]))
	require.Equal(t, mk.EmptyTreeRootHex, hex.EncodeToString(zeros[MerkleTreeDepth][:]))

	amt0, err := shared.ParseAmount(shared.Amount{AtomicUnits: mk.Leaf0.Amount})
	require.NoError(t, err)
	cm0, err := DeriveNoteCommitment(amt0, ownerBinding, mustHex(t, mk.Leaf0.SaltHex))
	require.NoError(t, err)
	require.Equal(t, mk.Leaf0.NoteCommitmentHex, hex.EncodeToString(cm0))

	nf0, err := DeriveNullifier(nk, rho, mk.Leaf0.LeafIndex)
	require.NoError(t, err)
	require.Equal(t, mk.Leaf0.NullifierHex, hex.EncodeToString(nf0))

	amt1, err := shared.ParseAmount(shared.Amount{AtomicUnits: mk.Leaf1RefundSameRho.Amount})
	require.NoError(t, err)
	cm1, err := DeriveNoteCommitment(amt1, ownerBinding, mustHex(t, mk.Leaf1RefundSameRho.SaltHex))
	require.NoError(t, err)
	require.Equal(t, mk.Leaf1RefundSameRho.NoteCommitmentHex, hex.EncodeToString(cm1))

	nf1, err := DeriveNullifier(nk, rho, mk.Leaf1RefundSameRho.LeafIndex)
	require.NoError(t, err)
	require.Equal(t, mk.Leaf1RefundSameRho.NullifierHex, hex.EncodeToString(nf1))
	require.NotEqual(t, nf0, nf1, "same rho at different leaf indices must produce distinct nullifiers")

	// Verify incremental Merkle insertion root after leaf 0 and leaf 1.
	root0 := cm0
	for d := uint32(0); d < MerkleTreeDepth; d++ {
		root0, err = Poseidon2Bytes(root0, zeros[d][:])
		require.NoError(t, err)
	}
	require.Equal(t, mk.RootAfterLeaf0Hex, hex.EncodeToString(root0))

	root1, err := Poseidon2Bytes(cm0, cm1)
	require.NoError(t, err)
	for d := uint32(1); d < MerkleTreeDepth; d++ {
		root1, err = Poseidon2Bytes(root1, zeros[d][:])
		require.NoError(t, err)
	}
	require.Equal(t, mk.RootAfterLeaf1Hex, hex.EncodeToString(root1))

	// 3. All 5 H_FIELDS_V1 binding & refund-salt producers + joint owner proof.
	for _, vec := range fx.Vectors {
		t.Run(vec.Name, func(t *testing.T) {
			var (
				digest []byte
				fr253  []byte
				err    error
			)
			switch vec.Producer {
			case "ShieldCreateSessionBindingV1":
				var skGrant *tasktypes.SessionKeyGrantV1
				if *fieldByName(t, vec.Fields, "has_session_key").Bool {
					skGrant = &tasktypes.SessionKeyGrantV1{
						SessionKey:   mustHex(t, *fieldByName(t, vec.Fields, "session_key_address").Hex),
						ExpiryHeight: *fieldByName(t, vec.Fields, "session_key_expiry_height").Value,
						SpendCap:     shared.NewAmount(*fieldByName(t, vec.Fields, "session_key_spend_cap").Value),
					}
				}
				digest, fr253, err = ShieldCreateSessionBindingV1(ShieldCreateSessionBindingInput{
					ChainID:             *fieldByName(t, vec.Fields, "chain_id").UTF8,
					CircuitVersion:      uint32(*fieldByName(t, vec.Fields, "circuit_version").Value),
					RelayerAddress:      mustHex(t, *fieldByName(t, vec.Fields, "relayer_address").Hex),
					OwnerPubkey:         mustHex(t, *fieldByName(t, vec.Fields, "owner_pubkey").Hex),
					InitialBuilder:      mustHex(t, *fieldByName(t, vec.Fields, "initial_builder").Hex),
					SessionKey:          skGrant,
					RefundOwnerBinding:  mustHex(t, *fieldByName(t, vec.Fields, "refund_owner_binding").Hex),
					InitialDeposit:      *fieldByName(t, vec.Fields, "initial_deposit").Value,
					AdminReserve:        *fieldByName(t, vec.Fields, "admin_reserve").Value,
					RelayFee:            *fieldByName(t, vec.Fields, "relay_fee").Value,
					ChangeCommitment:    mustHex(t, *fieldByName(t, vec.Fields, "change_commitment").Hex),
					ChangeEncryptedMemo: mustHex(t, *fieldByName(t, vec.Fields, "change_encrypted_memo").Hex),
					RefundEncryptedMemo: mustHex(t, *fieldByName(t, vec.Fields, "refund_encrypted_memo").Hex),
				})
			case "ShieldDepositSessionBindingV1":
				digest, fr253, err = ShieldDepositSessionBindingV1(ShieldDepositSessionBindingInput{
					ChainID:             *fieldByName(t, vec.Fields, "chain_id").UTF8,
					CircuitVersion:      uint32(*fieldByName(t, vec.Fields, "circuit_version").Value),
					RelayerAddress:      mustHex(t, *fieldByName(t, vec.Fields, "relayer_address").Hex),
					SessionID:           mustHex(t, *fieldByName(t, vec.Fields, "session_id").Hex),
					RefundOwnerBinding:  mustHex(t, *fieldByName(t, vec.Fields, "refund_owner_binding").Hex),
					DepositAmount:       *fieldByName(t, vec.Fields, "deposit_amount").Value,
					RelayFee:            *fieldByName(t, vec.Fields, "relay_fee").Value,
					ChangeCommitment:    mustHex(t, *fieldByName(t, vec.Fields, "change_commitment").Hex),
					ChangeEncryptedMemo: mustHex(t, *fieldByName(t, vec.Fields, "change_encrypted_memo").Hex),
				})
			case "ShieldMergeSplitBindingV1":
				cmFrame := fieldByName(t, vec.Fields, "output_commitments")
				var cms [][]byte
				for _, f := range cmFrame.Fields[1:] {
					cms = append(cms, mustHex(t, *f.Hex))
				}
				memoFrame := fieldByName(t, vec.Fields, "encrypted_memos")
				var memos [][]byte
				for _, f := range memoFrame.Fields[1:] {
					memos = append(memos, mustHex(t, *f.Hex))
				}
				digest, fr253, err = ShieldMergeSplitBindingV1(ShieldMergeSplitBindingInput{
					ChainID:           *fieldByName(t, vec.Fields, "chain_id").UTF8,
					CircuitVersion:    uint32(*fieldByName(t, vec.Fields, "circuit_version").Value),
					RelayerAddress:    mustHex(t, *fieldByName(t, vec.Fields, "relayer_address").Hex),
					OutputCommitments: cms,
					RelayFee:          *fieldByName(t, vec.Fields, "relay_fee").Value,
					EncryptedMemos:    memos,
				})
			case "ShieldWithdrawBindingV1":
				digest, fr253, err = ShieldWithdrawBindingV1(ShieldWithdrawBindingInput{
					ChainID:             *fieldByName(t, vec.Fields, "chain_id").UTF8,
					CircuitVersion:      uint32(*fieldByName(t, vec.Fields, "circuit_version").Value),
					SignerAddress:       mustHex(t, *fieldByName(t, vec.Fields, "signer_address").Hex),
					RecipientAddress:    mustHex(t, *fieldByName(t, vec.Fields, "recipient_address").Hex),
					WithdrawAmount:      *fieldByName(t, vec.Fields, "withdraw_amount").Value,
					RelayFee:            *fieldByName(t, vec.Fields, "relay_fee").Value,
					ChangeCommitment:    mustHex(t, *fieldByName(t, vec.Fields, "change_commitment").Hex),
					ChangeEncryptedMemo: mustHex(t, *fieldByName(t, vec.Fields, "change_encrypted_memo").Hex),
				})
			case "ShieldRefundSaltV1":
				digest, fr253, err = ShieldRefundSaltV1(
					*fieldByName(t, vec.Fields, "chain_id").UTF8,
					mustHex(t, *fieldByName(t, vec.Fields, "session_id").Hex),
					*fieldByName(t, vec.Fields, "payout_seq").Value,
				)
			case "IsolatedSessionOwnerProofV1":
				var skGrant *tasktypes.SessionKeyGrantV1
				if *fieldByName(t, vec.Fields, "has_session_key").Bool {
					skGrant = &tasktypes.SessionKeyGrantV1{
						SessionKey:   mustHex(t, *fieldByName(t, vec.Fields, "session_key_address").Hex),
						ExpiryHeight: *fieldByName(t, vec.Fields, "session_key_expiry_height").Value,
						SpendCap:     shared.NewAmount(*fieldByName(t, vec.Fields, "session_key_spend_cap").Value),
					}
				}
				var d32 [32]byte
				d32, err = tasktypes.IsolatedSessionOwnerProofDigest(tasktypes.IsolatedSessionOwnerProofInput{
					ChainID:        *fieldByName(t, vec.Fields, "chain_id").UTF8,
					OwnerPubkey:    mustHex(t, *fieldByName(t, vec.Fields, "owner_pubkey").Hex),
					OwnerAddress:   mustHex(t, *fieldByName(t, vec.Fields, "owner_address").Hex),
					FunderKind:     tasktypes.SessionFunderKindV1(*fieldByName(t, vec.Fields, "funder_kind").Value),
					FunderAccount:  mustHex(t, *fieldByName(t, vec.Fields, "funder_account").Hex),
					RefundKind:     tasktypes.SessionRefundKindV1(*fieldByName(t, vec.Fields, "refund_kind").Value),
					RefundTarget:   mustHex(t, *fieldByName(t, vec.Fields, "refund_target").Hex),
					InitialBuilder: mustHex(t, *fieldByName(t, vec.Fields, "initial_builder").Hex),
					InitialDeposit: *fieldByName(t, vec.Fields, "initial_deposit").Value,
					AdminReserve:   *fieldByName(t, vec.Fields, "admin_reserve").Value,
					SessionKey:     skGrant,
				})
				digest = d32[:]
			default:
				t.Fatalf("unhandled producer %q", vec.Producer)
			}
			require.NoError(t, err)
			require.Equal(t, vec.DigestHex, hex.EncodeToString(digest))
			if vec.Fr253Hex != "" {
				require.Equal(t, vec.Fr253Hex, hex.EncodeToString(fr253))
				require.Equal(t, vec.Fr253Dec, new(big.Int).SetBytes(fr253).String())
				_, err = ValidateCanonicalFrBytes(fr253)
				require.NoError(t, err)
			}
		})
	}
}

// buildSyntheticGroth16 constructs a cryptographically valid BN254 Groth16 VK
// and proof satisfying e(A, B) == e(alpha, beta) * e(vk_x, gamma) * e(C, delta)
// for the given public inputs.
func buildSyntheticGroth16(t *testing.T, publicInputs []fr.Element) (*VerifyingKey, Proof) {
	t.Helper()
	_, _, g1Gen, g2Gen := bn254.Generators()

	alphaScalar := big.NewInt(11)
	betaScalar := big.NewInt(13)
	gammaScalar := big.NewInt(17)
	deltaScalar := big.NewInt(19)

	vk := &VerifyingKey{
		IC: make([]bn254.G1Affine, len(publicInputs)+1),
	}
	vk.Alpha.ScalarMultiplication(&g1Gen, alphaScalar)
	vk.Beta.ScalarMultiplication(&g2Gen, betaScalar)
	vk.Gamma.ScalarMultiplication(&g2Gen, gammaScalar)
	vk.Delta.ScalarMultiplication(&g2Gen, deltaScalar)

	// Choose IC[i] = (23 + i) * G1.
	var vkXScalar fr.Element
	ic0 := fr.NewElement(23)
	vkXScalar.Set(&ic0)
	vk.IC[0].ScalarMultiplication(&g1Gen, big.NewInt(23))
	for i, inp := range publicInputs {
		c := uint64(24 + i)
		vk.IC[i+1].ScalarMultiplication(&g1Gen, big.NewInt(int64(c)))
		var term fr.Element
		term.SetUint64(c)
		term.Mul(&term, &inp)
		vkXScalar.Add(&vkXScalar, &term)
	}

	// Pick A = a*G1, B = b*G2, then solve C = (a*b - alpha*beta - vkX*gamma) / delta * G1.
	aFr := fr.NewElement(31)
	bFr := fr.NewElement(37)
	var ab, alphaFr, betaFr, gammaFr, deltaFr, alphaBeta, vkXGamma, num, cFr fr.Element
	alphaFr.SetBigInt(alphaScalar)
	betaFr.SetBigInt(betaScalar)
	gammaFr.SetBigInt(gammaScalar)
	deltaFr.SetBigInt(deltaScalar)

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

	var proof Proof
	proof.A.ScalarMultiplication(&g1Gen, &aBig)
	proof.B.ScalarMultiplication(&g2Gen, &bBig)
	proof.C.ScalarMultiplication(&g1Gen, &cBig)
	return vk, proof
}

func TestGroth16VerifyAndMalformedRejections(t *testing.T) {
	inputs := []fr.Element{Uint64ToFr(100), Uint64ToFr(200), Uint64ToFr(300)}
	vk, proof := buildSyntheticGroth16(t, inputs)

	// Round-trip VK & proof serialization.
	vkBytes := MarshalVK(vk)
	decodedVK, err := UnmarshalVK(vkBytes)
	require.NoError(t, err)
	require.NoError(t, VerifyGroth16(decodedVK, proof, inputs))

	require.NoError(t, decodedVK.Precompute())
	require.NoError(t, VerifyGroth16(decodedVK, proof, inputs))

	proofBytes := EncodeProof(proof)
	require.Len(t, proofBytes, ProofSize)
	decodedProof, err := DecodeProof(proofBytes)
	require.NoError(t, err)
	require.NoError(t, VerifyGroth16(decodedVK, decodedProof, inputs))

	// Tampered public input must fail pairing.
	badInputs := []fr.Element{Uint64ToFr(101), Uint64ToFr(200), Uint64ToFr(300)}
	require.ErrorIs(t, VerifyGroth16(decodedVK, decodedProof, badInputs), ErrInvalidProof)

	// Wrong proof length must fail.
	_, err = DecodeProof(proofBytes[:ProofSize-1])
	require.ErrorIs(t, err, ErrInvalidProof)
	_, err = DecodeProof(append(append([]byte(nil), proofBytes...), 0))
	require.ErrorIs(t, err, ErrInvalidProof)

	// Infinity proof point must fail.
	var infG1 bn254.G1Affine
	infBytes := infG1.Bytes()
	badProof := append([]byte(nil), proofBytes...)
	copy(badProof[:32], infBytes[:])
	_, err = DecodeProof(badProof)
	require.ErrorIs(t, err, ErrInvalidProof)

	// Infinity IC point in VK must fail.
	badVK := *vk
	badVK.IC = append([]bn254.G1Affine(nil), vk.IC...)
	badVK.IC[1] = bn254.G1Affine{}
	_, err = UnmarshalVK(MarshalVK(&badVK))
	require.ErrorIs(t, err, ErrInvalidVerifyingKey)

	// Trailing byte in VK must fail.
	_, err = UnmarshalVK(append(append([]byte(nil), vkBytes...), 0))
	require.ErrorIs(t, err, ErrInvalidVerifyingKey)

	// Circuit record validation.
	withdrawInputs := make([]fr.Element, 7) // k=1 => 1+6 = 7
	wVK, _ := buildSyntheticGroth16(t, withdrawInputs)
	wVKBytes := MarshalVK(wVK)
	wVKHash := sha256.Sum256(wVKBytes)

	rec := ShieldCircuitRecordV1{
		CircuitVersion:   1,
		Kind:             ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
		ProofSystem:      ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
		InputCount:       1,
		OutputCount:      1,
		PublicInputCount: 7,
		Status:           ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
		VerifyingKey:     wVKBytes,
		VerifyingKeyHash: wVKHash[:],
		ActivatedHeight:  1,
	}
	_, err = ValidateCircuitRecord(rec)
	require.NoError(t, err)

	// Non-WITHDRAW circuit cannot use WITHDRAW_ONLY.
	badRec := rec
	badRec.Kind = ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION
	badRec.PublicInputCount = 8
	_, err = ValidateCircuitRecord(badRec)
	require.ErrorIs(t, err, ErrInvalidCircuit)

	// UnmarshalVK rejects compressed point header flags on Alpha, G2, and IC.
	for _, off := range []int{0, g1Raw, g1Raw + g2Raw, vkFixedPrefixLength} {
		compVK := append([]byte(nil), wVKBytes...)
		compVK[off] |= 0x80
		_, err = UnmarshalVK(compVK)
		require.ErrorIs(t, err, ErrInvalidVerifyingKey)
	}

	// ExpectedPublicInputCount rejects uint32 overflow inputs.
	_, err = ExpectedPublicInputCount(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION, 0xfffffff9, 1)
	require.ErrorIs(t, err, ErrInvalidCircuit)
	_, err = ExpectedPublicInputCount(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT, 0x80000000, 0x80000000)
	require.ErrorIs(t, err, ErrInvalidCircuit)
}

func TestUniversalJoinSplitCircuitAndPublicInputs(t *testing.T) {
	require.Equal(t, int32(5), int32(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT))
	require.Equal(t, "SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT", ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT.String())
	require.Equal(t, int32(5), ShieldCircuitKindV1_value["SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT"])

	// Arity rules: UNIVERSAL_JOIN_SPLIT requires input_count == 2, output_count == 2, public_input_count == 10.
	pubCount, err := ExpectedPublicInputCount(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, 2, 2)
	require.NoError(t, err)
	require.Equal(t, uint32(10), pubCount)

	_, err = ExpectedPublicInputCount(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, 1, 2)
	require.ErrorIs(t, err, ErrInvalidCircuit)
	_, err = ExpectedPublicInputCount(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, 2, 1)
	require.ErrorIs(t, err, ErrInvalidCircuit)

	// Status rules: ACTIVE, WITHDRAW_ONLY, and DISABLED are all legal for UNIVERSAL_JOIN_SPLIT.
	for _, st := range []ShieldCircuitStatusV1{
		ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
		ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
		ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_DISABLED,
	} {
		require.NoError(t, ValidateCircuitStatusForKind(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, st))
	}

	// BuildUniversalJoinSplitPublicInputs checks exact 10-element layout and rejects bad nullifier count / action kind.
	root := Uint64ToFr(11)
	nf0, nf1 := Uint64ToFr(22), Uint64ToFr(33)
	out0, out1 := Uint64ToFr(44), Uint64ToFr(55)
	extLock := Uint64ToFr(88)
	binding := Uint64ToFr(99)

	for _, action := range []ShieldCircuitKindV1{
		ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION,
		ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION,
		ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT,
		ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
	} {
		pub, err := BuildUniversalJoinSplitPublicInputs(root, []fr.Element{nf0, nf1}, out0, out1, 66, 77, extLock, action, binding)
		require.NoError(t, err)
		require.Equal(t, []fr.Element{
			root,
			nf0,
			nf1,
			out0,
			out1,
			Uint64ToFr(66),
			Uint64ToFr(77),
			extLock,
			Uint64ToFr(uint64(action)),
			binding,
		}, pub)
	}

	_, err = BuildUniversalJoinSplitPublicInputs(root, []fr.Element{nf0}, out0, out1, 66, 77, extLock, ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW, binding)
	require.ErrorIs(t, err, ErrInvalidFieldElement)
	_, err = BuildUniversalJoinSplitPublicInputs(root, []fr.Element{nf0, nf1}, out0, out1, 66, 77, extLock, ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, binding)
	require.ErrorIs(t, err, ErrInvalidCircuit)
	_, err = BuildUniversalJoinSplitPublicInputs(root, []fr.Element{nf0, nf1}, out0, out1, 66, 77, extLock, ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNSPECIFIED, binding)
	require.ErrorIs(t, err, ErrInvalidCircuit)

	// ValidateCircuitRecord accepts a 10-input UNIVERSAL_JOIN_SPLIT VK in WITHDRAW_ONLY.
	uVK, _ := buildSyntheticGroth16(t, make([]fr.Element, 10))
	uVKBytes := MarshalVK(uVK)
	uVKHash := sha256.Sum256(uVKBytes)
	uRec := ShieldCircuitRecordV1{
		CircuitVersion:   5,
		Kind:             ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT,
		ProofSystem:      ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
		InputCount:       2,
		OutputCount:      2,
		PublicInputCount: 10,
		Status:           ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
		VerifyingKey:     uVKBytes,
		VerifyingKeyHash: uVKHash[:],
		ActivatedHeight:  1,
	}
	_, err = ValidateCircuitRecord(uRec)
	require.NoError(t, err)
}
