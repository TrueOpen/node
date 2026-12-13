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
		require.False(t, scheduled, "a body below schema version 3 never reads the schedule")
		require.Equal(t, height/100, period)
		require.Equal(t, (height/100+1)*100, closeHeight)
	}
	legacy.Verification.BatchSettlementPeriodBlocks = 0
	_, _, ok, _, err := f.keeper.settlementPeriodAt(f.ctx, 500, legacy)
	require.NoError(t, err)
	require.False(t, ok)
	// A schema version 3 body without a schedule (V1 never switched on) is
	// numbered by height / length too.
	require.NoError(t, f.keeper.V1.PeriodBase.Remove(f.ctx))
	off := f.v1Params
	off.Verification.V1ProtocolEnabled = false
	period, _, ok, scheduled, err := f.keeper.settlementPeriodAt(f.ctx, 2_500, off)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, scheduled)
	require.Equal(t, uint64(2), period)
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(2_500), off, off, 2_500))
	longer := off
	longer.Verification.BatchSettlementPeriodBlocks++
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(2_500), off, longer, 2_500))
	_, err = f.keeper.V1.PeriodBase.Get(f.ctx)
	require.True(t, errIsNotFound(err), "a chain that never switched V1 on gets no schedule")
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

// Switching V1 on, and changing the period length afterwards, opens a segment
// whose first period is above every period number in use anywhere: no batch,
// quota or brake row of an earlier period is ever met again. The segment
// applies from the block of the change.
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
	require.Equal(t, []types.SettlementPeriodEpochV1{{BaseHeight: 460, BasePeriod: 121, PeriodBlocks: v1PeriodBlocks}}, schedule.Epochs)

	// The batch that was open under the old numbering closes now.
	require.Equal(t, []collections.Triple[uint64, types.AddrKey, uint64]{collections.Join3(uint64(460), worker, uint64(4))}, f.closeRows(t))
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(4)))
	require.NoError(t, err)
	require.Equal(t, uint64(460), batch.CloseHeight)

	// A dispatch recorded later in the same block is accepted and numbered by
	// the new segment: nothing is refused in the block of the change.
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(460), bytes32(0x03), f.worker, 460, next))
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(121)))
	require.NoError(t, err)
	require.Equal(t, 460+v1PeriodBlocks, batch.CloseHeight)
	require.Equal(t, batchOpen, batch.Status)
	period, ok, err := f.keeper.CurrentWorkerSettlementPeriod(f.at(int64(460+v1PeriodBlocks)), 460+v1PeriodBlocks)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(122), period)

	// The task recorded before the change, in the same block or earlier, keeps
	// the number it was recorded under: it is read from its membership, not
	// recomputed from its record height.
	recorded, ok, err := f.keeper.taskSettlementPeriod(f.ctx, bytes32(0x01), 460, next)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(4), recorded)
	recorded, _, err = f.keeper.taskSettlementPeriod(f.ctx, bytes32(0x03), 460, next)
	require.NoError(t, err)
	require.Equal(t, uint64(121), recorded)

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
	require.Equal(t, types.SettlementPeriodEpochV1{BaseHeight: 3_000, BasePeriod: 124, PeriodBlocks: 10}, schedule.Epochs[1])
	require.Equal(t, types.SettlementPeriodEpochV1{BaseHeight: 3_100, BasePeriod: 135, PeriodBlocks: v1PeriodBlocks}, schedule.Epochs[2])
	// Period numbers only ever rise with the height.
	previous := uint64(0)
	for height := uint64(460); height <= 6_000; height++ {
		period, _, ok := v1ScheduledPeriod(schedule, height)
		require.True(t, ok)
		require.GreaterOrEqual(t, period, previous, "height %d", height)
		previous = period
	}

	// Two changes in one block: both segments are kept, the later applies, and
	// its first period is above what the earlier one handed out in between.
	twice := back
	twice.Verification.BatchSettlementPeriodBlocks = 20
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(7_000), back, twice, 7_000))
	require.NoError(t, f.keeper.Params.Set(f.ctx, twice))
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(7_000), bytes32(0x04), f.worker, 7_000, twice))
	between, _, err := f.keeper.taskSettlementPeriod(f.ctx, bytes32(0x04), 7_000, twice)
	require.NoError(t, err)
	thrice := twice
	thrice.Verification.BatchSettlementPeriodBlocks = 30
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(7_000), twice, thrice, 7_000))
	require.NoError(t, f.keeper.Params.Set(f.ctx, thrice))
	schedule, _ = f.keeper.V1.PeriodBase.Get(f.ctx)
	require.Len(t, schedule.Epochs, 5)
	require.Equal(t, uint64(7_000), schedule.Epochs[3].BaseHeight)
	require.Equal(t, uint64(7_000), schedule.Epochs[4].BaseHeight)
	require.Equal(t, uint64(30), schedule.Epochs[4].PeriodBlocks)
	require.Greater(t, schedule.Epochs[4].BasePeriod, between)
	require.NoError(t, types.ValidateV1Genesis(types.GenesisState{SettlementPeriodBase: &schedule}))
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(7_000), bytes32(0x05), f.worker, 7_000, thrice))
	after, _, err := f.keeper.taskSettlementPeriod(f.ctx, bytes32(0x05), 7_000, thrice)
	require.NoError(t, err)
	require.Equal(t, schedule.Epochs[4].BasePeriod, after)
	still, _, err := f.keeper.taskSettlementPeriod(f.ctx, bytes32(0x04), 7_000, thrice)
	require.NoError(t, err)
	require.Equal(t, between, still)
}

// Once a schedule exists it stays in force when V1 is switched off: a task
// dispatched afterwards is numbered by the schedule and never joins a batch of
// an earlier period, paid or forfeited, that height / length would name.
func TestV1ScheduleStaysInForceAfterV1IsSwitchedOff(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	worker := f.workerKey(t)
	// A chain with batch settlement at 1000 blocks before V1: periods 0..2
	// under height / length. V1 is switched on at 2500: period 2 runs.
	require.NoError(t, f.keeper.V1.PeriodBase.Remove(f.ctx))
	legacy := types.DefaultTaskParamsV2()
	legacy.Verification.BatchSettlementPeriodBlocks = v1PeriodBlocks
	require.NoError(t, f.keeper.Params.Set(f.ctx, legacy))
	on := f.v1Params
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(2_500), legacy, on, 2_500))
	require.NoError(t, f.keeper.Params.Set(f.ctx, on))
	// Under V1 the period of height 2500 is 3: one above height / length.
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(2_500), bytes32(0x01), f.worker, 2_500, on))
	first, _, err := f.keeper.taskSettlementPeriod(f.ctx, bytes32(0x01), 2_500, on)
	require.NoError(t, err)
	require.Equal(t, uint64(3), first)
	// That batch is paid; the next one, period 4 (heights 3500..4499), is forfeited.
	for period, status := range map[uint64]types.WorkerBatchStatusV1{
		3: types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_SETTLED,
		4: types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_FORFEITED_CHEAT,
	} {
		require.NoError(t, f.keeper.WorkerBatch.Set(f.ctx, collections.Join(worker, period), types.WorkerBatchState{
			OperatorAddress: f.worker, Period: period, Status: status, TaskCount: 1,
			WorkerDue: shared.NewAmount(0), ForfeitedAmount: shared.NewAmount(0),
		}))
	}

	// Governance switches V1 off at 4600. height / length would now give
	// period 4, the forfeited batch; at 3600 it gave 3, the paid one.
	off := on
	off.Verification.V1ProtocolEnabled = false
	require.NoError(t, off.Validate())
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(4_600), on, off, 4_600))
	require.NoError(t, f.keeper.Params.Set(f.ctx, off))
	require.Equal(t, uint64(4), uint64(4_600)/v1PeriodBlocks)
	period, closeHeight, ok, scheduled, err := f.keeper.settlementPeriodAt(f.ctx, 4_600, off)
	require.NoError(t, err)
	require.True(t, ok && scheduled, "the schedule is still read with V1 off")
	require.Equal(t, uint64(5), period)
	require.Equal(t, uint64(5_500), closeHeight)
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(4_600), bytes32(0x02), f.worker, 4_600, off))
	joined, err := f.keeper.WorkerBatchTask.Get(f.ctx, bytes32(0x02))
	require.NoError(t, err)
	require.Equal(t, uint64(5), joined.Period, "the new task is in a batch of its own period")
	for period, want := range map[uint64]uint32{3: 1, 4: 1} {
		batch, err := f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, period))
		require.NoError(t, err)
		require.Equal(t, want, batch.TaskCount, "the ended batch of period %d took no new task", period)
	}
	fresh, err := f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(5)))
	require.NoError(t, err)
	require.Equal(t, batchOpen, fresh.Status)
	require.Equal(t, uint64(5_500), fresh.CloseHeight)

	// A change of the length while V1 is off opens a segment as well.
	longer := off
	longer.Verification.BatchSettlementPeriodBlocks = 2 * v1PeriodBlocks
	require.NoError(t, f.keeper.v1OnParamsUpdate(f.at(4_700), off, longer, 4_700))
	schedule, err := f.keeper.V1.PeriodBase.Get(f.ctx)
	require.NoError(t, err)
	require.Len(t, schedule.Epochs, 2)
	require.Equal(t, types.SettlementPeriodEpochV1{BaseHeight: 4_700, BasePeriod: 6, PeriodBlocks: 2 * v1PeriodBlocks}, schedule.Epochs[1])
}

// Under the schedule a batch found under the period's number but closing at
// another height is not the period's batch, and takes no task. Under V1 the
// running period's own batch takes tasks only while it is open; with V1 off it
// takes them whatever its status, as it always did.
func TestV1BatchOfAnotherPeriodTakesNoTask(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	worker := f.workerKey(t)
	// Height 750 is period 0 of the fixture's schedule, closing at 1000.
	for name, batch := range map[string]types.WorkerBatchState{
		"a pre-schedule batch":          {Status: types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_SETTLED},
		"a batch of another segment":    {Status: types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_FORFEITED_CHEAT, CloseHeight: 400},
		"an open batch closing earlier": {Status: batchOpen, CloseHeight: 999},
	} {
		batch.OperatorAddress, batch.Period, batch.TaskCount = f.worker, 0, 3
		batch.WorkerDue, batch.ForfeitedAmount = shared.NewAmount(0), shared.NewAmount(0)
		require.NoError(t, f.keeper.WorkerBatch.Set(f.ctx, collections.Join(worker, uint64(0)), batch))
		err := f.keeper.joinWorkerBatch(f.at(750), bytes32(0x09), f.worker, 750, f.v1Params)
		require.ErrorContains(t, err, "belongs to an earlier period", name)
		member, err := f.keeper.WorkerBatchTask.Has(f.ctx, bytes32(0x09))
		require.NoError(t, err)
		require.False(t, member, name)
	}
	// Under V1 the running period's own batch takes no task once it is no
	// longer open: forfeited mid-period, a later task would earn its Worker
	// nothing although the user pays for it.
	for _, status := range []types.WorkerBatchStatusV1{
		types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_FORFEITED_CHEAT,
		types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_FORFEITED_TIMEOUT,
		types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_CLOSING,
		types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_SETTLED,
	} {
		require.NoError(t, f.keeper.WorkerBatch.Set(f.ctx, collections.Join(worker, uint64(0)), types.WorkerBatchState{
			OperatorAddress: f.worker, Period: 0, Status: status, TaskCount: 3,
			CloseHeight: v1PeriodBlocks, WorkerDue: shared.NewAmount(0), ForfeitedAmount: shared.NewAmount(0),
		}))
		err := f.keeper.joinWorkerBatch(f.at(750), bytes32(0x09), f.worker, 750, f.v1Params)
		require.ErrorContains(t, err, "no longer open", status.String())
		batch, err := f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(0)))
		require.NoError(t, err)
		require.Equal(t, uint32(3), batch.TaskCount)
	}
	// The open batch of the running period takes it.
	require.NoError(t, f.keeper.WorkerBatch.Set(f.ctx, collections.Join(worker, uint64(0)), types.WorkerBatchState{
		OperatorAddress: f.worker, Period: 0, Status: batchOpen, TaskCount: 3,
		CloseHeight: v1PeriodBlocks, WorkerDue: shared.NewAmount(0), ForfeitedAmount: shared.NewAmount(0),
	}))
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(750), bytes32(0x09), f.worker, 750, f.v1Params))
	batch, err := f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(0)))
	require.NoError(t, err)
	require.Equal(t, uint32(4), batch.TaskCount)

	// With V1 switched off (the schedule stays), the running period's
	// forfeited batch still takes the period's later tasks, as before V1.
	off := f.v1Params
	off.Verification.V1ProtocolEnabled = false
	require.NoError(t, f.keeper.WorkerBatch.Set(f.ctx, collections.Join(worker, uint64(0)), types.WorkerBatchState{
		OperatorAddress: f.worker, Period: 0, Status: types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_FORFEITED_CHEAT, TaskCount: 3,
		CloseHeight: v1PeriodBlocks, WorkerDue: shared.NewAmount(0), ForfeitedAmount: shared.NewAmount(0),
	}))
	require.NoError(t, f.keeper.joinWorkerBatch(f.at(750), bytes32(0x0a), f.worker, 750, off))
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, collections.Join(worker, uint64(0)))
	require.NoError(t, err)
	require.Equal(t, uint32(4), batch.TaskCount)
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
	requireV1Wired(t, f.keeper)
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
