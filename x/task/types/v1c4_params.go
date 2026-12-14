package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C4 parameters (VerificationParamsV1 106, 107; design §2.3).
// Default* stays the proto zero; the values below are only installed by
// WithV1Recommended. The chain never acts on them: Nexus and Cortex read them
// to choose between the inline path and object storage.
const (
	RecommendedInlineOutputMaxBytes = uint64(2 << 20) // 2 MiB
	RecommendedInlineInputMaxBytes  = uint64(8 << 20) // 8 MiB

	V1InlineMinBytes       = uint64(64 << 10)
	V1InlineOutputMaxBytes = uint64(16 << 20)
	V1InlineInputMaxBytes  = uint64(64 << 20)
)

func (p TaskParamsV1) withV1C4Recommended() TaskParamsV1 {
	p.Verification.InlineOutputMaxBytes = RecommendedInlineOutputMaxBytes
	p.Verification.InlineInputMaxBytes = RecommendedInlineInputMaxBytes
	return p
}

func (p TaskParamsV1) v1C4FieldsUnset() bool {
	return p.Verification.InlineOutputMaxBytes == 0 && p.Verification.InlineInputMaxBytes == 0
}

// validateV1C4Params: a body below schema version 3 cannot frame the C4
// fields; with the switch on both must be inside their design ranges.
func (p TaskParamsV1) validateV1C4Params() error {
	if p.SchemaVersion < TaskParamsSchemaVersionV3 {
		if !p.v1C4FieldsUnset() {
			return fmt.Errorf("V1 protocol parameters require schema_version %d", TaskParamsSchemaVersionV3)
		}
		return nil
	}
	if !p.Verification.V1ProtocolEnabled {
		return nil
	}
	v := p.Verification
	if v.InlineOutputMaxBytes < V1InlineMinBytes || v.InlineOutputMaxBytes > V1InlineOutputMaxBytes {
		return fmt.Errorf("verification.inline_output_max_bytes must be in [%d, %d]", V1InlineMinBytes, V1InlineOutputMaxBytes)
	}
	if v.InlineInputMaxBytes < V1InlineMinBytes || v.InlineInputMaxBytes > V1InlineInputMaxBytes {
		return fmt.Errorf("verification.inline_input_max_bytes must be in [%d, %d]", V1InlineMinBytes, V1InlineInputMaxBytes)
	}
	return nil
}

// v1C4VerificationCanonicalFields frames VerificationParamsV1 fields 106 and
// 107, after C3's 86-105 and before 150.
func v1C4VerificationCanonicalFields(v VerificationParamsV1) []shared.CanonicalFieldV1 {
	return shared.RawCanonicalFieldsV1(
		shared.Uint64BE(v.InlineOutputMaxBytes),
		shared.Uint64BE(v.InlineInputMaxBytes),
	)
}
