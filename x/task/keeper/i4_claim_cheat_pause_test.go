package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// I4 item 2 (I3 new finding 2): in the block a cheat was confirmed, a Task
// Builder still dispatched to the now paused Worker; the chain refused those
// records (WINNER_NOT_ELIGIBLE, the Worker is paused) and the Worker then
// claimed dispatch compensation for them. Compensation is what a Builder owes
// a Worker whose accepted ticket it failed to record; when the Worker's own
// pause after a confirmed cheat refused the record, nothing is owed. Other
// pauses (an honest Worker's unbonding, a withdrawn confirmation) still pay.

const i4PublicationWindow = 50

func newI4ClaimFixture(t *testing.T) *dispatchFixture {
	t.Helper()
	return newDispatchFixtureAtHeight(t, 121, func(params *types.TaskParamsV1) {
		params.Verification.BatchPublicationWindowBlocks = i4PublicationWindow
	})
}

// recordWindow is the claim's record window [max(earliest, bound), deadline].
func (f *dispatchFixture) i4RecordWindow(t *testing.T, entry *types.DispatchEntryV1) (uint64, uint64) {
	t.Helper()
	params, err := f.keeper.ParamsForSession(f.ctx, f.sessionID)
	require.NoError(t, err)
	order := entry.SignedOrder.Order
	deadline, _, err := dispatchWindowBounds(order.EarliestSubmitHeight, entry.WinnerTicket.BoundChangeHeight, params.Dispatch.RecordDeadlineBlocks, params.Dispatch.DispatchCompensationClaimWindowBlocks)
	require.NoError(t, err)
	return max(order.EarliestSubmitHeight, entry.WinnerTicket.BoundChangeHeight), deadline
}

func (f *dispatchFixture) i4SetCheatHistory(t *testing.T, jail uint64, heights ...uint64) {
	t.Helper()
	key, err := f.keeper.v1WorkerKey(f.worker)
	require.NoError(t, err)
	history := types.MinerCheatHistoryState{Worker: f.worker}
	for i, h := range heights {
		history.Entries = append(history.Entries, types.CheatHistoryEntryV1{EffectId: uint64(i + 1), Height: h, Tier: uint32(i + 1)})
	}
	require.NoError(t, f.keeper.V1C2.CheatHistory.Set(f.ctx, key, history))
	if jail != 0 {
		require.NoError(t, f.keeper.V1C2.Jail.Set(f.ctx, key, jail))
	}
}

// i4Claim records the order while the Worker is paused with reasons (refused,
// no fault), then claims its compensation right after the record deadline.
func (f *dispatchFixture) i4Claim(t *testing.T, reasons uint32, setup func(start, deadline uint64)) (*types.DispatchEntryV1, error) {
	t.Helper()
	f.hub.pauseReasons = reasons
	entry, result := f.recordResult(t, 0)
	f.requireRefusedWithoutFault(t, entry, result)
	start, deadline := f.i4RecordWindow(t, entry)
	if setup != nil {
		setup(start, deadline)
	}
	dispatchFixtureHeight(f, deadline+2)
	_, err := NewMsgServerImpl(f.keeper).ClaimDispatchCompensation(f.ctx, &types.MsgClaimDispatchCompensation{Order: entry.SignedOrder, Ticket: entry.WinnerTicket, Accept: entry.Accept, SubmitterAddress: f.worker})
	return entry, err
}

func requireNotClaimable(t *testing.T, f *dispatchFixture, entry *types.DispatchEntryV1, err error) {
	t.Helper()
	require.Error(t, err)
	code, ok := dispatchRejectionCode(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_COMPENSATION_NOT_CLAIMABLE, code)
	_, readErr := f.keeper.readDispatchClaim(f.ctx, entry.Accept.DispatchTicketHash)
	require.True(t, errIsNotFound(readErr), "no claim row is written")
}

func requireClaimed(t *testing.T, f *dispatchFixture, entry *types.DispatchEntryV1, err error) {
	t.Helper()
	require.NoError(t, err)
	row, readErr := f.keeper.readDispatchClaim(f.ctx, entry.Accept.DispatchTicketHash)
	require.NoError(t, readErr)
	require.Equal(t, types.DispatchCompensationClaimStatusV1_DISPATCH_COMPENSATION_CLAIM_STATUS_V1_PENDING_REBUTTAL, row.Status)
}

func TestI4ConfirmedCheaterGetsNoCompensationForRecordsItsPauseRefused(t *testing.T) {
	// INTEG2 / I3: confirmed at the height the record was refused.
	f := newI4ClaimFixture(t)
	entry, err := f.i4Claim(t, hubtypes.WorkerPauseReasonPendingCheat, func(start, _ uint64) { f.i4SetCheatHistory(t, 0, start) })
	requireNotClaimable(t, f, entry, err)

	// Confirmed at the record deadline itself.
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonPendingCheat, func(_, deadline uint64) { f.i4SetCheatHistory(t, 0, deadline) })
	requireNotClaimable(t, f, entry, err)

	// Confirmed before the order (a Builder that had not seen the pause dispatched it):
	// the pause of the confirmation still covers the window.
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonPendingCheat, func(start, _ uint64) { f.i4SetCheatHistory(t, 0, start-i4PublicationWindow) })
	requireNotClaimable(t, f, entry, err)

	// Jailed after the effect executed: the stop of the latest confirmation covers it too.
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonPendingCheat, func(start, _ uint64) { f.i4SetCheatHistory(t, start+100, start-i4PublicationWindow-10) })
	requireNotClaimable(t, f, entry, err)

	// An earlier and a later confirmation: the earlier one's pause covers the window.
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonPendingCheat, func(start, deadline uint64) { f.i4SetCheatHistory(t, 0, start, deadline+1) })
	requireNotClaimable(t, f, entry, err)
}

func TestI4HonestPausesStillGetDispatchCompensation(t *testing.T) {
	// An honest Worker paused for its own unbonding (no confirmed cheat).
	f := newI4ClaimFixture(t)
	entry, err := f.i4Claim(t, hubtypes.WorkerPauseReasonUnbonding, nil)
	requireClaimed(t, f, entry, err)

	// The cheat pause with no confirmation in the history (a withdrawn confirmation leaves it).
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonPendingCheat, nil)
	requireClaimed(t, f, entry, err)

	// A confirmation after the record deadline cannot have refused the record.
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonUnbonding, func(_, deadline uint64) { f.i4SetCheatHistory(t, 0, deadline+1) })
	requireClaimed(t, f, entry, err)

	// An old confirmation whose pause ran out before the window (no stop left).
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonUnbonding, func(start, _ uint64) { f.i4SetCheatHistory(t, 0, start-i4PublicationWindow-1) })
	requireClaimed(t, f, entry, err)

	// An old confirmation whose stop ended before the window.
	f = newI4ClaimFixture(t)
	entry, err = f.i4Claim(t, hubtypes.WorkerPauseReasonUnbonding, func(start, _ uint64) { f.i4SetCheatHistory(t, start-1, start-i4PublicationWindow-10) })
	requireClaimed(t, f, entry, err)

	// No pause at all: the Builder simply did not record; the claim matures and is paid as before.
	f = newI4ClaimFixture(t)
	entry = f.entry(t, f.signedOrder(t, 0, f.ownerKey), f.hub.builders[0])
	start, deadline := f.i4RecordWindow(t, entry)
	f.i4SetCheatHistory(t, 0, start-i4PublicationWindow-1)
	claim := dispatchFixtureClaim(t, f, entry, deadline+2)
	runDispatchFixtureQueue(t, f, dispatchClaimMaturity, claim.RebuttalDeadlineHeight+1)
	paid, err := f.keeper.readDispatchClaim(f.ctx, claim.DispatchTicketHash)
	require.NoError(t, err)
	require.Equal(t, types.DispatchCompensationClaimStatusV1_DISPATCH_COMPENSATION_CLAIM_STATUS_V1_PAID, paid.Status)
}
