package types_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func TestPerformanceDay(t *testing.T) {
	base := types.PerformanceDayBaseState{BaseHeight: 1_000, BaseDay: 40}
	cases := []struct {
		name   string
		height uint64
		blocks uint64
		day    uint64
		ok     bool
	}{
		{"base height is the base day", 1_000, 100, 40, true},
		{"last block of the base day", 1_099, 100, 40, true},
		{"next day", 1_100, 100, 41, true},
		{"height before the base", 999, 100, 0, false},
		{"zero day length", 1_000, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			day, err := types.PerformanceDay(tc.height, base, tc.blocks)
			require.Equal(t, tc.ok, err == nil, "err=%v", err)
			require.Equal(t, tc.day, day)
		})
	}
}

func TestNextPerformanceDayBaseOnADayBoundaryKeepsTheDay(t *testing.T) {
	cases := []struct {
		name   string
		base   types.PerformanceDayBaseState
		height uint64
		want   types.PerformanceDayBaseState
	}{
		{"first block of day 3", types.PerformanceDayBaseState{}, 300, types.PerformanceDayBaseState{BaseHeight: 300, BaseDay: 3}},
		{"second change in the same block", types.PerformanceDayBaseState{BaseHeight: 300, BaseDay: 3}, 300, types.PerformanceDayBaseState{BaseHeight: 300, BaseDay: 3}},
		{"boundary counted from a moved base", types.PerformanceDayBaseState{BaseHeight: 250, BaseDay: 3}, 450, types.PerformanceDayBaseState{BaseHeight: 450, BaseDay: 5}},
		{"last block of a day starts the next", types.PerformanceDayBaseState{}, 299, types.PerformanceDayBaseState{BaseHeight: 299, BaseDay: 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next, err := types.NextPerformanceDayBase(tc.height, tc.base, 100)
			require.NoError(t, err)
			require.Equal(t, tc.want, next)
			day, err := types.PerformanceDay(tc.height, next, 10)
			require.NoError(t, err)
			require.Equal(t, tc.want.BaseDay, day)
		})
	}
}

func TestNextPerformanceDayBaseKeepsDaysContinuous(t *testing.T) {
	base := types.PerformanceDayBaseState{BaseHeight: 0, BaseDay: 0}
	// Day 2 under 100-block days ends at 299; a change at 250 starts day 3.
	next, err := types.NextPerformanceDayBase(250, base, 100)
	require.NoError(t, err)
	require.Equal(t, types.PerformanceDayBaseState{BaseHeight: 250, BaseDay: 3}, next)
	cases := []struct {
		height uint64
		day    uint64
	}{{250, 3}, {259, 3}, {260, 4}, {350, 13}}
	for _, tc := range cases {
		day, err := types.PerformanceDay(tc.height, next, 10)
		require.NoError(t, err)
		require.Equal(t, tc.day, day, "height %d", tc.height)
	}
}

func TestPerformanceCounterWindow(t *testing.T) {
	bucket := bytes.Repeat([]byte{7}, 32)
	cases := []struct {
		name  string
		write func(*types.PerformanceCounterState)
		today uint64
		want  types.PerformanceWindow
	}{
		{
			name: "dispatches and rejects inside seven days",
			write: func(c *types.PerformanceCounterState) {
				c.AddDispatch(10, false)
				c.AddDispatch(12, true)
				c.AddReject(16)
			},
			today: 16,
			want:  types.PerformanceWindow{Dispatched: 2, Rejected: 2},
		},
		{
			name: "a day seven days back drops out",
			write: func(c *types.PerformanceCounterState) {
				c.AddDispatch(10, true)
				c.AddDispatch(16, false)
			},
			today: 17,
			want:  types.PerformanceWindow{Dispatched: 1},
		},
		{
			name: "a reused slot forgets its old day",
			write: func(c *types.PerformanceCounterState) {
				c.AddDispatch(3, true)
				c.AddDispatch(10, false)
			},
			today: 10,
			want:  types.PerformanceWindow{Dispatched: 1},
		},
		{
			name: "a revoked reject takes its dispatch with it",
			write: func(c *types.PerformanceCounterState) {
				c.AddDispatch(10, true)
				c.AddDispatch(10, false)
				c.RevokeReject(10)
				c.RevokeReject(10)
			},
			today: 10,
			want:  types.PerformanceWindow{Dispatched: 1},
		},
		{
			name: "verifier reliability keeps thirty days",
			write: func(c *types.PerformanceCounterState) {
				c.AddWindow(30, true)
				c.AddWindow(31, false)
				require.NoError(t, c.AddSelection(5, true))
				require.NoError(t, c.AddSelection(31, false))
			},
			today: 34,
			want:  types.PerformanceWindow{Windowed: 2, Handraised: 1, Selected: 2, Reliable: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := types.NewPerformanceCounter("op", bucket, shared.Duty_DUTY_VERIFIER)
			tc.write(&c)
			require.NoError(t, c.Validate(tc.today))
			require.Equal(t, tc.want, c.Window(tc.today))
		})
	}
}

func TestWorkerCounterHasNoReliability(t *testing.T) {
	c := types.NewPerformanceCounter("op", bytes.Repeat([]byte{1}, 32), shared.Duty_DUTY_WORKER)
	require.Error(t, c.AddSelection(1, true))
}

func TestEffectiveWeeks(t *testing.T) {
	cases := []struct {
		name    string
		settled []uint64 // days of settlements
		today   uint64
		want    uint32
	}{
		{"open week below the threshold", []uint64{0, 1}, 3, 0},
		{"a full week counts once it closed", []uint64{0, 1, 2}, 7, 1},
		{"a full week counts when the next settlement rolls it", []uint64{0, 1, 2, 8}, 8, 1},
		{"a thin week does not count", []uint64{0, 1, 8, 9, 10}, 15, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := types.NewPerformanceCounter("op", bytes.Repeat([]byte{1}, 32), shared.Duty_DUTY_WORKER)
			for _, day := range tc.settled {
				c.AddSettled(day, 3, 0, false)
			}
			require.Equal(t, tc.want, c.EffectiveWeeksAt(tc.today, 3))
		})
	}
}

func TestComputePerformanceScores(t *testing.T) {
	params := types.DefaultDispatchWeightParams()
	bucket := bytes.Repeat([]byte{3}, 32)
	worker := func(dispatched, rejected, settled int, speed uint64) types.PerformanceCounterState {
		c := types.NewPerformanceCounter("op", bucket, shared.Duty_DUTY_WORKER)
		for i := 0; i < dispatched; i++ {
			c.AddDispatch(100, i < rejected)
		}
		for i := 0; i < settled; i++ {
			c.AddSettled(100, params.EffectiveWeekMinSettled, speed, true)
		}
		return c
	}
	cases := []struct {
		name    string
		counter types.PerformanceCounterState
		ref     types.BucketReference
		ratios  [4]uint32
	}{
		{
			// No history and an empty bucket score every item full but
			// seniority.
			name: "new worker", counter: worker(0, 0, 0, 0),
			ratios: [4]uint32{1_000_000, 1_000_000, 1_000_000, 0},
		},
		{
			// 10 rejects over 80 dispatches smoothed by 20: 1e6 - 100_000.
			name: "reject rate is smoothed", counter: worker(80, 10, 0, 0),
			ratios: [4]uint32{900_000, 1_000_000, 1_000_000, 0},
		},
		{
			// Half the per-member average volume; twice the bucket speed
			// smoothed over 100 prior orders at the average.
			name:    "volume and speed against the bucket",
			counter: worker(0, 0, 100, 4_000),
			ref:     types.BucketReference{Settled: 2_000, SpeedSum: 2_000 * 100, SpeedCount: 100, PreviousMembers: 10},
			ratios:  [4]uint32{1_000_000, 666_666, 500_000, 0},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := types.ComputePerformanceScores(types.PerformanceScoreInputs{Params: params, Today: 100, Reference: tc.ref, Counter: tc.counter})
			require.NoError(t, err)
			require.Equal(t, tc.ratios, got.ItemRatiosPPM)
			var sum uint64
			weights := [4]uint32{params.WorkerRejectWeightPpm, params.WorkerSpeedWeightPpm, params.WorkerVolumeWeightPpm, params.WorkerSeniorityWeightPpm}
			for i, ratio := range tc.ratios {
				item := types.ScoreItem(params.ScoreFloorPpm, ratio)
				require.Equal(t, item, got.ItemScoresPPM[i])
				sum += uint64(weights[i]) * uint64(item)
			}
			require.Equal(t, uint32(sum/1_000_000), got.ScorePPM)
			// Under the newbie count the adjusted score is full.
			require.Equal(t, uint32(1_000_000), got.AdjustedPPM)
		})
	}
}

func TestScoreItem(t *testing.T) {
	cases := []struct {
		floor, ratio, want uint32
	}{
		{200_000, 0, 200_000}, {200_000, 1_000_000, 1_000_000}, {200_000, 500_000, 600_000}, {200_000, 2_000_000, 1_000_000},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, types.ScoreItem(tc.floor, tc.ratio))
	}
}

func TestPenaltyLifecycle(t *testing.T) {
	params := types.DefaultDispatchWeightParams()
	params.RecoveryJailUnits, params.RecoveryCheatUnits = 3, 5
	base := types.PenaltyState{SchemaVersion: types.PenaltyStateSchemaVersionV1, OperatorAddress: "op", Duty: shared.Duty_DUTY_WORKER}
	type step struct {
		event   types.PenaltyEventKind // zero = recovery
		units   uint32
		factor  uint32
		changed bool
	}
	cases := []struct {
		name  string
		steps []step
	}{
		{"jail tiers deepen and cap", []step{
			{event: types.PenaltyEventJail, factor: params.PenaltyJailTier1Ppm},
			{event: types.PenaltyEventJail, factor: params.PenaltyJailTier2Ppm},
			{event: types.PenaltyEventJail, factor: params.PenaltyJailTier3Ppm},
			{event: types.PenaltyEventJail, factor: params.PenaltyJailTier3Ppm},
		}},
		{"cheat takes the lower factor", []step{
			{event: types.PenaltyEventJail, factor: params.PenaltyJailTier1Ppm},
			{event: types.PenaltyEventCheat, factor: params.PenaltyCheatPpm},
		}},
		{"recovery steps one tier at a time", []step{
			{event: types.PenaltyEventJail},
			{event: types.PenaltyEventJail, factor: params.PenaltyJailTier2Ppm},
			{units: 2, factor: params.PenaltyJailTier2Ppm},
			{units: 1, factor: params.PenaltyJailTier1Ppm, changed: true},
			{units: 3, factor: 1_000_000, changed: true},
		}},
		{"a fault restarts recovery", []step{
			{event: types.PenaltyEventCheat},
			{units: 4, factor: params.PenaltyCheatPpm},
			{event: types.PenaltyEventJail, factor: params.PenaltyCheatPpm},
			{units: 4, factor: params.PenaltyCheatPpm, changed: true},
			{units: 1, factor: 1_000_000, changed: true},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := base
			for i, s := range tc.steps {
				var changed bool
				if s.event != 0 {
					var err error
					state, err = types.ApplyPenaltyEvent(state, s.event, uint64(i+1))
					require.NoError(t, err)
				} else {
					state, changed = types.AdvancePenaltyRecovery(state, s.units, params, uint64(i+1))
					require.Equal(t, s.changed, changed, "step %d", i)
				}
				if s.factor != 0 {
					require.Equal(t, s.factor, types.PenaltyFactorPPM(state, params), "step %d", i)
				}
				if !types.PenaltyCleared(state) {
					require.NoError(t, state.Validate(), "step %d", i)
				}
			}
		})
	}
}

func TestPenaltyValidateSurvivesLowerRecoveryUnits(t *testing.T) {
	params := types.DefaultDispatchWeightParams()
	state := types.PenaltyState{SchemaVersion: types.PenaltyStateSchemaVersionV1, OperatorAddress: "op", Duty: shared.Duty_DUTY_VERIFIER, JailTier: 1, JailRecoveryProgress: 900}
	require.NoError(t, state.Validate())
	params.RecoveryJailUnits = 100
	next, changed := types.AdvancePenaltyRecovery(state, 1, params, 9)
	require.True(t, changed)
	require.True(t, types.PenaltyCleared(next))
}

func TestCollisionRule(t *testing.T) {
	bucket := bytes.Repeat([]byte{5}, 32)
	type event struct {
		accept bool
		height uint64
	}
	cases := []struct {
		name string
		// events in order; want lists the outcome of each reject (true =
		// offset) and, for accepts, whether a pending reject was revoked.
		events []event
		want   []bool
	}{
		{"reject after an accept is offset", []event{{true, 100}, {false, 105}}, []bool{false, true}},
		{"one accept offsets one reject", []event{{true, 100}, {false, 101}, {false, 102}}, []bool{false, true, false}},
		{"reject outside the window counts", []event{{true, 100}, {false, 111}}, []bool{false, false}},
		{"accept after a reject revokes it", []event{{false, 100}, {true, 104}}, []bool{false, true}},
		{"revoking uses the accept's offset", []event{{false, 100}, {true, 104}, {false, 105}}, []bool{false, true, false}},
		{"accept outside the window revokes nothing", []event{{false, 100}, {true, 120}}, []bool{false, false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := types.PerformanceOperatorState{SchemaVersion: types.PerformanceOperatorSchemaVersionV1, OperatorAddress: "op"}
			for i, e := range tc.events {
				if e.accept {
					_, revoked := types.NoteAccept(&op, e.height, 10)
					require.Equal(t, tc.want[i], revoked, "event %d", i)
				} else {
					outcome := types.NoteNoCapacityReject(&op, e.height, 1, 10, bucket)
					require.Equal(t, tc.want[i], outcome == types.CollisionOffset, "event %d", i)
				}
				require.NoError(t, op.Validate(), "event %d", i)
			}
		})
	}
}

func TestNoteAnchorPrep(t *testing.T) {
	cases := []struct {
		name        string
		windows     [][2]uint64
		from, until uint64
	}{
		{"first window", [][2]uint64{{10, 20}}, 10, 20},
		{"overlap merges", [][2]uint64{{10, 20}, {15, 30}}, 10, 30},
		{"disjoint takes the newer", [][2]uint64{{10, 20}, {40, 50}}, 40, 50},
		{"inverted window is ignored", [][2]uint64{{10, 20}, {30, 25}}, 10, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := types.PerformanceOperatorState{SchemaVersion: types.PerformanceOperatorSchemaVersionV1, OperatorAddress: "op"}
			for _, w := range tc.windows {
				types.NoteAnchorPrep(&op, w[0], w[1])
			}
			require.Equal(t, tc.from, op.AnchorPrepFrom)
			require.Equal(t, tc.until, op.AnchorPrepUntil)
			require.True(t, op.InAnchorPrep(tc.from))
			require.False(t, op.InAnchorPrep(tc.until+1))
		})
	}
}

func TestDispatchWeightTransitionIsOneWay(t *testing.T) {
	v1, v2 := types.WeightRuleVersionV1, types.WeightRuleVersionV2
	cases := []struct {
		name                     string
		fromRule, toRule         uint32
		fromStakeless, stakeless bool
		ok                       bool
	}{
		{"stay", v1, v1, false, false, true},
		{"rule forward", v1, v2, false, false, true},
		{"rule back", v2, v1, false, false, false},
		{"stakeless on", v2, v2, false, true, true},
		{"stakeless off", v2, v2, true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			current, next := types.DefaultDispatchWeightParams(), types.DefaultDispatchWeightParams()
			current.WeightRuleVersion, current.StakelessAdmission = tc.fromRule, tc.fromStakeless
			next.WeightRuleVersion, next.StakelessAdmission = tc.toRule, tc.stakeless
			require.Equal(t, tc.ok, types.ValidateDispatchWeightTransition(current, next) == nil)
		})
	}
}
