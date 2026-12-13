package keeper

import (
	"context"
	"errors"
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Tests of the C2 code audit round 1 fixes.

func (f *v1Fixture) openAudit(t *testing.T) bool {
	t.Helper()
	has, err := f.keeper.V1C2.OpenAudit.Has(f.ctx, collections.Join(f.workerKey(t), types.Hash32Key(f.taskKey)))
	require.NoError(t, err)
	return has
}

// 问题 1 (round 2, 裁定 1): the V1 switch can be turned off while audits are
// open; the open tasks keep to their frozen parameters and run to their end.
func TestV1C2SwitchOffLeavesOpenTasksOnTheirFrozenParameters(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.True(t, f.openAudit(t), "the audit is open from its dispatch record")
	require.True(t, f.c2Obligations(t), "an open audit keeps the bond in")
	f.sample(t)
	// The task is frozen on a V1 body (version 999 stands for the version in
	// force at its acceptance).
	require.NoError(t, f.keeper.ParamsHistory.Set(f.ctx, 999, types.TaskParamsHistoryState{ParamsVersion: 999, Params: f.v1Params}))
	require.NoError(t, f.keeper.TaskParamsVersion.Set(f.ctx, f.taskKey, 999))

	off := f.v1Params
	off.Verification.V1ProtocolEnabled = false
	require.NoError(t, f.updateParams(off), "governance turns V1 off with an audit open")

	// The sampled task's receipt is still accepted: its frozen parameters
	// decide, not the ones in force.
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, f.lock(t).Phase)
	// Without the pin the current (off) body would apply and refuse it.
	require.NoError(t, f.keeper.TaskParamsVersion.Remove(f.ctx, f.taskKey))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, f.attest(t, 16, 0xa1, false))
	require.NoError(t, f.keeper.TaskParamsVersion.Set(f.ctx, f.taskKey, 999))

	// The V1 block steps still run: the C2 items of the Worker use the V1
	// fields the off body kept.
	running, err := f.keeper.v1C2Params(f.ctx)
	require.NoError(t, err)
	require.Equal(t, f.v1Params.Verification.GrayReviewMaxBlocks, running.Verification.GrayReviewMaxBlocks)
	cleared := off
	cleared.Verification.DefaultGrayProbeTriggerCount, cleared.Verification.GrayReviewMaxBlocks = 0, 0
	require.NoError(t, f.keeper.Params.Set(f.ctx, cleared))
	running, err = f.keeper.v1C2Params(f.ctx)
	require.NoError(t, err)
	require.False(t, running.Verification.V1ProtocolEnabled)
	require.Equal(t, uint64(types.RecommendedGrayReviewMaxBlocks), running.Verification.GrayReviewMaxBlocks,
		"an off body that cleared the V1 fields runs the open items on the recommended ones")
	require.NoError(t, f.keeper.Params.Set(f.ctx, off))

	require.NoError(t, f.conclude(t, 40, V1AuditOutcome{Conclusion: pass}))
	require.False(t, f.openAudit(t), "the conclusion closes the audit")
	has, err := f.keeper.V1C2.MaterialLock.Has(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.False(t, has, "the material record goes with the conclusion")
	// The probe gate of the Worker is judged after V1 is off as well.
	until, err := f.keeper.V1C2.Gate.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	f.block(t, until)
	has, err = f.keeper.V1C2.Gate.Has(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.False(t, has)
	require.False(t, f.c2Obligations(t))
}

// 疑点 1: a gray watch whose batches are not declared keeps the bond in.
func TestV1C2GrayWatchKeepsTheBondIn(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.NoError(t, f.keeper.V1C2.OpenAudit.Remove(f.ctx, collections.Join(f.workerKey(t), types.Hash32Key(f.taskKey))))
	require.False(t, f.c2Obligations(t))
	require.NoError(t, f.keeper.v1OpenGrayWatch(f.at(10), f.v1Params, f.workerKey(t), f.worker, f.modelID, 10))
	require.True(t, f.c2Obligations(t))
}

// 问题 4: a consumed incident is never counted again.
func TestV1C2ConsumedIncidentIsNotCountedAgain(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	params := f.v1Params
	params.Verification.AnchorBrakeMinCases = 100
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	record := func(incident, height uint64) {
		require.NoError(t, f.keeper.v1RecordSporadicHit(f.at(int64(height)), params, f.worker, incident, bytes32(byte(incident)), 1, f.modelID, height))
	}
	record(1, 100)
	record(2, 200)
	require.Len(t, f.pendingEffects(t), 1, "two incidents confirm the first cheat")
	hits := f.hits(t)
	require.Len(t, hits, 2)
	for _, hit := range hits {
		require.True(t, hit.Consumed)
	}
	// Incident 1 again (its gray review turns out over the line): nothing.
	record(1, 300)
	require.Len(t, f.hits(t), 2)
	// One new incident alone is no cheat.
	record(3, 400)
	require.Len(t, f.pendingEffects(t), 1)
}

// 问题 5: the life cap must cover the whole worst path.
func TestV1C2LifeCapMustCoverTheWorstPath(t *testing.T) {
	params := DefaultTaskParamsForC2Test(t)
	params.Verification.MaxAuditLifecycleBlocks = 187_200
	require.Error(t, params.Validate())
	params.Verification.MaxAuditLifecycleBlocks = 192_824
	require.Error(t, params.Validate())
	params.Verification.MaxAuditLifecycleBlocks = 192_825
	require.NoError(t, params.Validate())
}

func DefaultTaskParamsForC2Test(t *testing.T) types.TaskParamsV1 {
	t.Helper()
	params := types.DefaultTaskParams().WithV1Recommended(2)
	require.NoError(t, params.Validate())
	return params
}

// 问题 6 ②: a failing material window is retried with the backoff, the
// record's due height with it; ③ a failing pending effect is marked, an event
// is emitted, and an import does not run it.
func TestV1C2FailingDeadlinesBackOffAndFailingEffectsAreMarked(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	due := f.lock(t).DueHeight
	// The window's extension lookup fails: the audit record is unreadable.
	meta := f.meta(t)
	require.NoError(t, f.keeper.V1.AuditMeta.Remove(f.ctx, f.taskKey))
	events := f.block(t, due)
	require.True(t, hasEvent(events, "task.v1.EventV1DeadlineItemDeferred"))
	lock := f.lock(t)
	require.Equal(t, due+types.V1QuarantineBackoffBaseBlocks, lock.DueHeight, "the record follows its retry")
	has, err := f.keeper.V1C2.MaterialDue.Has(f.ctx, types.NewDeadlineIndexKey(lock.DueHeight, f.taskKey))
	require.NoError(t, err)
	require.True(t, has)
	failures, err := f.keeper.V1C2.DeadlineRetry.Get(f.ctx, collections.Join(v1DeadlineMaterial, []byte(f.taskKey)))
	require.NoError(t, err)
	require.Equal(t, uint32(1), failures)
	// Repaired: the retry goes through and the count is cleared.
	require.NoError(t, f.keeper.V1.AuditMeta.Set(f.ctx, f.taskKey, meta))
	f.block(t, lock.DueHeight)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, f.lock(t).Phase)
	_, err = f.keeper.V1C2.DeadlineRetry.Get(f.ctx, collections.Join(v1DeadlineMaterial, []byte(f.taskKey)))
	require.True(t, errIsNotFound(err))

	// A pending effect whose execution fails (the Worker has no bond row
	// the Hub can slash: here the security fund cannot take the move).
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(400), f.v1Params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(0x61)), 400))
	effect := f.pendingEffects(t)[0]
	f.bank.balances[v1ModuleAddr(hubtypes.ServiceBondModuleName)] = 0
	events = f.block(t, effect.ExecuteAtHeight)
	require.True(t, hasEvent(events, "task.v1.EventPendingCheatExecutionFailed"))
	effect = f.pendingEffects(t)[0]
	require.True(t, effect.ExecutionFailed)
	has, err = f.keeper.V1C2.PendingEffectDue.Has(f.ctx, collections.Join(effect.ExecuteAtHeight, effect.EffectId))
	require.NoError(t, err)
	require.False(t, has)
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	g, _ := newV1C2Fixture(t)
	require.NoError(t, g.keeper.initV1C2Genesis(g.ctx, exported))
	has, err = g.keeper.V1C2.PendingEffectDue.Has(g.ctx, collections.Join(effect.ExecuteAtHeight, effect.EffectId))
	require.NoError(t, err)
	require.False(t, has, "a failed effect is not re-armed by an import")
	require.Len(t, exported.V1Consequences.DeadlineRetries, 0)
}

// 问题 9: a re-upload entry locked before the re-upload request is refused.
func TestV1C2ReuploadMustBeLockedAfterItsRequest(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	require.NoError(t, f.dispute(20, types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD, bytes32(0xa1), 3, bytes32(0x4b)))
	response, err := f.server.BatchAttestMaterialReceipts(f.at(22), &types.MsgBatchAttestMaterialReceipts{
		SubmitterAddress: f.builders[0], Items: []types.MaterialReceiptAttestationV1{{
			TaskId: f.taskID, MaterialBundleHash: bytes32(0xa2), MaterialSizeBytes: 1, LockedAtHeight: 19, IsReupload: true, AuditKeyFingerprint: bytes32(0x4b),
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 22, 0xa2, true))
}

// 问题 2: an ended V1 batch is removed with its subsidy and dispute rows once
// no conviction can reach it; the Hub penalty summaries are removed after
// their window.
func TestV1C2EndedBatchesAndPenaltySummariesArePruned(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	require.NoError(t, f.dispute(16, types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND, nil, 0, nil))
	require.NoError(t, f.conclude(t, 40, V1AuditOutcome{Conclusion: pass, Fees: f.seatFees()}))
	period := f.meta(t).DispatchPeriod
	key := collections.Join(f.workerKey(t), period)
	_, err := f.keeper.V1C2.DisputeCounts.Get(f.ctx, key)
	require.NoError(t, err)
	_, err = f.keeper.processWorkerBatchCloses(f.at(1000), 1000, 16)
	require.NoError(t, err)
	end := f.batchOf(t, period).PublicationEndHeight
	require.NoError(t, f.keeper.v1ProcessBatchPublications(f.at(int64(end)), end, 16))
	_, err = f.keeper.processWorkerBatchQueue(f.at(int64(end)), end, 16)
	require.NoError(t, err)
	require.Equal(t, batchSettled, f.batchOf(t, period).Status)
	pruneAt := end + f.v1Params.Verification.CheatRollingWindowBlocks + c2PublishWindow
	// Member rows still there: the batch waits.
	require.NoError(t, f.keeper.v1PruneBatches(f.at(int64(pruneAt)), pruneAt, 64, f.v1Params))
	_, err = f.keeper.WorkerBatch.Get(f.ctx, key)
	require.NoError(t, err)
	// The member row goes with the task's evidence; then the batch goes.
	_, err = f.keeper.cleanupWorkerBatchTask(f.ctx, f.taskKey)
	require.NoError(t, err)
	later := pruneAt + f.v1Params.Verification.BatchSettlementPeriodBlocks
	require.NoError(t, f.keeper.v1PruneBatches(f.at(int64(later)), later, 64, f.v1Params))
	_, err = f.keeper.WorkerBatch.Get(f.ctx, key)
	require.True(t, errIsNotFound(err))
	_, err = f.keeper.V1C2.DisputeCounts.Get(f.ctx, key)
	require.True(t, errIsNotFound(err))
	_, err = f.keeper.V1C2.AuditSubsidy.Get(f.ctx, key)
	require.True(t, errIsNotFound(err))

	// A penalty summary is removed after its window.
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(50), f.v1Params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(0x62)), 50))
	effect := f.pendingEffects(t)[0]
	f.block(t, effect.ExecuteAtHeight)
	require.NotEmpty(t, f.st.c2.penalties)
	removeAt := effect.ExecuteAtHeight + f.v1Params.Verification.CheatRollingWindowBlocks
	require.NoError(t, f.keeper.v1PrunePenaltySummaries(f.at(int64(removeAt)), removeAt, 64))
	require.Equal(t, 1, f.st.c2.deletedSummaries)
}

// v1C2FailingHooks plays C3 bound over C2, with a conclusion hook that fails
// while fail is set.
type v1C2FailingHooks struct {
	v1C2CompleteHooks
	fail   *bool
	record *v1TestHooks
}

// OnTaskSampled also records the call for the C1 fixture helpers.
func (h v1C2FailingHooks) OnTaskSampled(ctx context.Context, meta types.TaskAuditMetaState) (uint64, error) {
	h.record.sampled = append(h.record.sampled, meta)
	return h.v1C2CompleteHooks.OnTaskSampled(ctx, meta)
}

func (h v1C2FailingHooks) OnAuditConcluded(ctx context.Context, meta types.TaskAuditMetaState) error {
	if *h.fail {
		return errors.New("panel state unreadable")
	}
	return h.v1C2CompleteHooks.OnAuditConcluded(ctx, meta)
}

// 问题 10: through the real C1 quarantine close (9ff2cae), a billing hold
// task concluded UNVERIFIED_TIMEOUT reaches C2 once, with no fault, and C2's
// open audit and material record go.
func TestV1C2RealQuarantineCloseIsANoFaultConclusion(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	fail := true
	panel := &v1TestPanel{windows: V1MaterialWindows{Upload: c2UploadWindow, Reupload: c2ReuploadWindow, Verify: c2VerifyWindow, Reference: 20}}
	f.keeper = f.keeper.WithV1AuditHooks(v1C2FailingHooks{v1C2CompleteHooks{NewV1ConsequenceHooks(f.keeper, panel)}, &fail, f.hooks})
	require.NoError(t, f.keeper.MarkV1AuditWired())
	f.server = msgServer{k: f.keeper}
	f.bond(f.worker, c2Bond)
	held := f.heldTask(t)
	require.True(t, f.openAudit(t), "a held audit is still open")
	expire := held + types.RecommendedBillingAttestMaxHoldBlocks
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	f.quietBlocks(t, expire, expire+threshold-1)
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD))
	end := f.runQuarantineCycles(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD)
	fail = false
	events := f.block(t, end)
	refunded, found := v1EventAttr(events, "task.v1.EventV1QuarantinedTaskClosed", "refunded")
	require.True(t, found)
	require.Equal(t, "true", refunded)
	require.False(t, f.openAudit(t))
	has, err := f.keeper.V1C2.MaterialLock.Has(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.False(t, has)
	require.Empty(t, f.pendingEffects(t))
	require.Empty(t, f.hits(t))
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
	require.Equal(t, 1, panel.closed, "C2 heard of the conclusion once and released the panel")
	require.Equal(t, c2Bond, f.st.c2.bonds[f.worker])
	f.requireC2Conserved(t)
}

var _ = status.Code
var _ = codes.OK
