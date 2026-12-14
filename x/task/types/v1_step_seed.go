package types

import (
	"crypto/sha256"
	"encoding/binary"
)

// V1StepSeedDomain is the literal of the panel step seed (CHAINFIX1). Like
// the audit coin it is a plain SHA-256 over its own literal, not a domain of
// the Wire registry: every Verifier reads the stored seed from the panel.
const V1StepSeedDomain = "TRUEOPEN_V1_STEP_SEED_V1"

// V1StepSeed derives the step seed of one task's panel from the height seed
// of the first material lock (round 2 N1). anchor is the height of that lock
// and heightSeed the seed the audit draw's rule gives that anchor height: the
// first two verified proposer VRF beacons of distinct proposers from anchor + 2
// on (one when a single validator is bonded), or the degraded or forced seed
// once max_vrf_wait_blocks has passed:
//
//	SHA-256(literal || 0x00 || lp(chain_id) || lp(task_id) || u64be(anchor) ||
//	        lp(height_seed) || degraded)
//
// where lp(x) is the 4-byte big-endian length of x followed by x, and
// degraded is one byte (1 for a degraded or forced height seed).
func V1StepSeed(chainID string, taskID []byte, anchor uint64, heightSeed []byte, degraded bool) []byte {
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
	binary.BigEndian.PutUint64(at[:], anchor)
	h.Write(at[:])
	lp(heightSeed)
	flag := byte(0)
	if degraded {
		flag = 1
	}
	h.Write([]byte{flag})
	return h.Sum(nil)
}
