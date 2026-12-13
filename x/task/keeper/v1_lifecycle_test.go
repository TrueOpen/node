package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// A V1 task that waits for its draw or its conclusion takes none of the
// pre-V1 verification messages and cannot be settled around the audit.
func TestV1TaskCannotBeSettledOrChallengedAroundTheAudit(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	drawn := f.sampleFor(t, v1TriggerFirstOrder)
	height := int64(drawn + 5)

	_, err := f.server.SettleTask(f.at(height), &types.MsgSettleTask{TaskId: f.taskID, SubmitterAddress: f.builders[0]})
	require.ErrorIs(t, err, types.ErrInvalidTaskStatus, "a sampled task is not in settlement before its conclusion")
	_, err = f.keeper.settleTaskFromDeadline(f.at(height), f.taskKey, 0, uint64(height))
	require.Error(t, err)
	_, err = f.server.OpenChallengeRound(f.at(height), &types.MsgOpenChallengeRound{
		TaskId: f.taskID, OpenerAddress: mustCore(t, f.anchorOnlyFixture).UserAddress, MaxTotalDebit: shared.NewAmount(1_000_000),
	})
	require.Error(t, err)
	// No pre-V1 sweep has anything to act on.
	for h := height; h < height+500; h += 50 {
		result, err := f.keeper.RunEndBlockDeadlineSweeps(f.at(h), uint64(h), 64)
		require.NoError(t, err)
		require.Zero(t, result.Total, "height %d", h)
	}
	require.Equal(t, types.TaskPhase_TASK_PHASE_RECEIPT_COMMITTED, mustCore(t, f.anchorOnlyFixture).TaskPhase)
	require.Equal(t, v1Reserved, func() uint64 { _, frozen := f.sessionBalance(t); return frozen }(), "the reservation stays frozen until the conclusion")

	// After the conclusion the task is final; a settlement message is a replay.
	require.NoError(t, f.conclude(t, uint64(height+600), V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS}))
	response, err := f.server.SettleTask(f.at(height+601), &types.MsgSettleTask{TaskId: f.taskID, SubmitterAddress: f.builders[0]})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, response.Status)
	f.requireConserved(t)
	// The closed round reproduces from its stored rows, as a query preview does.
	settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.NoError(t, err)
	plan, err := f.keeper.reconstructSettlementPlan(f.ctx, settlement)
	require.NoError(t, err)
	require.Equal(t, settlement.UnpaidSeatTotal, plan.UnpaidSeatTotal)
	require.NoError(t, types.ValidateTaskSettlementFeeRule(settlement))
	items, err := types.SettlementItems(plan, f.worker, mustCore(t, f.anchorOnlyFixture).UserAddress, settlement.WorkerNetHeldForBatch)
	require.NoError(t, err)
	total := uint64(0)
	for _, item := range items {
		amount, err := shared.ParseAmount(item.Amount)
		require.NoError(t, err)
		total += amount
	}
	require.Equal(t, v1Reserved, total, "the settlement items account for the whole reservation")
}

// The same receipt sent twice is accepted once; a different receipt for the
// task is a conflict on either channel.
func TestV1ReceiptReplayAndConflict(t *testing.T) {
	f := newV1Fixture(t, false)
	f.verifiedReceipt(t, 10)
	again := f.fastReceipt(t, 11, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, false, anchorOnlyGenerated)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, again.Status)
	require.Equal(t, uint64(10), f.meta(t).AnchorHeight)
	receipts, _, err := f.keeper.v1FenwickPrefix(f.ctx, f.workerKey(t), 0, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), receipts, "counted once")

	slow, err := f.server.SubmitInferReceipt(f.at(11), f.receiptMsg(t))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, slow.Status)

	conflicting := f.receiptMsg(t)
	conflicting.Receipt.OutputHash = bytes32(0x7a)
	_, err = f.server.SubmitInferReceipt(f.at(11), conflicting)
	require.ErrorContains(t, err, "conflicting infer receipt")
	response, err := f.server.BatchSubmitInferReceipts(f.at(11), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries:          []types.BatchReceiptEntryV1{{Receipt: conflicting.Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
}

// The audit record leaves with the task's details at cleanup.
func TestV1AuditRecordIsRemovedWithTheTask(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
	core := mustCore(t, f.anchorOnlyFixture)
	require.Equal(t, shared.TaskFinalityStatusV1_TASK_FINALITY_STATUS_V1_FINAL, core.FinalityStatus)
	scheduled, err := f.keeper.EvidenceCleanupIndex.Has(f.ctx,
		types.NewDeadlineIndexKey(core.GetTaskFinalityHeight()+core.EvidenceRetentionBlocksSnapshot, f.taskKey))
	require.NoError(t, err)
	require.True(t, scheduled, "a settled V1 task is scheduled for cleanup like any other")
	_, err = f.keeper.V1.AuditMeta.Get(f.ctx, f.taskKey)
	require.NoError(t, err, "the record is kept while the task's details are")
	// The step that removes the task's details when it is compacted.
	require.NoError(t, f.keeper.removeCompactedTaskDetails(f.ctx, f.taskKey, nil))
	_, err = f.keeper.V1.AuditMeta.Get(f.ctx, f.taskKey)
	require.True(t, errIsNotFound(err), "the audit record is removed with the task")
}

// A dispatch whose candidate pool was frozen under admission without a bond
// is refused under V1, and a Worker that used up the sequence space of a
// period takes no further dispatch in it.
func TestV1DispatchSequenceCapacity(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	key := v1ActorPeriodKey(f.workerKey(t), 0)
	require.NoError(t, f.keeper.V1.WorkerSeq.Set(f.ctx, key, uint64(types.V1FenwickCapacity)-2))
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(5), f.taskKey, f.worker, 5, f.v1Params))
	require.NoError(t, f.keeper.v1OnDispatchRecorded(f.at(5), f.taskKey, f.worker, f.modelID, 5, f.v1Params))
	require.Equal(t, uint64(types.V1FenwickCapacity)-1, f.meta(t).DispatchSeq)
	require.NoError(t, f.keeper.V1.AuditMeta.Remove(f.ctx, f.taskKey))
	err := f.keeper.v1OnDispatchRecorded(f.at(6), f.taskKey, f.worker, f.modelID, 6, f.v1Params)
	require.ErrorContains(t, err, "dispatch capacity")
}
