package keeper

import (
	"context"
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

// stageDutyHub keeps one pending stage duty count per operator and refuses an
// underflow, as the Hub does.
type stageDutyHub struct {
	types.HubKeeper
	duties map[string]uint32
}

func (h stageDutyHub) AcquirePendingStageDuty(_ context.Context, operator string) error {
	h.duties[operator]++
	return nil
}

func (h stageDutyHub) ReleasePendingStageDuty(_ context.Context, operator string) error {
	if h.duties[operator] == 0 {
		return fmt.Errorf("pending stage duty count of %s underflows", operator)
	}
	h.duties[operator]--
	return nil
}

// withStageDutyHub counts stage duties on top of the fixture's Hub, starting
// with one duty for each given fact, the way open_verify acquires them.
func withStageDutyHub(f *internalFixture, held []types.TaskCandidateFactState) stageDutyHub {
	hub := stageDutyHub{HubKeeper: f.keeper.hubKeeper, duties: map[string]uint32{}}
	for _, fact := range held {
		hub.duties[fact.OperatorAddress]++
	}
	f.keeper.hubKeeper = hub
	return hub
}

// runCandidateFactCleanup runs the CANDIDATE_FACTS cleanup phase of a task to
// its end and returns how many facts it deleted.
func runCandidateFactCleanup(t *testing.T, f *internalFixture, taskKey types.TaskKey) uint64 {
	t.Helper()
	cursor := types.TaskCleanupCursorState{TaskId: taskKey, Phase: types.TaskCleanupPhase_TASK_CLEANUP_PHASE_CANDIDATE_FACTS}
	var deleted uint64
	for cursor.Phase == types.TaskCleanupPhase_TASK_CLEANUP_PHASE_CANDIDATE_FACTS {
		step, err := f.keeper.runTaskCleanupStep(f.ctx, taskKey, &cursor, 100, 100)
		require.NoError(t, err)
		deleted += step.deleted
	}
	iter, err := f.keeper.TaskCandidateFact.Iterate(f.ctx, collections.NewPrefixedTripleRange[types.Hash32Key, int32, uint32](taskKey))
	require.NoError(t, err)
	defer iter.Close()
	require.False(t, iter.Valid(), "cleanup deletes every candidate fact of the task")
	return deleted
}

func nonZeroDuties[V uint32 | int](duties map[string]V) map[string]uint32 {
	out := map[string]uint32{}
	for operator, count := range duties {
		if count != 0 {
			out[operator] = uint32(count)
		}
	}
	return out
}

// A Verifier round that is never assigned fails its task at the verify-open
// deadline. The failure leaves the hand-raises' stage duties in place, and
// cleanup gives them back when it deletes the facts; before, the count kept
// them forever and the operator could never withdraw its unbonding.
func TestUnassignedVerifierRoundReleasesStageDutiesAtCleanup(t *testing.T) {
	f, taskKey, window, _, facts := verifierFinalizeFixture(t)
	hub := withStageDutyHub(f, facts)
	stageVerifyOpenFailureReadyTask(t, f, taskKey)
	require.NoError(t, f.keeper.VerifyOpenDeadlineIndex.Set(f.ctx, types.NewDeadlineIndexKey(window.AssignmentDeadlineHeight, taskKey)))
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(window.AssignmentDeadlineHeight)))
	_, err := f.keeper.processExpiredVerifyOpenDeadlines(f.ctx, window.AssignmentDeadlineHeight, 1)
	require.NoError(t, err)
	core, err := f.keeper.TaskCore.Get(f.ctx, taskKey)
	require.NoError(t, err)
	require.Equal(t, types.TaskPhase_TASK_PHASE_FAILED, core.TaskPhase)

	holds, err := f.keeper.PendingStageDutyHolds(f.ctx)
	require.NoError(t, err)
	require.Len(t, holds, len(facts), "the failed task still holds one duty per hand-raise")
	require.Equal(t, nonZeroDuties(hub.duties), holds)

	require.Equal(t, uint64(len(facts)), runCandidateFactCleanup(t, f, taskKey))
	require.Empty(t, nonZeroDuties(hub.duties), "every hand-raise's stage duty is released")
	holds, err = f.keeper.PendingStageDutyHolds(f.ctx)
	require.NoError(t, err)
	require.Empty(t, holds)
}

// Cleanup releases a fact's duty exactly when the fact still holds one: the
// stage did not reach its assignment, which releases all of them itself.
func TestCandidateFactCleanupReleasesOnlyHeldStageDuties(t *testing.T) {
	stage := types.TaskCandidateStage_TASK_CANDIDATE_STAGE_OPEN_VERIFY
	for _, testCase := range []struct {
		name   string
		status types.TaskCandidateStageStatusV1
		remove bool
		held   bool
	}{
		{name: "open hand-raise window", status: types.TaskCandidateStageStatusV1_TASK_CANDIDATE_STAGE_STATUS_V1_OPEN, held: true},
		{name: "legal set being finalized", status: types.TaskCandidateStageStatusV1_TASK_CANDIDATE_STAGE_STATUS_V1_FINALIZING, held: true},
		{name: "assignment applied", status: types.TaskCandidateStageStatusV1_TASK_CANDIDATE_STAGE_STATUS_V1_FINALIZED},
		{name: "no union", remove: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			f, taskKey, _, _, facts := verifierFinalizeFixture(t)
			stageKey := types.NewTaskStageKey(taskKey, stage)
			if testCase.remove {
				require.NoError(t, f.keeper.TaskStageHandraiseUnion.Remove(f.ctx, stageKey))
			} else {
				union, err := f.keeper.TaskStageHandraiseUnion.Get(f.ctx, stageKey)
				require.NoError(t, err)
				union.Status = testCase.status
				require.NoError(t, f.keeper.TaskStageHandraiseUnion.Set(f.ctx, stageKey, union))
			}
			var held []types.TaskCandidateFactState
			if testCase.held {
				held = facts
			}
			hub := withStageDutyHub(f, held)

			holds, err := f.keeper.PendingStageDutyHolds(f.ctx)
			require.NoError(t, err)
			require.Equal(t, nonZeroDuties(hub.duties), holds)

			// The stub refuses an underflow, so a release of a fact that holds
			// nothing fails the cleanup step.
			require.Equal(t, uint64(len(facts)), runCandidateFactCleanup(t, f, taskKey))
			require.Empty(t, nonZeroDuties(hub.duties))
		})
	}
}

// Panel hand-raises hold their duties while the round's working row is stored,
// and the draw gives them back.
func TestPendingStageDutyHoldsFollowAPanelRound(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	selection := f.selection(t)
	f.sweep(t, selection.Window.WindowRandomnessHeight)
	selection = f.selection(t)
	_, err := f.server.SubmitVerifierHandraises(f.at(int64(selection.Window.HandraiseCloseHeight)), &types.MsgSubmitVerifierHandraises{
		TaskId: f.taskID, Handraises: f.handraises(t, selection), SubmitterAddress: f.builders[0],
	})
	require.NoError(t, err)
	holds, err := f.keeper.PendingStageDutyHolds(f.ctx)
	require.NoError(t, err)
	require.NotEmpty(t, holds)
	require.Equal(t, nonZeroDuties(f.hubState.duties), holds)

	f.sweep(t, selection.Window.SelectionRandomnessHeight)
	require.Len(t, f.round(t).Members, 3)
	holds, err = f.keeper.PendingStageDutyHolds(f.ctx)
	require.NoError(t, err)
	require.Empty(t, holds)
	require.Empty(t, nonZeroDuties(f.hubState.duties))
}

// A panel working row that cannot be read is removed without a release, so it
// holds nothing.
func TestPendingStageDutyHoldsSkipAnUnreadablePanelRow(t *testing.T) {
	f := initInternalFixture(t)
	taskKey := types.NewTaskKey(bytes32(0x5a))
	require.NoError(t, f.keeper.AnchorPanelSelection.Set(f.ctx, taskKey, internaltypes.AnchorPanelSelectionStoreState{
		TaskId: taskKey, PanelRound: 1, Window: []byte{0xff},
	}))
	_, _, err := f.keeper.loadAnchorPanelSelection(f.ctx, taskKey)
	require.Error(t, err)
	holds, err := f.keeper.PendingStageDutyHolds(f.ctx)
	require.NoError(t, err)
	require.Empty(t, holds)
}
