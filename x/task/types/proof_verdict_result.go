package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// ProofVerdictResultDigest derives the value a panel-round ResultReceiptV3
// carries as verifier_value_root:
//
//	H_FIELDS_V1("TRUEOPEN_PROOF_VERDICT_RESULT_V1",
//	  chain_id, task_id, uint32_be(verify_round), verifier_operator_address,
//	  opening_hash, proof_hash, uint32_be(verdict), position_verdicts)
//
// position_verdicts is one field: uint32_be(count) followed, in message order,
// by uint64_be(position) || uint32_be(verdict) per entry. The reason strings
// are informational and are not part of the preimage. An abstention (verdict
// NO_VERDICT) appends uint32_be(abstain_reason) as a ninth field. The existing
// TRUEOPEN_RESULT_COMMITMENT_V3 preimage contains verifier_value_root, so the
// Verifier's commit binds the verdict.
func ProofVerdictResultDigest(
	chainID string,
	taskID []byte,
	verifyRound uint32,
	verifierOperatorAddress string,
	result ProofVerdictResultV1,
) ([32]byte, error) {
	chain, err := canonicalUTF8Field("chain_id", chainID)
	if err != nil {
		return [32]byte{}, err
	}
	task, err := canonicalHash32("task_id", taskID)
	if err != nil {
		return [32]byte{}, err
	}
	verifier, err := CanonicalOperatorAddressBytes("verifier_operator_address", verifierOperatorAddress)
	if err != nil {
		return [32]byte{}, err
	}
	opening, err := canonicalHash32("opening_hash", result.OpeningHash)
	if err != nil {
		return [32]byte{}, err
	}
	proof, err := canonicalHash32("proof_hash", result.ProofHash)
	if err != nil {
		return [32]byte{}, err
	}
	if result.Verdict < 0 || len(result.Verdicts) > int(^uint32(0)>>1) {
		return [32]byte{}, fmt.Errorf("proof verdict is out of range")
	}
	positions := make([]byte, 0, 4+12*len(result.Verdicts))
	positions = append(positions, shared.Uint32BE(uint32(len(result.Verdicts)))...)
	for _, entry := range result.Verdicts {
		if entry.Verdict < 0 {
			return [32]byte{}, fmt.Errorf("position verdict is out of range")
		}
		positions = append(positions, shared.Uint64BE(entry.Position)...)
		positions = append(positions, shared.Uint32BE(uint32(entry.Verdict))...)
	}
	fields := [][]byte{
		chain,
		task,
		shared.Uint32BE(verifyRound),
		verifier,
		opening,
		proof,
		shared.Uint32BE(uint32(result.Verdict)),
		positions,
	}
	// An abstention (anchor commitment schema version 3 only) commits to its
	// reason as a ninth field. Every other verdict frames the eight fields it
	// always had, so its digest is unchanged.
	if result.Verdict == AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT {
		if result.AbstainReason < 0 {
			return [32]byte{}, fmt.Errorf("abstain reason is out of range")
		}
		fields = append(fields, shared.Uint32BE(uint32(result.AbstainReason)))
	}
	return canonicalTaskDigestV1(shared.DomainProofVerdictResultV1, fields...)
}
