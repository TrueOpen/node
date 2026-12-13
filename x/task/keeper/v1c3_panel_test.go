package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- wiring ----------------------------------------------------------------------

func TestV1C3WiringOpensTheSwitchOnlyWithTheCompleteHooks(t *testing.T) {
	f := newV1C3Fixture(t)
	require.True(t, f.keeper.V1AuditWired(), "the complete hook set marks the audit wired")
	require.NoError(t, f.keeper.validateV1Switch(f.ctx, f.v1Params), "with the C3 panel bound the V1 switch is accepted")

	// C2's consequences alone (the panel stand-in) do not conclude every
	// sampled task: the mark is refused and the switch stays closed.
	partial := f.keeper.WithV1AuditHooks(NewV1ConsequenceHooks(f.keeper, NoopV1PanelHooks{}))
	require.ErrorIs(t, partial.MarkV1AuditWired(), types.ErrV1AuditNotWired)
	require.ErrorIs(t, partial.validateV1Switch(f.ctx, f.v1Params), types.ErrV1AuditNotWired)

	// The Hub must be at schema version 3 and enforce the separation.
	f.c3.params.SchemaVersion = 2
	f.c3.params.Service.EnforceThirdPartyValidatorMinerSep, f.c3.params.Service.VerifierPauseCooldownBlocks, f.c3.params.Service.MaxOperatorsPerEntity = false, 0, 0
	require.ErrorContains(t, f.keeper.validateV1Switch(f.ctx, f.v1Params), "schema_version 3")
	f.c3.params = hubtypes.DefaultHubParams().WithV1C3Recommended()
	f.c3.params.Service.EnforceThirdPartyValidatorMinerSep = false
	require.ErrorContains(t, f.keeper.validateV1Switch(f.ctx, f.v1Params), "enforce_third_party_validator_miner_sep")
}

func TestV1C3HandraiseIsClosedForV1Tasks(t *testing.T) {
	f := newV1C3Fixture(t)
	f.dispatch(t, 5)
	_, err := f.server.SubmitVerifierHandraises(f.at(6), &types.MsgSubmitVerifierHandraises{
		TaskId: f.taskID, Handraises: []types.VerifierHandraiseV1{{}}, SubmitterAddress: f.builders[0],
	})
	require.ErrorContains(t, err, "handraise is closed")
}

// ---- end to end ----------------------------------------------------------------

// The whole V1 path through the message entry points: dispatch record,
// receipt, draw, panel, material lock, three commits (the third opens the
// reveals), three reveals, two-thirds PASS, settlement and fees.
func TestV1C3EndToEndPanelConcludesPassAndPaysTheSeats(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.False(t, panel.IsReferenceMajority, "eight idle independent entities: a purely random panel")
	require.Len(t, panel.PrimaryVerifiers, 3)
	require.Len(t, panel.BackupIndependentVerifiers, 2)
	for _, verifier := range panel.PrimaryVerifiers {
		require.NotEqual(t, f.worker, verifier)
		require.Equal(t, uint64(1), f.inflight(t, verifier))
	}
	require.Equal(t, uint64(15+types.RecommendedPrimaryCommitWindowBlocks), panel.PrimaryCommitDeadlineHeight)
	require.Equal(t, uint64(15+types.RecommendedVerifyWindowBlocks), panel.VerifyDeadlineHeight)

	// A Verifier outside the panel cannot commit; the panel can.
	require.Error(t, f.commit(t, c3Addr(0xc9), c3Pass(), 20))
	for i, verifier := range panel.PrimaryVerifiers {
		require.NoError(t, f.commit(t, verifier, c3Pass(), uint64(20+i)))
	}
	require.True(t, f.panel(t).EarlyRevealOpen, "the third commit opens the reveals at once")
	// A reveal that does not open its commitment is refused.
	wrong := c3Pass()
	wrong.mean = 2_000
	require.Error(t, f.reveal(t, panel.PrimaryVerifiers[0], wrong, 30))
	before := len(f.st.earnings)
	for i, verifier := range panel.PrimaryVerifiers {
		require.NoError(t, f.reveal(t, verifier, c3Pass(), uint64(30+i)))
	}
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	require.False(t, f.hasPanel(t), "the concluded panel is released")
	for _, verifier := range panel.PrimaryVerifiers {
		require.Zero(t, f.inflight(t, verifier))
		require.Empty(t, f.standing(t, verifier).MissedPeriods_30D)
	}
	require.Greater(t, len(f.st.earnings), before, "the seats are paid")
	require.Empty(t, f.penalties(t))
	f.requireC2Conserved(t)
}

// ---- selection -----------------------------------------------------------------

func TestV1C3FewIndependentEntitiesGiveAReferenceMajorityPanel(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addVerifier(t, c3Addr(0xb1))
	f.addVerifier(t, c3Addr(0xb2))
	f.addReference(t, c3Addr(0xe1))
	f.addReference(t, c3Addr(0xe2))
	f.addReference(t, c3Addr(0xe3))
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.True(t, panel.IsReferenceMajority)
	require.Equal(t, []bool{true, true, false}, panel.PrimaryIsReference)
	require.NotEmpty(t, panel.BackupReferenceVerifier)
	require.Len(t, panel.BackupIndependentVerifiers, 1)
}

func TestV1C3TheWorkerAndItsLinkedAddressesAreNeverDrawn(t *testing.T) {
	f := newV1C3Fixture(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	// 0xb1 shares its stake owner with the Worker; 0xb2 shares its revenue
	// recipient with 0xb1: both are in the Worker's component.
	row := f.c3.rows[f.worker]
	row.StakeOwnerAddress = c3Addr(0x77)
	f.c3.rows[f.worker] = row
	row = f.c3.rows[c3Addr(0xb1)]
	row.StakeOwnerAddress, row.RevenueRecipientAddress = c3Addr(0x77), c3Addr(0x78)
	f.c3.rows[c3Addr(0xb1)] = row
	row = f.c3.rows[c3Addr(0xb2)]
	row.RevenueRecipientAddress = c3Addr(0x78)
	f.c3.rows[c3Addr(0xb2)] = row
	f.dispatch(t, 5)
	frozen, err := f.keeper.V1C3.TaskEnv.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, c3Env, frozen.EnvClassId)
	pool, found, err := f.keeper.v1BuildPool(f.ctx, types.V1PanelAssignmentState{TaskId: f.taskID, ModelId: f.modelID, Worker: f.worker,
		RequiredEnvClassId: c3Env}, 10, frozen.WorkerAddresses, f.v1Params)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, pool.entities, 6, "the Worker's component is dropped")
	for _, entity := range pool.entities {
		for _, node := range entity.nodes {
			require.NotContains(t, []string{f.worker, c3Addr(0xb1), c3Addr(0xb2)}, node.operator)
		}
	}
	// Paused, suspended, jailed, unbonded and non-Verifier nodes are out too.
	row = f.c3.rows[c3Addr(0xb3)]
	row.VerifierPaused = true
	f.c3.rows[c3Addr(0xb3)] = row
	row = f.c3.rows[c3Addr(0xb4)]
	row.VerifierAutoSuspended = true
	f.c3.rows[c3Addr(0xb4)] = row
	f.c3.jailed[c3Addr(0xb5)] = true
	f.st.c2.bonds[c3Addr(0xb6)] = 0
	check, err := f.keeper.v1PoolEligibilityAt(f.ctx, 10)
	require.NoError(t, err)
	alive := 0
	for _, entity := range pool.entities {
		if v1PickNode(entity, c3Seed(1), func(c v1Candidate) bool { return f.keeper.v1NodeAlive(f.ctx, check, c, f.modelID, f.v1Params) }) != "" {
			alive++
		}
	}
	require.Equal(t, 2, alive, "the snapshot keeps them, the draw skips them")
}

// ---- reference group -------------------------------------------------------------

func TestV1C3NoPanelGoesToTheReferenceGroupAndTimesOutUnverified(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addReference(t, c3Addr(0xe1)) // one idle reference: no initial panel
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, panel.Stage)
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_NO_INITIAL_PANEL, panel.ReferenceArbReason)
	require.Equal(t, uint64(15+types.RecommendedReferenceWindowBlocks), panel.ReferenceArbDeadlineHeight)
	backlog, err := f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.Equal(t, uint64(1), backlog.RefArbInflight)
	f.quietBlocks(t, 16, panel.ReferenceArbDeadlineHeight)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, f.meta(t).Conclusion,
		"a reference timeout concludes without fault and pays the Worker")
	backlog, err = f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.Zero(t, backlog.RefArbInflight)
	require.Equal(t, uint64(1), backlog.ReferenceTimeouts, "the timeout counts in the model's backlog")
	require.Empty(t, f.penalties(t))
	f.requireC2Conserved(t)
}

// threePanel stages a purely random panel with its three commits and
// returns its primaries.
func threePanel(t *testing.T, f *v1C3Fixture, results [3]c3Result) []string {
	t.Helper()
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.addReference(t, c3Addr(0xe1))
	f.sampleAndLock(t)
	primaries := f.panel(t).PrimaryVerifiers
	for i, verifier := range primaries {
		require.NoError(t, f.commit(t, verifier, results[i], uint64(20+i)))
	}
	return primaries
}

func TestV1C3AnOutlierGoesToTheReferenceGroupWhichJudgesTheWrongVoter(t *testing.T) {
	f := newV1C3Fixture(t)
	outlier := c3Pass()
	outlier.mean = 400_000
	results := [3]c3Result{c3Pass(), c3Pass(), outlier}
	primaries := threePanel(t, f, results)
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, panel.Stage, "§14: no direct finding, the reference group recomputes")
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_OUTLIER_DETECTED, panel.ReferenceArbReason)
	require.Empty(t, f.penalties(t))

	ref := c3Pass()
	_, err := f.server.SubmitReferenceVerdict(f.at(40), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: ref.summary(),
		BillingCheckVerdict: ref.billing, VerifiedBillingUnits: ref.units,
	})
	require.NoError(t, err)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	penalties := f.penalties(t)
	require.Len(t, penalties, 1)
	require.Equal(t, primaries[2], penalties[0].Verifier, "only the member that deviates from the reference is a wrong voter")
	require.Equal(t, types.RecommendedVerifierWrongVoteSlashTier1Bps, penalties[0].SlashBps)
	require.False(t, penalties[0].Tombstone)
	require.True(t, f.c3.rows[primaries[2]].VerifierAutoSuspended, "the suspension is in force at once")
	require.Empty(t, f.c3.slashes, "the slash waits out the publication window")
	f.quietBlocks(t, 41, penalties[0].ExecuteAtHeight)
	require.Len(t, f.c3.slashes, 1)
	require.Equal(t, uint64(1_000*2_000/10_000), f.c3.slashes[0].applied)
	f.requireC2Conserved(t)
}

// §14: the diligent member that deviates from two lazy ones is vindicated
// by the reference group; the two lazy members are the wrong voters.
func TestV1C3TheReferenceGroupVindicatesTheDiligentMinority(t *testing.T) {
	f := newV1C3Fixture(t)
	diligent := c3Pass()
	diligent.mean = 400_000
	results := [3]c3Result{c3Pass(), c3Pass(), diligent}
	primaries := threePanel(t, f, results)
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	_, err := f.server.SubmitReferenceVerdict(f.at(40), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: diligent.summary(),
		BillingCheckVerdict: diligent.billing, VerifiedBillingUnits: diligent.units,
	})
	require.NoError(t, err)
	var wrong []string
	for _, penalty := range f.penalties(t) {
		wrong = append(wrong, penalty.Verifier)
	}
	require.ElementsMatch(t, primaries[:2], wrong)
}

// R3-04: two PASSED and one MISMATCH with agreeing metrics never concludes
// by two thirds; the reference group's MISMATCH is a hard reject and the two
// PASSED members are wrong voters.
func TestV1C3ABillingSplitAlwaysGoesToTheReferenceGroup(t *testing.T) {
	f := newV1C3Fixture(t)
	mismatch := c3Pass()
	mismatch.billing = types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH
	mismatch.units = 7
	results := [3]c3Result{c3Pass(), c3Pass(), mismatch}
	primaries := threePanel(t, f, results)
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS, f.panel(t).ReferenceArbReason)
	_, err := f.server.SubmitReferenceVerdict(f.at(40), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: mismatch.summary(),
		BillingCheckVerdict: mismatch.billing, VerifiedBillingUnits: 7,
	})
	require.NoError(t, err)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, f.meta(t).Conclusion)
	var wrong []string
	for _, penalty := range f.penalties(t) {
		wrong = append(wrong, penalty.Verifier)
	}
	require.ElementsMatch(t, primaries[:2], wrong)
	f.requireC2Conserved(t)
}

// Only an active reference Verifier covering the task may arbitrate.
func TestV1C3OnlyACoveringReferenceMayArbitrate(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addReference(t, c3Addr(0xe1))
	f.sampleAndLock(t)
	ref := c3Pass()
	_, err := f.server.SubmitReferenceVerdict(f.at(20), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xb1), MetricSummary: ref.summary(), BillingCheckVerdict: ref.billing,
	})
	require.ErrorContains(t, err, "not an active reference Verifier")
	_, err = f.server.SubmitReferenceVerdict(f.at(20), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: ref.summary(),
		BillingCheckVerdict: types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED,
	})
	require.Error(t, err, "a reference verdict carries an explicit billing check")
}

// ---- misses, substitutes and unrevealed commits ------------------------------------

func TestV1C3AMissedPrimaryIsReplacedByASubstitute(t *testing.T) {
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
	missed := f.panel(t).PrimaryVerifiers[2]
	require.Equal(t, panel.BackupIndependentVerifiers[0], panel.SeatOccupants[2], "an independent seat takes an independent substitute")
	require.True(t, panel.BackupIndActivated[0])
	require.Zero(t, f.inflight(t, missed))
	standing := f.standing(t, missed)
	require.Len(t, standing.MissedPeriods_30D, 1)
	require.Zero(t, standing.MissedPeriods_30D[0].SlashedBps, "the first missed periods are free")
	require.True(t, f.c3.rows[missed].VerifierAutoSuspended, "a missed period suspends for 24 hours")
	require.Empty(t, f.penalties(t))
	substitute := panel.SeatOccupants[2]
	require.NoError(t, f.commit(t, substitute, c3Pass(), panel.PrimaryCommitDeadlineHeight+1))
	for i, verifier := range panel.SeatOccupants {
		require.NoError(t, f.reveal(t, verifier, c3Pass(), panel.PrimaryCommitDeadlineHeight+2+uint64(i)))
	}
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	f.requireC2Conserved(t)
}

// R3-01 (c): a commit left unrevealed while the other two agree is a miss
// with the free periods, not a wrong vote.
func TestV1C3AnUnrevealedCommitBesideAgreeingRevealsIsAMiss(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := threePanel(t, f, [3]c3Result{c3Pass(), c3Pass(), c3Pass()})
	require.NoError(t, f.reveal(t, primaries[0], c3Pass(), 30))
	require.NoError(t, f.reveal(t, primaries[1], c3Pass(), 31))
	f.quietBlocks(t, 32, f.panel(t).VerifyDeadlineHeight)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	standing := f.standing(t, primaries[2])
	require.Len(t, standing.UnrevealedCommitPeriods_90D, 1)
	require.Equal(t, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_MISS, standing.UnrevealedCommitPeriods_90D[0].Level)
	require.Len(t, standing.MissedPeriods_30D, 1)
	require.Empty(t, f.penalties(t), "inside the free periods")
	require.Empty(t, f.standing(t, primaries[2]).WrongVotes_90D)
	f.requireC2Conserved(t)
}

// R3-01 (b): a commit left unrevealed while the other reveals deviate costs
// the first tier and seven days; R4-1: too few reveals alone does not.
func TestV1C3AnUnrevealedCommitIsEscalatedOnlyWhenTheRevealsDisagree(t *testing.T) {
	f := newV1C3Fixture(t)
	outlier := c3Pass()
	outlier.mean = 400_000
	primaries := threePanel(t, f, [3]c3Result{c3Pass(), outlier, c3Pass()})
	require.NoError(t, f.reveal(t, primaries[0], c3Pass(), 30))
	require.NoError(t, f.reveal(t, primaries[1], outlier, 31))
	f.quietBlocks(t, 32, f.panel(t).VerifyDeadlineHeight)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)
	penalties := f.penalties(t)
	require.Len(t, penalties, 1)
	require.Equal(t, primaries[2], penalties[0].Verifier)
	require.Equal(t, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_WRONG, penalties[0].Kind)
	require.Equal(t, types.RecommendedVerifierWrongVoteSlashTier1Bps, penalties[0].SlashBps)
	require.False(t, penalties[0].Tombstone)

	g := newV1C3Fixture(t)
	primaries = threePanel(t, g, [3]c3Result{c3Pass(), c3Pass(), c3Pass()})
	require.NoError(t, g.reveal(t, primaries[0], c3Pass(), 30))
	g.quietBlocks(t, 31, g.panel(t).VerifyDeadlineHeight)
	panel := g.panel(t)
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_INSUFFICIENT_REVEALS, panel.ReferenceArbReason)
	require.Empty(t, g.penalties(t), "R4-1: two silent members of the same room are misses, not wrong voters")
	for _, verifier := range primaries[1:] {
		require.Equal(t, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_MISS,
			g.standing(t, verifier).UnrevealedCommitPeriods_90D[0].Level)
	}
}

// R3-01 (a), (d): one record per Verifier and period, an upgrade charges only
// the difference, and no unrevealed commit ever reaches 100% or a tombstone.
func TestV1C3UnrevealedCommitsMergePerPeriodAndNeverTombstone(t *testing.T) {
	f := newV1C3Fixture(t)
	verifier := c3Addr(0xb1)
	f.addVerifier(t, verifier)
	ctx := f.at(100)
	params := f.v1Params
	// Three unrevealed commits in one period, none escalated: one miss period.
	for i := 0; i < 3; i++ {
		require.NoError(t, f.keeper.v1FaultUnrevealed(ctx, verifier, f.taskID, false, params, 100))
	}
	standing := f.standing(t, verifier)
	require.Len(t, standing.UnrevealedCommitPeriods_90D, 1)
	require.Len(t, standing.MissedPeriods_30D, 1)
	// An escalated one in the same period upgrades the record once and drops
	// the period from the miss ledger (no real miss in it).
	require.NoError(t, f.keeper.v1FaultUnrevealed(ctx, verifier, f.taskID, true, params, 100))
	require.NoError(t, f.keeper.v1FaultUnrevealed(ctx, verifier, f.taskID, true, params, 100))
	standing = f.standing(t, verifier)
	require.Equal(t, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_WRONG, standing.UnrevealedCommitPeriods_90D[0].Level)
	require.Empty(t, standing.MissedPeriods_30D)
	require.Len(t, f.penalties(t), 1, "the same period is charged once")
	require.Equal(t, types.RecommendedVerifierWrongVoteSlashTier1Bps, f.penalties(t)[0].SlashBps)
	// Escalated again in a later period of the window: 20% again, never 100%.
	later := 100 + 3*v1PeriodBlocks
	require.NoError(t, f.keeper.v1FaultUnrevealed(f.at(int64(later)), verifier, f.taskID, true, params, later))
	for _, penalty := range f.penalties(t) {
		require.Equal(t, types.RecommendedVerifierWrongVoteSlashTier1Bps, penalty.SlashBps)
		require.False(t, penalty.Tombstone)
	}
	require.Empty(t, f.standing(t, verifier).WrongVotes_90D, "the two ledgers stay apart")
	// A wrong vote revealed after an earlier finding was judged, in a later
	// period, is 100% and a tombstone (H3).
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(int64(later)), verifier, f.taskID, later-1, params, later))
	next := later + v1PeriodBlocks
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(int64(next)), verifier, f.taskID, later+1, params, next))
	last := f.penalties(t)
	require.True(t, last[len(last)-1].Tombstone)
	require.Equal(t, types.BasisPointsMaximum, last[len(last)-1].SlashBps)
}

// The miss ledger: one record per period, the first free periods, then 5%.
func TestV1C3MissedPeriodsAreFreeThenCharged(t *testing.T) {
	f := newV1C3Fixture(t)
	verifier := c3Addr(0xb1)
	f.addVerifier(t, verifier)
	for period := uint64(0); period < 4; period++ {
		height := 100 + period*v1PeriodBlocks
		for i := 0; i < 2; i++ {
			_, err := f.keeper.v1FaultMiss(f.at(int64(height)), verifier, f.taskID, f.v1Params, height, true)
			require.NoError(t, err)
		}
	}
	standing := f.standing(t, verifier)
	require.Len(t, standing.MissedPeriods_30D, 4)
	penalties := f.penalties(t)
	require.Len(t, penalties, 2, "periods 3 and 4 are charged, the first two are free")
	for _, penalty := range penalties {
		require.Equal(t, types.RecommendedVerifierMissSlashBps, penalty.SlashBps)
	}
}

// ---- backlog and dispatch admission --------------------------------------------

func TestV1C3TheReferenceBacklogPausesOnlyItsModelAndHonoursTheGrace(t *testing.T) {
	f := newV1C3Fixture(t)
	f.addReference(t, c3Addr(0xe1))
	params := f.v1Params
	params.Verification.MinRefBacklogPauseFloor = 2
	// C_ref is the reference's default cap (8): the line is max(2, 8).
	for i := 0; i < 8; i++ {
		require.NoError(t, f.keeper.v1BacklogReferenceEnter(f.ctx, f.modelID, c3Env, params, 100))
	}
	backlog, err := f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.True(t, backlog.PausedNewDispatch)
	require.Equal(t, uint64(100), backlog.PausedAtHeight)
	grace := 100 + types.RecommendedPausePropagationGraceBlocks
	// An order issued inside the propagation grace is still admitted until
	// grace + record_deadline_blocks; a later order is refused (R3-10).
	require.NoError(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, grace, grace+params.Dispatch.RecordDeadlineBlocks, params))
	requireRejectCode(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, grace, grace+params.Dispatch.RecordDeadlineBlocks+1, params),
		types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_ENV_BACKLOG_PAUSED)
	requireRejectCode(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, grace+1, grace+1, params),
		types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_ENV_BACKLOG_PAUSED)
	// Another model is not paused.
	other := make([]byte, 32)
	other[0] = 0x99
	f.st.configs[string(other)] = hubtypes.ModelAuditConfigState{ModelId: other, AllowedEnvClassIds: []string{c3Env},
		DeviationConfig: &hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: 1}}
	_, err = f.server.SetReferenceVerifiers(f.at(4), &types.MsgSetReferenceVerifiers{Authority: f.authority, Entries: []types.ReferenceVerifierEntry{{
		OperatorAddress: c3Addr(0xe2), Active: true, ModelIds: [][]byte{other}, EnvClassIds: []string{c3Env},
	}}})
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, other, 500, 500, params))
}

func TestV1C3DispatchAdmissionRules(t *testing.T) {
	f := newV1C3Fixture(t)
	params := f.v1Params
	// Never covered by a reference Verifier: refused.
	requireRejectCode(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 10, 10, params),
		types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_ENV_UNCOVERED)
	f.addReference(t, c3Addr(0xe1))
	require.NoError(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 10, 10, params))
	// A class the model does not allow cannot even be declared against it (S1).
	_, err := f.server.DeclareOperatorEnvClass(f.at(4), &types.MsgDeclareOperatorEnvClass{OperatorAddress: f.worker, EnvClassId: "cpu.other", ModelId: f.modelID})
	require.ErrorContains(t, err, "does not allow")
	// A class declared against another model that this model does not allow:
	// the record is refused.
	other := make([]byte, 32)
	other[0] = 0x98
	f.st.configs[string(other)] = hubtypes.ModelAuditConfigState{ModelId: other, AllowedEnvClassIds: []string{"cpu.other"},
		DeviationConfig: &hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: 1}}
	_, err = f.server.DeclareOperatorEnvClass(f.at(4), &types.MsgDeclareOperatorEnvClass{OperatorAddress: f.worker, EnvClassId: "cpu.other", ModelId: other})
	require.NoError(t, err)
	requireRejectCode(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 10, 10, params),
		types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ENV_CLASS_NOT_ALLOWED)
	f.declareEnv(t, f.worker, c3Env)
	// A node locked to the Verifier role takes no Worker order.
	row := f.c3.rows[f.worker]
	row.RoleLock = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER
	f.c3.rows[f.worker] = row
	requireRejectCode(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 10, 10, params),
		types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_WORKER_ROLE_LOCKED)
	row.RoleLock = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER
	f.c3.rows[f.worker] = row
	// A Worker that is a third-party validator is refused until the operator
	// registers the validator as its own.
	raw, err := f.keeper.addressCodec.StringToBytes(f.worker)
	require.NoError(t, err)
	f.staking.powers[string(raw)] = 1
	requireRejectCode(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 10, 10, params),
		types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_THIRD_PARTY_VALIDATOR)
	valoper, err := f.staking.codec.BytesToString(raw)
	require.NoError(t, err)
	_, err = f.server.SetOperatorExemptValidators(f.at(4), &types.MsgSetOperatorExemptValidators{
		Authority: f.authority, ValidatorAddresses: []string{valoper}, Exempt: true,
	})
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 10, 10, params))
	// Losing the last reference pauses with the grace (R3-08).
	_, err = f.server.SetReferenceVerifiers(f.at(50), &types.MsgSetReferenceVerifiers{Authority: f.authority, Entries: []types.ReferenceVerifierEntry{{
		OperatorAddress: c3Addr(0xe1), Active: false,
	}}})
	require.NoError(t, err)
	backlog, err := f.keeper.v1Backlog(f.ctx, f.modelID, c3Env)
	require.NoError(t, err)
	require.Equal(t, uint64(50), backlog.UncoveredSinceHeight)
	require.NoError(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 51, 60, params))
	requireRejectCode(t, f.keeper.v1AdmitDispatch(f.ctx, f.taskKey, f.worker, f.modelID, 53, 60, params),
		types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_ENV_UNCOVERED)
}

// ---- unbonding --------------------------------------------------------------------

func TestV1C3OpenSeatsAndPendingPenaltiesKeepTheVerifierBondIn(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.sampleAndLock(t)
	verifier := f.panel(t).PrimaryVerifiers[0]
	open, err := f.keeper.WorkerHasOpenObligations(f.ctx, verifier)
	require.NoError(t, err)
	require.True(t, open, "an open panel seat keeps the bond in")
	idle := c3Addr(0xc1)
	f.addVerifier(t, idle)
	open, err = f.keeper.WorkerHasOpenObligations(f.ctx, idle)
	require.NoError(t, err)
	require.False(t, open)
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(20), idle, f.taskID, 19, f.v1Params, 20))
	open, err = f.keeper.WorkerHasOpenObligations(f.at(20), idle)
	require.NoError(t, err)
	require.True(t, open, "a pending penalty and a suspension keep the bond in")
}

// ---- genesis --------------------------------------------------------------------

func TestV1C3GenesisRoundTripRebuildsTheDerivedStores(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.addReference(t, c3Addr(0xe1))
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.NoError(t, f.commit(t, panel.PrimaryVerifiers[0], c3Pass(), 20))
	require.NoError(t, f.keeper.v1FaultWrongVote(f.at(21), c3Addr(0xb8), f.taskID, 20, f.v1Params, 21))
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1C3Genesis(f.ctx, &exported))
	require.NotNil(t, exported.V1Consequences)
	require.NotNil(t, exported.V1Consequences.V1Panel)
	require.NoError(t, types.ValidateV1C3Genesis(*exported.V1Consequences.V1Panel))

	g := newV1C3Fixture(t)
	require.NoError(t, g.keeper.V1C3.EnvClass.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.V1C3.EnvPool.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.V1C3.TaskEnv.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.V1C3.PoolSnapshot.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.initV1C3Genesis(g.ctx, exported))
	var again types.GenesisState
	require.NoError(t, g.keeper.exportV1C3Genesis(g.ctx, &again))
	require.Equal(t, exported.V1Consequences.V1Panel, again.V1Consequences.V1Panel, "export, import, export is a fixed point")
	for _, verifier := range panel.PrimaryVerifiers {
		require.Equal(t, uint64(1), g.inflight(t, verifier), "in-flight counts are rebuilt")
	}
	due, err := g.keeper.V1C3.PanelDue.Has(g.ctx, types.NewDeadlineIndexKey(panel.NextDueHeight, f.taskKey))
	require.NoError(t, err)
	require.True(t, due, "the deadline index is rebuilt")

	broken := exported
	brokenPanel := *exported.V1Consequences.V1Panel
	brokenPanel.Votes = append(brokenPanel.Votes, types.V1PanelVoteState{TaskId: make([]byte, 32), Verifier: c3Addr(0xb1)})
	consequences := *exported.V1Consequences
	consequences.V1Panel = &brokenPanel
	broken.V1Consequences = &consequences
	require.ErrorContains(t, types.ValidateV1C3Genesis(brokenPanel), "no panel")
}

// ---- V1 off ------------------------------------------------------------------------

func TestV1C3OffWritesNothing(t *testing.T) {
	f := newV1C3Fixture(t)
	params := f.v1Params
	params.Verification.V1ProtocolEnabled = false
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	_, err := f.server.DeclareOperatorEnvClass(f.at(4), &types.MsgDeclareOperatorEnvClass{OperatorAddress: c3Addr(0xb1), EnvClassId: c3Env, ModelId: f.modelID})
	require.ErrorContains(t, err, "not enabled")
	_, err = f.server.SetReferenceVerifiers(f.at(4), &types.MsgSetReferenceVerifiers{Authority: f.authority, Entries: []types.ReferenceVerifierEntry{{
		OperatorAddress: c3Addr(0xe1), Active: true, ModelIds: [][]byte{f.modelID}, EnvClassIds: []string{c3Env},
	}}})
	require.ErrorContains(t, err, "not enabled")
}

func requireRejectCode(t *testing.T, err error, code types.DispatchRejectCodeV1) {
	t.Helper()
	require.Error(t, err)
	got, ok := dispatchRejectionCode(err)
	require.True(t, ok, "%v is not a dispatch rejection", err)
	require.Equal(t, code, got, err.Error())
}
