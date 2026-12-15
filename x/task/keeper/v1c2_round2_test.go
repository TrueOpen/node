package keeper

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Tests of the C2 code audit round 2 fixes.

func (f *v1Fixture) gateUntil(t *testing.T) (uint64, bool) {
	t.Helper()
	until, err := f.keeper.V1C2.Gate.Get(f.ctx, f.workerKey(t))
	if errIsNotFound(err) {
		return 0, false
	}
	require.NoError(t, err)
	return until, true
}

func (f *v1Fixture) judgeGates(t *testing.T, height uint64) {
	t.Helper()
	require.NoError(t, f.keeper.v1ProcessGates(f.at(int64(height)), height, 16))
}

// 裁定 2: the gate is the Worker's last V1 dispatch + probe_root_ttl_blocks +
// max_audit_lifecycle_blocks, and a later dispatch moves it on.
func TestV1C2GateFollowsTheLastV1Dispatch(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	v := f.v1Params.Verification
	until, found := f.gateUntil(t)
	require.True(t, found, "the dispatch at 5 sets the gate")
	require.Equal(t, 5+v.ProbeRootTtlBlocks+v.MaxAuditLifecycleBlocks, until)
	require.NoError(t, f.keeper.v1NoteV1Dispatch(f.at(1_000), f.workerKey(t), 1_000, f.v1Params))
	moved, _ := f.gateUntil(t)
	require.Equal(t, 1_000+v.ProbeRootTtlBlocks+v.MaxAuditLifecycleBlocks, moved)
	// The old due entry is dropped; nothing is judged at the old height.
	f.judgeGates(t, until)
	_, found = f.gateUntil(t)
	require.True(t, found)
	has, err := f.keeper.V1C2.GateDue.Has(f.ctx, collections.Join(until, f.workerKey(t)))
	require.NoError(t, err)
	require.False(t, has)
	f.judgeGates(t, moved)
	_, found = f.gateUntil(t)
	require.False(t, found)
}

// 裁定 2: a clean Worker whose review passed (gate released) and whose watch
// runs is free to unbond once its gate is judged; a probe reveal after the
// judgment is refused.
func TestV1C2CleanWorkerUnbondsAfterItsGate(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(3), f.v1Params, f.workerKey(t), f.worker, f.modelID, 3))
	rootID, path, salt := f.gradeFixtureTaskAsProbe(t, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, gray)
	require.False(t, f.openAudit(t), "the fixture audit is concluded")
	review, _ := f.grayReview(t)
	review.UnbondGateReleased = true
	require.NoError(t, f.keeper.V1C2.GrayReview.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), review))
	require.True(t, f.c2Obligations(t), "a released review still holds the bond until the gate")

	until, _ := f.gateUntil(t)
	f.judgeGates(t, until-1)
	require.True(t, f.c2Obligations(t), "not due yet")
	f.judgeGates(t, until)
	require.False(t, f.c2Obligations(t), "judged: the bond can leave")
	review, open := f.grayReview(t)
	require.True(t, open, "a review within its line is left as it is")
	require.Zero(t, review.BadProbes)
	require.Empty(t, f.hits(t))

	err := f.reveal(until+1, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, path)
	require.ErrorContains(t, err, "gate was already judged")
	require.False(t, f.meta(t).IsProbeRevealed)

	// A new V1 dispatch holds the bond again.
	require.NoError(t, f.keeper.v1NoteV1Dispatch(f.at(int64(until+10)), f.workerKey(t), until+10, f.v1Params))
	require.True(t, f.c2Obligations(t))
}

// 裁定 2: a reveal that arrives late, after the review's gate was released,
// still convicts before the bond can be withdrawn: the gate holds the bond
// and judges the review at its height.
func TestV1C2LateRevealIsConvictedBeforeWithdrawal(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(3), f.v1Params, f.workerKey(t), f.worker, f.modelID, 3))
	rootID, path, salt := f.gradeFixtureTaskAsProbe(t, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, gray)
	rates, err := f.keeper.v1ModelGrayRates(f.ctx, f.v1Params, f.modelID)
	require.NoError(t, err)
	review, _ := f.grayReview(t)
	review.BadProbes, review.UnbondGateReleased = rates.ProbeTriggerCount, true
	require.NoError(t, f.keeper.V1C2.GrayReview.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), review))
	// A hit already in the window: the next one confirms a cheat.
	require.NoError(t, f.keeper.v1RecordSporadicHit(f.at(30), f.v1Params, f.worker, review.IncidentId+100, bytes32(0x77), 1, f.modelID, 30))
	require.Len(t, f.hits(t), 1)

	until, _ := f.gateUntil(t)
	require.True(t, f.c2Obligations(t), "the bond waits for the gate")
	// The reveal comes in at the last block before the gate.
	require.NoError(t, f.reveal(until-1, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, path))
	review, _ = f.grayReview(t)
	require.Equal(t, rates.ProbeTriggerCount+1, review.BadProbes, "over the line, but no declaration ever comes")
	require.True(t, f.c2Obligations(t))

	f.judgeGates(t, until)
	_, open := f.grayReview(t)
	require.False(t, open, "the gate completed the review")
	_, watching := f.grayWatch(t)
	require.True(t, watching)
	hits := f.hits(t)
	require.Len(t, hits, 2, "the review's hit is booked at the gate")
	require.Len(t, f.pendingEffects(t), 1, "the second hit confirms the cheat while the bond is still in")
	require.True(t, f.c2Obligations(t), "the pending effect now holds the bond")
}

// 裁定 2: a watch batch over its line is judged at the gate as well.
func TestV1C2GateJudgesAWatchBatchOverItsLine(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.closeFixtureAudit(t)
	require.NoError(t, f.keeper.v1OpenGrayWatch(f.at(10), f.v1Params, f.workerKey(t), f.worker, f.modelID, 10))
	rates, err := f.keeper.v1ModelGrayRates(f.ctx, f.v1Params, f.modelID)
	require.NoError(t, err)
	watch, _ := f.grayWatch(t)
	watch.WatchBadCount = rates.WatchTriggerCount + 1
	require.NoError(t, f.keeper.V1C2.GrayWatch.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), watch))
	require.True(t, f.c2Obligations(t))
	until, _ := f.gateUntil(t)
	f.judgeGates(t, until)
	hits := f.hits(t)
	require.Len(t, hits, 1)
	require.Equal(t, watch.BatchIncidentId, hits[0].IncidentId)
	next, watching := f.grayWatch(t)
	require.True(t, watching, "the watch restarts")
	require.NotEqual(t, watch.BatchIncidentId, next.BatchIncidentId)
	require.Zero(t, next.WatchBadCount)
	require.False(t, f.c2Obligations(t))
}

// 新 1: a paid batch whose effect is held for over 30 days is kept for the
// claw-back the later APPLY performs.
func TestV1C2HeldEffectKeepsItsPaidBatchForTheClawBack(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	review := v1TestAddress(0xab)
	params := f.v1Params
	params.Verification.CheatReviewAuthority = review
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	key := collections.Join(f.workerKey(t), c2SynthPeriod)
	paid := shared.NewAmount(1_000)
	require.NoError(t, f.keeper.WriteWorkerBatch(f.ctx, key, types.WorkerBatchState{
		OperatorAddress: f.worker, Period: c2SynthPeriod, Status: batchSettled, WorkerDue: paid, ForfeitedAmount: shared.NewAmount(0),
		PaidAmount: &paid, PublicationEndHeight: 50,
	}))
	require.NoError(t, f.keeper.v1ScheduleBatchPrune(f.at(50), key, 50))
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(100), params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(0x61)), 100))
	effect := f.pendingEffects(t)[0]
	require.False(t, effect.BatchHoldApplied, "a paid batch carries no hold count")
	_, err := f.server.ResolvePendingCheatEffect(f.at(110), &types.MsgResolvePendingCheatEffect{
		EffectIds: []uint64{effect.EffectId}, Action: types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_HOLD, Authority: review,
	})
	require.NoError(t, err)
	// Far past the prune height (30 days and more): the batch stays.
	late := 50 + params.Verification.CheatRollingWindowBlocks + params.Verification.BatchPublicationWindowBlocks + 100_000
	require.NoError(t, f.keeper.v1PruneBatches(f.at(int64(late)), late, 64, params))
	_, err = f.keeper.WorkerBatch.Get(f.ctx, key)
	require.NoError(t, err, "a held effect of the period keeps its batch")
	_, err = f.server.ResolvePendingCheatEffect(f.at(int64(late+1)), &types.MsgResolvePendingCheatEffect{
		EffectIds: []uint64{effect.EffectId}, Action: types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY, Authority: f.authorityString(t),
	})
	require.NoError(t, err)
	batch := f.batchOf(t, c2SynthPeriod)
	require.NotNil(t, batch.ClawbackAmount)
	require.Equal(t, shared.NewAmount(1_000), *batch.ClawbackAmount, "the claw-back still reaches the batch")
	f.requireC2Conserved(t)
	// With the effect gone the batch is removed at its next turn.
	later := late + params.Verification.BatchSettlementPeriodBlocks
	require.NoError(t, f.keeper.v1PruneBatches(f.at(int64(later)), later, 64, params))
	_, err = f.keeper.WorkerBatch.Get(f.ctx, key)
	require.True(t, errIsNotFound(err))
}

// 新 2: a life cap that fails 16 times force-closes the audit; the escalation
// order it carried is settled as UNVERIFIED_TIMEOUT (resolved in DRAIN) and
// the panel releases the task.
func TestV1C2SixteenFailedLifeCapsForceCloseAndSettleTheEscalation(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.Verification.AnchorLateWindowBlocks = c2LateWindow
	params.Verification.BatchPublicationWindowBlocks = c2PublishWindow
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	fail := false
	panel := &v1TestPanel{windows: V1MaterialWindows{Upload: c2UploadWindow, Reupload: c2ReuploadWindow, Verify: c2VerifyWindow, Reference: 20}}
	f.keeper = f.keeper.WithV1AuditHooks(v1C2FailingHooks{v1C2CompleteHooks{NewV1ConsequenceHooks(f.keeper, panel)}, &fail, f.hooks})
	require.NoError(t, f.keeper.MarkV1AuditWired())
	f.server = msgServer{k: f.keeper}
	f.bond(f.worker, c2Bond)
	f.dispatch(t, 5)

	escalation := f.openEscalation(t, 1, 100)
	f.sample(t)
	meta := f.meta(t)
	meta.TriggerKind, meta.EscalationId = escalTier, escalation.EscalationId
	require.NoError(t, f.keeper.V1.AuditMeta.Set(f.ctx, f.taskKey, meta))
	// DRAIN with this order as the only one left.
	current, _ := f.escalation(t)
	current.Phase, current.PhaseDeadlineHeight, current.TargetOrders, current.DrawnOrders = types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN, 0, 1, 1
	require.NoError(t, f.keeper.V1C2.Escalation.Set(f.ctx, f.workerKey(t), current))

	fail = true
	run := func(height uint64) error {
		return f.keeper.v1RunTaskDue(f.at(int64(height)), v1DeadlineLifeCap, f.keeper.V1C2.LifecycleCapDue, height, 16,
			func(cc context.Context, key types.DeadlineIndexKey, _ uint64) error {
				return f.keeper.v1LifecycleCapDue(cc, key)
			},
			f.keeper.v1RescheduleLifeCap)
	}
	capDue := func() (uint64, bool) {
		iter, err := f.keeper.V1C2.LifecycleCapDue.Iterate(f.ctx, nil)
		require.NoError(t, err)
		defer iter.Close()
		for ; iter.Valid(); iter.Next() {
			key, err := iter.Key()
			require.NoError(t, err)
			if string(key.K2()) == string(f.taskKey) {
				return key.K1(), true
			}
		}
		return 0, false
	}
	failures := 0
	for {
		due, found := capDue()
		if !found {
			break
		}
		require.NoError(t, run(due))
		failures++
		require.LessOrEqual(t, failures, int(types.V1QueueFailureQuarantineThreshold))
	}
	require.Equal(t, int(types.V1QueueFailureQuarantineThreshold), failures, "closed on the 16th failure")
	require.NotZero(t, f.meta(t).ForceClosedHeight)
	require.False(t, f.openAudit(t))
	_, active := f.escalation(t)
	require.False(t, active, "the DRAIN order resolved and the escalation ended")
	require.Equal(t, 1, panel.closed, "the panel released the task")
	_, err = f.keeper.V1C2.DeadlineRetry.Get(f.ctx, collections.Join(v1DeadlineLifeCap, []byte(f.taskKey)))
	require.True(t, errIsNotFound(err))
	require.Equal(t, c2Bond, f.st.c2.bonds[f.worker], "no fault")
}

// 第 3 条: a back-dated outage rolls back every late window of its range,
// more than 256 of them.
func TestV1C2BackDatedOutageRollsBackMoreThan256Windows(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	due := f.lock(t).DueHeight
	f.blocks(t, 14, due)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, f.lock(t).Phase)
	// 300 other late windows of the range, ahead of the fixture's.
	for i := 0; i < 300; i++ {
		other := bytes32(0x01)
		other[0], other[1], other[2] = 0x00, byte(i>>8), byte(i)
		require.NoError(t, f.keeper.V1C2.RecentLate.Set(f.ctx, types.NewDeadlineIndexKey(due-1-uint64(i%2), types.NewTaskKey(other))))
	}
	at := due + 7
	response, err := f.setOutage(at, types.MsgSetInfraOutage{
		Active: true, RetroactiveFromHeight: due - 3, MaxDurationBlocks: 100, SubmitterAddress: f.builders[0], Reason: "store down",
	})
	require.NoError(t, err)
	require.NotZero(t, response.RetroactiveBlocksAdded)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, f.lock(t).Phase, "the 301st window is rolled back too")
	iter, err := f.keeper.V1C2.RecentLate.Iterate(f.ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	require.False(t, iter.Valid(), "every window of the range was visited")
}

// 第 7 条: a brake release resolves at most limit effects per call; the rest
// wait for the next call.
func TestV1C2BrakeReleaseIsTruncatedAtItsLimit(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	params := f.v1Params
	n := int(params.Verification.AnchorBrakeMinCases) + 2
	for i := 0; i < n; i++ {
		require.NoError(t, f.keeper.v1ConfirmCheat(f.at(int64(100+i)), params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(byte(0x70+i))), uint64(100+i)))
	}
	effects := f.pendingEffects(t)
	require.Len(t, effects, n)
	period := effects[0].BrakePeriod
	height := effects[n-1].ExecuteAtHeight + 1
	total := uint32(0)
	for call := 0; call < n; call++ {
		resolved, err := f.keeper.v1ResolveBrakeEffects(f.at(int64(height)), f.modelID, period, false, height, 2)
		require.NoError(t, err)
		require.LessOrEqual(t, resolved, uint32(2))
		if resolved == 0 {
			break
		}
		total += resolved
		require.Len(t, f.pendingEffects(t), n-int(total))
	}
	require.Equal(t, uint32(n), total)
	require.Empty(t, f.pendingEffects(t))
}
