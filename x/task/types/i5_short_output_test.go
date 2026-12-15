package types

import (
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// i5SeedJudge is the judge of the shipped localnet text profile
// (config/localnet_genesis_seed.json, the wire golden model): every metric
// compared, pass_min_finite_count 16.
func i5SeedJudge() V1JudgeConfig {
	return V1JudgeConfig{
		Mode: V1JudgeLogprob,
		Spec: shared.MetricSpec{NumericScale: shared.NumericScale_NUMERIC_SCALE_FP_1E6, CompareLogprobDiff: true,
			CompareRankDelta: true, CompareTopkJaccard: true, CompareUnionJs: true, ComparedTopK: 20},
		Thresholds: shared.VerificationThresholds{
			PassMinFiniteCount: 16, PassMaxMissingComparedCount: 0,
			PassMeanAbsLogprobDiffMax: 50_000, PassAbsLogprobDiffP95Max: 100_000, PassAbsLogprobDiffP99Max: 200_000,
			PassRankDeltaNonzeroRateMax: 50_000, PassTopkJaccardMeanMin: 900_000, PassUnionJsP99Max: 50_000,
			RejectMeanAbsLogprobDiffMin: 300_000, RejectAbsLogprobDiffP95Min: 500_000, RejectAbsLogprobDiffP99Min: 800_000,
			RejectRankDeltaNonzeroRateMin: 300_000, RejectTopkJaccardMeanMax: 600_000, RejectUnionJsP99Min: 200_000,
		},
	}
}

// i5Position is one compared output position as the Verifier's metric leaf
// gives it (fp_1e6).
type i5Position struct {
	diff    uint32 // |worker logprob - verifier logprob|
	rank    bool   // rank_delta != 0
	jaccard uint32
	js      uint32
	missing bool
}

func i5Honest() i5Position { return i5Position{jaccard: 1_000_000} }

// i5Summary derives MetricSummaryV1 from positions as cortex
// metric.SummaryV1PanelV3 does for a V1 panel (I7): round-half-up means over
// the finite positions (the abs diff capped at V1LogprobMeanCapFp1e6),
// nearest-rank tails after dropping the t(n) largest values (0 when none is
// left).
func i5Summary(ps []i5Position) MetricSummaryV1 {
	var diffs, js []uint64
	var rank, jacc uint64
	missing := uint32(0)
	for _, p := range ps {
		if p.missing {
			missing++
			continue
		}
		diffs = append(diffs, uint64(p.diff))
		js = append(js, uint64(p.js))
		jacc += uint64(p.jaccard)
		if p.rank {
			rank++
		}
	}
	n := uint64(len(diffs))
	m := MetricSummaryV1{FiniteCount: uint32(n), MissingComparedCount: missing}
	if len(ps) == 0 { // no output: every ratio present(0)
		m.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{}
		m.XUnionJsP99Fp_1E6 = &MetricSummaryV1_UnionJsP99Fp_1E6{}
		return m
	}
	if n == 0 { // no finite position: every comparison at its worst
		m.MeanAbsLogprobDiffFp_1E6, m.AbsLogprobDiffP95Fp_1E6, m.AbsLogprobDiffP99Fp_1E6 = 4_294_967_295, 4_294_967_295, 4_294_967_295
		m.RankDeltaNonzeroRateFp_1E6 = 1_000_000
		m.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{}
		m.XUnionJsP99Fp_1E6 = &MetricSummaryV1_UnionJsP99Fp_1E6{UnionJsP99Fp_1E6: 1_000_000}
		return m
	}
	var sum uint64
	for _, d := range diffs {
		sum += min(d, uint64(V1LogprobMeanCapFp1e6))
	}
	trim := int(V1LogprobAnomalyBudget(uint32(n)))
	half := func(a uint64) uint32 { return uint32((2*a + n) / (2 * n)) }
	nearest := func(pct uint64, v []uint64) uint32 {
		s := append([]uint64(nil), v...)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		s = s[:len(s)-trim]
		if len(s) == 0 {
			return 0
		}
		r := (pct*uint64(len(s)) + 99) / 100
		return uint32(s[r-1])
	}
	m.MeanAbsLogprobDiffFp_1E6 = half(sum)
	m.AbsLogprobDiffP95Fp_1E6, m.AbsLogprobDiffP99Fp_1E6 = nearest(95, diffs), nearest(99, diffs)
	m.RankDeltaNonzeroRateFp_1E6 = half(rank * 1_000_000)
	m.ComparedRankCount, m.ComparedTopkCount = uint32(n), uint32(n)
	m.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: half(jacc)}
	m.XUnionJsP99Fp_1E6 = &MetricSummaryV1_UnionJsP99Fp_1E6{UnionJsP99Fp_1E6: nearest(99, js)}
	return m
}

func i5Positions(n int, p i5Position) []i5Position {
	out := make([]i5Position, n)
	for i := range out {
		out[i] = p
	}
	return out
}

func i5Judge(t *testing.T, c V1JudgeConfig, ps []i5Position) (v1, legacy V1SampleVerdictV1) {
	t.Helper()
	s := V1Sample{MetricSummary: i5Summary(ps), BillingCheckVerdict: BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, VerifiedBillingUnits: uint64(len(ps))}
	v1, err := c.JudgeV1Sample(s)
	require.NoError(t, err)
	// What JudgeV1Sample gave before I5: JudgeMetricSample on the raw summary.
	raw, err := JudgeMetricSample(s.MetricSummary, c.Spec, c.Thresholds)
	require.NoError(t, err)
	legacy = map[MetricSampleVerdictV1]V1SampleVerdictV1{
		MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_PASS:         vPass,
		MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_INCONCLUSIVE: vGray,
		MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_REJECT:       vReject,
	}[raw]
	return v1, legacy
}

// The I4 Run A1 finding: an honest short answer (every position agreeing) was
// GRAY for having fewer than 16 positions; it now passes. 16 and more are
// judged as before.
func TestI5HonestShortOutputPasses(t *testing.T) {
	c := i5SeedJudge()
	for _, n := range []int{1, 2, 3, 4, 5, 6, 7, 8, 12, 15} {
		got, before := i5Judge(t, c, i5Positions(n, i5Honest()))
		require.Equal(t, vGray, before, "n=%d was GRAY before I5", n)
		require.Equal(t, vPass, got, "n=%d", n)
	}
	for _, n := range []int{16, 24, 200} {
		got, before := i5Judge(t, c, i5Positions(n, i5Honest()))
		require.Equal(t, vPass, before)
		require.Equal(t, vPass, got, "n=%d", n)
	}
	// Honest noise below the pass lines at every position.
	noisy := i5Honest()
	noisy.diff, noisy.jaccard, noisy.js = 40_000, 950_000, 20_000
	for _, n := range []int{1, 4, 8} {
		got, _ := i5Judge(t, c, i5Positions(n, noisy))
		require.Equal(t, vPass, got, "n=%d", n)
	}
}

// I7: within the anomaly budget (t(n) = n for n <= 7) a short order's odd
// positions do not reach the tails; they keep it out of PASS only through the
// capped, floored mean. Forging every position hard-rejects from 8 positions
// on and is GRAY below; a missing position never passes.
func TestI5ShortOutputPerPositionBar(t *testing.T) {
	c := i5SeedJudge()
	for _, n := range []int{1, 2, 4, 8, 15} {
		// One position at 0.15 (an honest outlier): 0.15 / 16 on the mean.
		ps := i5Positions(n, i5Honest())
		ps[n-1].diff = 150_000
		got, _ := i5Judge(t, c, ps)
		require.Equal(t, vPass, got, "n=%d one position at 0.15", n)

		// The integration stack's cheat engine shifts every logprob by 3.0.
		got, before := i5Judge(t, c, i5Positions(n, i5Position{diff: 3_000_000, jaccard: 1_000_000}))
		if n >= 8 {
			require.Equal(t, vReject, got, "n=%d forged by 3.0", n)
		} else {
			require.Equal(t, vGray, got, "n=%d forged by 3.0 is within the budget", n)
		}

		// One honest cliff (0.9) among agreeing positions: GRAY through the mean.
		ps = i5Positions(n, i5Honest())
		ps[0].diff = 900_000
		got, _ = i5Judge(t, c, ps)
		require.Equal(t, vGray, got, "n=%d one position at 0.9", n)

		// One position whose top-k differs (union JS 0.25): within the budget.
		ps = i5Positions(n, i5Honest())
		ps[0].js = 250_000
		got, _ = i5Judge(t, c, ps)
		require.Equal(t, vPass, got, "n=%d one position with JS 0.25", n)

		// A position the Worker gave no value for.
		ps = i5Positions(n, i5Honest())
		ps[0].missing = true
		got, before = i5Judge(t, c, ps)
		require.NotEqual(t, vPass, got, "n=%d missing", n)
		if n == 1 { // no finite position: the Verifier's worst values, unchanged
			require.Equal(t, before, got)
		} else {
			require.NotEqual(t, vReject, got, "n=%d missing", n)
		}
	}
}

// The averaged metrics take the denominator 16 for a short order; the tails
// keep it from passing anything a position-by-position look would not.
func TestI5ShortOutputAveragesFloored(t *testing.T) {
	c := i5SeedJudge()
	// Every position at 0.08: the mean (0.08 > 0.05) failed alone; with the
	// floor it is 0.08 x n / 16 and the p95 (0.08 <= 0.1) decides.
	for n, want := range map[int]V1SampleVerdictV1{1: vPass, 4: vPass, 8: vPass, 10: vPass, 11: vGray, 15: vGray} {
		got, _ := i5Judge(t, c, i5Positions(n, i5Position{diff: 80_000, jaccard: 1_000_000}))
		require.Equal(t, want, got, "n=%d all at 0.08", n)
	}
	// One rank flip: a rate of 1/n hard-rejected a 1- to 3-token honest answer
	// (rate >= 30%); with the floor it is 1/16 (GRAY, not a hard reject).
	for _, n := range []int{1, 2, 3} {
		ps := i5Positions(n, i5Honest())
		ps[0].rank = true
		got, before := i5Judge(t, c, ps)
		require.Equal(t, vReject, before, "n=%d one rank flip was a hard reject", n)
		require.Equal(t, vGray, got, "n=%d one rank flip", n)
	}
	// I7: flips within the budget (t(8) = 7) never hard-reject; every one of
	// 16 positions flipped does ((16 - 10) / 16 = 37.5% >= 30%).
	ps := i5Positions(8, i5Honest())
	for i := 0; i < 8; i++ {
		ps[i].rank = true
	}
	got, _ := i5Judge(t, c, ps)
	require.Equal(t, vGray, got)
	ps = i5Positions(16, i5Position{jaccard: 1_000_000, rank: true})
	got, _ = i5Judge(t, c, ps)
	require.Equal(t, vReject, got)
	// Jaccard: four positions at 0.8 -> 1 - 0.2 x 4 / 16 = 0.95 (pass line 0.9).
	ps = i5Positions(4, i5Position{jaccard: 800_000})
	got, _ = i5Judge(t, c, ps)
	require.Equal(t, vPass, got)
	// Every position's top-k disjoint (jaccard 0): in 8 positions within the
	// budget (GRAY); in 32, 1 - (32 - 14) / 32 = 0.44 <= 0.6 rejects.
	ps = i5Positions(8, i5Position{jaccard: 0})
	got, _ = i5Judge(t, c, ps)
	require.Equal(t, vGray, got)
	ps = i5Positions(32, i5Position{jaccard: 0})
	got, _ = i5Judge(t, c, ps)
	require.Equal(t, vReject, got)
}

// Outputs the rule leaves alone: no output, no finite position, a profile
// without a minimum, and the step judge.
func TestI5ShortOutputUnchangedCases(t *testing.T) {
	c := i5SeedJudge()
	got, before := i5Judge(t, c, nil)
	require.Equal(t, before, got, "a zero-token output")
	ps := i5Positions(4, i5Honest())
	for i := range ps {
		ps[i].missing = true
	}
	got, before = i5Judge(t, c, ps)
	require.Equal(t, before, got, "no finite position")

	c.Thresholds.PassMinFiniteCount = 0
	for _, n := range []int{1, 8} {
		got, before := i5Judge(t, c, i5Positions(n, i5Position{diff: 80_000, jaccard: 1_000_000}))
		require.Equal(t, before, got, "no minimum: n=%d", n)
	}

	// The legacy round judge (JudgeMetricSample) is not changed.
	m := i5Summary(i5Positions(8, i5Honest()))
	raw, err := JudgeMetricSample(m, i5SeedJudge().Spec, i5SeedJudge().Thresholds)
	require.NoError(t, err)
	require.Equal(t, MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_INCONCLUSIVE, raw)

	// The input summary is not modified (the oneof wrapper is replaced, not written).
	m = i5Summary(i5Positions(4, i5Position{jaccard: 800_000}))
	before4 := m.GetTopkJaccardMeanFp_1E6()
	_, _ = v1ShortOutputSummary(m, i5SeedJudge().Spec, i5SeedJudge().Thresholds)
	require.Equal(t, before4, m.GetTopkJaccardMeanFp_1E6())
}

func TestI5ScaleHalfUp(t *testing.T) {
	for _, tc := range []struct {
		v        uint32
		num, den uint64
		want     uint32
	}{
		{80_000, 8, 16, 40_000}, {1, 1, 2, 1}, {1, 1, 3, 0}, {3, 1, 2, 2}, {4_294_967_295, 15, 16, 4_026_531_839},
		{1_000_000, 1, 16, 62_500}, {1_000_000, 1, 4_294_967_295, 0},
	} {
		require.Equal(t, tc.want, v1ScaleHalfUp(tc.v, tc.num, tc.den), fmt.Sprintf("%d x %d / %d", tc.v, tc.num, tc.den))
	}
}
