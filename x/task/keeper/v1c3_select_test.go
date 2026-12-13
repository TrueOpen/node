package keeper

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

func c3Pool(idle, busy, refs int) v1Pool {
	var candidates []v1Candidate
	for i := 0; i < idle+busy; i++ {
		inflight := uint64(0)
		if i >= idle {
			inflight = 8
		}
		operator := fmt.Sprintf("op-%03d", i)
		candidates = append(candidates, v1Candidate{operator: operator, addresses: []string{operator}, capacity: 8, inflight: inflight})
	}
	pool := v1Pool{entities: v1GroupEntities(candidates, []string{"worker"})}
	for _, entity := range pool.entities {
		if len(entity.idle) > 0 {
			pool.idle = append(pool.idle, entity)
		}
	}
	for i := 0; i < refs; i++ {
		pool.refsIdle = append(pool.refsIdle, fmt.Sprintf("ref-%d", i))
	}
	return pool
}

func c3Seed(i int) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(i))
	sum := sha256.Sum256(b[:])
	return sum[:]
}

func c3Params() types.TaskParamsV1 {
	return types.DefaultTaskParams().WithV1Recommended(2)
}

// The same pool and seed give the same panel; the three primaries and the
// substitutes are distinct entities.
func TestV1C3PanelDrawIsDeterministic(t *testing.T) {
	pool := c3Pool(10, 0, 3)
	a := v1PlanPanel(pool, c3Params(), c3Seed(1))
	b := v1PlanPanel(pool, c3Params(), c3Seed(1))
	require.Equal(t, a, b)
	require.False(t, a.refMajority)
	seen := map[string]bool{}
	for _, operator := range append(append([]string(nil), a.primaries...), a.backupsInd...) {
		require.False(t, seen[operator], "an entity sits at most once")
		seen[operator] = true
	}
	require.Len(t, a.primaries, 3)
	require.Len(t, a.backupsInd, int(types.RecommendedBackupVerifierCount))
	require.NotEqual(t, a, v1PlanPanel(pool, c3Params(), c3Seed(2)))
}

// Each idle entity is a primary with probability 3/M: over many seeds every
// entity's count stays within 5 standard deviations of the mean.
func TestV1C3PanelDrawIsUniformOverEntities(t *testing.T) {
	const entities, draws = 10, 6_000
	pool := c3Pool(entities, 0, 0)
	counts := map[string]int{}
	for i := 0; i < draws; i++ {
		for _, operator := range v1PlanPanel(pool, c3Params(), c3Seed(i)).primaries {
			counts[operator]++
		}
	}
	require.Len(t, counts, entities)
	mean := float64(draws*3) / entities
	p := 3.0 / entities
	sd := math.Sqrt(draws * p * (1 - p))
	for operator, count := range counts {
		require.InDeltaf(t, mean, float64(count), 5*sd, "%s drawn %d times, mean %.0f", operator, count, mean)
	}
}

// Case A needs at least min_independent_verifiers_pure idle entities AND an
// idle share of at least min_avail_entity_share_bps_pure (R3-07): 9 idle of
// 21 (42.8%) falls back to a reference-majority panel although 9 >= 7.
func TestV1C3IdleShareGateFallsBackToAReferenceMajority(t *testing.T) {
	require.False(t, v1PlanPanel(c3Pool(7, 0, 3), c3Params(), c3Seed(1)).refMajority, "7 idle of 7")
	require.True(t, v1PlanPanel(c3Pool(6, 0, 3), c3Params(), c3Seed(1)).refMajority, "6 idle: below the pure threshold")
	plan := v1PlanPanel(c3Pool(9, 12, 3), c3Params(), c3Seed(1))
	require.True(t, plan.refMajority, "9 idle of 21 is below the 50% idle share")
	require.Equal(t, []bool{true, true, false}, plan.primaryRef)
	require.False(t, v1PlanPanel(c3Pool(11, 10, 3), c3Params(), c3Seed(1)).refMajority, "11 of 21 passes both gates")
	// No idle independent entity: three references; too few references: no
	// initial panel.
	plan = v1PlanPanel(c3Pool(0, 5, 4), c3Params(), c3Seed(1))
	require.Equal(t, []bool{true, true, true}, plan.primaryRef)
	require.NotEmpty(t, plan.backupRef)
	require.True(t, v1PlanPanel(c3Pool(0, 5, 2), c3Params(), c3Seed(1)).noPanel)
	require.True(t, v1PlanPanel(c3Pool(3, 0, 1), c3Params(), c3Seed(1)).noPanel)
}

// Candidates linked by any shared address form one entity; the Worker's
// component is dropped; entity order is by id, not by input order.
func TestV1C3EntitiesGroupLinkedAddresses(t *testing.T) {
	candidates := []v1Candidate{
		{operator: "a", addresses: []string{"a", "x"}, capacity: 1},
		{operator: "b", addresses: []string{"b", "x"}, capacity: 1},
		{operator: "c", addresses: []string{"c", "y"}, capacity: 1},
		{operator: "d", addresses: []string{"d", "w"}, capacity: 1},
		{operator: "e", addresses: []string{"e"}, capacity: 1, inflight: 1},
	}
	entities := v1GroupEntities(candidates, []string{"worker", "w"})
	require.Len(t, entities, 3, "{a,b}, {c}, {e}; d shares w with the Worker")
	reversed := []v1Candidate{candidates[4], candidates[3], candidates[2], candidates[1], candidates[0]}
	again := v1GroupEntities(reversed, []string{"w", "worker"})
	require.Equal(t, len(entities), len(again))
	for i := range entities {
		require.Equal(t, entities[i].id, again[i].id)
	}
	for _, entity := range entities {
		if len(entity.nodes) == 1 && entity.nodes[0].operator == "e" {
			require.Empty(t, entity.idle, "a full node is not idle")
		}
	}
}
