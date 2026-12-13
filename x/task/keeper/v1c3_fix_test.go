package keeper

import (
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Tests of the C3 code audit round 1 fixes (code-round-01/FINDINGS.md).

// refPanel stages the production panel (force_reference_majority on): one
// independent Verifier and three references, sampled and locked; it returns
// the primaries (two references and the independent).
func refPanel(t *testing.T, f *v1C3Fixture) []string {
	t.Helper()
	f.addVerifier(t, c3Addr(0xb1))
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.addReference(t, c3Addr(0xe3))
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.True(t, panel.IsReferenceMajority)
	require.Equal(t, []bool{true, true, false}, panel.PrimaryIsReference)
	require.Equal(t, c3Addr(0xb1), panel.PrimaryVerifiers[2])
	return panel.PrimaryVerifiers
}

// ---- S1 -----------------------------------------------------------------------

// Attack: a Worker declares a class with Verifiers and references, takes a
// task, and switches to a class nobody covers to dodge the audit. The switch
// is refused while the task is open; and the panel is drawn for the class
// frozen at dispatch whatever the record says later.
func TestV1C3FixChangingTheClassCannotDodgeTheAudit(t *testing.T) {
	f := newV1C3Fixture(t)
	const empty = "gpu.nobody-here"
	config := f.st.configs[string(f.modelID)]
	config.AllowedEnvClassIds = []string{c3Env, empty}
	f.st.configs[string(f.modelID)] = config
	f.addVerifier(t, c3Addr(0xb1))
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.addReference(t, c3Addr(0xe3))
	f.dispatch(t, 5)
	require.NoError(t, f.keeper.AddWorkerActiveTaskIndex(f.ctx, f.worker, f.taskID))

	_, err := f.server.DeclareOperatorEnvClass(f.at(6), &types.MsgDeclareOperatorEnvClass{OperatorAddress: f.worker, EnvClassId: empty, ModelId: f.modelID})
	require.ErrorContains(t, err, "keeps its environment class", "an open task freezes the Worker's class record")

	// Even a record changed behind the rule's back does not move the task.
	raw, err := f.keeper.addressCodec.StringToBytes(f.worker)
	require.NoError(t, err)
	require.NoError(t, f.keeper.V1C3.EnvClass.Set(f.ctx, raw, types.OperatorEnvClassState{OperatorAddress: f.worker, EnvClassId: empty}))
	f.sample(t)
	f.compareLogprob()
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	panel := f.panel(t)
	require.Equal(t, c3Env, panel.RequiredEnvClassId, "the panel is drawn for the class frozen at dispatch")
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.Contains(t, panel.PrimaryVerifiers, c3Addr(0xb1))
}

// ---- H1 -----------------------------------------------------------------------

// A Verifier that reports 0 measured units cannot make the honest Worker
// bill 0 (L5: on a billing-pending task, where the audit's units are what
// the Worker is paid for): on the reference-majority panel the reference
// units are billed and the independent member is a wrong voter.
func TestV1C3FixOneVerifierReportingZeroUnitsCannotZeroTheWorker(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addVerifier(t, c3Addr(0xb1))
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.addReference(t, c3Addr(0xe3))
	f.dispatch(t, 5)
	result := f.fastReceipt(t, 10, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, false, 0)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
	f.drawWith(t, 10, types.BasisPointsMaximum, true)
	require.True(t, f.meta(t).Sampled)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, f.meta(t).BillingStatus)
	f.compareLogprob()
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	primaries := f.panel(t).PrimaryVerifiers
	require.Equal(t, []bool{true, true, false}, f.panel(t).PrimaryIsReference)
	zero := c3Pass()
	zero.units = 0
	results := []c3Result{c3Pass(), c3Pass(), zero}
	for i, verifier := range primaries {
		require.NoError(t, f.commit(t, verifier, results[i], uint64(20+i)))
	}
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	meta := f.meta(t)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, meta.Conclusion)
	require.Equal(t, uint64(anchorOnlyGenerated), meta.SettledUnits, "the billing-pending task bills the reference units, not 0")
	penalties := f.penalties(t)
	require.Len(t, penalties, 1)
	require.Equal(t, primaries[2], penalties[0].Verifier, "a units figure off by more than the tolerance is a wrong vote")
	f.requireC2Conserved(t)
}

// On a purely random panel a units split beyond the tolerance goes to the
// reference group; inside the tolerance it concludes with the smallest of
// the agreeing figures.
func TestV1C3FixUnitsAreComparedWithATolerance(t *testing.T) {
	cfg := types.V1JudgeConfig{Deviation: hubtypes.VerifierDeviationConfigV1{TolVerifiedBillingUnits: 2}}
	passed := types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED
	sample := func(units uint64) types.V1Sample {
		return types.V1Sample{BillingCheckVerdict: passed, VerifiedBillingUnits: units}
	}
	require.False(t, cfg.BillingDiffers(sample(10), sample(12)))
	require.True(t, cfg.BillingDiffers(sample(10), sample(13)))
	require.True(t, cfg.BillingDiffers(sample(10), sample(0)))
	verdicts := []types.V1SampleVerdictV1{types.V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS, types.V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS,
		types.V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS}
	agg := cfg.AggregateV1Panel([]types.V1Sample{sample(10), sample(12), sample(0)}, verdicts, false)
	require.False(t, agg.Conclude)
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS, agg.ReferReason)
	agg = cfg.AggregateV1Panel([]types.V1Sample{sample(10), sample(12), sample(11)}, verdicts, false)
	require.True(t, agg.Conclude)
	require.Equal(t, uint64(10), agg.Units)

	f := newV1C3Fixture(t)
	zero := c3Pass()
	zero.units = 0
	results := [3]c3Result{c3Pass(), c3Pass(), zero}
	primaries := threePanel(t, f, results)
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS, f.panel(t).ReferenceArbReason)
}

// ---- H2 -----------------------------------------------------------------------

// A capacity raised in the block of the draw does not reach it: the pool is
// the snapshot taken at dispatch, before the draw seed could be known.
func TestV1C3FixACapacityChangeAtTheDrawDoesNotReachThePanel(t *testing.T) {
	stage := func(raiseBeforeDispatch bool) types.V1PanelAssignmentState {
		f := newV1C3Fixture(t)
		busy := c3Addr(0xb1)
		f.addVerifier(t, busy)
		f.addReference(t, c3Addr(0xe1))
		f.addReference(t, c3Addr(0xe2))
		f.addReference(t, c3Addr(0xe3))
		row := f.c3.rows[busy]
		row.MaxConcurrentVerifications = 1
		f.c3.rows[busy] = row
		raw, err := f.keeper.addressCodec.StringToBytes(busy)
		require.NoError(t, err)
		require.NoError(t, f.keeper.v1AddInflight(f.ctx, raw, 1))
		raise := func() {
			row := f.c3.rows[busy]
			row.MaxConcurrentVerifications = 8
			f.c3.rows[busy] = row
		}
		if raiseBeforeDispatch {
			raise()
		}
		f.dispatch(t, 5)
		if !raiseBeforeDispatch {
			raise() // in the draw block, once the seed can be known
		}
		f.sample(t)
		return f.panel(t)
	}
	late := stage(false)
	require.Equal(t, []bool{true, true, true}, late.PrimaryIsReference, "the late capacity is not seen: no independent seat")
	early := stage(true)
	require.Equal(t, []bool{true, true, false}, early.PrimaryIsReference)
	require.Equal(t, c3Addr(0xb1), early.PrimaryVerifiers[2], "the same capacity set before the dispatch is seen")
}

// A Verifier that joins the class pool after the dispatch is not drawn for
// the task; one that leaves it (paused) is skipped.
func TestV1C3FixPoolMembershipIsTheSnapshot(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.addReference(t, c3Addr(0xe3))
	f.dispatch(t, 5)
	f.addVerifier(t, c3Addr(0xb1)) // after the snapshot
	f.sample(t)
	require.Equal(t, []bool{true, true, true}, f.panel(t).PrimaryIsReference)

	g := newV1C3Fixture(t)
	g.addVerifier(t, c3Addr(0xb1))
	g.addReference(t, c3Addr(0xe1))
	g.addReference(t, c3Addr(0xe2))
	g.addReference(t, c3Addr(0xe3))
	g.dispatch(t, 5)
	row := g.c3.rows[c3Addr(0xb1)]
	row.VerifierPaused = true
	g.c3.rows[c3Addr(0xb1)] = row
	g.sample(t)
	require.Equal(t, []bool{true, true, true}, g.panel(t).PrimaryIsReference, "a paused snapshot member is skipped")
}

// No snapshot at or below the anchor: the task goes to the reference group.
func TestV1C3FixNoSnapshotBeforeTheAnchorGoesToTheReferenceGroup(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addVerifier(t, c3Addr(0xb1))
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.dispatch(t, 5)
	require.NoError(t, f.keeper.V1C3.PoolSnapshot.Clear(f.ctx, nil))
	f.sample(t)
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, panel.Stage)
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_NO_POOL_SNAPSHOT, panel.ReferenceArbReason)
}

// Snapshots are refreshed at most every V1PoolSnapshotIntervalBlocks and
// superseded ones are pruned after the retention.
func TestV1C3FixPoolSnapshotsRefreshAndPrune(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addVerifier(t, c3Addr(0xb1))
	params := f.v1Params
	heights := func() []uint64 {
		out, err := f.keeper.v1PoolSnapshotHeights(f.ctx, f.modelID, c3Env)
		require.NoError(t, err)
		return out
	}
	require.NoError(t, f.keeper.v1RefreshPoolSnapshot(f.ctx, f.modelID, c3Env, params, 100))
	require.NoError(t, f.keeper.v1RefreshPoolSnapshot(f.ctx, f.modelID, c3Env, params, 100+types.V1PoolSnapshotIntervalBlocks-1))
	require.Equal(t, []uint64{100}, heights(), "a fresh snapshot is kept")
	second := 100 + types.V1PoolSnapshotIntervalBlocks
	require.NoError(t, f.keeper.v1RefreshPoolSnapshot(f.ctx, f.modelID, c3Env, params, second))
	require.Equal(t, []uint64{100, second}, heights())
	snapshot, found, err := f.keeper.v1PoolSnapshotFor(f.ctx, f.modelID, c3Env, second-1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(100), snapshot.Height, "a task anchored before the second snapshot uses the first")
	third := second + params.Verification.V1PoolSnapshotRetainBlocks()
	require.NoError(t, f.keeper.v1RefreshPoolSnapshot(f.ctx, f.modelID, c3Env, params, third))
	require.Equal(t, []uint64{second, third}, heights(), "the superseded snapshot past the retention is pruned")
}

// ---- H3 -----------------------------------------------------------------------

// The second tier counts only a wrong vote committed after an earlier
// finding was judged (N2: the value is fixed at the commit); findings in one
// period merge into one.
func TestV1C3FixTheSecondTierNeedsARevealAfterTheFirstFinding(t *testing.T) {
	f := newV1C3Fixture(t)
	verifier := c3Addr(0xb1)
	f.addVerifier(t, verifier)
	params := f.v1Params
	first := uint64(1_000)
	// Two wrong votes judged in one period: one finding.
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(int64(first)), verifier, f.taskID, 900, params, first))
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(int64(first+1)), verifier, f.taskID, 901, params, first+1))
	require.Len(t, f.penalties(t), 1)
	// A vote committed before the first finding (and revealed after it),
	// judged in a later period: the first tier again, no tombstone.
	second := first + v1PeriodBlocks
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(int64(second)), verifier, f.taskID, first-1, params, second))
	for _, penalty := range f.penalties(t) {
		require.False(t, penalty.Tombstone)
		require.Equal(t, types.RecommendedVerifierWrongVoteSlashTier1Bps, penalty.SlashBps)
	}
	// A vote committed after the first finding: 100% and a tombstone.
	third := second + v1PeriodBlocks
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(int64(third)), verifier, f.taskID, first+1, params, third))
	last := f.penalties(t)
	require.Len(t, last, 3)
	require.True(t, last[2].Tombstone)
	require.Equal(t, types.BasisPointsMaximum, last[2].SlashBps)
}

// The review authority may cancel or hold a Verifier penalty within the
// publication window, x/gov alone applies; a cancelled finding no longer
// counts and its suspension is lifted; a held penalty keeps the bond in.
func TestV1C3FixVerifierPenaltiesCanBeWithdrawn(t *testing.T) {
	f := newV1C3Fixture(t)
	review := c3Addr(0x5e)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.Verification.CheatReviewAuthority = review
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	verifier := c3Addr(0xb1)
	f.addVerifier(t, verifier)
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(100), verifier, f.taskID, 99, params, 100))
	penalty := f.penalties(t)[0]
	require.True(t, f.c3.rows[verifier].VerifierAutoSuspended)
	require.Greater(t, f.c3.rows[verifier].VerifierSuspendedUntilHeight, uint64(1_000))

	resolve := func(authority string, action types.PendingCheatResolutionActionV1, ids ...uint64) error {
		_, err := f.server.ResolveVerifierPenalty(f.at(110), &types.MsgResolveVerifierPenalty{PenaltyIds: ids, Action: action, Authority: authority})
		return err
	}
	cancel := types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_CANCEL
	hold := types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_HOLD
	apply := types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY
	require.ErrorContains(t, resolve(c3Addr(0x5f), cancel, penalty.PenaltyId), "neither x/gov nor the cheat review authority")
	require.ErrorContains(t, resolve(review, apply, penalty.PenaltyId), "only x/gov")
	require.NoError(t, resolve(review, cancel, penalty.PenaltyId))
	require.Empty(t, f.penalties(t))
	require.Empty(t, f.standing(t, verifier).WrongVotes_90D, "the cancelled finding no longer counts")
	require.Zero(t, f.c3.rows[verifier].VerifierSuspendedUntilHeight, "its suspension is lifted")
	// A later vote revealed after the cancelled finding is a first tier.
	later := 100 + v1PeriodBlocks
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(int64(later)), verifier, f.taskID, 200, params, later))
	penalty = f.penalties(t)[0]
	require.False(t, penalty.Tombstone)

	// HOLD: the penalty survives its execution height and keeps the bond in.
	require.NoError(t, resolve(review, hold, penalty.PenaltyId))
	f.quietBlocks(t, later+1, penalty.ExecuteAtHeight+1)
	require.Len(t, f.penalties(t), 1)
	require.True(t, f.penalties(t)[0].ManualHold)
	require.Empty(t, f.c3.slashes)
	open, err := f.keeper.WorkerHasOpenObligations(f.at(int64(penalty.ExecuteAtHeight+1)), verifier)
	require.NoError(t, err)
	require.True(t, open, "a held penalty keeps the bond in")
	// x/gov applies it.
	require.NoError(t, resolve(f.authority, apply, penalty.PenaltyId))
	require.Empty(t, f.penalties(t))
	require.Len(t, f.c3.slashes, 1)
}

// ---- H4 -----------------------------------------------------------------------

// A substitute commits at least the reveal margin before the verify
// deadline; one woken too late gets the minimum commit window and the
// reveals that open after it move the verify deadline.
func TestV1C3FixSubstitutesLeaveARevealWindow(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.NoError(t, f.commit(t, panel.PrimaryVerifiers[0], c3Pass(), 20))
	require.NoError(t, f.commit(t, panel.PrimaryVerifiers[1], c3Pass(), 21))
	f.quietBlocks(t, 22, panel.PrimaryCommitDeadlineHeight)
	panel = f.panel(t)
	require.LessOrEqual(t, panel.BackupCommitDeadlineHeight+types.V1RevealMarginBlocks, panel.VerifyDeadlineHeight)

	// Woken close to the verify deadline.
	params := f.v1Params
	late := types.V1PanelAssignmentState{TaskId: f.taskID, VerifyDeadlineHeight: 1_015, SeatOccupants: []string{""},
		SeatIsReference: []bool{false}, BackupIndependentVerifiers: []string{c3Addr(0xc1)}, BackupIndActivated: []bool{false},
		Stage: types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING}
	g := newV1C3Fixture(t)
	g.addVerifier(t, c3Addr(0xc1))
	require.NoError(t, g.keeper.v1ActivateBackups(g.at(1_000), &late, params, 1_000))
	require.Equal(t, uint64(1_000)+types.V1BackupMinCommitBlocks, late.BackupCommitDeadlineHeight)
	require.NoError(t, g.keeper.v1OpenReveals(g.at(1_010), &late, 1_010))
	require.Equal(t, uint64(1_010)+types.V1RevealMarginBlocks, late.VerifyDeadlineHeight, "the verify deadline moves to keep the margin")
	require.Equal(t, uint64(1_010), late.RevealOpenHeight)
}

// Once the reveals are open a false material report wakes no substitute and
// moves no deadline.
func TestV1C3FixNoSubstituteAfterTheRevealsOpen(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.sampleAndLock(t)
	panel := f.panel(t)
	for i, verifier := range panel.PrimaryVerifiers {
		require.NoError(t, f.commit(t, verifier, c3Pass(), uint64(20+i)))
	}
	panel = f.panel(t)
	require.True(t, panel.EarlyRevealOpen)
	require.NoError(t, f.keeper.v1PanelOnFalseReport(f.at(30), f.taskKey, panel.PrimaryVerifiers[0]))
	after := f.panel(t)
	require.Equal(t, panel.NextDueHeight, after.NextDueHeight, "no deadline moves")
	require.Equal(t, []bool{false, false}, after.BackupIndActivated, "no substitute is woken")
	require.Zero(t, after.BackupCommitDeadlineHeight)
}

// An unrevealed commit with no block to reveal in is no fault.
func TestV1C3FixNoRevealWindowIsNoFault(t *testing.T) {
	f := newV1C3Fixture(t)
	outlier := c3Pass()
	outlier.mean = 400_000
	primaries := threePanel(t, f, [3]c3Result{c3Pass(), outlier, c3Pass()})
	panel := f.panel(t)
	panel.RevealOpenHeight = panel.VerifyDeadlineHeight
	require.NoError(t, f.keeper.V1C3.Panel.Set(f.ctx, f.taskKey, panel))
	require.NoError(t, f.reveal(t, primaries[0], c3Pass(), 30))
	require.NoError(t, f.reveal(t, primaries[1], outlier, 31))
	f.quietBlocks(t, 32, panel.VerifyDeadlineHeight)
	require.Empty(t, f.penalties(t))
	require.Empty(t, f.standing(t, primaries[2]).UnrevealedCommitPeriods_90D)
}

// ---- R3-01 (b) ----------------------------------------------------------------

// Two reveals in different tiers but inside the metric tolerance, with one
// billing check, do not escalate an unrevealed commit: it is a miss.
func TestV1C3FixATierSplitAloneDoesNotEscalateAnUnrevealedCommit(t *testing.T) {
	f := newV1C3Fixture(t)
	pass, gray := c3Pass(), c3Pass()
	pass.mean, gray.mean = 9_000, 11_000 // PASS up to 10,000; tolerance 50,000
	primaries := threePanel(t, f, [3]c3Result{pass, gray, c3Pass()})
	require.NoError(t, f.reveal(t, primaries[0], pass, 30))
	require.NoError(t, f.reveal(t, primaries[1], gray, 31))
	f.quietBlocks(t, 32, f.panel(t).VerifyDeadlineHeight)
	require.Empty(t, f.penalties(t))
	standing := f.standing(t, primaries[2])
	require.Len(t, standing.UnrevealedCommitPeriods_90D, 1)
	require.Equal(t, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_MISS, standing.UnrevealedCommitPeriods_90D[0].Level)
}

// ---- M1 -----------------------------------------------------------------------

// The judge configuration is frozen when the task is sampled: a later change
// of the model's tolerances does not change the panel's judgment.
func TestV1C3FixTheJudgeConfigurationIsFrozenAtSampling(t *testing.T) {
	f := newV1C3Fixture(t)
	near := c3Pass()
	near.mean = 5_000
	results := [3]c3Result{c3Pass(), c3Pass(), near}
	primaries := threePanel(t, f, results)
	require.Equal(t, uint32(50_000), f.panel(t).Judge.TolMeanLogprobDiffFp_1E6)
	config := f.st.configs[string(f.modelID)]
	config.DeviationConfig = &hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: 1}
	f.st.configs[string(f.modelID)] = config
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion,
		"with the live tolerance of 1 the third reveal would be an outlier")
}

// ---- M2 -----------------------------------------------------------------------

func TestV1C3FixABacklogPauseResumesOnCoverageAndByGovernance(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addReference(t, c3Addr(0xe1))
	params := f.v1Params
	params.Verification.MinRefBacklogPauseFloor = 2
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	for i := 0; i < 8; i++ {
		require.NoError(t, f.keeper.v1BacklogReferenceEnter(f.ctx, f.modelID, c3Env, params, 100))
	}
	backlog, err := f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.True(t, backlog.PausedNewDispatch)
	// Two more references: C_ref 24, line 24, 8 <= 12 -> resumes at once.
	f.addReference(t, c3Addr(0xe2))
	f.addReference(t, c3Addr(0xe3))
	backlog, err = f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.False(t, backlog.PausedNewDispatch, "a coverage refresh that meets the resume rule lifts the pause")

	for i := 0; i < 16; i++ {
		require.NoError(t, f.keeper.v1BacklogReferenceEnter(f.ctx, f.modelID, c3Env, params, 200))
	}
	backlog, err = f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.True(t, backlog.PausedNewDispatch)
	msg := &types.MsgResumeModelEnvDispatch{ModelId: f.modelID, EnvClassId: c3Env, Authority: c3Addr(0x5f)}
	_, err = f.server.ResumeModelEnvDispatch(f.at(201), msg)
	require.ErrorContains(t, err, "not x/gov")
	msg.Authority = f.authority
	_, err = f.server.ResumeModelEnvDispatch(f.at(201), msg)
	require.NoError(t, err)
	backlog, err = f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.False(t, backlog.PausedNewDispatch)
	_, err = f.server.ResumeModelEnvDispatch(f.at(202), msg)
	require.ErrorContains(t, err, "not paused")
}

// ---- M3 -----------------------------------------------------------------------

func TestV1C3FixAnyoneMayPruneAPoolMemberThatCannotServe(t *testing.T) {
	f := newV1C3Fixture(t)
	verifier := c3Addr(0xb1)
	f.addVerifier(t, verifier)
	msg := &types.MsgPruneEnvPoolMember{OperatorAddress: verifier, SubmitterAddress: c3Addr(0x5f)}
	_, err := f.server.PruneEnvPoolMember(f.at(10), msg)
	require.ErrorContains(t, err, "can still serve")
	row := f.c3.rows[verifier]
	row.Status = hubtypes.ServiceBondStatus_SERVICE_BOND_STATUS_UNBONDING
	f.c3.rows[verifier] = row
	_, err = f.server.PruneEnvPoolMember(f.at(10), msg)
	require.NoError(t, err)
	count, err := f.keeper.v1EnvPoolCount(f.ctx, c3Env)
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = f.server.PruneEnvPoolMember(f.at(11), msg)
	require.ErrorContains(t, err, "in no environment class pool")
}

// ---- L1 -----------------------------------------------------------------------

// A penalty whose execution keeps failing is held for x/gov after
// V1VerifierPenaltyMaxAttempts attempts.
func TestV1C3FixAFailingPenaltyIsHeldForGovernance(t *testing.T) {
	f := newV1C3Fixture(t)
	verifier := c3Addr(0xb1)
	f.addVerifier(t, verifier)
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(100), verifier, f.taskID, 99, f.v1Params, 100))
	penalty := f.penalties(t)[0]
	height := penalty.ExecuteAtHeight
	for attempt := uint32(1); attempt <= types.V1VerifierPenaltyMaxAttempts; attempt++ {
		current, err := f.keeper.V1C3.Penalty.Get(f.ctx, penalty.PenaltyId)
		require.NoError(t, err)
		require.False(t, current.ManualHold)
		require.NoError(t, f.keeper.v1RetryPenalty(f.at(int64(height)), collections.Join(current.ExecuteAtHeight, current.PenaltyId), height))
		height += v1C3RetryBlocks
	}
	held, err := f.keeper.V1C3.Penalty.Get(f.ctx, penalty.PenaltyId)
	require.NoError(t, err)
	require.True(t, held.ManualHold)
	require.Equal(t, types.V1VerifierPenaltyMaxAttempts, held.FailedAttempts)
	due, err := f.keeper.V1C3.PenaltyDue.Has(f.ctx, collections.Join(held.ExecuteAtHeight, held.PenaltyId))
	require.NoError(t, err)
	require.False(t, due, "a held penalty is off the schedule")
}

// ---- L2 -----------------------------------------------------------------------

// The fee ratio derived from verify_ratio_bps is capped at 50,000 like a
// configured panel_verify_ratio_bps.
func TestV1C3FixTheDerivedPanelFeeRatioIsCapped(t *testing.T) {
	f := newV1C3Fixture(t)
	refPanel(t, f)
	budget, err := f.keeper.TaskBudget.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	budget.VerifyRatioBpsSnapshot = 10_000 // 10,000 * 10,000 / 500 = 200,000 uncapped
	require.NoError(t, f.keeper.TaskBudget.Set(f.ctx, f.taskKey, budget))
	slot, _, err := f.keeper.v1PanelFees(f.ctx, f.panel(t))
	require.NoError(t, err)
	infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	gross, err := v1ReceiptGross(infer.GeneratedTokenCount, budget)
	require.NoError(t, err)
	capped, ok := mulDivFloorRound(gross, uint64(hubtypes.ModelAuditPanelVerifyRatioMaxBps), uint64(types.BasisPointsMaximum))
	require.True(t, ok)
	require.Equal(t, capped/types.V1PanelPrimarySeats, slot, fmt.Sprintf("gross %d", gross))
}

// ---- round 2 ------------------------------------------------------------------

// N1: an outsider validator that points its audit vote address at an honest
// Verifier cannot drop it from the snapshot or the draw.
func TestV1C3FixAForeignVoteAddressCannotDropAnHonestVerifier(t *testing.T) {
	f := newV1C3Fixture(t)
	honest := c3Addr(0xb1)
	f.addVerifier(t, honest)
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.addReference(t, c3Addr(0xe3))
	require.NoError(t, f.keeper.AnchorVoteKey.Set(f.ctx, bytes20(0x99), types.AnchorVoteKeyState{
		ValidatorOperatorAddress: "trueopenvaloper1outsider", VoteAddress: honest, Height: 1,
	}))
	raw, err := f.keeper.addressCodec.StringToBytes(honest)
	require.NoError(t, err)
	identity, err := f.keeper.IsConsensusIdentity(f.ctx, raw, nil, nil)
	require.NoError(t, err)
	require.True(t, identity, "the vote address registry names the honest Verifier")
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.Equal(t, []bool{true, true, false}, panel.PrimaryIsReference)
	require.Equal(t, honest, panel.PrimaryVerifiers[2], "the panel does not count vote addresses")
}

// N2: a wrong vote committed before the first finding but revealed after it
// stays in the first tier.
func TestV1C3FixTheSecondTierUsesTheCommitHeight(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	outlier := c3Pass()
	outlier.mean = 400_000
	results := [3]c3Result{c3Pass(), c3Pass(), outlier}
	primaries := threePanel(t, f, results) // commits at 20-22
	wrong := primaries[2]
	// A finding judged at 25, after the commit (22) and before the reveal.
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(25), wrong, bytes32(0x77), 24, f.v1Params, 25))
	require.Len(t, f.penalties(t), 1)
	later := 25 + v1PeriodBlocks
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], later-10+uint64(i)))
	}
	_, err := f.server.SubmitReferenceVerdict(f.at(int64(later)), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: c3Pass().summary(),
		BillingCheckVerdict: c3Pass().billing, VerifiedBillingUnits: c3Pass().units,
	})
	require.NoError(t, err)
	penalties := f.penalties(t)
	require.Len(t, penalties, 2)
	require.False(t, penalties[1].Tombstone, "committed before the first finding: the first tier")
	require.Equal(t, types.RecommendedVerifierWrongVoteSlashTier1Bps, penalties[1].SlashBps)
}

// L4: a task without its frozen class is not drawn for an empty class; the
// draw fails as an invariant breach and stays queued.
func TestV1C3FixAMissingFrozenClassIsAnInvariantBreach(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addVerifier(t, c3Addr(0xb1))
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.dispatch(t, 5)
	require.NoError(t, f.keeper.V1C3.TaskEnv.Remove(f.ctx, f.taskKey))
	f.sample(t)
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_ASSIGNMENT, panel.Stage)
	require.Greater(t, panel.SampledHeight, uint64(13), "the failed draw of the sampling block was pushed back")
	queued, err := f.keeper.V1C3.AssignQueue.Has(f.ctx, types.NewDeadlineIndexKey(panel.SampledHeight, f.taskKey))
	require.NoError(t, err)
	require.True(t, queued, "the failed draw is retried from the queue")
	cache, _ := sdk.UnwrapSDKContext(f.at(14)).CacheContext()
	require.ErrorIs(t, f.keeper.v1PanelAssign(cache, f.taskKey, 14), types.ErrInvariantBroken)
	f.compareLogprob()
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false), "the material lock is not blocked")
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_ASSIGNMENT, f.panel(t).Stage, "never the reference group of an empty class")
}
