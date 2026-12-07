package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

// A task compacted after its settlement epoch summary was dispatched must be
// skipped, not reported as a broken invariant: the error surfaced from
// EndBlock and halted the chain.
func TestRegisterEpochTaskSummarySource_SkipsDispatchedEpoch(t *testing.T) {
	f := newAnchorOnlyFixture(t, 0, true)
	k, ctx := f.keeper, f.ctx
	length := k.epochLengthBlocks(ctx)
	taskKey := bytes32(0x51)

	dispatched := uint64(7)
	require.NoError(t, k.EpochTaskSummaryReceipt.Set(ctx, dispatched, types.EpochTaskSummaryReceiptState{}))
	late := types.TaskTerminalSummaryState{TaskId: taskKey, SettlementHeight: dispatched*length + 3}
	require.NoError(t, k.registerEpochTaskSummarySource(ctx, late))
	has, err := k.EpochTaskSummarySourceIndex.Has(ctx, types.NewDeadlineIndexKey(late.SettlementHeight, taskKey))
	require.NoError(t, err)
	require.False(t, has, "a dispatched epoch takes no more sources")
	iter, err := k.EpochTaskSummaryScheduleIndex.Iterate(ctx, nil)
	require.NoError(t, err)
	require.False(t, iter.Valid(), "a dispatched epoch is not scheduled again")
	require.NoError(t, iter.Close())

	// An open epoch is still registered and scheduled.
	open := types.TaskTerminalSummaryState{TaskId: taskKey, SettlementHeight: (dispatched+1)*length + 3}
	require.NoError(t, k.registerEpochTaskSummarySource(ctx, open))
	has, err = k.EpochTaskSummarySourceIndex.Has(ctx, types.NewDeadlineIndexKey(open.SettlementHeight, taskKey))
	require.NoError(t, err)
	require.True(t, has)
}
