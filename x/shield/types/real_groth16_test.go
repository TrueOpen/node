package types

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/stretchr/testify/require"
)

type realGroth16Fixture struct {
	Schema   string `json:"schema"`
	ChainID  string `json:"chain_id"`
	Circuits []struct {
		Name                string `json:"name"`
		CircuitVersion      uint32 `json:"circuit_version"`
		Kind                string `json:"kind"`
		InputCount          uint32 `json:"input_count"`
		OutputCount         uint32 `json:"output_count"`
		PublicInputCount    uint32 `json:"public_input_count"`
		VerifyingKeyHex     string `json:"verifying_key_hex"`
		VerifyingKeyHashHex string `json:"verifying_key_hash_hex"`
	} `json:"circuits"`
	MergeSplit struct {
		CircuitVersion uint32   `json:"circuit_version"`
		ProofHex       string   `json:"proof_hex"`
		PublicSignals  []string `json:"public_signals"`
	} `json:"merge_split"`
	CreateSession struct {
		CircuitVersion uint32   `json:"circuit_version"`
		ProofHex       string   `json:"proof_hex"`
		PublicSignals  []string `json:"public_signals"`
	} `json:"create_session"`
	DepositSession struct {
		CircuitVersion uint32   `json:"circuit_version"`
		ProofHex       string   `json:"proof_hex"`
		PublicSignals  []string `json:"public_signals"`
	} `json:"deposit_session"`
	DummySplit struct {
		CircuitVersion uint32   `json:"circuit_version"`
		ProofHex       string   `json:"proof_hex"`
		PublicSignals  []string `json:"public_signals"`
	} `json:"dummy_split"`
	WithdrawRefund struct {
		CircuitVersion uint32   `json:"circuit_version"`
		ProofHex       string   `json:"proof_hex"`
		PublicSignals  []string `json:"public_signals"`
	} `json:"withdraw_refund"`
}

func parseCircuitKind(t *testing.T, name string) ShieldCircuitKindV1 {
	t.Helper()
	switch name {
	case "CREATE_SESSION":
		return ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION
	case "DEPOSIT_SESSION":
		return ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION
	case "MERGE_SPLIT":
		return ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT
	case "WITHDRAW":
		return ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW
	case "UNIVERSAL_JOIN_SPLIT":
		return ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT
	default:
		t.Fatalf("unknown circuit kind %q", name)
		return 0
	}
}

func parseDecimalFrSignals(t *testing.T, signals []string) []fr.Element {
	t.Helper()
	out := make([]fr.Element, len(signals))
	for i, s := range signals {
		bi, ok := new(big.Int).SetString(s, 10)
		require.True(t, ok, "signal[%d] invalid decimal %q", i, s)
		require.Less(t, bi.Cmp(fr.Modulus()), 0, "signal[%d] >= BN254 Fr modulus", i)
		out[i].SetBigInt(bi)
	}
	return out
}

func TestRealCircomSnarkjsGroth16CrossLanguageVerification(t *testing.T) {
	raw, err := os.ReadFile("testdata/real_groth16_vectors.json")
	require.NoError(t, err)

	var fx realGroth16Fixture
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.Equal(t, "trueopen.shield.real_groth16_vectors.v1", fx.Schema)
	require.Len(t, fx.Circuits, 4)

	vksRaw := make(map[uint32]*VerifyingKey, 4)
	vksPre := make(map[uint32]*VerifyingKey, 4)
	for _, c := range fx.Circuits {
		vkBytes, err := hex.DecodeString(c.VerifyingKeyHex)
		require.NoError(t, err)
		vkHash, err := hex.DecodeString(c.VerifyingKeyHashHex)
		require.NoError(t, err)

		rec := ShieldCircuitRecordV1{
			CircuitVersion:   c.CircuitVersion,
			Kind:             parseCircuitKind(t, c.Kind),
			ProofSystem:      ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
			InputCount:       c.InputCount,
			OutputCount:      c.OutputCount,
			PublicInputCount: c.PublicInputCount,
			Status:           ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
			VerifyingKey:     vkBytes,
			VerifyingKeyHash: vkHash,
			ActivatedHeight:  1,
		}
		vk, err := ValidateCircuitRecord(rec)
		require.NoError(t, err, "circuit %s VK failed strict gnark validation", c.Name)
		vksRaw[c.CircuitVersion] = vk

		vkPre, err := UnmarshalVK(vkBytes)
		require.NoError(t, err)
		require.NoError(t, vkPre.Precompute())
		vksPre[c.CircuitVersion] = vkPre
	}

	cases := []struct {
		name           string
		circuitVersion uint32
		proofHex       string
		publicSignals  []string
	}{
		{"merge_split_2in_2out", fx.MergeSplit.CircuitVersion, fx.MergeSplit.ProofHex, fx.MergeSplit.PublicSignals},
		{"create_session_1in_1change", fx.CreateSession.CircuitVersion, fx.CreateSession.ProofHex, fx.CreateSession.PublicSignals},
		{"deposit_session_1in_1change", fx.DepositSession.CircuitVersion, fx.DepositSession.ProofHex, fx.DepositSession.PublicSignals},
		{"merge_split_1real_1dummy", fx.DummySplit.CircuitVersion, fx.DummySplit.ProofHex, fx.DummySplit.PublicSignals},
		{"withdraw_refund_nonzero_salt", fx.WithdrawRefund.CircuitVersion, fx.WithdrawRefund.ProofHex, fx.WithdrawRefund.PublicSignals},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proofBytes, err := hex.DecodeString(tc.proofHex)
			require.NoError(t, err)
			require.Len(t, proofBytes, ProofSize)

			proof, err := DecodeProof(proofBytes)
			require.NoError(t, err, "DecodeProof failed on real snarkjs proof")
			require.True(t, bytes.Equal(proofBytes, EncodeProof(proof)), "EncodeProof(DecodeProof(b)) round-trip mismatch")

			inputs := parseDecimalFrSignals(t, tc.publicSignals)
			require.NoError(t, VerifyGroth16(vksRaw[tc.circuitVersion], proof, inputs), "unprecomputed VerifyGroth16 failed")
			require.NoError(t, VerifyGroth16(vksPre[tc.circuitVersion], proof, inputs), "precomputed VerifyGroth16 failed")

			// Every single public input slot must be constrained: mutating any slot by +1 must fail verification.
			var one fr.Element
			one.SetUint64(1)
			for i := range inputs {
				tampered := append([]fr.Element(nil), inputs...)
				tampered[i].Add(&tampered[i], &one)
				require.Error(t, VerifyGroth16(vksPre[tc.circuitVersion], proof, tampered),
					"mutating public input[%d] must invalidate real Groth16 proof", i)
			}

			// Flipping a bit inside the 128-byte proof must fail decode or pairing verification.
			badProofBytes := bytes.Clone(proofBytes)
			badProofBytes[len(badProofBytes)-1] ^= 0x01
			if badProof, decErr := DecodeProof(badProofBytes); decErr == nil {
				require.Error(t, VerifyGroth16(vksPre[tc.circuitVersion], badProof, inputs),
					"bit-flipped proof must fail VerifyGroth16")
			}

			// Verifying against a different circuit's VK (same public input count when applicable) must fail.
			otherVersion := (tc.circuitVersion % 4) + 1
			if otherVersion == 1 {
				otherVersion = 2
			}
			if otherVersion != tc.circuitVersion && len(vksPre[otherVersion].IC) == len(inputs)+1 {
				require.Error(t, VerifyGroth16(vksPre[otherVersion], proof, inputs),
					"cross-circuit VK verification must fail")
			}
		})
	}
}

type realGroth16V2ProofVector struct {
	CircuitVersion uint32   `json:"circuit_version"`
	ActionKind     uint32   `json:"action_kind"`
	ProofHex       string   `json:"proof_hex"`
	PublicSignals  []string `json:"public_signals"`
}

type realGroth16V2Fixture struct {
	Schema  string `json:"schema"`
	ChainID string `json:"chain_id"`
	Circuit struct {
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
	CreateSession2In                  realGroth16V2ProofVector `json:"create_session_2in"`
	DepositSession2In                 realGroth16V2ProofVector `json:"deposit_session_2in"`
	MergeSplit2In2Out                 realGroth16V2ProofVector `json:"merge_split_2in_2out"`
	MergeSplit1In2OutDummy            realGroth16V2ProofVector `json:"merge_split_1in_2out_dummy"`
	WithdrawDustSweep2In              realGroth16V2ProofVector `json:"withdraw_dust_sweep_2in"`
	WithdrawDustSweepBoundary1InDummy realGroth16V2ProofVector `json:"withdraw_dust_sweep_boundary_1in_dummy"`
}

func TestRealCircomSnarkjsUniversalJoinSplitV2Verification(t *testing.T) {
	raw, err := os.ReadFile("testdata/real_groth16_v2_vectors.json")
	require.NoError(t, err)

	var fx realGroth16V2Fixture
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.Equal(t, "trueopen.shield.real_groth16_v2_vectors.v1", fx.Schema)
	require.Equal(t, int32(ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT), fx.Circuit.KindEnumNumber)
	require.Equal(t, uint32(2), fx.Circuit.InputCount)
	require.Equal(t, uint32(2), fx.Circuit.OutputCount)
	require.Equal(t, uint32(10), fx.Circuit.PublicInputCount)

	vkBytes, err := hex.DecodeString(fx.Circuit.VerifyingKeyHex)
	require.NoError(t, err)
	vkHash, err := hex.DecodeString(fx.Circuit.VerifyingKeyHashHex)
	require.NoError(t, err)

	rec := ShieldCircuitRecordV1{
		CircuitVersion:   fx.Circuit.CircuitVersion,
		Kind:             parseCircuitKind(t, fx.Circuit.Kind),
		ProofSystem:      ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
		InputCount:       fx.Circuit.InputCount,
		OutputCount:      fx.Circuit.OutputCount,
		PublicInputCount: fx.Circuit.PublicInputCount,
		Status:           ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
		VerifyingKey:     vkBytes,
		VerifyingKeyHash: vkHash,
		ActivatedHeight:  1,
	}
	vkRaw, err := ValidateCircuitRecord(rec)
	require.NoError(t, err, "shield_joinsplit_v2 VK failed strict gnark validation")
	require.True(t, bytes.Equal(vkBytes, MarshalVK(vkRaw)), "MarshalVK(UnmarshalVK(vk)) round-trip mismatch")

	// WITHDRAW_ONLY must also validate cleanly on UNIVERSAL_JOIN_SPLIT.
	withdrawOnlyRec := rec
	withdrawOnlyRec.Status = ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY
	_, err = ValidateCircuitRecord(withdrawOnlyRec)
	require.NoError(t, err)

	vkPre, err := UnmarshalVK(vkBytes)
	require.NoError(t, err)
	require.NoError(t, vkPre.Precompute())

	cases := []struct {
		name string
		vec  realGroth16V2ProofVector
	}{
		{"create_session_2in", fx.CreateSession2In},
		{"deposit_session_2in", fx.DepositSession2In},
		{"merge_split_2in_2out", fx.MergeSplit2In2Out},
		{"merge_split_1in_2out_dummy", fx.MergeSplit1In2OutDummy},
		{"withdraw_dust_sweep_2in", fx.WithdrawDustSweep2In},
		{"withdraw_dust_sweep_boundary_1in_dummy", fx.WithdrawDustSweepBoundary1InDummy},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, fx.Circuit.CircuitVersion, tc.vec.CircuitVersion)
			require.Len(t, tc.vec.PublicSignals, 10)

			proofBytes, err := hex.DecodeString(tc.vec.ProofHex)
			require.NoError(t, err)
			require.Len(t, proofBytes, ProofSize)

			proof, err := DecodeProof(proofBytes)
			require.NoError(t, err, "DecodeProof failed on real snarkjs V2 proof")
			require.True(t, bytes.Equal(proofBytes, EncodeProof(proof)))

			inputs := parseDecimalFrSignals(t, tc.vec.PublicSignals)
			// Verify BuildUniversalJoinSplitPublicInputs matches the 10 decimal public signals verbatim.
			built, err := BuildUniversalJoinSplitPublicInputs(
				inputs[0],
				[]fr.Element{inputs[1], inputs[2]},
				inputs[3],
				inputs[4],
				inputs[5].Uint64(),
				inputs[6].Uint64(),
				inputs[7],
				ShieldCircuitKindV1(tc.vec.ActionKind),
				inputs[9],
			)
			require.NoError(t, err)
			require.Equal(t, inputs, built)

			require.NoError(t, VerifyGroth16(vkRaw, proof, inputs), "unprecomputed VerifyGroth16 failed")
			require.NoError(t, VerifyGroth16(vkPre, proof, inputs), "precomputed VerifyGroth16 failed")

			// Every single one of the 10 public input slots must be bound in the QAP: mutating slot[i] by +1 must fail!
			var one fr.Element
			one.SetUint64(1)
			for i := range inputs {
				tampered := append([]fr.Element(nil), inputs...)
				tampered[i].Add(&tampered[i], &one)
				require.Error(t, VerifyGroth16(vkPre, proof, tampered),
					"mutating V2 public input[%d] must invalidate real Groth16 proof", i)
			}

			// Flipping a bit inside the 128-byte compressed proof must fail decode or pairing verification.
			badProofBytes := bytes.Clone(proofBytes)
			badProofBytes[len(badProofBytes)-1] ^= 0x01
			if badProof, decErr := DecodeProof(badProofBytes); decErr == nil {
				require.Error(t, VerifyGroth16(vkPre, badProof, inputs),
					"bit-flipped V2 proof must fail VerifyGroth16")
			}
		})
	}
}
