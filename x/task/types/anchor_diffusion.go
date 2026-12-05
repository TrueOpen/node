package types

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

// DiffusionSampleDomainV1 is the literal prefix of the step checker's sample
// derivation for an audit of anchor commitment schema version 3. The checker
// concatenates its inputs without length prefixes, and the chain derives the
// same two values so that every panel member checks the steps the chain drew.
const DiffusionSampleDomainV1 = "IVC-SAMPLE-1"

// DiffusionSamplePositions derives the two raw sample values of an audit of
// anchor commitment schema version 3:
//
//	h = SHA-256("IVC-SAMPLE-1" || sample_beacon || ascii(lowercase hex of task_id))
//	positions = [u64_be(h[0:8]), u64_be(h[8:16])]
//
// The values are recorded in this order, neither sorted nor required to
// differ. The chain does not know the spec's step count, so a verifier maps
// them to steps: half = floor(S/2), steps = [p0 mod half, half + p1 mod (S - half)].
func DiffusionSamplePositions(sampleBeacon, taskID []byte) ([]uint64, error) {
	if len(sampleBeacon) != Hash32Len || len(taskID) != Hash32Len {
		return nil, fmt.Errorf("diffusion sampling needs a 32-byte beacon and a 32-byte task id")
	}
	h := sha256.New()
	h.Write([]byte(DiffusionSampleDomainV1))
	h.Write(sampleBeacon)
	h.Write([]byte(hex.EncodeToString(taskID)))
	sum := h.Sum(nil)
	return []uint64{binary.BigEndian.Uint64(sum[0:8]), binary.BigEndian.Uint64(sum[8:16])}, nil
}
