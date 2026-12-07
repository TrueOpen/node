package keeper

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// fixtureOrderValue is the order_value the chain derives for the fixture's
// signed order: worker_max + verify_max under the fixture Profile's 10%
// verify ratio.
func fixtureOrderValue(t *testing.T, f *dispatchFixture, signed types.SignedOrderV2) uint64 {
	t.Helper()
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	costs, err := types.TaskOrderCosts(signed.Order, 1000, params.Fee.RoutingFeeBps, params.Fee.ModelRevenueBps)
	require.NoError(t, err)
	value, err := shared.ParseAmount(costs.OrderValue)
	require.NoError(t, err)
	require.NotZero(t, value)
	return value
}

// With worker_bond_order_value_multiple k set, the record of a winner whose
// bond in force is below k x order_value is refused as winner ineligible
// (BOND_INSUFFICIENT); a bond exactly at k x order_value is admitted, and k = 0
// leaves the rule off whatever the bond.
func TestDispatchWinnerBondOrderValueMultiple(t *testing.T) {
	const k = hubtypes.RecommendedWorkerBondOrderValueMultiple
	for _, tc := range []struct {
		name     string
		multiple uint32
		// bond is the winner's bond in force as k x order_value + delta.
		delta   int64
		applied bool
	}{
		{name: "rule off at zero with a bond far below", multiple: 0, delta: -1, applied: true},
		{name: "bond exactly at the multiple", multiple: k, delta: 0, applied: true},
		{name: "bond one unit below the multiple", multiple: k, delta: -1, applied: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDispatchFixture(t)
			signed := f.signedOrder(t, 0, f.delegateKey)
			value := fixtureOrderValue(t, f, signed)
			bond := uint64(int64(uint64(k)*value) + tc.delta)
			if tc.multiple == 0 {
				bond = 1_000_000 // the profile's min_stake: only the multiple could refuse it
			}
			f.hub.quotaTerms.BondOrderValueMultiple = tc.multiple
			f.hub.effectiveBonds = map[string]uint64{f.worker: bond}
			entry := f.entry(t, signed, f.hub.builders[0])
			response, err := NewMsgServerImpl(f.keeper).RecordDispatch(f.ctx, &types.MsgRecordDispatch{SubmitterAddress: f.hub.builders[0], Entries: []*types.DispatchRecordEntryV1{dispatchEntryItem(entry)}})
			require.NoError(t, err)
			if tc.applied {
				require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
				return
			}
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
			state, err := f.keeper.DispatchWinnerIneligible.Get(f.ctx, entry.Accept.DispatchTicketHash)
			require.NoError(t, err)
			require.Equal(t, int32(types.DispatchWinnerIneligibleReasonV1_DISPATCH_WINNER_INELIGIBLE_REASON_V1_BOND_INSUFFICIENT), state.Reason)
		})
	}
}

// The multiple gates both admission modes: under stakeless admission a Worker
// with no bond is refused while k > 0, and admitted (in-flight cap allowing)
// when k = 0. A product that overflows uint64 exceeds every bond.
func TestDispatchWinnerBondRefusalOrderValueMultiple(t *testing.T) {
	bonded := hubtypes.ServiceBondSnapshot{Status: hubtypes.ServiceBondStatusActive, EffectiveActiveBond: 4_000, AvailableBond: 4_000, RequiredTaskLiability: 30}
	unbonded := hubtypes.ServiceBondSnapshot{Status: hubtypes.ServiceBondStatusActive}
	insufficient := types.DispatchWinnerIneligibleReasonV1_DISPATCH_WINNER_INELIGIBLE_REASON_V1_BOND_INSUFFICIENT
	none := types.DispatchWinnerIneligibleReasonV1_DISPATCH_WINNER_INELIGIBLE_REASON_V1_UNSPECIFIED

	require.Equal(t, none, dispatchWinnerBondRefusal(bonded, 1, false, 4, 10, 400))
	require.Equal(t, insufficient, dispatchWinnerBondRefusal(bonded, 1, false, 4, 11, 400))
	require.Equal(t, insufficient, dispatchWinnerBondRefusal(bonded, 1, true, 4, 11, 400), "stakeless admission is gated too")
	require.Equal(t, insufficient, dispatchWinnerBondRefusal(unbonded, 0, true, 4, 1, 400), "no bond serves no order while k > 0")
	require.Equal(t, none, dispatchWinnerBondRefusal(unbonded, 0, true, 4, 1, 0), "k = 0 keeps stakeless admission as before")
	require.Equal(t, insufficient, dispatchWinnerBondRefusal(hubtypes.ServiceBondSnapshot{Status: hubtypes.ServiceBondStatusActive, EffectiveActiveBond: ^uint64(0), AvailableBond: ^uint64(0), RequiredTaskLiability: 1},
		0, false, 4, ^uint64(0)/2, 3), "an overflowing product is above every bond")
	require.False(t, hubtypes.BondBelowOrderMultiple(^uint64(0), ^uint64(0)/uint64(hubtypes.MaxWorkerBondOrderValueMultiple), hubtypes.MaxWorkerBondOrderValueMultiple))
}

// A TIMEOUT attempt of a member whose bond in force is below k x order_value
// (or that has no bond row) is not counted: the Builder skipped it with a
// ticket that timed out unsent because it could not serve the order. A
// TIMEOUT of a member that could have served it is still a reject.
func TestDispatchPerformanceSkipsTimeoutOfUnderBondedMember(t *testing.T) {
	f := newDispatchFixture(t)
	signed := f.signedOrder(t, 0, f.delegateKey)
	value := fixtureOrderValue(t, f, signed)
	under := sdk.AccAddress(bytes.Repeat([]byte{0x31}, 20)).String()
	enough := sdk.AccAddress(bytes.Repeat([]byte{0x32}, 20)).String()
	absent := sdk.AccAddress(bytes.Repeat([]byte{0x33}, 20)).String()
	f.hub.effectiveBonds = map[string]uint64{under: 400*value - 1, enough: 400 * value, f.worker: 400 * value}
	f.hub.noBond = map[string]bool{absent: true}
	timeout := types.DispatchAttemptOutcomeV1_DISPATCH_ATTEMPT_OUTCOME_V1_TIMEOUT
	state := types.DispatchRecordState{RecordedHeight: 130, Rounds: []*types.DispatchRoundV1{{Attempts: []*types.DispatchAttemptV1{
		{Outcome: timeout, Member: &types.CandidateMemberRefV1{OperatorAddress: under}},
		{Outcome: timeout, Member: &types.CandidateMemberRefV1{OperatorAddress: enough}},
		{Outcome: timeout, Member: &types.CandidateMemberRefV1{OperatorAddress: absent}},
		{Outcome: types.DispatchAttemptOutcomeV1_DISPATCH_ATTEMPT_OUTCOME_V1_ACCEPTED, Member: &types.CandidateMemberRefV1{OperatorAddress: f.worker}},
	}}}}
	counts := func(multiple uint32) []hubtypes.DispatchAttemptCount {
		f.hub.quotaTerms.BondOrderValueMultiple = multiple
		f.hub.attemptFacts = nil
		f.keeper.recordDispatchPerformance(f.ctx, state, signed.Order, value, false)
		require.Len(t, f.hub.attemptFacts, 1)
		var out []hubtypes.DispatchAttemptCount
		for _, attempt := range f.hub.attemptFacts[0].Attempts {
			out = append(out, attempt.Count)
		}
		return out
	}
	require.Equal(t, []hubtypes.DispatchAttemptCount{hubtypes.DispatchAttemptUncounted, hubtypes.DispatchAttemptRejected, hubtypes.DispatchAttemptUncounted, hubtypes.DispatchAttemptAccepted}, counts(400))
	require.Equal(t, []hubtypes.DispatchAttemptCount{hubtypes.DispatchAttemptRejected, hubtypes.DispatchAttemptRejected, hubtypes.DispatchAttemptRejected, hubtypes.DispatchAttemptAccepted}, counts(0))
}
