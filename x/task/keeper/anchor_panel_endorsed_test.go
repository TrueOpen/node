package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// A panel round without a decision pays the Worker only when a member
// positively checked the material and revealed PASS and nobody stated
// anything against the Worker (plan v0.6.10-audit3, audit 3 finding 2). Such
// a round closes as a provisional PASS, published and open to a re-audit;
// silence and abstentions alone end the audit unverified (refund, nobody
// paid), as ADR-0040 decision 6 had it before plan v0.6.9.

// lonePass has every member commit, the first member reveal PASS and the
// others reveal nothing; it sweeps past the reveal deadline.
func (f *anchorPanelFixture) lonePass(t *testing.T) types.AnchorPanelRoundState {
	t.Helper()
	round := f.assign(t)
	at := round.AssignmentHeight + 1
	for _, member := range round.Members {
		require.NoError(t, f.commit(t, round, member, votePass, at))
	}
	require.NoError(t, f.reveal(t, round, round.Members[0], votePass, at))
	f.sweep(t, f.clock(t, round, at).RevealDeadline+1)
	return round
}

// requireProvisionalPass asserts an audit whose round closed without a
// decision and published a PASS.
func (f *anchorPanelFixture) requireProvisionalPass(t *testing.T) types.AnchorAuditState {
	t.Helper()
	audit := f.reload(t)
	require.Zero(t, audit.ResultHeight, "a provisional verdict is not final")
	require.Equal(t, votePass, audit.ProvisionalVerdict)
	require.NotZero(t, audit.PublicationEndHeight)
	require.Equal(t, noVerdict, audit.PanelRounds[0].Result, "the round itself reached no decision")
	under, err := f.keeper.AnchorUnderReviewIndex.Has(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.True(t, under, "published for a re-audit like any provisional verdict")
	return audit
}

// One member revealed PASS and the two others committed and never revealed:
// a provisional PASS. Once its publication window has passed it is final; the
// Worker is paid, the member that revealed is paid its seat, the two others
// get commit_no_result.
func TestPanelLonePassIsPublishedThenPaid(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	round := f.lonePass(t)
	audit := f.requireProvisionalPass(t)
	f.sweep(t, audit.PublicationEndHeight)
	audit = f.reload(t)
	require.Equal(t, votePass, audit.TaskVerdict)
	require.NotZero(t, audit.ResultHeight)
	assignment, err := f.keeper.ReadTaskAssignment(f.ctx, f.taskKey)
	require.NoError(t, err)
	settlement, err := f.settleNow(t, audit.ResultHeight+1)
	require.NoError(t, err)
	f.requireUnjudgedPaid(t, settlement, 1)
	require.Len(t, f.hubState.verifierFaults, 2)
	for i, member := range round.Members[1:] {
		f.requireVerifierFault(t, i, member, hubtypes.FaultTypeCommitNoResult, assignment.ResultRevealMissingSlashBps)
		require.Equal(t, round.AssignmentHeight, f.hubState.verifierFaults[i].DutyAssignedHeight)
		require.Equal(t, f.clock(t, round, round.AssignmentHeight+1).RevealDeadline, f.hubState.verifierFaults[i].DutyMissHeight)
	}
}

// A lone member that committed reaches the reveal phase although the other
// two never committed (the round used to close at the commit deadline, so a
// single checker could never be heard). Its PASS is published.
func TestPanelLoneCommitterIsHeard(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	round := f.assign(t)
	at := round.AssignmentHeight + 1
	require.NoError(t, f.commit(t, round, round.Members[0], votePass, at))
	deadline := f.commitDeadline(t, round)
	f.sweep(t, deadline+1)
	require.Zero(t, f.reload(t).PanelRounds[0].ClosedHeight, "one commit keeps the round open for its reveal")
	require.NoError(t, f.reveal(t, round, round.Members[0], votePass, deadline+1))
	audit := f.requireProvisionalPass(t)
	require.NotZero(t, audit.PanelRounds[0].ClosedHeight, "the last commit revealed: the round closes")
}

// A lone PASS is open to a re-audit; a re-audit that rejects overturns it and
// the member that passed it is a wrong voter.
func TestPanelLonePassCanBeOverturned(t *testing.T) {
	f, _ := newChallengeFixture(t, 9)
	round := f.lonePass(t)
	f.requireProvisionalPass(t)
	f.openChallenge(t, challengeOpener())
	challenge := f.assign(t)
	f.castVotes(t, challenge, challenge.AssignmentHeight+1, voteReject, voteReject)
	audit := f.reload(t)
	require.Equal(t, voteReject, audit.TaskVerdict)
	require.Equal(t, types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_REAUDIT, audit.ResultSource)
	require.Equal(t, []string{round.Members[0]}, anchorPanelWrongVoters(audit.PanelRounds, audit.TaskVerdict))
}

// A drawn panel that never commits states nothing: the audit ends unverified,
// the task is refunded, nobody is paid, every member gets verifier_miss with
// the height its duty was assigned at.
func TestSilentPanelIsRefunded(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	round := f.assign(t)
	commitDeadline := f.commitDeadline(t, round)
	f.sweep(t, commitDeadline+1)
	audit := f.reload(t)
	require.Equal(t, noVerdict, audit.TaskVerdict)
	require.Zero(t, audit.ProvisionalHeight)
	settlement, err := f.settleNow(t, audit.ResultHeight+1)
	require.NoError(t, err)
	f.requireUnverifiedRefunded(t, settlement)
	require.Len(t, f.hubState.verifierFaults, 3)
	for i, member := range round.Members {
		f.requireVerifierFault(t, i, member, hubtypes.FaultTypeVerifierMiss, 0)
		require.Equal(t, round.AssignmentHeight, f.hubState.verifierFaults[i].DutyAssignedHeight)
		require.Equal(t, commitDeadline, f.hubState.verifierFaults[i].DutyMissHeight, "the Hub learns when the miss happened")
	}
}

// A member that revealed REJECT or UNAVAILABLE stated something against the
// Worker that the panel neither confirmed nor cleared: refund, nobody paid,
// nobody penalised.
func TestUndecidedPanelWithAVoteAgainstTheWorkerIsRefunded(t *testing.T) {
	for _, against := range []types.AnchorVerdictV1{voteReject, voteUnavailable} {
		f := newAnchorPanelFixture(t, 4_000, 6)
		round := f.assign(t)
		at := round.AssignmentHeight + 1
		require.NoError(t, f.commit(t, round, round.Members[0], against, at))
		require.NoError(t, f.commit(t, round, round.Members[1], votePass, at))
		require.NoError(t, f.commit(t, round, round.Members[2], votePass, at))
		require.NoError(t, f.reveal(t, round, round.Members[0], against, at))
		require.NoError(t, f.reveal(t, round, round.Members[1], votePass, at))
		f.sweep(t, f.clock(t, round, at).RevealDeadline+1)
		audit := f.reload(t)
		require.Equal(t, noVerdict, audit.TaskVerdict, against.String())
		require.Zero(t, audit.ProvisionalHeight, against.String())
		settlement, err := f.settleNow(t, audit.ResultHeight+1)
		require.NoError(t, err)
		f.requireUnverifiedRefunded(t, settlement)
	}
}

// An audit that never had a panel drawn settles unverified.
func TestNeverDrawnPanelStaysUnverified(t *testing.T) {
	f := newAnchorPanelFixtureBeforeProof(t, 4_000, 2)
	f.openAndProveSampled(t, f.audit)
	audit := f.exhaustFormation(t)
	require.Zero(t, audit.ProvisionalHeight)
	settlement, err := f.settleNow(t, audit.ResultHeight+1)
	require.NoError(t, err)
	f.requireUnverifiedRefunded(t, settlement)
}

// The endorsement rule on round rows: a revealed PASS, nothing against the
// Worker, and no abstention saying no usable file was delivered.
func TestAnchorPanelEndorsedRule(t *testing.T) {
	members := []string{"a", "b", "c"}
	vote := func(member string, verdict types.AnchorVerdictV1, reason types.AnchorAbstainReasonV1) types.AnchorPanelVoteState {
		return types.AnchorPanelVoteState{VerifierOperatorAddress: member, Verdict: verdict, AbstainReason: reason}
	}
	none := types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_UNSPECIFIED
	env := types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_ENCODING_ENV
	gateway := types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE
	invalid := types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_REQUEST_INVALID
	for _, tc := range []struct {
		name  string
		votes []types.AnchorPanelVoteState
		want  bool
	}{
		{"silent", nil, false},
		{"one pass", []types.AnchorPanelVoteState{vote("a", votePass, none)}, true},
		{"pass and an encoding abstention", []types.AnchorPanelVoteState{vote("a", votePass, none), vote("b", noVerdict, env)}, true},
		{"abstentions only", []types.AnchorPanelVoteState{vote("a", noVerdict, env), vote("b", noVerdict, env)}, false},
		{"pass and a gateway-file abstention", []types.AnchorPanelVoteState{vote("a", votePass, none), vote("b", noVerdict, gateway)}, false},
		{"pass and a request-invalid abstention", []types.AnchorPanelVoteState{vote("a", votePass, none), vote("b", noVerdict, invalid)}, false},
		{"pass and a reject", []types.AnchorPanelVoteState{vote("a", votePass, none), vote("b", voteReject, none)}, false},
		{"pass and unavailable", []types.AnchorPanelVoteState{vote("a", votePass, none), vote("b", voteUnavailable, none)}, false},
		{"a non-member's pass", []types.AnchorPanelVoteState{vote("z", votePass, none)}, false},
	} {
		round := types.AnchorPanelRoundState{Members: members, Votes: tc.votes}
		require.Equal(t, tc.want, anchorPanelEndorsed(round), tc.name)
	}
	unbacked := types.AnchorPanelRoundState{Members: members, Votes: []types.AnchorPanelVoteState{vote("a", votePass, none)}, RejectUnbacked: true}
	require.False(t, anchorPanelEndorsed(unbacked))
}

// Diffusion rounds: a PASS with an abstention for the member's own encoding
// environment is published; with a gateway-file abstention (no Builder could
// serve the delivered file) the user is never charged.
func TestDiffusionEndorsementAndAbstentions(t *testing.T) {
	for _, tc := range []struct {
		reason    types.AnchorAbstainReasonV1
		published bool
	}{
		{types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_ENCODING_ENV, true},
		{types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE, false},
		{types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_REQUEST_INVALID, false},
	} {
		f := newDiffusionPanelFixture(t, func(*types.TaskParamsV1) {})
		f.abstainReason = tc.reason
		f.openAndProveSampled(t, f.audit)
		f.reload(t)
		round := f.assign(t)
		outcome := f.castVotes(t, round, round.AssignmentHeight, votePass, noVerdict)
		require.True(t, outcome.RoundClosed, tc.reason.String())
		audit := f.reload(t)
		if tc.published {
			require.Equal(t, votePass, audit.ProvisionalVerdict, tc.reason.String())
			continue
		}
		require.Equal(t, noVerdict, audit.TaskVerdict, tc.reason.String())
		settlement, err := f.settleNow(t, audit.ResultHeight+1)
		require.NoError(t, err)
		f.requireUnverifiedRefunded(t, settlement)
	}
	// All abstain: refund.
	f := newDiffusionPanelFixture(t, func(*types.TaskParamsV1) {})
	f.abstainReason = types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_ENCODING_ENV
	f.openAndProveSampled(t, f.audit)
	f.reload(t)
	round := f.assign(t)
	f.castVotes(t, round, round.AssignmentHeight, noVerdict, noVerdict, noVerdict)
	audit := f.reload(t)
	require.Equal(t, noVerdict, audit.TaskVerdict)
	settlement, err := f.settleNow(t, audit.ResultHeight+1)
	require.NoError(t, err)
	f.requireUnverifiedRefunded(t, settlement)
}
