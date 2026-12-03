package keeper

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
	"github.com/TrueOpen/wire/dispatch"
)

// passRound builds a round of the given pass whose attempts carry ranks.
func passRound(number, pass uint32, ranks ...uint32) *types.DispatchRoundV1 {
	round := &types.DispatchRoundV1{DispatchRound: number, Pass: pass}
	for _, rank := range ranks {
		round.Attempts = append(round.Attempts, &types.DispatchAttemptV1{Rank: rank, Member: &types.CandidateMemberRefV1{Slot: rank}})
	}
	return round
}

func TestValidateDispatchRanks(t *testing.T) {
	cases := []struct {
		name   string
		rounds []*types.DispatchRoundV1
		ok     bool
	}{
		{"no passes, ranks rise across rounds", []*types.DispatchRoundV1{passRound(0, 0, 1, 4), passRound(1, 0, 5)}, true},
		{"no passes, rank falls in a later round", []*types.DispatchRoundV1{passRound(0, 0, 1, 4), passRound(1, 0, 3)}, false},
		{"no passes, rank repeats", []*types.DispatchRoundV1{passRound(0, 0, 2, 2)}, false},
		{"passes restart ranks", []*types.DispatchRoundV1{passRound(0, 1, 2, 5), passRound(1, 2, 0, 1), passRound(2, 3, 7)}, true},
		{"rank rises across rounds of one pass", []*types.DispatchRoundV1{passRound(0, 1, 2), passRound(1, 1, 4)}, true},
		{"rank falls inside one pass", []*types.DispatchRoundV1{passRound(0, 1, 2), passRound(1, 1, 1)}, false},
		{"rank repeats across passes", []*types.DispatchRoundV1{passRound(0, 1, 2), passRound(1, 2, 2)}, false},
		{"pass decreases", []*types.DispatchRoundV1{passRound(0, 3, 6), passRound(1, 1, 7)}, false},
		{"zero and non-zero passes mixed", []*types.DispatchRoundV1{passRound(0, 1, 1), passRound(1, 0, 2)}, false},
		{"pass above three", []*types.DispatchRoundV1{passRound(0, 4, 1)}, false},
		{"empty round keeps the pass open", []*types.DispatchRoundV1{passRound(0, 1, 1), passRound(1, 1), passRound(2, 1, 3)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDispatchRanks(&types.DispatchRecordV1{Rounds: tc.rounds})
			require.Equal(t, tc.ok, err == nil, "err=%v", err)
		})
	}
}

func TestValidateDispatchPassMode(t *testing.T) {
	cases := []struct {
		name      string
		passes    []uint32
		stakeless bool
		period    uint64
		ok        bool
	}{
		{"off with zero passes", []uint32{0, 0}, false, 100, true},
		{"off with a pass", []uint32{1}, false, 100, false},
		{"on with zero pass", []uint32{0}, true, 100, false},
		{"on with all passes and a period", []uint32{1, 2, 3}, true, 100, true},
		{"quota-used pass without a period", []uint32{1, 2}, true, 0, false},
		{"no period, bonded then unbonded", []uint32{1, 3}, true, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := &types.DispatchRecordV1{}
			for i, pass := range tc.passes {
				record.Rounds = append(record.Rounds, passRound(uint32(i), pass, uint32(i)))
			}
			err := validateDispatchPassMode(record, tc.stakeless, tc.period)
			require.Equal(t, tc.ok, err == nil, "err=%v", err)
		})
	}
}

// passPool is a pool of eight equal-weight members; slots 2, 5 and 6 have no
// bond.
func passPool() ([]dispatch.RosterMember, dispatchClasses) {
	pool := make([]dispatch.RosterMember, 8)
	for i := range pool {
		pool[i] = dispatch.RosterMember{Slot: uint32(i), SlotVersion: 1, OperatorAddress: fmt.Sprintf("op%d", i), CandidateWeight: 1000}
	}
	return pool, dispatchClasses{stakeless: true, unbonded: map[uint32]bool{2: true, 5: true, 6: true}}
}

func passRecord(sticky string, applied bool) types.DispatchRecordState {
	snapshot := &types.DispatchStickySnapshotV1{AnchorSequence: 1, AnchorHeight: 100, RunCount: 1}
	if sticky != "" {
		snapshot.XLastRecordWinner = &types.DispatchStickySnapshotV1_LastRecordWinner{LastRecordWinner: sticky}
	}
	return types.DispatchRecordState{VrfOutput: make([]byte, 32), EarliestSubmitHeight: 101, StickySnapshot: snapshot, StickyApplied: applied}
}

func TestDispatchExpectedOrderGroupsByClass(t *testing.T) {
	pool, classes := passPool()
	params := types.DefaultTaskParams()
	params.Dispatch.StickyWindowBlocks, params.Dispatch.StickyMaxOrders = 10, 5
	weighted := make([]dispatch.WeightedMember, len(pool))
	for i, member := range pool {
		weighted[i] = dispatch.WeightedMember{Slot: member.Slot, Weight: member.CandidateWeight}
	}
	drawn, err := dispatch.DrawOrder("chain", [32]byte{}, weighted, params.Weights.MaxWeightedDrawAttemptsPerSelection)
	require.NoError(t, err)
	position := func(order []uint32, slot uint32) int {
		for i, s := range order {
			if s == slot {
				return i
			}
		}
		return -1
	}
	cases := []struct {
		name      string
		stakeless bool
		sticky    string
		applied   bool
		wantApply bool
		// moved is the slot expected at the start of its class.
		moved int
	}{
		{"no stakeless keeps the draw", false, "", false, false, -1},
		{"stakeless groups bonded first", true, "", false, false, -1},
		{"bonded sticky leads the bonded class", true, "op7", true, true, 7},
		{"unbonded sticky leads the unbonded class", true, "op6", true, true, 6},
		{"unclaimed sticky is not applied", true, "op6", false, false, -1},
		{"sticky outside the pool is not applied", true, "op9", true, false, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := classes
			if !tc.stakeless {
				in = dispatchClasses{}
			}
			order, apply, err := dispatchExpectedOrder("chain", passRecord(tc.sticky, tc.applied), nil, pool, in, params, 2)
			require.NoError(t, err)
			require.Equal(t, tc.wantApply, apply)
			require.Len(t, order, len(drawn))
			if !tc.stakeless {
				require.Equal(t, drawn, order)
				return
			}
			bondedEnd := len(drawn) - len(classes.unbonded)
			for i, slot := range order {
				require.Equal(t, i >= bondedEnd, classes.unbonded[slot], "slot %d at %d", slot, i)
			}
			// Apart from the moved slot, each class keeps the drawn order.
			for _, a := range drawn {
				for _, b := range drawn {
					if a == b || int(a) == tc.moved || int(b) == tc.moved || classes.unbonded[a] != classes.unbonded[b] {
						continue
					}
					require.Equal(t, position(drawn, a) < position(drawn, b), position(order, a) < position(order, b))
				}
			}
			if tc.moved >= 0 {
				start := 0
				if classes.unbonded[uint32(tc.moved)] {
					start = bondedEnd
				}
				require.Equal(t, uint32(tc.moved), order[start])
			}
		})
	}
}

// passAttempt is an attempt asking slot at rank.
func passAttempt(rank, slot uint32) *types.DispatchAttemptV1 {
	return &types.DispatchAttemptV1{Rank: rank, Member: &types.CandidateMemberRefV1{Slot: slot, SlotVersion: 1, OperatorAddress: fmt.Sprintf("op%d", slot)}}
}

func TestDispatchDrawIsWrongPerPass(t *testing.T) {
	pool, classes := passPool()
	// Grouped order: bonded 0 1 3 4 7, then unbonded 2 5 6.
	order := []uint32{0, 1, 3, 4, 7, 2, 5, 6}
	roster := func(slots ...uint32) []dispatch.RosterMember {
		out := make([]dispatch.RosterMember, 0, len(slots))
		for _, slot := range slots {
			out = append(out, pool[slot])
		}
		return out
	}
	rounds := func(list ...*types.DispatchRoundV1) types.DispatchRecordState {
		record := passRecord("", false)
		record.Rounds = list
		record.StickyAnchorSequence, record.StickyRunCount = 2, 1
		record.Winner = &types.CandidateMemberRefV1{OperatorAddress: "op5"}
		return record
	}
	round := func(number, pass uint32, attempts ...*types.DispatchAttemptV1) *types.DispatchRoundV1 {
		return &types.DispatchRoundV1{DispatchRound: number, Pass: pass, Attempts: attempts}
	}
	cases := []struct {
		name   string
		record types.DispatchRecordState
		number uint32
		roster []dispatch.RosterMember
		wrong  bool
	}{
		{"bonded pass asks its roster in order", rounds(round(0, 1, passAttempt(0, 0), passAttempt(2, 3)), round(1, 3, passAttempt(6, 5))), 0, roster(0, 3), false},
		{"bonded pass skips a roster member", rounds(round(0, 1, passAttempt(0, 0), passAttempt(2, 3)), round(1, 3, passAttempt(6, 5))), 0, roster(0, 1, 3), true},
		{"unbonded member in a bonded roster", rounds(round(0, 1, passAttempt(0, 0)), round(1, 3, passAttempt(6, 5))), 0, roster(0, 2), true},
		{"unbonded pass starts its range at zero", rounds(round(0, 1, passAttempt(0, 0), passAttempt(2, 3)), round(1, 3, passAttempt(6, 5))), 1, roster(5), false},
		{"unbonded pass skips an earlier unbonded member", rounds(round(0, 1, passAttempt(0, 0)), round(1, 3, passAttempt(6, 5))), 1, roster(2, 5), true},
		{"bonded member in the unbonded roster", rounds(round(0, 1, passAttempt(0, 0)), round(1, 3, passAttempt(6, 5))), 1, roster(1, 5), true},
		{"quota pass does not re-ask a member asked before", rounds(round(0, 1, passAttempt(1, 1)), round(1, 2, passAttempt(0, 0), passAttempt(3, 4)), round(2, 3, passAttempt(6, 5))), 1, roster(0, 1, 4), false},
		{"later round of a pass continues after its last rank", rounds(round(0, 1, passAttempt(0, 0)), round(1, 1, passAttempt(3, 4)), round(2, 3, passAttempt(6, 5))), 1, roster(0, 4), false},
		{"attempt rank does not match the order", rounds(round(0, 1, passAttempt(1, 0)), round(1, 3, passAttempt(6, 5))), 0, roster(0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := dispatchDrawInputs{roster: tc.roster, pool: pool, classes: classes}
			require.Equal(t, tc.wrong, dispatchDrawIsWrong(tc.record, 2, tc.number, in, order, false))
		})
	}
}

func TestDrawWeightedCandidatesByClass(t *testing.T) {
	facts := make([]types.TaskCandidateFactState, 6)
	for i := range facts {
		facts[i] = types.TaskCandidateFactState{Slot: uint32(i), OperatorAddress: fmt.Sprintf("op%d", i), CandidateWeight: uint32(100 * (i + 1))}
	}
	taskID, legal, randomness := make([]byte, 32), make([]byte, 32), make([]byte, 32)
	unbonded := map[uint32]bool{0: true, 3: true, 5: true}
	cases := []struct {
		name          string
		count         uint32
		unbonded      map[uint32]bool
		wantUnbonded  int
		matchesLegacy bool
	}{
		{"single class without a map", 3, nil, 0, true},
		{"bonded fill the seats first", 3, unbonded, 0, false},
		{"unbonded fill the rest", 5, unbonded, 2, false},
		{"empty map is one class", 4, map[uint32]bool{}, 0, true},
	}
	legacy := func(count uint32) []weightedDrawResult {
		out, err := drawWeightedCandidatesWithoutReplacement("chain", taskID, legal, 9, randomness, count, 64, facts, nil)
		require.NoError(t, err)
		return out
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := drawWeightedCandidatesWithoutReplacement("chain", taskID, legal, 9, randomness, tc.count, 64, facts, tc.unbonded)
			require.NoError(t, err)
			require.Len(t, got, int(tc.count))
			seen, drawnUnbonded, inUnbonded := map[uint32]bool{}, 0, false
			for _, result := range got {
				require.False(t, seen[result.Fact.Slot], "slot drawn twice")
				seen[result.Fact.Slot] = true
				if tc.unbonded[result.Fact.Slot] {
					drawnUnbonded++
					inUnbonded = true
				} else {
					require.False(t, inUnbonded, "bonded drawn after an unbonded member")
				}
			}
			require.Equal(t, tc.wantUnbonded, drawnUnbonded)
			if tc.matchesLegacy {
				require.Equal(t, legacy(tc.count), got)
			}
		})
	}
}

func TestAnchorPanelRejectBacking(t *testing.T) {
	reject, pass := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS
	votes := func(verdicts ...types.AnchorVerdictV1) []types.AnchorPanelVoteState {
		out := make([]types.AnchorPanelVoteState, len(verdicts))
		for i, v := range verdicts {
			out[i] = types.AnchorPanelVoteState{VerifierOperatorAddress: fmt.Sprintf("m%d", i), Verdict: v}
		}
		return out
	}
	members := []string{"m0", "m1", "m2"}
	cases := []struct {
		name   string
		met    []bool
		votes  []types.AnchorPanelVoteState
		backed bool
	}{
		{"legacy round counts every member", nil, votes(reject, reject, pass), true},
		{"two backed rejects", []bool{true, true, false}, votes(reject, reject, reject), true},
		{"one backed reject", []bool{true, false, false}, votes(reject, reject, reject), false},
		{"backed members voted pass", []bool{true, true, false}, votes(pass, pass, reject), false},
		{"short flag list counts missing as unmet", []bool{true}, votes(reject, reject, reject), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			round := types.AnchorPanelRoundState{Members: members, MemberMinStakeMet: tc.met, Votes: tc.votes}
			require.Equal(t, tc.backed, anchorPanelRejectBacked(round))
		})
	}
}

func TestAnchorPanelMinStakeMet(t *testing.T) {
	fact := func(operator string, active, minimum uint64) types.TaskCandidateFactState {
		return types.TaskCandidateFactState{OperatorAddress: operator, ActiveBondSnapshot: shared.NewAmount(active), MinStakeSnapshot: shared.NewAmount(minimum)}
	}
	facts := []types.TaskCandidateFactState{fact("a", 100, 100), fact("b", 0, 100), fact("c", 99, 100)}
	cases := []struct {
		name    string
		members []string
		want    []bool
		ok      bool
	}{
		{"in member order", []string{"c", "a", "b"}, []bool{false, true, false}, true},
		{"member without a fact", []string{"a", "z"}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := anchorPanelMinStakeMet(tc.members, facts)
			require.Equal(t, tc.ok, err == nil)
			if tc.ok {
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestAnchorPanelVoteReliable(t *testing.T) {
	pass, reject, unavailable, none := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT,
		types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
	cases := []struct {
		name                     string
		final, roundResult, vote types.AnchorVerdictV1
		reliable                 bool
	}{
		{"vote matches a pass", pass, pass, pass, true},
		{"vote overturned by a re-audit", reject, pass, pass, false},
		{"vote matches the re-audit", reject, pass, reject, true},
		{"unavailable round rewards unavailable", pass, unavailable, unavailable, true},
		{"unavailable round does not reward pass", pass, unavailable, pass, false},
		{"no conclusion rewards nobody", none, pass, pass, false},
		{"no conclusion even for unavailable", none, unavailable, unavailable, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.reliable, anchorPanelVoteReliable(tc.final, tc.roundResult, tc.vote))
		})
	}
}
