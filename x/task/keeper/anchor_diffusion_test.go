package keeper

import (
	"bytes"
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// newDiffusionPanelFixture stages a task of a diffusion profile (anchor
// commitment schema version 3) up to its sampled, selected audit, with tune
// adjusting the task's parameters first.
func newDiffusionPanelFixture(t *testing.T, tune func(*types.TaskParamsV1)) *anchorPanelFixture {
	t.Helper()
	return newDiffusionPanelFixtureWith(t, 4, tune)
}

// newDiffusionPanelFixtureWith is newDiffusionPanelFixture with the number of
// audit-capable candidates chosen: a late round draws members none of the
// earlier rounds had.
func newDiffusionPanelFixtureWith(t *testing.T, candidates int, tune func(*types.TaskParamsV1)) *anchorPanelFixture {
	t.Helper()
	f := newAnchorPanelFixtureWithSchema(t, 4_000, candidates, shared.WorkerAnchorCommitmentSchemaVersionV3, tune)
	require.True(t, f.diffusion)
	return f
}

func TestDiffusionReceiptComesOnlyFromATaskBuilder(t *testing.T) {
	f := newAnchorOnlyFixtureWithSchema(t, 0, true, shared.WorkerAnchorCommitmentSchemaVersionV3)
	at := f.at(int64(f.receiptAt))

	byWorker := f.receiptMsg(t)
	byWorker.SubmitterAddress = f.worker
	_, err := f.server.SubmitInferReceipt(at, byWorker)
	require.ErrorContains(t, err, "not a selected Task Builder", "a version-3 Worker has no self-submission")

	wrongCount := f.receiptMsg(t)
	wrongCount.Receipt.GeneratedTokenCount--
	_, err = f.server.SubmitInferReceipt(at, wrongCount)
	require.ErrorContains(t, err, "counts the order's work units")

	twoLeaves := f.receiptMsg(t)
	twoLeaves.Receipt.OutputLeafCount = 2
	_, err = f.server.SubmitInferReceipt(at, twoLeaves)
	require.ErrorContains(t, err, "one output file")

	extra := f.receiptMsg(t)
	extra.Receipt.RequiredEvidenceCommitments = append([]types.EvidenceCommitmentV1{{
		EvidenceKind: shared.EvidenceKind_EVIDENCE_KIND_WORKER_VALUE_OPENING, EvidenceHashOrRoot: bytes32(0x74), EncodedSizeBytes: 100,
	}}, extra.Receipt.RequiredEvidenceCommitments...)
	_, err = f.server.SubmitInferReceipt(at, extra)
	require.ErrorContains(t, err, "exactly the Worker anchor commitment")

	oversize := f.receiptMsg(t)
	oversize.Receipt.RequiredEvidenceCommitments[0].EncodedSizeBytes = 16<<20 + 1
	_, err = f.server.SubmitInferReceipt(at, oversize)
	require.ErrorContains(t, err, "exceeds the locked Profile limit")

	zeroRoot := f.receiptMsg(t)
	zeroRoot.Receipt.RequiredEvidenceCommitments[0].EvidenceHashOrRoot = make([]byte, types.Hash32Len)
	_, err = f.server.SubmitInferReceipt(at, zeroRoot)
	require.ErrorContains(t, err, "must not be zero")

	window := f.submitReceipt(t)
	receipt, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.True(t, receiptIsDiffusion(receipt.RequiredEvidenceCommitments))
	require.True(t, receiptIsAnchorOnly(receipt.RequiredEvidenceCommitments), "a version-3 task is verified by the anchor audit alone")
	require.Equal(t, types.VerifierCandidateWindowStatusV1_VERIFIER_CANDIDATE_WINDOW_STATUS_V1_READY, window.Status)
}

func TestDiffusionAuditAlwaysUsesThePanelAndTheCheckerSample(t *testing.T) {
	// The network audits by validator vote; the version-3 audit uses the panel
	// all the same, with the schedule of a panel audit.
	f := newDiffusionPanelFixture(t, func(p *types.TaskParamsV1) {
		p.Verification.AnchorAuditMode = uint32(1)
	})
	params, err := f.keeper.ParamsForTask(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.NotEqual(t, types.AnchorAuditModePanel, params.Verification.AnchorAuditMode)
	audit := f.audit
	require.Equal(t, uint32(types.AnchorAuditModePanel), audit.AuditMode)
	require.Equal(t, uint32(anchorSamplingModeOneStep), audit.SamplingMode)

	assignment, err := f.keeper.ReadVerifierAssignment(f.ctx, types.NewVerifyRoundKey(f.taskKey, types.VerifyRoundV1))
	require.NoError(t, err)
	want, err := types.DiffusionSamplePositions(assignment.SelectionRandomnessBeacon, f.taskID)
	require.NoError(t, err)
	require.Equal(t, want, audit.Positions, "the positions are the step checker's two raw values, in derivation order")

	v := params.Verification
	proofDeadline := assignment.SelectionRandomnessHeight + v.AnchorOpenWindowBlocks + v.AnchorProofWindowBlocks
	require.Equal(t, proofDeadline, audit.ProofDeadlineHeight)
	require.Equal(t, proofDeadline, audit.OpeningDeadlineHeight, "the opening stands for the proof, so it may come until the proof deadline")
	require.Equal(t, proofDeadline+diffusionPanelParams(params).AnchorEffectiveVerdictWindowBlocks(), audit.VerdictDeadlineHeight,
		"the verdict deadline covers the panel schedule")
}

func TestDiffusionOpeningIsTheProof(t *testing.T) {
	f := newDiffusionPanelFixture(t, func(*types.TaskParamsV1) {})
	state := f.audit
	opening := f.openingMsg(state, f.worker)
	// Raw values in recorded order are accepted whatever their order; another
	// order is not the audit's.
	require.NotEqual(t, state.Positions[0], state.Positions[1])
	swapped := *opening
	swapped.Positions = []uint64{state.Positions[1], state.Positions[0]}
	_, err := f.server.SubmitAnchorOpening(f.at(int64(state.SampleHeight+1)), &swapped)
	require.ErrorContains(t, err, "do not match the sampled positions")
	h := state.SampleHeight + 1
	response, err := f.server.SubmitAnchorOpening(f.at(int64(h)), opening)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
	audit := f.reload(t)
	require.Equal(t, audit.OpeningHash, audit.WorkerProofHash)
	require.Equal(t, audit.OpeningSizeBytes, audit.WorkerProofSizeBytes)
	require.Equal(t, audit.OpeningUri, audit.WorkerProofUri)
	require.Equal(t, h, audit.WorkerProofHeight)
	require.Len(t, audit.PanelRounds, 1, "the recorded opening opens the panel round")

	again, err := f.server.SubmitAnchorOpening(f.at(int64(h+1)), opening)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, again.Status)
	require.Len(t, f.reload(t).PanelRounds, 1, "a repeated opening opens nothing")

	_, err = f.server.SubmitAnchorProof(f.at(int64(h+1)), &types.MsgSubmitAnchorProof{
		TaskId: f.taskID, OpeningHash: opening.OpeningHash, ProofHash: bytes.Repeat([]byte{0x0d}, 32), ProofSizeBytes: 5,
		ProofUri: "https://da.example/p", EpochManifestHash: bytes.Repeat([]byte{0x0e}, 32), EpochManifestUri: "https://da.example/m",
		SubmitterAddress: f.worker,
	})
	require.ErrorContains(t, err, "records its proof with the opening")

	// The panel decides: a validator vote and a direct audit result are
	// refused, whatever the network's audit mode.
	_, err = f.vote(0, f.valAcct[0], types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS, h+1)
	require.ErrorContains(t, err, "decided by a Verifier panel")
	_, err = f.server.SubmitAnchorAuditResult(f.at(int64(h+1)), &types.MsgSubmitAnchorAuditResult{
		TaskId: f.taskID, OpeningHash: opening.OpeningHash, SubmitterAddress: f.operators[1],
		Verdicts: []types.AnchorPositionVerdictV1{
			{Position: state.Positions[0], Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS},
			{Position: state.Positions[1], Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS},
		},
	})
	require.ErrorContains(t, err, "not a selected round 1 Verifier")
}

func TestDiffusionAbstentionCountsTowardNoSide(t *testing.T) {
	pass := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS
	abstain := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT

	// Two PASS reach the threshold of three; the abstainer is revealed, not
	// absent, and earns no seat.
	f := newDiffusionPanelFixture(t, func(*types.TaskParamsV1) {})
	f.openAndProveSampled(t, f.audit)
	f.reload(t)
	round := f.assign(t)
	outcome := f.castVotes(t, round, round.AssignmentHeight, pass, pass, abstain)
	require.True(t, outcome.RoundClosed)
	require.Equal(t, pass, outcome.RoundResult)
	stored := f.round(t)
	vote, voted := anchorPanelVoteOf(stored, round.Members[2])
	require.True(t, voted)
	require.Equal(t, abstain, vote.Verdict)
	require.Equal(t, types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE, vote.AbstainReason)
	require.Empty(t, anchorPanelWrongVoters(f.reload(t).PanelRounds, pass), "an abstainer is never on the minority side")
	require.False(t, anchorPanelVoteReliable(pass, outcome.RoundResult, vote.Verdict), "an abstention is never reliable")
	payouts, _, _, _, unpaid, err := appendAnchorPanelPayouts(nil, []types.AnchorPanelRoundState{stored}, nil, 300, 0, 0, 0, 0, 1_000)
	require.NoError(t, err)
	require.Len(t, payouts, 2, "the two PASS voters are paid their seats")
	require.Equal(t, uint64(100), unpaid, "the abstainer's seat goes to the treasury")

	// One PASS and two abstentions reach nothing: the round ends without a
	// decision.
	g := newDiffusionPanelFixture(t, func(*types.TaskParamsV1) {})
	g.openAndProveSampled(t, g.audit)
	g.reload(t)
	round = g.assign(t)
	outcome = g.castVotes(t, round, round.AssignmentHeight, pass, abstain, abstain)
	require.True(t, outcome.RoundClosed)
	require.Equal(t, abstain, outcome.RoundResult, "abstentions reach no decision")
}

func TestTextAuditRefusesAnAbstention(t *testing.T) {
	f := newAnchorPanelFixture(t, 0, 4)
	round := f.assign(t)
	require.NoError(t, f.commit(t, round, round.Members[0], types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT, round.AssignmentHeight))
	for _, member := range round.Members[1:] {
		require.NoError(t, f.commit(t, round, member, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS, round.AssignmentHeight))
	}
	err := f.reveal(t, round, round.Members[0], types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT, round.AssignmentHeight)
	require.ErrorContains(t, err, "vote must be PASS, REJECT or UNAVAILABLE")
}

func TestDiffusionPanelVoteRules(t *testing.T) {
	positions := []uint64{^uint64(0), 7} // raw values, second below the first
	state := types.AnchorAuditState{Positions: positions, OpeningHash: bytes32(0x0c), WorkerProofHash: bytes32(0x0c)}
	member := "member"
	round := types.AnchorPanelRoundState{PanelRound: 2, Members: []string{member, "b", "c"}, AssignmentHeight: 100, VoteDeadlineHeight: 120}
	vote := func(verdict types.AnchorVerdictV1, reason types.AnchorAbstainReasonV1, verdicts ...types.AnchorVerdictV1) types.ResultReceiptV3 {
		result := types.ProofVerdictResultV1{OpeningHash: bytes32(0x0c), ProofHash: bytes32(0x0c), Verdict: verdict, AbstainReason: reason}
		for i, v := range verdicts {
			result.Verdicts = append(result.Verdicts, types.AnchorPositionVerdictV1{Position: positions[i], Verdict: v})
		}
		return types.ResultReceiptV3{VerifyRound: 2, VerifierOperatorAddress: member, ProofVerdict: &result}
	}
	pass, reject, none, unavailable := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT,
		types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE
	noReason := types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_UNSPECIFIED
	gateway := types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE
	for _, tc := range []struct {
		name string
		vote types.ResultReceiptV3
		want string
	}{
		{name: "pass", vote: vote(pass, noReason, pass, pass)},
		{name: "reject with an unjudged position", vote: vote(reject, noReason, none, none)},
		{name: "reject rejecting nothing", vote: vote(reject, noReason, pass, none)},
		{name: "reject with a rejected position", vote: vote(reject, noReason, reject, pass)},
		{name: "unavailable", vote: vote(unavailable, noReason)},
		{name: "abstention", vote: vote(none, gateway)},
		{name: "abstention for every reason", vote: vote(none, types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_REQUEST_INVALID)},
		{name: "abstention without a reason", vote: vote(none, noReason), want: "abstain reasons"},
		{name: "abstention with an unknown reason", vote: vote(none, types.AnchorAbstainReasonV1(9)), want: "abstain reasons"},
		{name: "a reason on a pass", vote: vote(pass, gateway, pass, pass), want: "abstain reasons"},
		{name: "abstention with positions", vote: vote(none, gateway, pass, pass), want: "carries no position verdicts"},
		{name: "pass with an unjudged position", vote: vote(pass, noReason, pass, none), want: "passes both positions"},
		{name: "pass with a rejected position", vote: vote(pass, noReason, reject, pass), want: "passes both positions"},
		{name: "one position only", vote: vote(pass, noReason, pass), want: "exactly the 2 sampled positions"},
		{name: "unavailable position verdict", vote: vote(reject, noReason, unavailable, pass), want: "must be PASS, REJECT or NO_VERDICT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateAnchorPanelVote(state, round, tc.vote, 110, true)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
	// Positions are matched one by one: the same values in another order fail.
	swapped := vote(pass, noReason, pass, pass)
	swapped.ProofVerdict.Verdicts[0].Position, swapped.ProofVerdict.Verdicts[1].Position = positions[1], positions[0]
	_, err := validateAnchorPanelVote(state, round, swapped, 110, true)
	require.ErrorContains(t, err, "names position")
	// Equal raw values are matched entry by entry.
	equal := types.AnchorAuditState{Positions: []uint64{5, 5}, OpeningHash: bytes32(0x0c), WorkerProofHash: bytes32(0x0c)}
	twice := types.ProofVerdictResultV1{OpeningHash: bytes32(0x0c), ProofHash: bytes32(0x0c), Verdict: pass,
		Verdicts: []types.AnchorPositionVerdictV1{{Position: 5, Verdict: pass}, {Position: 5, Verdict: pass}}}
	_, err = validateAnchorPanelVote(equal, round, types.ResultReceiptV3{VerifyRound: 2, VerifierOperatorAddress: member, ProofVerdict: &twice}, 110, true)
	require.NoError(t, err)
	// A text audit keeps its rules: no abstention, no reason, no unjudged
	// position.
	_, err = validateAnchorPanelVote(state, round, vote(none, gateway), 110, false)
	require.ErrorContains(t, err, "vote must be PASS, REJECT or UNAVAILABLE")
	_, err = validateAnchorPanelVote(state, round, vote(reject, noReason, none, reject), 110, false)
	require.ErrorContains(t, err, "must be PASS or REJECT")
}

func TestDiffusionAdmissionRules(t *testing.T) {
	text, image := shared.RuntimeClassV1, shared.DiffusionRuntimeClassV1
	both := []shared.TaskType{shared.TaskType_TASK_TYPE_TEXT_GENERATION, shared.TaskType_TASK_TYPE_CHAT,
		shared.TaskType_TASK_TYPE_IMAGE_GENERATION, shared.TaskType_TASK_TYPE_VIDEO_GENERATION}
	require.True(t, profileAllowsTaskType(text, both, shared.TaskType_TASK_TYPE_CHAT))
	require.False(t, profileAllowsTaskType(text, both, shared.TaskType_TASK_TYPE_IMAGE_GENERATION), "a text profile never runs an image order")
	require.True(t, profileAllowsTaskType(image, both, shared.TaskType_TASK_TYPE_VIDEO_GENERATION))
	require.False(t, profileAllowsTaskType(image, both, shared.TaskType_TASK_TYPE_TEXT_GENERATION), "a diffusion profile never runs a text order")
	require.False(t, profileAllowsTaskType(image, []shared.TaskType{shared.TaskType_TASK_TYPE_IMAGE_GENERATION}, shared.TaskType_TASK_TYPE_VIDEO_GENERATION),
		"the order's task type must be one the profile declares")
	// Speech generation is served by a diffusion-class profile that declares
	// it, and by nothing else; the reserved audio task type by no profile.
	speech := []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_GENERATION}
	require.True(t, profileAllowsTaskType(image, speech, shared.TaskType_TASK_TYPE_SPEECH_GENERATION))
	require.False(t, profileAllowsTaskType(image, speech, shared.TaskType_TASK_TYPE_IMAGE_GENERATION))
	require.False(t, profileAllowsTaskType(image, both, shared.TaskType_TASK_TYPE_SPEECH_GENERATION))
	require.False(t, profileAllowsTaskType(text, append(append([]shared.TaskType{}, both...), speech...), shared.TaskType_TASK_TYPE_SPEECH_GENERATION),
		"a text profile never runs a speech order")
	reserved := []shared.TaskType{shared.TaskType_TASK_TYPE_AUDIO_GENERATION}
	require.False(t, profileAllowsTaskType(image, reserved, shared.TaskType_TASK_TYPE_AUDIO_GENERATION))
	require.False(t, profileAllowsTaskType(text, reserved, shared.TaskType_TASK_TYPE_AUDIO_GENERATION))

	// The panel must be runnable whatever the network's audit mode.
	params := types.DefaultTaskParams().WithAnchorDefaults()
	params.Verification.AnchorAuditMode = uint32(1)
	params.Verification.AnchorPanelSize = 3
	params.Verification.AnchorPanelThreshold = 2
	params.Verification.AnchorPanelVoteWindowBlocks = 20
	require.NoError(t, params.Validate())
	require.NoError(t, validateDiffusionPanelParams(params))
	unset := params
	unset.Verification.AnchorPanelSize, unset.Verification.AnchorPanelThreshold = 0, 0
	require.NoError(t, unset.Validate(), "a network without panel parameters is valid in its own mode")
	require.Error(t, validateDiffusionPanelParams(unset), "but it cannot admit an image or video order")
	short := params
	short.Verification.AnchorPanelVoteWindowBlocks = 1
	require.Error(t, validateDiffusionPanelParams(short))
	retention := params
	retention.Cleanup.TaskTerminalSummaryRetentionBlocks = diffusionPanelParams(params).AnchorAuditLifeBlocks()
	require.Error(t, validateDiffusionPanelParams(retention), "the task retention must outlast the panel audit")
}

// An UNAVAILABLE panel times the Worker out; in the late window the Worker
// sends its opening again - the same opening at the same locations - and that
// is its late proof: the late round opens.
func TestDiffusionOpeningSentAgainIsTheLateProof(t *testing.T) {
	f := newDiffusionPanelFixtureWith(t, 9, lateParams(lateFreeCount))
	f.openAndProveSampled(t, f.audit)
	f.reload(t)
	first := f.assign(t)
	voteAt := f.castVotes(t, first, first.AssignmentHeight+1, voteUnavailable, voteUnavailable).Height
	audit := f.reload(t)
	require.Equal(t, lateStateAwaiting, audit.LateState)
	require.Equal(t, reasonUnavailable, audit.TimeoutReason)
	require.True(t, f.workerPaused())

	response, err := f.server.SubmitAnchorOpening(f.at(int64(voteAt+1)), f.openingMsg(audit, f.worker))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
	audit = f.reload(t)
	require.Equal(t, lateStateSubmitted, audit.LateState)
	require.False(t, f.workerPaused())
	require.Len(t, audit.PanelRounds, 2)
	require.Equal(t, uint32(1), audit.PanelRounds[1].Attempt)
	require.Zero(t, audit.PanelRounds[1].ClosedHeight, "the late round is open for its draw")

	// The one late attempt is used: a further opening is not another one.
	again, err := f.server.SubmitAnchorOpening(f.at(int64(voteAt+2)), f.openingMsg(audit, f.worker))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, again.Status)
	require.Len(t, f.reload(t).PanelRounds, 2)
}

// A Worker that missed the deadline records its first opening in the late
// window, and that opening is the late proof.
func TestDiffusionFirstOpeningInTheLateWindowIsTheLateProof(t *testing.T) {
	f := newDiffusionPanelFixture(t, lateParams(lateFreeCount))
	deadline := f.audit.OpeningDeadlineHeight
	require.Equal(t, f.audit.ProofDeadlineHeight, deadline)
	require.ErrorContains(t, f.openAt(deadline+1), "deadline", "before the timeout is recorded the deadline stands")
	require.Equal(t, uint64(1), f.sweep(t, deadline+1))
	audit := f.reload(t)
	require.Equal(t, reasonOpening, audit.TimeoutReason)
	require.NoError(t, f.openAt(audit.LateDeadlineHeight))
	audit = f.reload(t)
	require.Equal(t, lateStateSubmitted, audit.LateState)
	require.Equal(t, audit.OpeningHash, audit.WorkerProofHash)
	require.Len(t, audit.PanelRounds, 1)
	require.Equal(t, uint32(1), audit.PanelRounds[0].Attempt)
}

// A PASS of two members with one abstention settles the task: the Worker is
// paid the order's work units at its price, the two PASS voters their seats,
// and the abstainer nothing.
func TestDiffusionPassSettlesWithoutPayingTheAbstainer(t *testing.T) {
	pass := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS
	abstain := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
	// The whole panel flow, from the opening to the settlement, runs the same
	// whatever the network's audit mode.
	for _, mode := range []uint32{1, types.AnchorAuditModePanel} {
		t.Run(fmt.Sprintf("network audit mode %d", mode), func(t *testing.T) {
			f := newDiffusionPanelFixture(t, func(p *types.TaskParamsV1) { p.Verification.AnchorAuditMode = mode })
			f.openAndProveSampled(t, f.audit)
			f.reload(t)
			round := f.assign(t)
			f.castVotes(t, round, round.AssignmentHeight, pass, pass, abstain)
			audit := f.reload(t)
			f.sweep(t, audit.PublicationEndHeight)
			settlement, err := f.settleNow(t, audit.PublicationEndHeight+1)
			require.NoError(t, err)
			require.Equal(t, types.TaskVerdict_TASK_VERDICT_PASS, settlement.Verdict)
			budget, err := f.keeper.TaskBudget.Get(f.ctx, f.taskKey)
			require.NoError(t, err)
			gross := budget.MaxOutputTokens * f.priceTokens / 1_000_000
			require.Equal(t, shared.NewAmount(gross), settlement.WorkerGross, "the Worker is paid the order's work units")
			require.Equal(t, uint32(2), settlement.VerifierPayoutCount, "only the two PASS voters are paid")
			require.Empty(t, *f.faults)
			for i, member := range round.Members {
				require.Equal(t, hubtypes.TaskLiabilityStatusReleased, f.hubState.reservations[member])
				require.Equal(t, i == 2, f.hubState.uncredited[member], "only the abstainer is released without credit")
			}
		})
	}
}

// A REJECT with an abstention settles as any REJECT: the Worker is faulted
// once and not paid, whatever the network's audit mode.
func TestDiffusionRejectSettlesWithAnAbstention(t *testing.T) {
	reject := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT
	for _, mode := range []uint32{1, types.AnchorAuditModePanel} {
		t.Run(fmt.Sprintf("network audit mode %d", mode), func(t *testing.T) {
			f := newDiffusionPanelFixture(t, func(p *types.TaskParamsV1) { p.Verification.AnchorAuditMode = mode })
			f.openAndProveSampled(t, f.audit)
			f.reload(t)
			round := f.assign(t)
			f.castVotes(t, round, round.AssignmentHeight, reject, reject, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT)
			audit := f.reload(t)
			require.Equal(t, reject, audit.ProvisionalVerdict)
			f.sweep(t, audit.PublicationEndHeight)
			settlement, err := f.settleNow(t, audit.PublicationEndHeight+1)
			require.NoError(t, err)
			f.requireWorkerRejectedOnce(t, settlement, 4_000)
			require.True(t, f.hubState.uncredited[round.Members[2]])
		})
	}
}

// In a re-audit an abstainer earns no slot fee: its slot goes back to the
// opener, as an unrevealed member's does.
func TestDiffusionReauditAbstainerEarnsNoSlot(t *testing.T) {
	f, ledger := newChallengeFixtureWithSchema(t, 9, shared.WorkerAnchorCommitmentSchemaVersionV3)
	require.True(t, f.diffusion)
	f.publish(t, voteReject)
	opener := challengeOpener()
	f.openChallenge(t, opener)
	challenge := f.assign(t)
	f.castVotes(t, challenge, challenge.AssignmentHeight+1, votePass, votePass, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT)

	audit := f.reload(t)
	require.Equal(t, votePass, audit.TaskVerdict, "two PASS overturn the published REJECT")
	require.Equal(t, types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_REAUDIT, audit.ResultSource)
	require.Equal(t, "50", audit.ReauditFee, "the slot fees of the two PASS voters")
	require.Equal(t, challengeSlot, ledger.balances[challenge.Members[0]])
	require.Equal(t, challengeSlot, ledger.balances[challenge.Members[1]])
	require.Zero(t, ledger.balances[challenge.Members[2]], "an abstainer earns no slot fee")
	require.Equal(t, challengeBalance-2*challengeSlot, ledger.balances[opener], "bond and the abstainer's slot are back")

	settlement, err := f.settleNow(t, audit.FinalHeight+1)
	require.NoError(t, err)
	f.requireAuditedPaid(t, settlement)
	require.True(t, f.hubState.uncredited[challenge.Members[2]], "the abstainer is released without credit")
	require.Equal(t, challengeBalance, ledger.balances[opener], "the slashes repaid the slot fees")
	requireLedgerClosed(t, ledger)
}

// A round whose threshold cast UNAVAILABLE releases its revealed members when
// the late window opens; an abstainer among them is released without credit.
func TestDiffusionLateWindowReleasesTheAbstainerWithoutCredit(t *testing.T) {
	f := newDiffusionPanelFixtureWith(t, 9, lateParams(lateFreeCount))
	f.openAndProveSampled(t, f.audit)
	f.reload(t)
	round := f.assign(t)
	f.castVotes(t, round, round.AssignmentHeight+1, voteUnavailable, voteUnavailable, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT)
	audit := f.reload(t)
	require.Equal(t, lateStateAwaiting, audit.LateState)
	for i, member := range round.Members {
		require.Equal(t, hubtypes.TaskLiabilityStatusReleased, f.hubState.reservations[member], "the late round may follow")
		require.Equal(t, i == 2, f.hubState.uncredited[member], "only the abstainer is released without credit")
	}
}

// The order admission path end to end: an image order is served by a
// diffusion profile only, and admitted only while the task parameters can run
// the Verifier panel its audit always uses; a text order is never served by a
// diffusion profile.
func TestDiffusionOrderAdmission(t *testing.T) {
	f := newDispatchFixture(t)
	params, err := f.keeper.ParamsForSession(f.ctx, f.sessionID)
	require.NoError(t, err)
	params.Verification.AnchorAuditMode = 0
	params.Verification.AnchorPanelSize, params.Verification.AnchorPanelThreshold = 0, 0
	require.NoError(t, params.Validate())
	text := f.signedOrder(t, 0, f.ownerKey)
	order := text.Order
	order.TaskType = shared.TaskType_TASK_TYPE_IMAGE_GENERATION
	image := signDispatchOrder(t, order, f.ownerKey)
	rejectCode := func(signed types.SignedOrderV2, params types.TaskParamsV1) types.DispatchRejectCodeV1 {
		t.Helper()
		_, err := f.keeper.prepareDispatchOrder(f.ctx, signed, f.hub.builders[0], params, signed.Order.EarliestSubmitHeight)
		if err == nil {
			return types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_UNSPECIFIED
		}
		code, ok := dispatchRejectionCode(err)
		require.True(t, ok, "%v", err)
		return code
	}
	unavailable := types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_PROFILE_UNAVAILABLE
	unsupported := types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_VERIFICATION_PROFILE_UNSUPPORTED
	admitted := types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_UNSPECIFIED

	// The text profile serves the text order and not the image one.
	require.Equal(t, admitted, rejectCode(text, params))
	require.Equal(t, unavailable, rejectCode(image, params))

	profile, _ := f.hub.GetProfileState(sdk.UnwrapSDKContext(f.ctx), nil, 1)
	profile.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_IMAGE_GENERATION, shared.TaskType_TASK_TYPE_VIDEO_GENERATION}
	profile.ExecutionSnapshot.RuntimeClass = shared.DiffusionRuntimeClassV1
	verification := &profile.ExecutionSnapshot.VerificationProfile
	verification.JudgmentFunctionVersion = shared.DiffusionJudgmentFunctionVersionV1
	verification.CanonicalEncodingVersion = shared.RawFileCanonicalEncodingVersionV1
	verification.MetricAggregateProofVersion = ""
	verification.TokenScope = shared.TokenScope_TOKEN_SCOPE_UNSPECIFIED
	verification.EvidenceSchema = shared.EvidenceSchemaV1{SchemaVersion: shared.EvidenceSchemaVersionV1,
		RequiredInferEvidence: []shared.InferEvidenceRequirementV1{{
			EvidenceKind:            shared.EvidenceKind_EVIDENCE_KIND_WORKER_ANCHOR_OPENING,
			CommitmentSchemaVersion: shared.WorkerAnchorCommitmentSchemaVersionV3, MaxEncodedSizeBytes: 16 << 20,
			RegistrationHash: bytes32(0x5e),
		}}}
	f.hub.profile = &profile

	// A network whose body cannot run a panel admits no image order.
	require.Equal(t, unsupported, rejectCode(image, params))
	panel := params
	panel.Verification.AnchorPanelSize, panel.Verification.AnchorPanelThreshold = 3, 2
	panel.Verification.AnchorPanelVoteWindowBlocks = 20
	require.NoError(t, panel.Validate(), "still a valid body of its own mode")
	if life := diffusionPanelParams(panel).AnchorAuditLifeBlocks(); life >= panel.Cleanup.TaskTerminalSummaryRetentionBlocks {
		panel.Cleanup.TaskTerminalSummaryRetentionBlocks = life + 1
	}
	require.Equal(t, admitted, rejectCode(image, panel))
	short := panel
	short.Cleanup.TaskTerminalSummaryRetentionBlocks = diffusionPanelParams(panel).AnchorAuditLifeBlocks()
	require.Equal(t, unsupported, rejectCode(image, short), "the task retention must outlast the panel audit")

	// The diffusion profile never serves a text order, even one it lists.
	require.Equal(t, unavailable, rejectCode(text, panel))
	profile.TaskTypes = append(profile.TaskTypes, text.Order.TaskType)
	require.Equal(t, unavailable, rejectCode(text, panel))
	// A malformed diffusion snapshot is refused by the executor check.
	profile.TaskTypes = profile.TaskTypes[:2]
	verification.EvidenceSchema.RequiredInferEvidence[0].RegistrationHash = nil
	require.Equal(t, unsupported, rejectCode(image, panel))
}
