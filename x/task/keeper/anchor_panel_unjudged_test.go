package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Settlement of a delivered task whose drawn panel ended without a decision
// (devnet 2026-12-07, Wan 480p order b5f834da: three overloaded members never
// committed, and the honest Worker was refunded to nothing).

// panelRevealsThenDeadline has every member commit, the given members reveal,
// and closes the round after its reveal deadline. It returns the round.
func (f *anchorPanelFixture) panelRevealsThenDeadline(t *testing.T, reveals ...types.AnchorVerdictV1) types.AnchorPanelRoundState {
	t.Helper()
	round := f.assign(t)
	at := round.AssignmentHeight + 1
	verdicts := append([]types.AnchorVerdictV1(nil), reveals...)
	for len(verdicts) < len(round.Members) {
		verdicts = append(verdicts, votePass)
	}
	for i, member := range round.Members {
		require.NoError(t, f.commit(t, round, member, verdicts[i], at))
	}
	for i := range reveals {
		require.NoError(t, f.reveal(t, round, round.Members[i], verdicts[i], at))
	}
	f.sweep(t, f.clock(t, round, at).RevealDeadline+1)
	audit := f.reload(t)
	require.Equal(t, noVerdict, audit.TaskVerdict)
	require.Equal(t, types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_VERIFIER_PANEL, audit.ResultSource)
	return round
}

// One member revealed PASS and the other two never revealed: no decision, and
// nothing was stated against the Worker. The Worker is paid, the member that
// revealed is paid its seat, the two that did not reveal get nothing and their
// commit_no_result fault, carrying the height their duty was assigned at.
func TestPanelSilentShortOfAPassPaysTheWorkerAndTheRevealer(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	round := f.panelRevealsThenDeadline(t, votePass)
	audit := f.reload(t)
	require.True(t, anchorPanelUnjudgedDelivery(&audit))
	require.False(t, anchorPanelUnverified(&audit))
	assignment, err := f.keeper.ReadTaskAssignment(f.ctx, f.taskKey)
	require.NoError(t, err)
	settlement, err := f.settleNow(t, audit.ResultHeight+1)
	require.NoError(t, err)
	f.requireUnjudgedPaid(t, settlement, 1)
	require.Len(t, f.hubState.verifierFaults, 2)
	for i, member := range round.Members[1:] {
		f.requireVerifierFault(t, i, member, hubtypes.FaultTypeCommitNoResult, assignment.ResultRevealMissingSlashBps)
		require.Equal(t, round.AssignmentHeight, f.hubState.verifierFaults[i].DutyAssignedHeight,
			"the Hub learns when the missed duty was assigned")
	}
}

// A drawn panel that never commits: every member gets verifier_miss with the
// assignment height of its duty, and the Worker is paid.
func TestSilentPanelMissesCarryTheAssignmentHeight(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	round := f.assign(t)
	f.sweep(t, f.commitDeadline(t, round)+1)
	audit := f.reload(t)
	settlement, err := f.settleNow(t, audit.ResultHeight+1)
	require.NoError(t, err)
	f.requireUnjudgedPaid(t, settlement, 0)
	require.Len(t, f.hubState.verifierFaults, 3)
	for i, member := range round.Members {
		f.requireVerifierFault(t, i, member, hubtypes.FaultTypeVerifierMiss, 0)
		require.Equal(t, round.AssignmentHeight, f.hubState.verifierFaults[i].DutyAssignedHeight)
	}
}

// A member that revealed REJECT or UNAVAILABLE stated something against the
// Worker that the panel neither confirmed nor cleared. That undecided audit
// stays unverified: the task is refunded, nobody is paid and nobody is
// penalised, as for a verification round without consensus.
func TestUndecidedPanelWithAVoteAgainstTheWorkerIsRefunded(t *testing.T) {
	for _, against := range []types.AnchorVerdictV1{voteReject, voteUnavailable} {
		f := newAnchorPanelFixture(t, 4_000, 6)
		f.panelRevealsThenDeadline(t, against, votePass)
		audit := f.reload(t)
		require.False(t, anchorPanelUnjudgedDelivery(&audit), against.String())
		settlement, err := f.settleNow(t, audit.ResultHeight+1)
		require.NoError(t, err)
		f.requireUnverifiedRefunded(t, settlement)
	}
}

// An audit that never had a panel drawn is not an unjudged delivery: it
// settles unverified, so exhausting the Verifiers can never earn a Worker the
// pay of an audit it escaped.
func TestNeverDrawnPanelStaysUnverified(t *testing.T) {
	f := newAnchorPanelFixtureBeforeProof(t, 4_000, 2)
	f.openAndProveSampled(t, f.audit)
	audit := f.exhaustFormation(t)
	require.False(t, anchorPanelUnjudgedDelivery(&audit))
	settlement, err := f.settleNow(t, audit.ResultHeight+1)
	require.NoError(t, err)
	f.requireUnverifiedRefunded(t, settlement)
}
