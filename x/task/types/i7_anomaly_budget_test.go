package types

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

type i7Vectors struct {
	Constants struct {
		AnomalyPBps        uint32 `json:"anomaly_p_bps"`
		AnomalyAlphaNum    uint64 `json:"anomaly_alpha_num"`
		AnomalyAlphaDen    uint64 `json:"anomaly_alpha_den"`
		AnomalyFractionBps uint32 `json:"anomaly_fraction_bps"`
		AnomalyBinomMaxN   uint32 `json:"anomaly_binom_max_n"`
		MeanCapFp1e6       uint32 `json:"mean_cap_fp_1e6"`
	} `json:"constants"`
	Thresholds map[string]map[string]uint32 `json:"thresholds"`
	Budget     []struct {
		N uint32 `json:"n"`
		T uint32 `json:"t"`
	} `json:"budget"`
	Cases []struct {
		Name           string            `json:"name"`
		Summary        map[string]uint32 `json:"summary"`
		ThresholdsName string            `json:"thresholds_name"`
		Verdict        string            `json:"verdict"`
	} `json:"cases"`
}

func i7LoadVectors(t *testing.T) i7Vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/v1_logprob_judge_v1.json") // wire testdata/v1/task, byte copy
	require.NoError(t, err)
	var v i7Vectors
	require.NoError(t, json.Unmarshal(raw, &v))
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

// The constants and t(n) are the wire contract's (docs/V1_LOGPROB_JUDGE.md).
func TestI7AnomalyBudgetVectors(t *testing.T) {
	v := i7LoadVectors(t)
	require.Equal(t, V1LogprobAnomalyPBps, v.Constants.AnomalyPBps)
	require.Equal(t, V1LogprobAnomalyAlphaNum, v.Constants.AnomalyAlphaNum)
	require.Equal(t, V1LogprobAnomalyAlphaDen, v.Constants.AnomalyAlphaDen)
	require.Equal(t, V1LogprobAnomalyFractionBps, v.Constants.AnomalyFractionBps)
	require.Equal(t, V1LogprobAnomalyBinomMaxN, v.Constants.AnomalyBinomMaxN)
	require.Equal(t, V1LogprobMeanCapFp1e6, v.Constants.MeanCapFp1e6)
	require.NotEmpty(t, v.Budget)
	for _, b := range v.Budget {
		require.Equal(t, b.T, V1LogprobAnomalyBudget(b.N), "t(%d)", b.N)
	}
}

// t(n) never decreases, never exceeds n, covers every output of at most 7
// positions, and from 128 on is at least a fifth of the positions.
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
	require.Equal(t, uint32(858_993_459), V1LogprobAnomalyBudget(4_294_967_295))
}

// Every verdict of the wire vectors.
func TestI7JudgeVectors(t *testing.T) {
	v := i7LoadVectors(t)
	require.NotEmpty(t, v.Cases)
	for _, tc := range v.Cases {
		c := i5SeedJudge()
		c.Thresholds = i7ThresholdsFrom(v.Thresholds[tc.ThresholdsName])
		got, err := c.JudgeV1Sample(V1Sample{MetricSummary: i7SummaryFrom(tc.Summary),
			BillingCheckVerdict: BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED})
		require.NoError(t, err, tc.Name)
		want := map[string]V1SampleVerdictV1{"PASS": vPass, "GRAY": vGray, "HARD_REJECT": vReject}[tc.Verdict]
		require.Equal(t, want, got, tc.Name)
	}
}

// The red line: honest cliff positions (24 nat, a rank change, J 0.1, JS
// 0.69) never hard-reject an order of 1 to 512 positions while their count
// stays within the budget, whatever the honest noise around them; one past
// the budget does from 8 positions on (up to 100 positions left).
func TestI7CliffsWithinTheBudgetNeverHardReject(t *testing.T) {
	c := i5SeedJudge()
	cliff := i5Position{diff: 24_000_000, rank: true, jaccard: 100_000, js: 690_000}
	noise := i5Position{diff: 40_000, jaccard: 950_000, js: 2_000}
	for n := 1; n <= 512; n++ {
		budget := int(V1LogprobAnomalyBudget(uint32(n)))
		for _, k := range []int{1, 2, 3, budget / 2, budget} {
			if k < 1 || k > budget {
				continue
			}
			ps := i5Positions(n, noise)
			for j := 0; j < k; j++ {
				ps[(j*7+1)%n] = cliff
			}
			got, _ := i5Judge(t, c, ps)
			require.NotEqual(t, vReject, got, "n=%d with %d cliffs", n, k)
		}
		// While at most 100 positions are left the p99 is their maximum, so
		// one cliff past the budget reaches it (beyond, the p99 itself leaves
		// out 1% more).
		if budget < n && n >= 8 && n-budget <= 100 {
			ps := i5Positions(n, noise)
			for j := 0; j <= budget; j++ {
				ps[j] = cliff
			}
			got, _ := i5Judge(t, c, ps)
			require.Equal(t, vReject, got, "n=%d with t(n)+1 cliffs", n)
		}
	}
}

// The reject-side discount: worked examples, a summary without finite
// positions and a disabled metric pass through unchanged, the input summary is
// not modified.
func TestI7RejectSummaryDiscount(t *testing.T) {
	c := i5SeedJudge()
	// 64 positions (t = 19), mean 0.34: (340000 x 64 - 19 x 1e6) / 64 = 43125.
	m := MetricSummaryV1{FiniteCount: 64, MeanAbsLogprobDiffFp_1E6: 340_000, RankDeltaNonzeroRateFp_1E6: 312_500,
		XTopkJaccardMeanFp_1E6: &MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: 700_000},
		XUnionJsP99Fp_1E6:      &MetricSummaryV1_UnionJsP99Fp_1E6{}}
	r := v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds)
	require.Equal(t, uint32(43_125), r.MeanAbsLogprobDiffFp_1E6)
	require.Equal(t, uint32(15_625), r.RankDeltaNonzeroRateFp_1E6) // (20 - 19) / 64
	require.Equal(t, uint32(996_875), r.GetTopkJaccardMeanFp_1E6()) // deficit (19.2 - 19) / 64 = 3125
	require.Equal(t, uint32(700_000), m.GetTopkJaccardMeanFp_1E6())
	// 4 positions under the floor 16 (t = 4): everything discounted to zero.
	m = MetricSummaryV1{FiniteCount: 4, MeanAbsLogprobDiffFp_1E6: 1_000_000, RankDeltaNonzeroRateFp_1E6: 1_000_000}
	r = v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds)
	require.Zero(t, r.MeanAbsLogprobDiffFp_1E6)
	require.Zero(t, r.RankDeltaNonzeroRateFp_1E6)
	// No finite position: unchanged (the Verifier's worst values reject).
	m = MetricSummaryV1{MissingComparedCount: 3, MeanAbsLogprobDiffFp_1E6: 4_294_967_295}
	require.Equal(t, m, v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds))
	// Disabled rank comparison: the field is left alone.
	spec := c.Spec
	spec.CompareRankDelta = false
	m = MetricSummaryV1{FiniteCount: 64}
	require.Equal(t, uint32(0), v1AnomalyBudgetRejectSummary(m, spec, c.Thresholds).RankDeltaNonzeroRateFp_1E6)
}

// The legacy round judge reads the summary as it is (no budget).
func TestI7LegacyJudgeUnchanged(t *testing.T) {
	c := i5SeedJudge()
	m := MetricSummaryV1{FiniteCount: 64, MeanAbsLogprobDiffFp_1E6: 340_000, ComparedRankCount: 64, ComparedTopkCount: 64,
		XTopkJaccardMeanFp_1E6: &MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: 1_000_000},
		XUnionJsP99Fp_1E6:      &MetricSummaryV1_UnionJsP99Fp_1E6{}}
	raw, err := JudgeMetricSample(m, c.Spec, c.Thresholds)
	require.NoError(t, err)
	require.Equal(t, MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_REJECT, raw)
	got, err := c.JudgeV1Sample(V1Sample{MetricSummary: m, BillingCheckVerdict: BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED})
	require.NoError(t, err)
	require.Equal(t, vGray, got)
}
