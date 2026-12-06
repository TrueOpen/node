package types

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// A fee rule 3 settlement row agrees with its task: while the budget exists,
// payees and rates equal its snapshot and neither fee exceeds its maximum; the
// maintenance is the Worker's, the Verifiers' and the unpaid seats', counted
// only while no cleanup cursor has begun removing the payout rows. Fee rule 2
// rows are not judged by these rules.
func TestFeeRule3SettlementCrossChecks(t *testing.T) {
	id := bytes.Repeat([]byte{0x22}, Hash32Len)
	tid := hex.EncodeToString(id)
	build := func() (GenesisState, map[string]uint64) {
		return GenesisState{
			TaskBudgets: []TaskBudgetState{{
				TaskId: id, RoutingFeeBpsSnapshot: 30, ModelRevenueBpsSnapshot: 500,
				RoutingFeeMax: shared.NewAmount(3), ModelRevenueMax: shared.NewAmount(50),
				RoutingFeePayee: "routing", ModelRevenuePayee: "model",
			}},
			TaskSettlements: []TaskSettlementState{{
				TaskId: id, FeeRuleVersion: TaskFeeRuleVersionV3,
				RoutingFeeBps: 30, RoutingFeePayee: "routing", RoutingFee: shared.NewAmount(3),
				ModelRevenueBps: 500, ModelRevenuePayee: "model", ModelRevenue: shared.NewAmount(50),
				WorkerMaintenance: shared.NewAmount(5), UnpaidSeatTotal: shared.NewAmount(2), MaintenanceFee: shared.NewAmount(8),
			}},
		}, map[string]uint64{tid: 1}
	}
	gs, payouts := build()
	require.NoError(t, validateFeeRule3Settlements(gs, payouts))

	for name, tc := range map[string]struct {
		edit func(*GenesisState, map[string]uint64)
		err  string
	}{
		"routing payee differs": {func(gs *GenesisState, _ map[string]uint64) { gs.TaskSettlements[0].RoutingFeePayee = "other" }, "budget snapshot"},
		"model rate differs":    {func(gs *GenesisState, _ map[string]uint64) { gs.TaskSettlements[0].ModelRevenueBps = 499 }, "budget snapshot"},
		"routing fee above its maximum": {func(gs *GenesisState, _ map[string]uint64) {
			gs.TaskSettlements[0].RoutingFee = shared.NewAmount(4)
		}, "routing_fee exceeds"},
		"model revenue above its maximum": {func(gs *GenesisState, _ map[string]uint64) {
			gs.TaskSettlements[0].ModelRevenue = shared.NewAmount(51)
		}, "model_revenue exceeds"},
		"maintenance misses a seat": {func(gs *GenesisState, _ map[string]uint64) {
			gs.TaskSettlements[0].MaintenanceFee = shared.NewAmount(7)
		}, "maintenance_fee"},
		"maintenance misses a Verifier": {func(_ *GenesisState, payouts map[string]uint64) { delete(payouts, tid) }, "maintenance_fee"},
	} {
		gs, payouts := build()
		tc.edit(&gs, payouts)
		require.ErrorContains(t, validateFeeRule3Settlements(gs, payouts), tc.err, name)
	}

	// Payout rows are removed before the settlement row: while the task is
	// being compacted its maintenance is not recounted.
	gs, payouts = build()
	delete(payouts, tid)
	gs.TaskCleanupCursors = []TaskCleanupCursorState{{TaskId: id}}
	require.NoError(t, validateFeeRule3Settlements(gs, payouts))
	// Without the budget only the maintenance is checked.
	gs, payouts = build()
	gs.TaskBudgets = nil
	gs.TaskSettlements[0].RoutingFeePayee = "other"
	require.NoError(t, validateFeeRule3Settlements(gs, payouts))
	// A fee rule 2 row is left to the fee rule 2 checks.
	gs, payouts = build()
	gs.TaskSettlements[0].FeeRuleVersion = TaskFeeRuleVersionV2
	gs.TaskSettlements[0].MaintenanceFee = shared.NewAmount(0)
	require.NoError(t, validateFeeRule3Settlements(gs, payouts))
}
