package keeper

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

func TestV1ScheduledPeriodArithmetic(t *testing.T) {
	schedule := types.SettlementPeriodBaseState{Epochs: []types.SettlementPeriodEpochV1{
		{BaseHeight: 0, BasePeriod: 0, PeriodBlocks: 100},
		{BaseHeight: 251, BasePeriod: 5, PeriodBlocks: 50},
	}}
	for _, tc := range []struct{ height, period, closeHeight uint64 }{
		{0, 0, 100}, {99, 0, 100}, {100, 1, 200}, {250, 2, 300},
		{251, 5, 301}, {300, 5, 301}, {301, 6, 351}, {1_000, 19, 1_001},
	} {
		period, closeHeight, ok := v1ScheduledPeriod(schedule, tc.height)
		require.True(t, ok)
		require.Equal(t, tc.period, period, "height %d", tc.height)
		require.Equal(t, tc.closeHeight, closeHeight, "height %d", tc.height)
	}
	_, _, ok := v1ScheduledPeriod(types.SettlementPeriodBaseState{}, 10)
	require.False(t, ok)
	_, _, ok = v1ScheduledPeriod(types.SettlementPeriodBaseState{Epochs: []types.SettlementPeriodEpochV1{{BaseHeight: 50, BasePeriod: 1, PeriodBlocks: 10}}}, 49)
	require.False(t, ok, "a height before the first segment belongs to none")
}

// A body that does not enable V1 keeps height / length, whatever the schedule holds.
func TestV1SettlementPeriodIsThePreV1RuleWhenV1IsOff(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	require.NoError(t, f.keeper.V1.PeriodBase.Set(f.ctx, types.SettlementPeriodBaseState{Epochs: []types.SettlementPeriodEpochV1{{BaseHeight: 0, BasePeriod: 900, PeriodBlocks: 7}}}))
	legacy := types.DefaultTaskParams()
	legacy.Verification.BatchSettlementPeriodBlocks = 100
	for _, height := range []uint64{0, 1, 99, 100, 12_345} {
		period, closeHeight, ok, scheduled, err := f.keeper.settlementPeriodAt(f.ctx, height, legacy)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, scheduled)
		require.Equal(t, height/100, period)
		require.Equal(t, (height/100+1)*100, closeHeight)
	}
	legacy.Verification.BatchSettlementPeriodBlocks = 0
	_, _, ok, _, err := f.keeper.settlementPeriodAt(f.ctx, 500, legacy)
	require.NoError(t, err)
	require.False(t, ok)
}

func (f *v1Fixture) closeRows(t *testing.T) []collections.Triple[uint64, types.AddrKey, uint64] {
	t.Helper()
	var rows []collections.Triple[uint64, types.AddrKey, uint64]
	iter, err := f.keeper.WorkerBatchCloseIndex.Iterate(f.ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		require.NoError(t, err)
		rows = append(rows, key)
	}
	return rows
}

// Switching V1 on, and changing the period length under it, opens a segment
// whose first period is above every period number in use anywhere: no batch,
// quota or brake row of an earlier period is ever met again.
func TestV1ScheduleChangeNeverReusesAPeriodNumber(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	worker := f.workerKey(t)
	// A chain that ran without V1 at a period length of 100: an open batch of
	// period 4, rows of far higher period numbers elsewhere.
	require.NoError(t, f.keeper.V1.PeriodBase.Remove(f.ctx))
	legacy := types.DefaultTaskParams()
	legacy.Verification.BatchSettlementPeriodBlocks = 100
	require.NoError(t, f.keeper.Params.Set(f.ctx, legacy))
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(450), bytes32(0x01), f.worker, 450, legacy))
	require.Equal(t, []collections.Triple[uint64, types.AddrKey, uint64]{collections.Join3(uint64(500), worker, uint64(4))}, f.closeRows(t))
	batch, err := f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(4)))
	require.NoError(t, err)
	require.Zero(t, batch.CloseHeight, "a pre-V1 batch carries no close height")
	require.NoError(t, f.keeper.WorkerBatch.Set(f.ctx, collections.Join(worker, uint64(77)), types.WorkerBatchState{
		OperatorAddress: f.worker, Period: 77, Status: types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_SETTLED,
		WorkerDue: shared.NewAmount(0), ForfeitedAmount: shared.NewAmount(0),
	}))
	require.NoError(t, f.keeper.AnchorBrake.Set(f.ctx, collections.Join(types.Hash32Key(bytes32(0x6d)), uint64(90)), types.AnchorBrakeState{ModelId: bytes32(0x6d), Period: 90}))
	f.st.maxQuotaPeriod = 120

	// V1 is switched on at height 460 with a period length of 1000.
	next := f.v1Params
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(460), legacy, next, 460))
	require.NoError(t, f.keeper.Params.Set(f.ctx, next))
	schedule, err := f.keeper.V1.PeriodBase.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, []types.SettlementPeriodEpochV1{{BaseHeight: 461, BasePeriod: 121, PeriodBlocks: v1PeriodBlocks}}, schedule.Epochs)

	// The batch that was open under the old numbering closes now.
	require.Equal(t, []collections.Triple[uint64, types.AddrKey, uint64]{collections.Join3(uint64(460), worker, uint64(4))}, f.closeRows(t))
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(4)))
	require.NoError(t, err)
	require.Equal(t, uint64(460), batch.CloseHeight)

	// Nothing is dispatched under V1 in the block of the change.
	err = f.keeper.joinWorkerBatch(f.at(460), bytes32(0x02), f.worker, 460, next)
	require.ErrorContains(t, err, "starts with the next block")
	// From the next block on: period 121, closing one period length later.
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(461), bytes32(0x03), f.worker, 461, next))
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(121)))
	require.NoError(t, err)
	require.Equal(t, 461+v1PeriodBlocks, batch.CloseHeight)
	require.Equal(t, batchOpen, batch.Status)
	period, ok, err := f.keeper.CurrentWorkerSettlementPeriod(f.at(int64(461+v1PeriodBlocks)), 461+v1PeriodBlocks)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(122), period)

	// A parameter update that leaves the length alone opens no segment.
	same := next
	same.Verification.MaxDrawsPerBlock = 64
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(3_000), next, same, 3_000))
	schedule, _ = f.keeper.V1.PeriodBase.Get(f.ctx)
	require.Len(t, schedule.Epochs, 1)

	// The length is shortened at 3000 (period 123 runs), then set back at 3100.
	shorter := same
	shorter.Verification.BatchSettlementPeriodBlocks = 10
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(3_000), same, shorter, 3_000))
	back := shorter
	back.Verification.BatchSettlementPeriodBlocks = v1PeriodBlocks
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(3_100), shorter, back, 3_100))
	schedule, _ = f.keeper.V1.PeriodBase.Get(f.ctx)
	require.Len(t, schedule.Epochs, 3)
	require.NoError(t, types.ValidateV1Genesis(types.GenesisState{SettlementPeriodBase: &schedule}))
	require.Equal(t, uint64(3_001), schedule.Epochs[1].BaseHeight)
	require.Greater(t, schedule.Epochs[1].BasePeriod, uint64(123))
	// Period numbers only ever rise with the height, and a new segment never
	// starts at or below a number handed out before it.
	previous := uint64(0)
	for height := uint64(461); height <= 6_000; height++ {
		period, _, ok := v1ScheduledPeriod(schedule, height)
		require.True(t, ok)
		require.GreaterOrEqual(t, period, previous, "height %d", height)
		previous = period
	}
	for index := 1; index < len(schedule.Epochs); index++ {
		last, _, ok := v1ScheduledPeriod(types.SettlementPeriodBaseState{Epochs: schedule.Epochs[:index]}, schedule.Epochs[index].BaseHeight-1)
		require.True(t, ok)
		require.Greater(t, schedule.Epochs[index].BasePeriod, last)
		require.Greater(t, schedule.Epochs[index].BasePeriod, uint64(120), "and above every stored row")
	}

	// Two changes in one block leave one segment for that block.
	twice := back
	twice.Verification.BatchSettlementPeriodBlocks = 20
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(7_000), back, twice, 7_000))
	thrice := twice
	thrice.Verification.BatchSettlementPeriodBlocks = 30
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(7_000), twice, thrice, 7_000))
	schedule, _ = f.keeper.V1.PeriodBase.Get(f.ctx)
	require.Len(t, schedule.Epochs, 4)
	require.Equal(t, uint64(30), schedule.Epochs[3].PeriodBlocks)
	require.NoError(t, types.ValidateV1Genesis(types.GenesisState{SettlementPeriodBase: &schedule}))
}

// The schedule is bounded.
func TestV1ScheduleIsBounded(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	current := f.v1Params
	for index := 1; index < v1MaxSettlementSegments; index++ {
		next := current
		next.Verification.BatchSettlementPeriodBlocks = current.Verification.BatchSettlementPeriodBlocks + 1
		height := uint64(index) * 5_000
		require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(int64(height)), current, next, height))
		current = next
	}
	next := current
	next.Verification.BatchSettlementPeriodBlocks++
	require.ErrorContains(t, f.keeper.v1OnParamsUpdate(f.at(900_000), current, next, 900_000), "segments")
}

// An imported batch that carries a close height is closed at that height, not
// at period * length + length.
func TestV1BatchCloseHeightSurvivesImport(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	genesis := types.GenesisState{Params: f.v1Params, WorkerBatches: []types.WorkerBatchState{
		{OperatorAddress: f.worker, Period: 121, Status: batchOpen, CloseHeight: 1_461, WorkerDue: shared.NewAmount(0), ForfeitedAmount: shared.NewAmount(0)},
		{OperatorAddress: f.worker, Period: 3, Status: batchOpen, WorkerDue: shared.NewAmount(0), ForfeitedAmount: shared.NewAmount(0)},
	}}
	require.NoError(t, f.keeper.rebuildWorkerBatchIndexes(f.ctx, genesis))
	worker := f.workerKey(t)
	require.ElementsMatch(t, []collections.Triple[uint64, types.AddrKey, uint64]{
		collections.Join3(uint64(1_461), worker, uint64(121)),
		collections.Join3(uint64(4*v1PeriodBlocks), worker, uint64(3)),
	}, f.closeRows(t))
}

// A chain that starts with V1 on gets a schedule that continues height /
// length from height zero.
func TestV1GenesisWithV1OnStartsTheSchedule(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000, false)
	params := types.DefaultTaskParams().WithV1Recommended(2)
	require.NoError(t, f.keeper.initV1Genesis(f.ctx, types.GenesisState{Params: params}))
	schedule, err := f.keeper.V1.PeriodBase.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, []types.SettlementPeriodEpochV1{{PeriodBlocks: types.RecommendedV1BatchSettlementPeriodBlocks}}, schedule.Epochs)
	period, closeHeight, ok, scheduled, err := f.keeper.settlementPeriodAt(f.ctx, 400_000, params)
	require.NoError(t, err)
	require.True(t, ok && scheduled)
	require.Equal(t, uint64(2), period)
	require.Equal(t, uint64(518_400), closeHeight)

	off := newAnchorOnlyFixture(t, 1_000_000, false)
	require.NoError(t, off.keeper.initV1Genesis(off.ctx, types.GenesisState{Params: types.DefaultTaskParams()}))
	_, err = off.keeper.V1.PeriodBase.Get(off.ctx)
	require.True(t, errIsNotFound(err), "no schedule on a chain without V1")
}
