package types

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// The fixture is Wire's testdata/v1/hub/model_profile_diffusion_v1.json, byte
// for byte: one diffusion profile from its model id to its registration digest.
func TestDiffusionProfileMatchesTheWireVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/model_profile_diffusion_v1.json")
	require.NoError(t, err)
	var doc struct {
		ChainID         string `json:"chain_id"`
		ProposerAddress string `json:"proposer_address"`
		Vectors         []struct {
			Name        string `json:"name"`
			Domain      string `json:"domain"`
			PayloadUTF8 string `json:"payload_utf8"`
			DigestHex   string `json:"digest_hex"`
		} `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	vectors := map[string]string{}
	var projectionPayload, registrationPayload string
	for _, vector := range doc.Vectors {
		vectors[vector.Domain] = vector.DigestHex
		switch vector.Domain {
		case shared.DomainModelChainProjectionV3:
			projectionPayload = vector.PayloadUTF8
		case shared.DomainModelRegistrationDigestV3:
			registrationPayload = vector.PayloadUTF8
		}
	}
	require.NotEmpty(t, projectionPayload)
	require.NotEmpty(t, registrationPayload)

	// The registrant's canonical projection parses into the typed projection
	// the Keeper registers, and re-encodes to the same bytes.
	projection, err := ParseModelProfileProjectionJSON([]byte(projectionPayload))
	require.NoError(t, err)
	require.Equal(t, shared.DiffusionRuntimeClassV1, projection.RuntimeClass)
	encoded, err := CanonicalModelProfileProjection(projection)
	require.NoError(t, err)
	require.Equal(t, projectionPayload, string(encoded))

	evidence, err := EvidenceSchemaHash(projection)
	require.NoError(t, err)
	require.Equal(t, vectors[shared.DomainEvidenceSchemaV1], hex.EncodeToString(evidence))
	require.Equal(t, vectors[shared.DomainModelIDV1], hex.EncodeToString(projection.ModelId))

	digest, _, err := ModelRegistrationDigest(doc.ChainID, doc.ProposerAddress, projection)
	require.NoError(t, err)
	require.Equal(t, vectors[shared.DomainModelRegistrationDigestV3], hex.EncodeToString(digest))

	requirement, ok := shared.DiffusionAnchorRequirement(projection.VerificationProfile.EvidenceSchema)
	require.True(t, ok)
	require.Len(t, requirement.RegistrationHash, 32)
	require.False(t, bytes.Equal(requirement.RegistrationHash, make([]byte, 32)))
}
