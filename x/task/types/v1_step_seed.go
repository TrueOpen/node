package types

import (
	"crypto/sha256"
	"encoding/binary"
)

// V1StepSeedDomain is the literal of the panel step seed (CHAINFIX1). Like
// the audit coin it is a plain SHA-256 over its own literal, not a domain of
// the Wire registry: nothing outside the chain recomputes it, every
// Verifier reads the stored seed from the panel.
const V1StepSeedDomain = "TRUEOPEN_V1_STEP_SEED_V1"

// V1StepSeed derives the step seed of one task's panel from the beacon of the
// block the verify window opened in:
//
//	SHA-256(literal || 0x00 || lp(chain_id) || lp(task_id) || u64be(height) ||
//	        lp(proposer) || lp(randomness) || degraded)
//
// where lp(x) is the 4-byte big-endian length of x followed by x, and
// degraded is one byte (1 when randomness is the block hash because the block
// carried no verified proposer beacon).
func V1StepSeed(chainID string, taskID []byte, height uint64, proposer string, randomness []byte, degraded bool) []byte {
	h := sha256.New()
	h.Write([]byte(V1StepSeedDomain))
	h.Write([]byte{0})
	lp := func(field []byte) {
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(field)))
		h.Write(size[:])
		h.Write(field)
	}
	lp([]byte(chainID))
	lp(taskID)
	var at [8]byte
	binary.BigEndian.PutUint64(at[:], height)
	h.Write(at[:])
	lp([]byte(proposer))
	lp(randomness)
	flag := byte(0)
	if degraded {
		flag = 1
	}
	h.Write([]byte{flag})
	return h.Sum(nil)
}
