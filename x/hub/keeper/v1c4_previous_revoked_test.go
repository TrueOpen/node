package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// C4 code audit round 1 M2: a Task Builder's previous generation retired by a
// revocation is told apart from one retired by an ordinary rotation.
func TestPreviousGenerationRevokedTellsRevocationFromRotation(t *testing.T) {
	rotated := participantIdentityState{PreviousRetiredHeight: 100, UpdatedHeight: 100, PreviousAuthorizationNonce: 1, AuthorizationNonce: 2}
	require.False(t, previousGenerationRevoked(rotated, shared.ParticipantTypeBuilder), "ordinary rotation")
	revokedThenRotated := participantIdentityState{PreviousRetiredHeight: 80, UpdatedHeight: 100, PreviousAuthorizationNonce: 1, AuthorizationNonce: 2}
	require.True(t, previousGenerationRevoked(revokedThenRotated, shared.ParticipantTypeBuilder), "rotation after a revocation")
	require.False(t, previousGenerationRevoked(participantIdentityState{UpdatedHeight: 100}, shared.ParticipantTypeBuilder), "no previous generation")
	require.False(t, previousGenerationRevoked(revokedThenRotated, shared.ParticipantTypeCortexNode), "Cortex identities are never flagged")
	snapshot := serviceKeySnapshot(revokedThenRotated, shared.ParticipantTypeBuilder)
	require.True(t, snapshot.PreviousRevoked)
}
