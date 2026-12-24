package keeper

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// epochLengthHub gives the fixture's Hub an epoch length; the terminal summary
// prune refuses to run without one.
type epochLengthHub struct{ types.HubKeeper }

func (h epochLengthHub) GetHubParams(ctx sdk.Context) hubtypes.HubParamsSnapshot {
	params := h.HubKeeper.GetHubParams(ctx)
	params.EpochLengthBlocks = hubtypes.DefaultEpochLengthBlocks
	return params
}

// dispatchEmptyEpochSummary writes the receipt of an epoch through the runner's
// own finish step, as if every source registered by then had been folded.
func dispatchEmptyEpochSummary(t *testing.T, k Keeper, ctx context.Context, epoch uint64) types.EpochTaskSummaryReceiptState {
	t.Helper()
	_, _, due, err := k.epochTaskSummaryBounds(ctx, epoch)
	require.NoError(t, err)
	cursor, err := k.loadOrCreateEpochTaskSummaryCursor(ctx, epoch, due)
	require.NoError(t, err)
	require.NoError(t, k.finishEpochTaskSummary(ctx, cursor, due, due))
	receipt, err := k.EpochTaskSummaryReceipt.Get(ctx, epoch)
	require.NoError(t, err)
	return receipt
}

func requireNoEpochSummarySchedule(t *testing.T, k Keeper, ctx context.Context) {
	t.Helper()
	iter, err := k.EpochTaskSummaryScheduleIndex.Iterate(ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	require.False(t, iter.Valid(), "a dispatched epoch must not be scheduled again")
}

// TestEvidenceCleanup_CompactsAfterItsEpochSummaryWasDispatched replays the
// order of events that halted a chain: two tasks settled in one epoch, both
// held by a selected panel audit well past the summary's due height. The first
// to be compacted registered the epoch and the summary was dispatched with it
// alone; the second was compacted a few hundred blocks later. Cleanup holds are
// not bounded by the due height, so that order is legitimate, and the second
// compaction must complete instead of failing the block.
func TestEvidenceCleanup_CompactsAfterItsEpochSummaryWasDispatched(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	f.zeroAuditRate(t)
	f.submitReceipt(t)
	f.sampleRound(t)
	settlement, err := f.settleNow(t, f.window.SelectionRandomnessHeight+2)
	require.NoError(t, err)
	f.keeper.hubKeeper = epochLengthHub{HubKeeper: f.keeper.hubKeeper}

	epoch := shared.EpochForHeight(settlement.SettlementHeight, f.keeper.epochLengthBlocks(f.ctx))
	receipt := dispatchEmptyEpochSummary(t, f.keeper, f.ctx, epoch)

	core := mustCore(t, f)
	cleanupAt := core.GetTaskFinalityHeight() + core.EvidenceRetentionBlocksSnapshot
	ctx := f.at(int64(cleanupAt))
	for i := 0; i < 200; i++ {
		processed, err := f.keeper.processEvidenceCleanupEndBlock(ctx, cleanupAt, 16)
		require.NoError(t, err)
		if processed == 0 {
			break
		}
	}

	summary, err := f.keeper.ReadTaskTerminalSummary(f.ctx, f.taskKey)
	require.NoError(t, err, "the task is compacted")
	require.Equal(t, settlement.SettlementHeight, summary.SettlementHeight)
	registered, err := f.keeper.EpochTaskSummarySourceIndex.Has(f.ctx, types.NewDeadlineIndexKey(summary.SettlementHeight, f.taskKey))
	require.NoError(t, err)
	require.False(t, registered, "a source of a dispatched epoch is not registered")
	requireNoEpochSummarySchedule(t, f.keeper, f.ctx)
	after, err := f.keeper.EpochTaskSummaryReceipt.Get(f.ctx, epoch)
	require.NoError(t, err)
	require.Equal(t, receipt, after, "a dispatched receipt is final")

	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	pruneAt := summary.CompactedHeight + params.Cleanup.TaskTerminalSummaryRetentionBlocks
	held, classesGone, err := f.keeper.taskFailureClassHold(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.True(t, held, "the settled task has a failure class, which outlives the summary's own retention")
	require.Greater(t, classesGone, pruneAt)
	_, err = f.keeper.SweepTaskTerminalSummaryPrune(f.at(int64(pruneAt)), pruneAt, 16)
	require.NoError(t, err)
	_, err = f.keeper.ReadTaskTerminalSummary(f.ctx, f.taskKey)
	require.NoError(t, err, "the terminal summary waits for the failure class")
	_, err = f.keeper.SweepTaskFailureClassPrune(f.at(int64(classesGone)), classesGone, 16)
	require.NoError(t, err)
	_, err = f.keeper.SweepTaskTerminalSummaryPrune(f.at(int64(classesGone)), classesGone, 16)
	require.NoError(t, err)
	_, err = f.keeper.ReadTaskTerminalSummary(f.ctx, f.taskKey)
	require.ErrorIs(t, err, collections.ErrNotFound, "the terminal summary is pruned once its failure class is gone")
}

// TestEpochTaskSummarySource_EntryPoints covers both writers of a source:
// compaction at runtime and the rebuild at genesis import. They agree that a
// dispatched epoch takes no more sources and that an open epoch is scheduled.
func TestEpochTaskSummarySource_EntryPoints(t *testing.T) {
	f := newAnchorOnlyFixture(t, 0, true)
	k := f.keeper
	length := k.epochLengthBlocks(f.ctx)
	compaction, genesisImport := k.registerEpochTaskSummarySource, k.rebuildEpochTaskSummarySource
	cases := []struct {
		name       string
		register   func(context.Context, types.TaskTerminalSummaryState) error
		dispatched bool
	}{
		{"compaction into an open epoch", compaction, false},
		{"compaction into a dispatched epoch", compaction, true},
		{"genesis import into an open epoch", genesisImport, false},
		{"genesis import into a dispatched epoch", genesisImport, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := sdk.UnwrapSDKContext(f.ctx).CacheContext()
			epoch := uint64(7)
			if tc.dispatched {
				dispatchEmptyEpochSummary(t, k, ctx, epoch)
			}
			taskKey := bytes32(0x51)
			summary := types.TaskTerminalSummaryState{TaskId: taskKey, SettlementHeight: epoch*length + 3}
			require.NoError(t, tc.register(ctx, summary))

			registered, err := k.EpochTaskSummarySourceIndex.Has(ctx, types.NewDeadlineIndexKey(summary.SettlementHeight, taskKey))
			require.NoError(t, err)
			require.Equal(t, !tc.dispatched, registered)
			if tc.dispatched {
				requireNoEpochSummarySchedule(t, k, ctx)
				return
			}
			_, _, due, err := k.epochTaskSummaryBounds(ctx, epoch)
			require.NoError(t, err)
			scheduled, err := k.EpochTaskSummaryScheduleIndex.Has(ctx, types.NewEpochTaskSummaryScheduleKey(due, epoch))
			require.NoError(t, err)
			require.True(t, scheduled)
		})
	}
}
