package keeper

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

func requireCleanupRow(t *testing.T, ctx context.Context, k Keeper, task types.TaskKey, height uint64, want bool, msg string) {
	t.Helper()
	has, err := k.EvidenceCleanupIndex.Has(ctx, types.NewDeadlineIndexKey(height, task))
	require.NoError(t, err)
	require.Equal(t, want, has, msg)
}

// TestEpochTaskSummaryRunsWhenAnEarlierRowWasVisited replays the state that
// froze the shared EndBlock schedule on a test network. The chain runs with
// cleanup.max_epoch_task_summary_bytes at its limit (1 MiB, the whole shared
// per-block byte budget; the value is runtime-immutable). A due EpochTaskSummary
// step reserves that much, so once any row sorted ahead of it had been visited
// in the block the step did not fit, the queue reported zero visits and the
// schedule stopped. The row ahead of it came back every block, so the summary
// and every queue sorted after it (evidence cleanup, dispatch pruning, terminal
// summary pruning) never ran again.
func TestEpochTaskSummaryRunsWhenAnEarlierRowWasVisited(t *testing.T) {
	arm := newCleanupDiffArm(t, false, func(p *types.TaskParamsV1) {
		p.Cleanup.MaxEpochTaskSummaryBytes = types.MaxEpochTaskSummaryBytesLimit
	})
	k, ctx := arm.f.keeper, arm.f.ctx

	epoch := uint64(1)
	_, _, due, err := k.epochTaskSummaryBounds(ctx, epoch)
	require.NoError(t, err)
	require.NoError(t, k.EpochTaskSummaryScheduleIndex.Set(ctx, types.NewEpochTaskSummaryScheduleKey(due, epoch)))

	// Sorted ahead of the summary and visited every block: a cleanup row of a
	// task whose Worker batch is still open.
	waiting := cleanupDiffTaskID(41, 1)
	arm.addBlocked(t, ctx, waiting, due-1)
	// Sorted after the summary: a compacted task whose row retires on its visit.
	compacted := cleanupDiffTaskID(41, 2)
	arm.compact(t, ctx, compacted, due+1)
	require.NoError(t, addDeadlineIndex(ctx, k.EvidenceCleanupIndex, compacted, due+1))

	height := due + 10
	result, _, err := k.runEndBlockDeadlineSweepsWithBudget(arm.f.at(int64(height)), height, 1024, maxDeadlineSweepBytesPerBlockV1, 10_000)
	require.NoError(t, err)

	receipt, err := k.EpochTaskSummaryReceipt.Get(ctx, epoch)
	require.NoError(t, err, "the due epoch summary is dispatched")
	require.Equal(t, height, receipt.DispatchedHeight)
	scheduled, err := k.EpochTaskSummaryScheduleIndex.Has(ctx, types.NewEpochTaskSummaryScheduleKey(due, epoch))
	require.NoError(t, err)
	require.False(t, scheduled)
	require.Equal(t, uint64(1), result.EpochTaskSummary)

	requireCleanupRow(t, ctx, k, waiting, height+cleanupBlockedRetryBlocksV1, true, "the waiting row is re-filed one retry distance ahead")
	requireCleanupRow(t, ctx, k, compacted, due+1, false, "the row sorted after the summary is still visited")
	require.Equal(t, uint64(2), result.EvidenceCleanup)
	require.GreaterOrEqual(t, result.Total, result.EpochTaskSummary+result.EvidenceCleanup,
		"the summary step counts against the shared item budget")
}

// TestEndBlockScheduleSkipsAQueueThatCannotTakeItsHead: a queue whose due head
// does not fit the remaining byte budget reports zero visits. That queue sits
// out the rest of the block; the queues sorted after it still run.
func TestEndBlockScheduleSkipsAQueueThatCannotTakeItsHead(t *testing.T) {
	arm := newCleanupDiffArm(t, false, nil)
	k, ctx := arm.f.keeper, arm.f.ctx

	const start = uint64(500_000)
	// A dispatch-record prune row: its conservative estimate (8 KiB plus the
	// record) cannot fit the 4 KiB left in this block.
	pruned := cleanupDiffTaskID(42, 1)
	require.NoError(t, k.DispatchRecord.Set(ctx, pruned, internaltypes.DispatchRecordStoreState{TaskId: pruned}))
	require.NoError(t, k.DispatchRecordPrune.Set(ctx, types.NewDeadlineIndexKey(start, pruned)))
	// Sorted after it in the same phase: a compacted task's cleanup row, 256 bytes.
	compacted := cleanupDiffTaskID(42, 2)
	arm.compact(t, ctx, compacted, start+1)
	require.NoError(t, addDeadlineIndex(ctx, k.EvidenceCleanupIndex, compacted, start+1))

	height := start + 5
	result, _, err := k.runEndBlockDeadlineSweepsWithBudget(arm.f.at(int64(height)), height, 1024, 4<<10, 10_000)
	require.NoError(t, err)

	requireCleanupRow(t, ctx, k, compacted, start+1, false, "a queue sorted after one that cannot take its head still runs")
	require.Equal(t, uint64(1), result.EvidenceCleanup)
	require.Equal(t, uint64(0), result.DispatchPrune)
	still, err := k.DispatchRecordPrune.Has(ctx, types.NewDeadlineIndexKey(start, pruned))
	require.NoError(t, err)
	require.True(t, still, "the row that did not fit waits for a later block")
}

// TestFailingEpochTaskSummaryStepIsDeferred: the EpochTaskSummary queue runs
// ahead of every other task EndBlock queue, so an error from one of its steps
// used to fail EndBlock and halt the chain. A failing step now has its writes
// discarded and its schedule row moved deadlineSweepFailureRetryBlocksV1
// blocks ahead; the queues after it still run. Once the cause is gone the
// deferred row finishes the summary.
func TestFailingEpochTaskSummaryStepIsDeferred(t *testing.T) {
	arm := newCleanupDiffArm(t, false, nil)
	k, ctx := arm.f.keeper, arm.f.ctx

	epoch := uint64(1)
	start, _, due, err := k.epochTaskSummaryBounds(ctx, epoch)
	require.NoError(t, err)
	// A source without a terminal summary: the step fails with
	// ErrInvariantBroken after it has created the epoch cursor.
	orphan := types.NewDeadlineIndexKey(start, cleanupDiffTaskID(43, 1))
	require.NoError(t, k.EpochTaskSummarySourceIndex.Set(ctx, orphan))
	require.NoError(t, k.EpochTaskSummaryScheduleIndex.Set(ctx, types.NewEpochTaskSummaryScheduleKey(due, epoch)))
	// Sorted after the summary: a compacted task whose row retires on its visit.
	compacted := cleanupDiffTaskID(43, 2)
	arm.compact(t, ctx, compacted, due+1)
	require.NoError(t, addDeadlineIndex(ctx, k.EvidenceCleanupIndex, compacted, due+1))
	scheduledAt := func(height uint64) bool {
		t.Helper()
		has, err := k.EpochTaskSummaryScheduleIndex.Has(ctx, types.NewEpochTaskSummaryScheduleKey(height, epoch))
		require.NoError(t, err)
		return has
	}

	height := due + 10
	result, _, err := k.runEndBlockDeadlineSweepsWithBudget(arm.f.at(int64(height)), height, 1024, maxDeadlineSweepBytesPerBlockV1, 10_000)
	require.NoError(t, err, "a failing summary step does not fail EndBlock")
	require.Equal(t, uint64(1), result.EpochTaskSummary, "the deferred step counts as one visit")
	retry := height + deadlineSweepFailureRetryBlocksV1
	require.False(t, scheduledAt(due))
	require.True(t, scheduledAt(retry), "the row is deferred by the retry distance")
	_, err = k.EpochTaskSummaryCursor.Get(ctx, epoch)
	require.ErrorIs(t, err, collections.ErrNotFound, "the failed step's writes are discarded")
	_, err = k.EpochTaskSummaryReceipt.Get(ctx, epoch)
	require.ErrorIs(t, err, collections.ErrNotFound)
	requireCleanupRow(t, ctx, k, compacted, due+1, false, "the queues after the summary still run")
	require.Equal(t, uint64(1), result.EvidenceCleanup)

	result, _, err = k.runEndBlockDeadlineSweepsWithBudget(arm.f.at(int64(retry-1)), retry-1, 1024, maxDeadlineSweepBytesPerBlockV1, 10_000)
	require.NoError(t, err)
	require.Equal(t, uint64(0), result.EpochTaskSummary, "the deferred row is not visited before its retry height")
	require.True(t, scheduledAt(retry))

	// The cause goes away. The deferred row, filed later than the epoch's due
	// height, finishes the summary on its retry.
	require.NoError(t, k.EpochTaskSummarySourceIndex.Remove(ctx, orphan))
	result, _, err = k.runEndBlockDeadlineSweepsWithBudget(arm.f.at(int64(retry)), retry, 1024, maxDeadlineSweepBytesPerBlockV1, 10_000)
	require.NoError(t, err)
	require.Equal(t, uint64(1), result.EpochTaskSummary)
	receipt, err := k.EpochTaskSummaryReceipt.Get(ctx, epoch)
	require.NoError(t, err)
	require.Equal(t, retry, receipt.DispatchedHeight)
	require.Equal(t, due, receipt.DueHeight, "the receipt keeps the epoch's own due height")
	require.False(t, scheduledAt(retry))
}

// TestEpochTaskSummaryRowIsNeverEarlierThanItsDueHeight: a schedule row filed
// before the epoch's due height is still refused (and deferred).
func TestEpochTaskSummaryRowIsNeverEarlierThanItsDueHeight(t *testing.T) {
	arm := newCleanupDiffArm(t, false, nil)
	k, ctx := arm.f.keeper, arm.f.ctx

	epoch := uint64(1)
	_, _, due, err := k.epochTaskSummaryBounds(ctx, epoch)
	require.NoError(t, err)
	early := due - 1
	require.NoError(t, k.EpochTaskSummaryScheduleIndex.Set(ctx, types.NewEpochTaskSummaryScheduleKey(early, epoch)))

	result, _, err := k.runEndBlockDeadlineSweepsWithBudget(arm.f.at(int64(early)), early, 1024, maxDeadlineSweepBytesPerBlockV1, 10_000)
	require.NoError(t, err)
	require.Equal(t, uint64(1), result.EpochTaskSummary)
	_, err = k.EpochTaskSummaryReceipt.Get(ctx, epoch)
	require.ErrorIs(t, err, collections.ErrNotFound, "no receipt before the epoch's due height")
	has, err := k.EpochTaskSummaryScheduleIndex.Has(ctx, types.NewEpochTaskSummaryScheduleKey(early+deadlineSweepFailureRetryBlocksV1, epoch))
	require.NoError(t, err)
	require.True(t, has)
}
