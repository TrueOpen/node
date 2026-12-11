package keeper

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// TestUnbackedReauditRejectOpenAtSettlementPaysWorkerPass_F12 proves F-12:
// when a published PASS verdict faces an open re-audit round whose vote
// deadline has elapsed with 2 unbacked REJECT reveals (MemberMinStakeMet=false)
// and 1 unrevealed commit (so the round was not closed early before settlement),
// direct settlement closes the round as unbacked NO_VERDICT, preserves the
// provisional PASS verdict, pays the honest Worker in full, and records zero
// Worker faults.
func TestUnbackedReauditRejectOpenAtSettlementPaysWorkerPass_F12(t *testing.T) {
	f, _ := newChallengeFixture(t, 9)
	f.publish(t, votePass)
	f.openChallenge(t, challengeOpener())
	challenge := f.assign(t)

	// Mark the drawn challenge panel members as stakeless / below minimum stake
	// so two REJECT votes cannot back a conviction on their own.
	audit := f.reload(t)
	lastIdx := len(audit.PanelRounds) - 1
	require.Equal(t, types.AnchorPanelRoundKindV1_ANCHOR_PANEL_ROUND_KIND_V1_REAUDIT, audit.PanelRounds[lastIdx].Kind)
	audit.PanelRounds[lastIdx].MemberMinStakeMet = []bool{false, false, false}
	require.NoError(t, f.keeper.AnchorAudit.Set(f.ctx, f.taskKey, audit))

	commitAt := challenge.AssignmentHeight + 1
	// All 3 commit, but only 2 reveal REJECT before VoteDeadlineHeight so the
	// round remains open (not early-closed) when settlement runs directly!
	require.NoError(t, f.commit(t, challenge, challenge.Members[0], voteReject, commitAt))
	require.NoError(t, f.commit(t, challenge, challenge.Members[1], voteReject, commitAt))
	require.NoError(t, f.commit(t, challenge, challenge.Members[2], votePass, commitAt))

	revealAt := f.commitDeadline(t, challenge) + 1
	require.NoError(t, f.reveal(t, challenge, challenge.Members[0], voteReject, revealAt))
	require.NoError(t, f.reveal(t, challenge, challenge.Members[1], voteReject, revealAt))

	audit = f.reload(t)
	require.Zero(t, audit.ResultHeight, "challenge round must still be open prior to EndBlock sweep")
	require.Zero(t, audit.PanelRounds[lastIdx].ClosedHeight)

	// Settle directly WITHOUT calling f.sweep first (reproducing the exact F-12 race!).
	settleHeight := max(audit.VerdictDeadlineHeight, challenge.VoteDeadlineHeight) + 1
	settlement, err := f.settleNow(t, settleHeight)
	require.NoError(t, err)

	final := f.reload(t)
	require.Equal(t, votePass, final.TaskVerdict, "unbacked re-audit REJECT must collapse to NO_VERDICT and keep provisional PASS")
	require.True(t, final.PanelRounds[lastIdx].RejectUnbacked)
	require.Equal(t, noVerdict, final.PanelRounds[lastIdx].Result)
	f.requireAuditedPaid(t, settlement)
	require.Empty(t, *f.faults, "honest Worker must receive zero faults")
}

type modelIndexedPanelHubStub struct {
	panelHubStub
	supportedSlots []uint32
	resolveCalls   *atomic.Int64
}

func (s modelIndexedPanelHubStub) ModelSupportedCandidatePoolSlots(_ context.Context, _, _ []byte) ([]uint32, error) {
	return append([]uint32(nil), s.supportedSlots...), nil
}

func (s modelIndexedPanelHubStub) ResolveCandidatePoolMember(ctx context.Context, snapshotID []byte, slot uint32) (hubtypes.CandidatePoolMemberState, hubtypes.CandidateSlotBindingState, error) {
	s.resolveCalls.Add(1)
	return s.panelHubStub.ResolveCandidatePoolMember(ctx, snapshotID, slot)
}

// TestAnchorPanelFormationUsesModelSlotIndexNotFullPoolScan_P02 proves P-02:
// when Hub exposes ModelCandidateSlotIndex, SubmitAnchorProof / panel selection
// inspects ONLY the candidate slots registered for the task's model, not the
// entire global candidate pool bitmap.
func TestAnchorPanelFormationUsesModelSlotIndexNotFullPoolScan_P02(t *testing.T) {
	const (
		totalActivePoolOperators = 512
		modelSupporters          = 6
	)
	f := newAnchorPanelFixtureBeforeProof(t, 4_000, modelSupporters)

	// Expand the global epoch candidate pool to 512 active operators across
	// 8 segments (64 bytes), where slots 1..6 support this model and slots
	// 7..511 are active operators for OTHER models.
	f.hub.pool.SlotCapacity = totalActivePoolOperators
	f.hub.pool.ActiveCount = totalActivePoolOperators
	f.hub.poolBitmap = bytes.Repeat([]byte{0xff}, totalActivePoolOperators/8)
	for slot := uint32(modelSupporters + 1); slot < totalActivePoolOperators; slot++ {
		raw := make([]byte, 20)
		raw[0] = 0x99
		raw[18] = byte(slot >> 8)
		raw[19] = byte(slot)
		op := sdk.AccAddress(raw).String()
		f.hubState.slots[slot] = op
		f.hubState.notAudit[op] = true
	}

	var resolveCalls atomic.Int64
	supported := []uint32{1, 2, 3, 4, 5, 6}
	f.keeper.hubKeeper = modelIndexedPanelHubStub{
		panelHubStub:   f.keeper.hubKeeper.(panelHubStub),
		supportedSlots: supported,
		resolveCalls:   &resolveCalls,
	}
	f.server = msgServer{k: f.keeper}

	f.openAndProveSampled(t, f.audit)
	f.reload(t)

	require.Equal(t, int64(modelSupporters), resolveCalls.Load(),
		"SubmitAnchorProof must inspect only the %d model-supporting slots, never all %d active slots",
		modelSupporters, totalActivePoolOperators)
	selection := f.selection(t)
	require.Equal(t, uint32(modelSupporters), selection.Window.EligibleCount)
}

// TestAnchorPanelBacklogVisitRebasesHandraiseAndDrawDeadlines_P02 proves P-02:
// if EndBlock backlog delays the first panel visit past the original
// HandraiseCloseHeight / AssignmentDeadlineHeight, materializing the window
// rebases HandraiseCloseHeight, SelectionRandomnessHeight, and
// AssignmentDeadlineHeight from the actual visit height so hand-raises and
// panel draw still complete cleanly.
func TestAnchorPanelBacklogVisitRebasesHandraiseAndDrawDeadlines_P02(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	orig := f.selection(t).Window

	// Simulate an EndBlock backlog that delays the first visit past even the
	// original AssignmentDeadlineHeight!
	lateVisit := orig.AssignmentDeadlineHeight + 5
	require.Equal(t, uint64(1), f.sweep(t, lateVisit))

	rebased := f.selection(t)
	require.Equal(t, types.VerifierCandidateWindowStatusV1_VERIFIER_CANDIDATE_WINDOW_STATUS_V1_READY, rebased.Window.Status)
	wantHandraiseClose := lateVisit + f.params.Challenge.HandraiseWindowBlocks
	wantSelection := wantHandraiseClose + f.params.Challenge.AssignmentDelayBlocks
	wantDeadline := wantSelection + f.params.Challenge.AssignmentDelayBlocks
	require.Equal(t, wantHandraiseClose, rebased.Window.HandraiseCloseHeight)
	require.Equal(t, wantSelection, rebased.Window.SelectionRandomnessHeight)
	require.Equal(t, wantDeadline, rebased.Window.AssignmentDeadlineHeight)

	// Builders can now relay hand-raises within the rebased window and draw the panel!
	_, err := f.server.SubmitVerifierHandraises(f.at(int64(rebased.Window.HandraiseCloseHeight)), &types.MsgSubmitVerifierHandraises{
		TaskId: f.taskID, Handraises: f.handraises(t, rebased), SubmitterAddress: f.builders[0],
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), f.sweep(t, rebased.Window.SelectionRandomnessHeight))
	round := f.round(t)
	require.Len(t, round.Members, 3)
}

// TestAnchorPanelDedicatedEndBlockBudgetSurvivesDeadlineFlood_P02 proves P-02:
// AnchorPanelDueIndex has its own dedicated per-block EndBlock budget, so an
// InferDeadline backlog that exhausts maxPerBlock / shared Hub budget cannot
// starve anchor panel materialization.
func TestAnchorPanelDedicatedEndBlockBudgetSurvivesDeadlineFlood_P02(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	due := f.dueHeight(t)

	// Flood InferDeadlineIndex with 25 earlier-height tasks (height 1 < due)
	// that exceed maxPerBlock=4 in the shared deadline scheduler.
	for i := byte(1); i <= 25; i++ {
		raw := bytes.Repeat([]byte{i}, types.Hash32Len)
		raw[0] = 0xee
		require.NoError(t, addDeadlineIndex(f.ctx, f.keeper.InferDeadlineIndex, types.NewTaskKey(raw), 1))
	}

	result, err := f.keeper.RunEndBlockDeadlineSweeps(f.at(int64(due)), due, 4)
	require.NoError(t, err)
	require.Equal(t, uint64(1), result.AnchorPanel, "panel sweep must make progress under its dedicated budget despite InferDeadline flood")
	require.Equal(t, uint64(4), result.InferDeadline)
	require.Equal(t, types.VerifierCandidateWindowStatusV1_VERIFIER_CANDIDATE_WINDOW_STATUS_V1_READY, f.selection(t).Window.Status)
}

// TestEndBlockIsolatesCorruptVerifyRoundIndexRowAndAdvancesHealthyRow_P03 proves P-03:
// a corrupt single row in VerifierWindowBuildIndex is isolated inside a
// per-row CacheContext and deferred by 7200 blocks instead of returning an
// error out of RunEndBlockDeadlineSweeps / EndBlocker and halting the chain.
func TestEndBlockIsolatesCorruptVerifyRoundIndexRowAndAdvancesHealthyRow_P03(t *testing.T) {
	f := initInternalFixture(t)

	// Corrupt row at height 5: indexed at 5, but stored WindowRandomnessHeight is 99!
	corruptID := bytes.Repeat([]byte{0xc1}, types.Hash32Len)
	corruptKey := types.NewTaskKey(corruptID)
	corruptWindow := verifierWindowForDeadlineTest(corruptID, types.VerifyRoundV1, types.VerifierCandidateWindowStatusV1_VERIFIER_CANDIDATE_WINDOW_STATUS_V1_SOURCE_FROZEN)
	corruptWindow.WindowRandomnessHeight = 99
	require.NoError(t, f.keeper.VerifierCandidateWindow.Set(f.ctx, types.NewVerifyRoundKey(corruptKey, types.VerifyRoundV1), corruptWindow))
	require.NoError(t, f.keeper.VerifierWindowBuildIndex.Set(f.ctx, types.NewVerifyRoundIndexKey(5, corruptKey, types.VerifyRoundV1)))

	// Healthy residual READY row behind it at height 6.
	healthyID := bytes.Repeat([]byte{0xc2}, types.Hash32Len)
	healthyKey := types.NewTaskKey(healthyID)
	healthyWindow := verifierWindowForDeadlineTest(healthyID, types.VerifyRoundV1, types.VerifierCandidateWindowStatusV1_VERIFIER_CANDIDATE_WINDOW_STATUS_V1_READY)
	require.NoError(t, f.keeper.VerifierCandidateWindow.Set(f.ctx, types.NewVerifyRoundKey(healthyKey, types.VerifyRoundV1), healthyWindow))
	require.NoError(t, f.keeper.VerifierWindowBuildIndex.Set(f.ctx, types.NewVerifyRoundIndexKey(6, healthyKey, types.VerifyRoundV1)))

	result, err := f.keeper.RunEndBlockDeadlineSweeps(f.ctx, 10, 10)
	require.NoError(t, err, "corrupt single round-index row must not halt EndBlock")
	require.Equal(t, uint64(2), result.VerifierWindowBuild)

	stillAt5, err := f.keeper.VerifierWindowBuildIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(5, corruptKey, types.VerifyRoundV1))
	require.NoError(t, err)
	require.False(t, stillAt5)
	deferred, err := f.keeper.VerifierWindowBuildIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(10+deadlineSweepFailureRetryBlocksV1, corruptKey, types.VerifyRoundV1))
	require.NoError(t, err)
	require.True(t, deferred, "corrupt row must be deferred by 7200 blocks")

	healthyStillPresent, err := f.keeper.VerifierWindowBuildIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(6, healthyKey, types.VerifyRoundV1))
	require.NoError(t, err)
	require.False(t, healthyStillPresent, "healthy row behind corrupt row must still advance in the same block")
}
