package types

import (
	"fmt"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// MinimumProverBondMicro is the ADR-0047 Pool-P minimum staked bond ($2,000 in 6-decimal micro units).
const MinimumProverBondMicro uint64 = 2_000_000_000

// OperatorADR0047Capability describes an operator's ADR-0047 hardware/track capability,
// Prover pool registration, and verification work-unit capacity.
type OperatorADR0047Capability struct {
	OperatorAddress             string
	EnvClassID                  string
	SupportedTracks             []string
	SupportedQuantSpheres       []string
	HPKEPubKey                  []byte
	IsProver                    bool
	ProverBondMicro             uint64
	MaxEpochVerifyCapacityUnits uint64
	InFlightVerifyWorkUnits     uint64
	EffectiveFromHeight         uint64
}

func (c OperatorADR0047Capability) Validate() error {
	if strings.TrimSpace(c.OperatorAddress) == "" || strings.TrimSpace(c.OperatorAddress) != c.OperatorAddress {
		return fmt.Errorf("operator_address must be canonical and non-empty")
	}
	if strings.TrimSpace(c.EnvClassID) != c.EnvClassID {
		return fmt.Errorf("env_class_id must not contain leading/trailing whitespace")
	}
	for _, t := range c.SupportedTracks {
		if !shared.IsADR0047Track(t) {
			return fmt.Errorf("unsupported ADR-0047 track %q", t)
		}
	}
	for _, q := range c.SupportedQuantSpheres {
		if !shared.IsADR0047QuantSphere(q) {
			return fmt.Errorf("unsupported ADR-0047 quantization sphere %q", q)
		}
	}
	if len(c.HPKEPubKey) > 0 {
		if len(c.HPKEPubKey) != 33 || (c.HPKEPubKey[0] != 0x02 && c.HPKEPubKey[0] != 0x03) {
			return fmt.Errorf("hpke_pub_key must be 33-byte compressed secp256k1")
		}
		if _, err := secp256k1.ParsePubKey(c.HPKEPubKey); err != nil {
			return fmt.Errorf("invalid hpke_pub_key: %w", err)
		}
	}
	if c.IsProver {
		if len(c.HPKEPubKey) != 33 {
			return fmt.Errorf("staked Prover must register a 33-byte compressed secp256k1 HPKE public key")
		}
		if c.ProverBondMicro < MinimumProverBondMicro {
			return fmt.Errorf("ProverBond %d micro is below required $2,000 minimum (%d)", c.ProverBondMicro, MinimumProverBondMicro)
		}
	}
	return nil
}

func (c OperatorADR0047Capability) SupportsTrack(track string) bool {
	if track == "" {
		return true
	}
	for _, t := range c.SupportedTracks {
		if t == track {
			return true
		}
	}
	return false
}

func (c OperatorADR0047Capability) SupportsQuantSphere(sphere string) bool {
	if sphere == "" {
		return true
	}
	for _, q := range c.SupportedQuantSpheres {
		if q == sphere {
			return true
		}
	}
	return false
}

// ProfileADR0047Gate binds a (model_id, profile_version) to an ADR-0047 from_height
// capability gate, verification track, quantization sphere, homogeneous env_class_id
// rule, and baseline work-unit denominator for ceil(3.5 * W) deadline scaling.
type ProfileADR0047Gate struct {
	ModelID                    []byte
	ProfileVersion             uint32
	TrackID                    string
	QuantSphere                string
	RequiredEnvClassID         string
	RequireWorkerEnvClassMatch bool
	BaselineVerifyWorkUnits    uint64
	FromHeight                 uint64
}

func (g ProfileADR0047Gate) Validate() error {
	if err := validateRequiredHash32("profile gate model_id", g.ModelID); err != nil {
		return err
	}
	if g.ProfileVersion == 0 {
		return fmt.Errorf("profile_version must be > 0")
	}
	if g.TrackID != "" && !shared.IsADR0047Track(g.TrackID) {
		return fmt.Errorf("unsupported ADR-0047 profile track_id %q", g.TrackID)
	}
	if g.QuantSphere != "" && !shared.IsADR0047QuantSphere(g.QuantSphere) {
		return fmt.Errorf("unsupported ADR-0047 quant_sphere %q", g.QuantSphere)
	}
	if strings.TrimSpace(g.RequiredEnvClassID) != g.RequiredEnvClassID {
		return fmt.Errorf("required_env_class_id must be canonical")
	}
	return nil
}

// ProverCandidateMember represents one staked Pool-P Prover eligible for H+2 5-party VRF draw.
type ProverCandidateMember struct {
	Slot            uint32
	OperatorAddress string
	Weight          uint64
	ProverBondMicro uint64
	HPKEPubKey      []byte
}
