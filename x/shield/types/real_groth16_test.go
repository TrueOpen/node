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
