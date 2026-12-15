package types

import (
	"encoding/json"
	"os"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// I7 / I8 anomaly-budget judgment tests. The vectors are wire
// testdata/v1/task/v1_logprob_judge_v1.json (schema v2), byte copy.

type i8Vectors struct {
	Schema    string `json:"schema"`
	Constants struct {
		AnomalyPBps        uint32 `json:"anomaly_p_bps"`
		AnomalyAlphaNum    uint64 `json:"anomaly_alpha_num"`
		AnomalyAlphaDen    uint64 `json:"anomaly_alpha_den"`
		AnomalyFractionBps uint32 `json:"anomaly_fraction_bps"`
		AnomalyBinomMaxN   uint32 `json:"anomaly_binom_max_n"`
		MeanCapFp1e6       uint32 `json:"mean_cap_fp_1e6"`
	} `json:"constants"`
	Versions    map[string]string            `json:"versions"`
	BudgetTable []uint32                     `json:"budget_table"`
	Thresholds  map[string]map[string]uint32 `json:"thresholds"`
	Budget      []struct {
		N uint32 `json:"n"`
		T uint32 `json:"t"`
	} `json:"budget"`
	Cases []struct {
		Name           string            `json:"name"`
		Summary        map[string]uint32 `json:"summary"`
		SummaryLegacy  map[string]uint32 `json:"summary_legacy"`
		ThresholdsName string            `json:"thresholds_name"`
		Verdict        string            `json:"verdict"`
		VerdictLegacy  string            `json:"verdict_legacy"`
	} `json:"cases"`
	RangeCases []struct {
		Name    string            `json:"name"`
		Summary map[string]uint32 `json:"summary"`
		Valid   bool              `json:"valid"`
	} `json:"range_cases"`
	RegistrationCases []struct {
		Name       string            `json:"name"`
		Thresholds map[string]uint32 `json:"thresholds"`
		Accepted   bool              `json:"accepted"`
	} `json:"registration_cases"`
}

func i8LoadVectors(t *testing.T) i8Vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/v1_logprob_judge_v1.json") // wire testdata/v1/task, byte copy
	require.NoError(t, err)
	var v i8Vectors
	require.NoError(t, json.Unmarshal(raw, &v))
	require.Equal(t, "trueopen-wire-v1-logprob-judge-v2", v.Schema)
	return v
}

func i7SummaryFrom(m map[string]uint32) MetricSummaryV1 {
	s := MetricSummaryV1{FiniteCount: m["finite_count"], MissingComparedCount: m["missing_compared_count"],
		MeanAbsLogprobDiffFp_1E6: m["mean_abs_logprob_diff_fp_1e6"], AbsLogprobDiffP95Fp_1E6: m["abs_logprob_diff_p95_fp_1e6"],
		AbsLogprobDiffP99Fp_1E6: m["abs_logprob_diff_p99_fp_1e6"], RankDeltaNonzeroRateFp_1E6: m["rank_delta_nonzero_rate_fp_1e6"],
		ComparedTopkCount: m["compared_topk_count"], ComparedRankCount: m["compared_rank_count"]}
	if v, ok := m["topk_jaccard_mean_fp_1e6"]; ok {
		s.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: v}
	}
	if v, ok := m["union_js_p99_fp_1e6"]; ok {
		s.XUnionJsP99Fp_1E6 = &MetricSummaryV1_UnionJsP99Fp_1E6{UnionJsP99Fp_1E6: v}
	}
	return s
}

func i7ThresholdsFrom(m map[string]uint32) shared.VerificationThresholds {
	return shared.VerificationThresholds{
		PassMinFiniteCount: m["pass_min_finite_count"], PassMaxMissingComparedCount: m["pass_max_missing_compared_count"],
		PassMeanAbsLogprobDiffMax: m["pass_mean_abs_logprob_diff_max"], PassAbsLogprobDiffP95Max: m["pass_abs_logprob_diff_p95_max"],
		PassAbsLogprobDiffP99Max: m["pass_abs_logprob_diff_p99_max"], PassRankDeltaNonzeroRateMax: m["pass_rank_delta_nonzero_rate_max"],
		PassTopkJaccardMeanMin: m["pass_topk_jaccard_mean_min"], PassUnionJsP99Max: m["pass_union_js_p99_max"],
		RejectMeanAbsLogprobDiffMin: m["reject_mean_abs_logprob_diff_min"], RejectAbsLogprobDiffP95Min: m["reject_abs_logprob_diff_p95_min"],
		RejectAbsLogprobDiffP99Min: m["reject_abs_logprob_diff_p99_min"], RejectRankDeltaNonzeroRateMin: m["reject_rank_delta_nonzero_rate_min"],
		RejectTopkJaccardMeanMax: m["reject_topk_jaccard_mean_max"], RejectUnionJsP99Min: m["reject_union_js_p99_min"],
	}
}

var i8VerdictOf = map[string]V1SampleVerdictV1{"PASS": vPass, "GRAY": vGray, "HARD_REJECT": vReject}

// i8BudgetJudge is i5SeedJudge under an anomaly-budget profile.
func i8BudgetJudge() V1JudgeConfig {
	c := i5SeedJudge()
	c.AnomalyBudget = true
	return c
}

func i8Sample(m MetricSummaryV1) V1Sample {
	return V1Sample{MetricSummary: m, BillingCheckVerdict: BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED}
}

// The constants, the selector names and t(n) are the wire contract's.
func TestI7AnomalyBudgetVectors(t *testing.T) {
	v := i8LoadVectors(t)
	require.Equal(t, V1LogprobAnomalyPBps, v.Constants.AnomalyPBps)
	require.Equal(t, V1LogprobAnomalyAlphaNum, v.Constants.AnomalyAlphaNum)
	require.Equal(t, V1LogprobAnomalyAlphaDen, v.Constants.AnomalyAlphaDen)
	require.Equal(t, V1LogprobAnomalyFractionBps, v.Constants.AnomalyFractionBps)
	require.Equal(t, V1LogprobAnomalyBinomMaxN, v.Constants.AnomalyBinomMaxN)
	require.Equal(t, V1LogprobMeanCapFp1e6, v.Constants.MeanCapFp1e6)
	require.Equal(t, shared.JudgmentFunctionVersionV1, v.Versions["judgment_v1"])
	require.Equal(t, shared.MetricAggregateProofVersionV1, v.Versions["aggregation_v1"])
	require.Equal(t, shared.JudgmentFunctionVersionAnomalyBudgetV1, v.Versions["judgment_anomaly_budget"])
	require.Equal(t, shared.MetricAggregateProofVersionAnomalyBudgetV1, v.Versions["aggregation_anomaly_budget"])
	require.Len(t, v.BudgetTable, 256)
	for n, want := range v.BudgetTable {
		require.Equal(t, want, uint32(v1LogprobAnomalyBudgetTable[n]), "table[%d]", n)
	}
	require.NotEmpty(t, v.Budget)
	for _, b := range v.Budget {
		require.Equal(t, b.T, V1LogprobAnomalyBudget(b.N), "t(%d)", b.N)
	}
}

// L2: every entry of the constant table is the binary search over the
// chain's exact binomial tail it replaces.
func TestV1LogprobAnomalyBudgetTable(t *testing.T) {
	for n := uint32(0); n <= V1LogprobAnomalyBinomMaxN; n++ {
		want := uint32(0)
		if n > 0 {
			lo, hi := uint32(1), n+1
			for lo < hi {
				mid := lo + (hi-lo)/2
				if shared.BinomTailExceeds(n, V1LogprobAnomalyPBps, mid, V1LogprobAnomalyAlphaNum, V1LogprobAnomalyAlphaDen) {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			frac := uint32(uint64(n) * uint64(V1LogprobAnomalyFractionBps) / 10_000)
			want = min(max(lo-1, frac), n)
		}
		require.Equal(t, want, uint32(v1LogprobAnomalyBudgetTable[n]), "t(%d)", n)
	}
	// floor(n * 2000 / 10000) = floor(n / 5), computed without overflow.
	for _, n := range []uint64{256, 257, 4096, 1 << 32} {
		require.Equal(t, n*2000/10000, v1LogprobAnomalyBudgetN(n), "t(%d)", n)
	}
	require.Equal(t, uint64(1<<64-1)/5, v1LogprobAnomalyBudgetN(1<<64-1))
}

// t(n) never decreases, never exceeds n, covers every output of at most 7
// positions, and from 128 on is at least a fifth of the positions. The
// disclosed values: t(16) = 10, t(32) = 14, t(64) = 19, t(128) = 27.
func TestI7AnomalyBudgetShape(t *testing.T) {
	prev := uint32(0)
	for n := uint32(0); n <= 4096; n++ {
		b := V1LogprobAnomalyBudget(n)
		require.LessOrEqual(t, b, n)
		require.GreaterOrEqual(t, b, prev, "t(%d)", n)
		if n <= 7 {
			require.Equal(t, n, b, "t(%d)", n)
		}
		if n >= 128 {
			require.GreaterOrEqual(t, uint64(b)*5, uint64(n)-4, "t(%d)", n)
		}
		prev = b
	}
	for n, want := range map[uint32]uint32{8: 7, 16: 10, 32: 14, 64: 19, 128: 27, 256: 51, 512: 102} {
		require.Equal(t, want, V1LogprobAnomalyBudget(n), "t(%d)", n)
	}
	require.Equal(t, uint32(858_993_459), V1LogprobAnomalyBudget(4_294_967_295))
}

// Every verdict of the wire vectors under both judgments: an anomaly-budget
// profile judges `summary`, a V1 profile judges `summary_legacy` exactly as
// before the budget (verdict_legacy is the I5 judgment).
func TestI7JudgeVectors(t *testing.T) {
	v := i8LoadVectors(t)
	require.NotEmpty(t, v.Cases)
	for _, tc := range v.Cases {
		th := i7ThresholdsFrom(v.Thresholds[tc.ThresholdsName])
		budget := i8BudgetJudge()
		budget.Thresholds = th
		got, err := budget.JudgeV1Sample(i8Sample(i7SummaryFrom(tc.Summary)))
		require.NoError(t, err, tc.Name)
		require.Equal(t, i8VerdictOf[tc.Verdict], got, "%s (anomaly budget)", tc.Name)

		legacy := i5SeedJudge()
		legacy.Thresholds = th
		got, err = legacy.JudgeV1Sample(i8Sample(i7SummaryFrom(tc.SummaryLegacy)))
		require.NoError(t, err, tc.Name)
		require.Equal(t, i8VerdictOf[tc.VerdictLegacy], got, "%s (V1 judgment)", tc.Name)
		// The V1 judgment is the pre-budget code path: v1ShortOutputSummary
		// then JudgeMetricSample.
		s, th2 := v1ShortOutputSummary(i7SummaryFrom(tc.SummaryLegacy), legacy.Spec, th)
		raw, err := JudgeMetricSample(s, legacy.Spec, th2)
		require.NoError(t, err)
		require.Equal(t, map[MetricSampleVerdictV1]V1SampleVerdictV1{
			MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_PASS:         vPass,
			MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_INCONCLUSIVE: vGray,
			MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_REJECT:       vReject,
		}[raw], got, tc.Name)
	}
}

// M1: the range of an anomaly-budget summary, checked at reveal
// (ValidateV1SampleShape) and in the judge; a V1 profile accepts any of them.
func TestI8AnomalyBudgetSummaryRange(t *testing.T) {
	v := i8LoadVectors(t)
	require.NotEmpty(t, v.RangeCases)
	for _, tc := range v.RangeCases {
		s := i8Sample(i7SummaryFrom(tc.Summary))
		err := i8BudgetJudge().ValidateV1SampleShape(s)
		_, judgeErr := i8BudgetJudge().JudgeV1Sample(s)
		if tc.Valid {
			require.NoError(t, err, tc.Name)
			require.NoError(t, judgeErr, tc.Name)
		} else {
			require.Error(t, err, tc.Name)
			require.Error(t, judgeErr, tc.Name)
		}
		require.NoError(t, i5SeedJudge().ValidateV1SampleShape(s), tc.Name)
	}
}

// M3: the registration check of an anomaly-budget profile.
func TestI8RegistrationVectors(t *testing.T) {
	v := i8LoadVectors(t)
	spec := i5SeedJudge().Spec
	require.NotEmpty(t, v.RegistrationCases)
	for _, tc := range v.RegistrationCases {
		err := shared.ValidateAnomalyBudgetRejectLines(spec, i7ThresholdsFrom(tc.Thresholds))
		require.Equal(t, tc.Accepted, err == nil, "%s: %v", tc.Name, err)
	}
	// A metric not compared is not checked.
	off := spec
	off.CompareLogprobDiff, off.CompareRankDelta, off.CompareTopkJaccard = false, false, false
	require.NoError(t, shared.ValidateAnomalyBudgetRejectLines(off, i7ThresholdsFrom(v.Thresholds["i7_recommended"])))
}

// i8Pos is one compared position; status 0 finite, 1 missing, 2 non-finite.
type i8Pos struct {
	diff, jaccard, js uint32
	rank              bool
	status            int
}

// i8PanelSummary is cortex metric.SummaryV1PanelV3 (I8): mean capped at 1
// nat; tails without the t(n_all) - missing largest values (nothing dropped
// once missing > t(n_all)).
func i8PanelSummary(ps []i8Pos) MetricSummaryV1 {
	var diffs, js []uint64
	var rank, jacc, sum uint64
	missing := uint32(0)
	for _, p := range ps {
		if p.status != 0 {
			missing++
			continue
		}
		diffs = append(diffs, uint64(p.diff))
		js = append(js, uint64(p.js))
		jacc += uint64(p.jaccard)
		sum += min(uint64(p.diff), uint64(V1LogprobMeanCapFp1e6))
		if p.rank {
			rank++
		}
	}
	n := uint64(len(diffs))
	m := MetricSummaryV1{FiniteCount: uint32(n), MissingComparedCount: missing}
	if len(ps) == 0 {
		m.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{}
		m.XUnionJsP99Fp_1E6 = &MetricSummaryV1_UnionJsP99Fp_1E6{}
		return m
	}
	if n == 0 {
		m.MeanAbsLogprobDiffFp_1E6, m.AbsLogprobDiffP95Fp_1E6, m.AbsLogprobDiffP99Fp_1E6 = 4_294_967_295, 4_294_967_295, 4_294_967_295
		m.RankDeltaNonzeroRateFp_1E6 = 1_000_000
		m.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{}
		m.XUnionJsP99Fp_1E6 = &MetricSummaryV1_UnionJsP99Fp_1E6{UnionJsP99Fp_1E6: 1_000_000}
		return m
	}
	trim, _ := V1LogprobEffectiveBudget(uint32(n), missing)
	half := func(a uint64) uint32 { return uint32((2*a + n) / (2 * n)) }
	nearest := func(pct uint64, v []uint64) uint32 {
		s := append([]uint64(nil), v...)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		s = s[:uint64(len(s))-trim]
		if len(s) == 0 {
			return 0
		}
		return uint32(s[(pct*uint64(len(s))+99)/100-1])
	}
	m.MeanAbsLogprobDiffFp_1E6 = half(sum)
	m.AbsLogprobDiffP95Fp_1E6, m.AbsLogprobDiffP99Fp_1E6 = nearest(95, diffs), nearest(99, diffs)
	m.RankDeltaNonzeroRateFp_1E6 = half(rank * 1_000_000)
	m.ComparedRankCount, m.ComparedTopkCount = uint32(n), uint32(n)
	m.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: half(jacc)}
	m.XUnionJsP99Fp_1E6 = &MetricSummaryV1_UnionJsP99Fp_1E6{UnionJsP99Fp_1E6: nearest(99, js)}
	return m
}

func i8Judge(t *testing.T, c V1JudgeConfig, ps []i8Pos) V1SampleVerdictV1 {
	t.Helper()
	got, err := c.JudgeV1Sample(i8Sample(i8PanelSummary(ps)))
	require.NoError(t, err)
	return got
}

func i8Fill(n int, p i8Pos) []i8Pos {
	out := make([]i8Pos, n)
	for i := range out {
		out[i] = p
	}
	return out
}

var (
	i8Cliff   = i8Pos{diff: 24_000_000, rank: true, jaccard: 100_000, js: 690_000}
	i8Noise   = i8Pos{diff: 40_000, jaccard: 950_000, js: 2_000}
	i8Garbage = i8Pos{diff: 30_000_000, rank: true, js: 693_147}
)

// The red line: honest cliff positions never hard-reject an order of 1 to 512
// positions while their count (with any missing positions) stays within the
// budget; one past it does from 8 positions on (up to 99 positions left).
func TestI7CliffsWithinTheBudgetNeverHardReject(t *testing.T) {
	c := i8BudgetJudge()
	for n := 1; n <= 512; n++ {
		budget := int(V1LogprobAnomalyBudget(uint32(n)))
		for _, k := range []int{1, 2, 3, budget / 2, budget} {
			if k < 1 || k > budget {
				continue
			}
			ps := i8Fill(n, i8Noise)
			for j := 0; j < k; j++ {
				ps[(j*7+1)%n] = i8Cliff
			}
			require.NotEqual(t, vReject, i8Judge(t, c, ps), "n=%d with %d cliffs", n, k)
			// I8: the same count split between missing positions and cliffs.
			if k >= 2 && n > k {
				for j := 0; j < k/2; j++ {
					ps[(j*7+1)%n].status = 1
				}
				require.NotEqual(t, vReject, i8Judge(t, c, ps), "n=%d with %d cliffs and missing", n, k)
			}
		}
		if budget < n && n >= 8 && n-budget <= 99 {
			ps := i8Fill(n, i8Noise)
			for j := 0; j <= budget; j++ {
				ps[j] = i8Cliff
			}
			require.Equal(t, vReject, i8Judge(t, c, ps), "n=%d with t(n)+1 cliffs", n)
		}
	}
}

// H1: a Worker that marks positions missing spends the budget with them; past
// t(n_all) the sample is a hard reject whatever its few finite values.
func TestI8MissingPositionsUseTheBudget(t *testing.T) {
	c := i8BudgetJudge()
	for _, n := range []int{8, 16, 32, 64, 100, 128, 500, 4096} {
		budget := int(V1LogprobAnomalyBudget(uint32(n)))
		for _, finite := range []int{1, 7, n - budget - 1} {
			if finite < 1 || finite >= n {
				continue
			}
			ps := i8Fill(n, i8Garbage)
			for i := 0; i < n-finite; i++ {
				ps[i].status = 1 + i%2 // missing and non-finite alike
			}
			require.Equal(t, vReject, i8Judge(t, c, ps), "n=%d with %d finite forged positions", n, finite)
		}
		// Exactly t(n) missing positions among honest ones: never a hard reject.
		ps := i8Fill(n, i8Noise)
		for i := 0; i < budget; i++ {
			ps[i*n/budget].status = 1
		}
		require.NotEqual(t, vReject, i8Judge(t, c, ps), "n=%d with t(n) missing positions", n)
		// One more: a hard reject.
		ps = i8Fill(n, i8Noise)
		for i := 0; i <= budget && budget < n; i++ {
			ps[i].status = 1
		}
		if budget < n {
			require.Equal(t, vReject, i8Judge(t, c, ps), "n=%d with t(n)+1 missing positions", n)
		}
	}
	// The audit's example: 7 finite, 93 missing.
	ps := i8Fill(100, i8Garbage)
	for i := 7; i < 100; i++ {
		ps[i].status = 1
	}
	require.Equal(t, vReject, i8Judge(t, c, ps))
	// Under a V1 profile (the Verifier's SummaryV3) the same sample is a hard
	// reject too: its 7 garbage positions reach every tail.
}

// L4: a zero-token output is not hard-rejected under an anomaly-budget
// profile; a V1 profile keeps its verdict.
func TestI8ZeroTokenOutput(t *testing.T) {
	s := i8Sample(i8PanelSummary(nil))
	got, err := i8BudgetJudge().JudgeV1Sample(s)
	require.NoError(t, err)
	require.Equal(t, vPass, got)
	got, err = i5SeedJudge().JudgeV1Sample(s)
	require.NoError(t, err)
	require.Equal(t, vReject, got)
}

// The reject-side discount: worked examples with and without missing
// positions; a summary without finite positions and a disabled metric pass
// through unchanged; the input summary is not modified.
func TestI7RejectSummaryDiscount(t *testing.T) {
	c := i8BudgetJudge()
	// 64 positions (t = 19), mean 0.34: (340000 x 64 - 19 x 1e6) / 64 = 43125.
	m := MetricSummaryV1{FiniteCount: 64, MeanAbsLogprobDiffFp_1E6: 340_000, RankDeltaNonzeroRateFp_1E6: 312_500,
		XTopkJaccardMeanFp_1E6: &MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: 700_000},
		XUnionJsP99Fp_1E6:      &MetricSummaryV1_UnionJsP99Fp_1E6{}}
	b, over := V1LogprobEffectiveBudget(m.FiniteCount, m.MissingComparedCount)
	require.False(t, over)
	require.Equal(t, uint64(19), b)
	r := v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds, b)
	require.Equal(t, uint32(43_125), r.MeanAbsLogprobDiffFp_1E6)
	require.Equal(t, uint32(15_625), r.RankDeltaNonzeroRateFp_1E6)
	require.Equal(t, uint32(996_875), r.GetTopkJaccardMeanFp_1E6())
	require.Equal(t, uint32(700_000), m.GetTopkJaccardMeanFp_1E6())
	// I8: 60 finite + 4 missing (t(64) = 19, budget left 15):
	// (340000 x 60 - 15 x 1e6) / 60 = 90000.
	m.FiniteCount, m.MissingComparedCount = 60, 4
	b, over = V1LogprobEffectiveBudget(m.FiniteCount, m.MissingComparedCount)
	require.False(t, over)
	require.Equal(t, uint64(15), b)
	require.Equal(t, uint32(90_000), v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds, b).MeanAbsLogprobDiffFp_1E6)
	_, over = V1LogprobEffectiveBudget(44, 20)
	require.True(t, over)
	// 4 positions under the floor 16 (t = 4): everything discounted to zero.
	m = MetricSummaryV1{FiniteCount: 4, MeanAbsLogprobDiffFp_1E6: 1_000_000, RankDeltaNonzeroRateFp_1E6: 1_000_000}
	r = v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds, 4)
	require.Zero(t, r.MeanAbsLogprobDiffFp_1E6)
	require.Zero(t, r.RankDeltaNonzeroRateFp_1E6)
	// No finite position: unchanged (the Verifier's worst values reject).
	m = MetricSummaryV1{MissingComparedCount: 3, MeanAbsLogprobDiffFp_1E6: 4_294_967_295}
	require.Equal(t, m, v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds, 3))
	// Disabled rank comparison: the field is left alone.
	spec := c.Spec
	spec.CompareRankDelta = false
	m = MetricSummaryV1{FiniteCount: 64}
	require.Equal(t, uint32(0), v1AnomalyBudgetRejectSummary(m, spec, c.Thresholds, 19).RankDeltaNonzeroRateFp_1E6)
}

// A V1 profile reads the summary as before the budget: a 64-position summary
// with mean 0.34 hard-rejects (0.34 >= 0.3); an anomaly-budget profile
// discounts it to GRAY.
func TestI7LegacyJudgeUnchanged(t *testing.T) {
	m := MetricSummaryV1{FiniteCount: 64, MeanAbsLogprobDiffFp_1E6: 340_000, ComparedRankCount: 64, ComparedTopkCount: 64,
		XTopkJaccardMeanFp_1E6: &MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: 1_000_000},
		XUnionJsP99Fp_1E6:      &MetricSummaryV1_UnionJsP99Fp_1E6{}}
	raw, err := JudgeMetricSample(m, i5SeedJudge().Spec, i5SeedJudge().Thresholds)
	require.NoError(t, err)
	require.Equal(t, MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_REJECT, raw)
	got, err := i5SeedJudge().JudgeV1Sample(i8Sample(m))
	require.NoError(t, err)
	require.Equal(t, vReject, got)
	got, err = i8BudgetJudge().JudgeV1Sample(i8Sample(m))
	require.NoError(t, err)
	require.Equal(t, vGray, got)
}
