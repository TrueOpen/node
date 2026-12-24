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

// openFreezeSignalHub protects the failure classes of one finality height, as
// an open freeze signal does.
type openFreezeSignalHub struct {
	types.HubKeeper
	protected uint64
}

func (h openFreezeSignalHub) IsFreezeFailureWindowProtected(_ context.Context, _ []byte, _ uint32, finality uint64) (bool, error) {
	return finality == h.protected, nil
}

func storeFailureClass(t *testing.T, k Keeper, ctx context.Context, task types.TaskKey, class types.TaskFailureClass, finality, prune uint64) {
	t.Helper()
	require.NoError(t, k.TaskFailureClass.Set(ctx, types.NewVerifyRoundKey(task, 1), types.TaskFailureClassState{
		TaskId: task, VerifyRound: 1, ModelId: bytes32(0x31), ProfileVersion: 1, FailureClass: class,
		XTaskFinalityHeight: &types.TaskFailureClassState_TaskFinalityHeight{TaskFinalityHeight: finality},
		XPruneHeight:        &types.TaskFailureClassState_PruneHeight{PruneHeight: prune},
	}))
	require.NoError(t, k.TaskFailureClassWindowPruneIndex.Set(ctx, types.NewTaskFailureClassPruneKey(prune, task, 1)))
	if class != types.TaskFailureClass_TASK_FAILURE_CLASS_NONE {
		require.NoError(t, k.TaskFailureClassByProfileWindowIndex.Set(ctx,
			types.NewTaskFailureClassByProfileWindowKey(bytes32(0x31), 1, finality, class, task)))
	}
}

// failureClassRows counts what the store holds of all failure classes: rows,
// profile window index rows, prune index rows.
func failureClassRows(t *testing.T, k Keeper, ctx context.Context) (rows, window, prune int) {
	t.Helper()
	require.NoError(t, k.TaskFailureClass.Walk(ctx, nil, func(types.VerifyRoundKey, types.TaskFailureClassState) (bool, error) {
		rows++
		return false, nil
	}))
	require.NoError(t, k.TaskFailureClassByProfileWindowIndex.Walk(ctx, nil, func(types.TaskFailureClassByProfileWindowKey) (bool, error) {
		window++
		return false, nil
	}))
	require.NoError(t, k.TaskFailureClassWindowPruneIndex.Walk(ctx, nil, func(types.TaskFailureClassPruneKey) (bool, error) {
		prune++
		return false, nil
	}))
	return rows, window, prune
}

// The failure classes of a task have a longer retention than its terminal
// summary. The summary, due and otherwise free to go, waits for the last of
// them, so no failure class is ever left without its task.
func TestTerminalSummaryOutlivesTheFailureClassesOfItsTask(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	f.keeper.hubKeeper = openFreezeSignalHub{HubKeeper: epochLengthHub{HubKeeper: f.keeper.hubKeeper}}
	k := f.keeper
	task := cleanupDiffTaskID(12, 1)
	const settledAt, due, classDue = uint64(1_200), uint64(5_000), uint64(9_000)
	require.NoError(t, k.WriteTaskTerminalSummary(f.ctx, task, types.TaskTerminalSummaryState{
		TaskId: task, SettlementHeight: settledAt, SummaryHash: bytes32(0x5b),
	}))
	require.NoError(t, k.TaskTerminalSummaryPruneIndex.Set(f.ctx, types.NewDeadlineIndexKey(due, task)))
	dispatchEmptyEpochSummary(t, k, f.ctx, shared.EpochForHeight(settledAt, k.epochLengthBlocks(f.ctx)))
	storeFailureClass(t, k, f.ctx, task, types.TaskFailureClass_TASK_FAILURE_CLASS_NONE, settledAt, classDue)
	at := func(height uint64) context.Context {
		return sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(height))
	}

	_, err := k.SweepTaskTerminalSummaryPrune(at(due), due, 16)
	require.NoError(t, err)
	_, err = k.ReadTaskTerminalSummary(f.ctx, task)
	require.NoError(t, err, "the summary is kept while a failure class refers to its task")
	refiled, err := k.TaskTerminalSummaryPruneIndex.Has(f.ctx, types.NewDeadlineIndexKey(classDue+1, task))
	require.NoError(t, err)
	require.True(t, refiled, "it is looked at again once the failure class is due")

	pruned, err := k.SweepTaskFailureClassPrune(at(classDue), classDue, 16)
	require.NoError(t, err)
	require.Equal(t, uint64(1), pruned)
	visited, err := k.SweepTaskTerminalSummaryPrune(at(classDue+1), classDue+1, 16)
	require.NoError(t, err)
	require.Equal(t, uint64(1), visited)
	_, err = k.ReadTaskTerminalSummary(f.ctx, task)
	require.ErrorIs(t, err, collections.ErrNotFound)
	rows, window, prune := failureClassRows(t, k, f.ctx)
	require.Zero(t, rows+window+prune)
}

// The migration removes exactly the failure classes that lost their task,
// with their index rows, and keeps one an open freeze signal still counts.
func TestRemoveOrphanedTaskFailureClasses(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	const protectedFinality = uint64(3_000)
	f.keeper.hubKeeper = openFreezeSignalHub{HubKeeper: f.keeper.hubKeeper, protected: protectedFinality}
	k := f.keeper
	plain, faulty, counted, summarized := cleanupDiffTaskID(13, 1), cleanupDiffTaskID(13, 2), cleanupDiffTaskID(13, 3), cleanupDiffTaskID(13, 4)
	fault := types.TaskFailureClass_TASK_FAILURE_CLASS_WORKER_EVIDENCE_FAULT
	storeFailureClass(t, k, f.ctx, plain, types.TaskFailureClass_TASK_FAILURE_CLASS_NONE, 1_000, 9_000)
	storeFailureClass(t, k, f.ctx, faulty, fault, 1_100, 9_100)
	storeFailureClass(t, k, f.ctx, counted, fault, protectedFinality, 11_000)
	storeFailureClass(t, k, f.ctx, summarized, fault, 1_200, 9_200)
	require.NoError(t, k.WriteTaskTerminalSummary(f.ctx, summarized, types.TaskTerminalSummaryState{
		TaskId: summarized, SettlementHeight: 1_200, SummaryHash: bytes32(0x5c),
	}))

	for range 2 { // a second run finds nothing more to do
		require.NoError(t, k.RemoveOrphanedTaskFailureClasses(f.ctx))
		rows, window, prune := failureClassRows(t, k, f.ctx)
		require.Equal(t, [3]int{2, 2, 2}, [3]int{rows, window, prune})
		for _, kept := range []types.TaskKey{counted, summarized} {
			has, err := k.TaskFailureClass.Has(f.ctx, types.NewVerifyRoundKey(kept, 1))
			require.NoError(t, err)
			require.True(t, has)
		}
	}
}

// prunedRefsHub is a hub that no longer has any candidate pool or Builder set.
type prunedRefsHub struct {
	types.HubKeeper
	held bool
}

func (prunedRefsHub) GetCandidatePoolSnapshot(sdk.Context, []byte) (hubtypes.CandidatePoolSnapshotState, bool) {
	return hubtypes.CandidatePoolSnapshotState{}, false
}

func (h prunedRefsHub) HasCandidatePoolTaskRef(context.Context, []byte, []byte) (bool, error) {
	return h.held, nil
}

func (prunedRefsHub) GetBuilderSetByID(sdk.Context, string) (hubtypes.BuilderSetState, error) {
	return hubtypes.BuilderSetState{}, collections.ErrNotFound
}

func (h prunedRefsHub) HasBuilderSetTaskRef(context.Context, []byte, string) (bool, error) {
	return h.held, nil
}

// A task that released its candidate pool and Builder set keeps naming them
// after the hub pruned them: such a state imports. A task that still holds
// them does not.
func TestGenesisHubRefsAcceptPrunedReferencesOnlyOnceReleased(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	base := f.keeper.hubKeeper
	check := func(released, held bool) error {
		f.keeper.hubKeeper = prunedRefsHub{HubKeeper: base, held: held}
		task := cleanupDiffTaskID(14, 1)
		if err := f.keeper.validateGenesisHubRefs(f.ctx, types.GenesisState{TaskAssignments: []types.TaskAssignmentState{{
			TaskId: task, CandidatePoolSnapshotId: bytes32(1), CandidatePoolHash: bytes32(2), CandidatePoolRefReleased: released,
		}}}); err != nil {
			return err
		}
		return f.keeper.validateGenesisHubRefs(f.ctx, types.GenesisState{TaskBuilderSelections: []types.TaskBuilderSelectionState{{
			TaskId: task, BuilderSetId: "gone", BuilderSetHash: bytes32(3), BuilderSetRefReleased: released,
		}}})
	}
	require.NoError(t, check(true, false))
	require.ErrorContains(t, check(false, true), "missing or conflicting Hub candidate pool")
	require.ErrorContains(t, check(true, true), "does not match released state")
}
