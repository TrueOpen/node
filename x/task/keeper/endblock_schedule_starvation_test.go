package keeper

import (
	"context"
	"testing"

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

	requireCleanupRow(t, ctx, k, waiting, height+1, true, "the waiting row is re-filed for the next block")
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
