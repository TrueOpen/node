package keeper

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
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

type roundEffectRecoveryHubStub struct {
	types.HubKeeper
	ledger        *challengeLedger
	failTemporary bool
}

func (s *roundEffectRecoveryHubStub) ApplyRoundEconomicEffect(_ context.Context, req hubtypes.RoundEconomicEffectApplyRequest) (hubtypes.RoundEconomicEffectApplyReceipt, error) {
	if s.failTemporary {
		return hubtypes.RoundEconomicEffectApplyReceipt{}, errors.New("transient hub economic effect failure")
	}
	requested, _ := shared.ParseAmount(req.Effect.RequestedAmount)
	pool, _ := shared.ParseAmount(req.EffectPoolBalance)
	applied := min(requested, pool)
	pool -= applied
	s.ledger.move(shared.TaskChallengeEffectModuleName, hubtypes.TreasuryModuleName, applied)
	return hubtypes.RoundEconomicEffectApplyReceipt{
		EffectIndex:       req.Effect.EffectIndex,
		EffectKind:        req.Effect.EffectKind,
		RequestedAmount:   req.Effect.RequestedAmount,
		AppliedAmount:     shared.NewAmount(applied),
		UnfilledAmount:    shared.NewAmount(requested - applied),
		EffectPoolBalance: shared.NewAmount(pool),
	}, nil
}

// TestDeferredVerifyRoundRowAndRoundEconomicEffectsRecoverAfterRetryWindow_R2Node01
// proves R2-node-01:
//  1. A VerifierWindowBuildIndex row deferred to origHeight + 7200 succeeds when
//     revisited at origHeight + 7200 once its transient state error is resolved,
//     and removes the deferred index key cleanly.
//  2. A RoundEconomicEffectApplyIndex row deferred to origHeight + 7200 actually
//     executes applyRoundEconomicEffects at origHeight + 7200, disburses the
//     locked funds from task_challenge_effect, retires the cursor, and removes
//     the deferred index key instead of re-failing on cursor.NextApplyHeight != deadline.
func TestDeferredVerifyRoundRowAndRoundEconomicEffectsRecoverAfterRetryWindow_R2Node01(t *testing.T) {
	t.Run("VerifierWindowBuildIndex recovers after 7200-block deferral", func(t *testing.T) {
		f := initInternalFixture(t)
		taskID := bytes.Repeat([]byte{0xd4}, types.Hash32Len)
		taskKey := types.NewTaskKey(taskID)

		// First visit at height 10 fails because WindowRandomnessHeight (99) > due height (5).
		win := verifierWindowForDeadlineTest(taskID, types.VerifyRoundV1, types.VerifierCandidateWindowStatusV1_VERIFIER_CANDIDATE_WINDOW_STATUS_V1_READY)
		win.WindowRandomnessHeight = 99
		require.NoError(t, f.keeper.VerifierCandidateWindow.Set(f.ctx, types.NewVerifyRoundKey(taskKey, types.VerifyRoundV1), win))
		require.NoError(t, f.keeper.VerifierWindowBuildIndex.Set(f.ctx, types.NewVerifyRoundIndexKey(5, taskKey, types.VerifyRoundV1)))

		_, err := f.keeper.RunEndBlockDeadlineSweeps(f.ctx, 10, 10)
		require.NoError(t, err)

		deferredHeight := uint64(10 + deadlineSweepFailureRetryBlocksV1)
		hasDeferred, err := f.keeper.VerifierWindowBuildIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(deferredHeight, taskKey, types.VerifyRoundV1))
		require.NoError(t, err)
		require.True(t, hasDeferred)

		// Repair the window's stored WindowRandomnessHeight to its true original height (5),
		// while the index key sits at deferredHeight (7210 > 5).
		win.WindowRandomnessHeight = 5
		win.GeneratedHeight = 5
		require.NoError(t, f.keeper.VerifierCandidateWindow.Set(f.ctx, types.NewVerifyRoundKey(taskKey, types.VerifyRoundV1), win))

		res, err := f.keeper.RunEndBlockDeadlineSweeps(f.ctx, deferredHeight, 10)
		require.NoError(t, err)
		require.Equal(t, uint64(1), res.VerifierWindowBuild)

		stillDeferred, err := f.keeper.VerifierWindowBuildIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(deferredHeight, taskKey, types.VerifyRoundV1))
		require.NoError(t, err)
		require.False(t, stillDeferred, "deferred VerifierWindowBuildIndex key must be retired on recovery")
		redeferred, err := f.keeper.VerifierWindowBuildIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(deferredHeight+deadlineSweepFailureRetryBlocksV1, taskKey, types.VerifyRoundV1))
		require.NoError(t, err)
		require.False(t, redeferred, "recovered row must NOT be re-deferred")
	})

	t.Run("RoundEconomicEffectApplyIndex executes payouts and slashes after 7200-block deferral", func(t *testing.T) {
		f, _, _ := valueEvidenceFixture(t, true)
		taskKey := types.NewTaskKey(f.taskID)
		roundKey := types.NewVerifyRoundKey(taskKey, types.ChallengeVerifyRoundV1)

		// Clear unrelated earlier deadline rows from valueEvidenceFixture so we isolate RoundEconomicEffectApplyIndex.
		require.NoError(t, f.keeper.ValueEvidenceWindowCloseIndex.Clear(f.ctx, nil))

		zero := shared.NewAmount(0)
		funding := types.RoundFundingState{
			TaskId:                  f.taskID,
			VerifyRound:             types.ChallengeVerifyRoundV1,
			OpenerAddress:           f.operators[2],
			ChallengeOpenBond:       shared.NewAmount(100),
			ChallengeSlotFee:        shared.NewAmount(10),
			ChallengeVerifierCount:  1,
			VerifierBudget:          shared.NewAmount(10),
			TotalLock:               shared.NewAmount(110),
			BondLockedAmount:        shared.NewAmount(100),
			VerifierBudgetRemaining: shared.NewAmount(10),
			VerifierPaid:            zero,
			BondRefund:              zero,
			BondSlash:               zero,
			OpenerRecovery:          zero,
			TreasuryResidual:        zero,
			FundingLockHash:         bytes32(0x91),
		}
		require.NoError(t, f.keeper.WriteRoundFunding(f.ctx, roundKey, funding))

		round2 := types.VerificationRoundState{
			TaskId:         f.taskID,
			VerifyRound:    types.ChallengeVerifyRoundV1,
			RoundId:        bytes32(0x92),
			XClosedHeight:  &types.VerificationRoundState_ClosedHeight{ClosedHeight: 100},
			XRoundOutcome:  &types.VerificationRoundState_RoundOutcome{RoundOutcome: shared.RoundOutcomeV1_ROUND_OUTCOME_V1_CONCURRED},
			XVerdict:       &types.VerificationRoundState_Verdict{Verdict: types.TaskVerdict_TASK_VERDICT_PASS},
			XRoundFactsHash: &types.VerificationRoundState_RoundFactsHash{RoundFactsHash: bytes32(0x93)},
		}
		ctx200 := sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(200))
		require.NoError(t, f.keeper.freezeRoundEconomicEffects(
			ctx200,
			taskKey,
			round2,
			roundCloseResult{Samples: []types.VerifierSampleV1{{VerifierOperatorAddress: f.operators[0]}}},
			shared.RoundOutcomeV1_ROUND_OUTCOME_V1_CONCURRED,
			200,
		))

		ledger := &challengeLedger{
			BankKeeper: f.keeper.bankKeeper,
			balances:   map[string]int64{shared.TaskChallengeEffectModuleName: 110},
		}
		hubStub := &roundEffectRecoveryHubStub{
			HubKeeper:     f.keeper.hubKeeper,
			ledger:        ledger,
			failTemporary: true,
		}
		f.keeper.bankKeeper = ledger
		f.keeper.hubKeeper = hubStub

		res200, err := f.keeper.RunEndBlockDeadlineSweeps(ctx200, 200, 10)
		require.NoError(t, err, "transient failure in applyRoundEconomicEffects must be isolated and deferred")
		require.Equal(t, uint64(1), res200.RoundEconomicEffect)

		deferredHeight := uint64(200 + deadlineSweepFailureRetryBlocksV1)
		hasDeferred, err := f.keeper.RoundEconomicEffectApplyIndex.Has(ctx200, types.NewVerifyRoundIndexKey(deferredHeight, taskKey, types.ChallengeVerifyRoundV1))
		require.NoError(t, err)
		require.True(t, hasDeferred, "row must be deferred to 200 + 7200")
		cursor, err := f.keeper.RoundEconomicEffectApplyCursor.Get(ctx200, roundKey)
		require.NoError(t, err)
		require.Equal(t, uint64(200), cursor.NextApplyHeight, "cursor still records original NextApplyHeight=200")
		effect0AfterDefer, err := f.keeper.RoundEconomicEffect.Get(ctx200, types.NewRoundEconomicEffectKey(taskKey, types.ChallengeVerifyRoundV1, 0))
		require.NoError(t, err)
		require.Equal(t, shared.RoundEconomicEffectStatusV1_ROUND_ECONOMIC_EFFECT_STATUS_V1_PENDING, effect0AfterDefer.Effect.Status,
			"rolled-back CacheContext must keep effect 0 PENDING in KVStore on deferred attempt")

		// Reset non-KV in-memory mock ledger to match rolled-back KVStore, clear transient failure, and advance to deferredHeight (7400).
		ledger.balances = map[string]int64{shared.TaskChallengeEffectModuleName: 110}
		hubStub.failTemporary = false
		ctx7400 := sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(deferredHeight)))
		res7400, err := f.keeper.RunEndBlockDeadlineSweeps(ctx7400, deferredHeight, 10)
		require.NoError(t, err)
		require.Equal(t, uint64(1), res7400.RoundEconomicEffect)

		// Cursor must now be retired, deferred index key removed, and ALL 110 units disbursed!
		hasCursor, err := f.keeper.RoundEconomicEffectApplyCursor.Has(ctx7400, roundKey)
		require.NoError(t, err)
		require.False(t, hasCursor, "RoundEconomicEffectApplyCursor must finish and be removed after retry window")

		stillDeferred, err := f.keeper.RoundEconomicEffectApplyIndex.Has(ctx7400, types.NewVerifyRoundIndexKey(deferredHeight, taskKey, types.ChallengeVerifyRoundV1))
		require.NoError(t, err)
		require.False(t, stillDeferred, "deferred RoundEconomicEffectApplyIndex key must be removed")

		redeferred, err := f.keeper.RoundEconomicEffectApplyIndex.Has(ctx7400, types.NewVerifyRoundIndexKey(deferredHeight+deadlineSweepFailureRetryBlocksV1, taskKey, types.ChallengeVerifyRoundV1))
		require.NoError(t, err)
		require.False(t, redeferred, "recovered RoundEconomicEffectApplyIndex row must NOT loop into another 7200-block deferral")

		require.Zero(t, ledger.balances[shared.TaskChallengeEffectModuleName], "all 110 locked units in task_challenge_effect must be disbursed")
		require.Equal(t, int64(10), ledger.balances[f.operators[0]], "challenge verifier must receive its 10-unit slot fee after retry window")
	})
}
