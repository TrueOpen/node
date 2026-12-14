package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

func (f *v1Fixture) cheatHistory(t *testing.T) []types.CheatHistoryEntryV1 {
	t.Helper()
	history, err := f.keeper.V1C2.CheatHistory.Get(f.ctx, f.workerKey(t))
	if errIsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return history.Entries
}

// I3 item 3 (INTEG2 S3): after a cheat is confirmed, a hard reject of an order
// dispatched before the confirmation (the same cheating stretch, the Worker
// was paused at the confirmation) is refunded only: it opens no escalation and
// adds no step to the 30-day ladder. An order dispatched after the
// confirmation follows the usual rules.
func TestI3HardRejectDispatchedBeforeTheConfirmationOnlyRefunds(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.openEscalation(t, 1, 100) // session 0x51, recorded at 90
	// Another session: confirmed at 130.
	f.concludeSynth(t, 130, f.synth(t, 2, 0x77, 101, randomTier, 0, hardReject))
	require.Len(t, f.pendingEffects(t), 1)
	require.Len(t, f.cheatHistory(t), 1)
	require.Equal(t, uint64(130), f.cheatHistory(t)[0].Height)
	_, active := f.escalation(t)
	require.False(t, active)

	// INTEG2 saw this one reopen an escalation: dispatched at 120, rejected at 400.
	f.concludeSynth(t, 400, f.synth(t, 3, 0x88, 120, randomTier, 0, hardReject))
	// Recorded in the confirmation block itself (before the pause took effect).
	f.concludeSynth(t, 401, f.synth(t, 4, 0x89, 130, opsForce, 0, hardReject))
	// Two of them from different sessions would have been a second cheat.
	f.concludeSynth(t, 402, f.synth(t, 5, 0x8a, 125, randomTier, 0, hardReject))
	_, active = f.escalation(t)
	require.False(t, active, "a hard reject dispatched before the confirmation opens no escalation")
	require.Len(t, f.pendingEffects(t), 1, "and confirms nothing")
	require.Len(t, f.cheatHistory(t), 1, "and adds no step to the ladder")
	require.Empty(t, f.hits(t))

	// Dispatched after the confirmation: the usual rules.
	f.concludeSynth(t, 500, f.synth(t, 6, 0x90, 131, randomTier, 0, hardReject))
	escalation, active := f.escalation(t)
	require.True(t, active, "an order dispatched after the confirmation opens an escalation")
	require.Equal(t, uint64(500), escalation.StartedHeight)
	f.concludeSynth(t, 510, f.synth(t, 7, 0x91, 501, randomTier, 0, hardReject))
	effects := f.pendingEffects(t)
	require.Len(t, effects, 2, "a second independent hard reject confirms a second cheat")
	require.Len(t, f.cheatHistory(t), 2)
	require.Equal(t, uint32(2), f.cheatHistory(t)[1].Tier, "on the next step of the ladder")

	// The gate follows the latest confirmation (510): an order dispatched
	// between the two confirmations now belongs to the second one.
	f.concludeSynth(t, 600, f.synth(t, 8, 0x92, 505, randomTier, 0, hardReject))
	_, active = f.escalation(t)
	require.False(t, active)
	require.Len(t, f.cheatHistory(t), 2)
}

// A withdrawn confirmation leaves the history (v1CancelEffect): the orders
// dispatched before it are judged by the usual rules again.
func TestI3WithdrawnConfirmationGatesNothing(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.openEscalation(t, 1, 100)
	f.concludeSynth(t, 130, f.synth(t, 2, 0x77, 101, randomTier, 0, hardReject))
	effects := f.pendingEffects(t)
	require.Len(t, effects, 1)
	require.NoError(t, f.keeper.v1CancelEffect(f.at(140), effects[0], 140))
	require.Empty(t, f.cheatHistory(t))
	f.concludeSynth(t, 150, f.synth(t, 3, 0x88, 120, randomTier, 0, hardReject))
	_, active := f.escalation(t)
	require.True(t, active, "without a standing confirmation the hard reject opens an escalation")
}

// Without any confirmed cheat nothing changes: the first hard reject opens
// the escalation whatever its dispatch height.
func TestI3NoConfirmationNoGate(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.concludeSynth(t, 100, f.synth(t, 1, 0x51, 5, randomTier, 0, hardReject))
	_, active := f.escalation(t)
	require.True(t, active)
	confirmed, err := f.keeper.v1LastCheatConfirmedHeight(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Zero(t, confirmed)
}
