package keeper

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

// raiseAllAndDraw materializes the open round's window, has every window
// member raise its hand and sweeps to the draw. It returns the window.
func (f *anchorPanelFixture) raiseAllAndDraw(t *testing.T) anchorPanelSelection {
	t.Helper()
	selection := f.selection(t)
	f.sweep(t, selection.Window.WindowRandomnessHeight)
	selection = f.selection(t)
	_, err := f.server.SubmitVerifierHandraises(f.at(int64(selection.Window.HandraiseCloseHeight)), &types.MsgSubmitVerifierHandraises{
		TaskId: f.taskID, Handraises: f.handraises(t, selection), SubmitterAddress: f.builders[0],
	})
	require.NoError(t, err)
	f.sweep(t, selection.Window.SelectionRandomnessHeight)
	return selection
}

func (f *anchorPanelFixture) excluded(t *testing.T) []string {
	t.Helper()
	iter, err := f.keeper.AnchorPanelExcluded.Iterate(f.ctx, collections.NewPrefixedPairRange[types.TaskKey, types.AddrKey](f.taskKey))
	require.NoError(t, err)
	defer iter.Close()
	var out []string
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		require.NoError(t, err)
		operator, err := f.keeper.sessionAddressFromStore("excluded", key.K2())
		require.NoError(t, err)
		out = append(out, operator)
	}
	return out
}

// A drawn member whose own reservation fails is kept out of every later
// window of the task: failing its reservation cannot buy it a redraw (audit 3
// finding 12). The exclusions go with the audit.
func TestDrawnMemberThatCannotReserveIsExcludedFromTheRedraw(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	for _, candidate := range f.candidates {
		f.hubState.noReserve[candidate] = true
	}
	first := f.raiseAllAndDraw(t)
	excluded := f.excluded(t)
	require.Len(t, excluded, 1, "the member whose reservation failed")
	f.requireWaitingForAPanel(t, first.Window.SelectionRandomnessHeight+f.params.Challenge.HandraiseWindowBlocks)
	f.sweep(t, f.dueHeight(t))
	f.sweep(t, f.selection(t).Window.WindowRandomnessHeight)
	next := f.selection(t)
	for _, member := range next.Members {
		require.NotEqual(t, excluded[0], member.OperatorAddress, "an excluded member is not in a later window")
	}
	audit := f.exhaustFormation(t)
	require.Equal(t, noVerdict, audit.TaskVerdict)
	require.Empty(t, f.excluded(t), "the exclusions are dropped with the audit")
}

// The hand-raises of a round's windows are counted once: not for a window
// that is tried again, only for the one that forms the panel or the one at
// which the round gives up (audit 3 finding 11).
func TestRetriedWindowsAreCountedOnce(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	for _, candidate := range f.candidates {
		f.hubState.noReserve[candidate] = true
	}
	f.raiseAllAndDraw(t)
	f.requireWaitingForAPanel(t, f.dueHeight(t))
	require.Empty(t, f.hubState.windows, "a window that is tried again is not counted")
	for _, candidate := range f.candidates {
		delete(f.hubState.noReserve, candidate)
	}
	f.sweep(t, f.dueHeight(t))
	f.raiseAllAndDraw(t)
	require.Len(t, f.round(t).Members, 3)
	require.Len(t, f.hubState.windows, 1, "the window that formed the panel is counted")
}
