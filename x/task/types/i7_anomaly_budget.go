package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// I7 / I8: the anomaly budget of the V1 logprob judge.
//
// On a real model an honest output carries a few isolated positions where the
// Worker's step-by-step decode and the Verifier's prefill disagree by several
// nats ("cliff" positions: about 0.5% of the positions of Qwen3.5-9B-FP8 on
// completion prompts, at any depth, in batched and unbatched runs alike, up to
// 7% of one order's positions). With nearest-rank tails, p95 of fewer than 20
// positions and p99 of at most 100 are the maximum, so one cliff
// hard-rejected an honest order.
//
// The budget applies only to a profile whose judgment function is
// shared.JudgmentFunctionVersionAnomalyBudgetV1 (and aggregation
// shared.MetricAggregateProofVersionAnomalyBudgetV1). A profile naming the V1
// pair keeps the judgment it had before the budget (I5: v1ShortOutputSummary
// then JudgeMetricSample on the Verifier's SummaryV3), bit for bit.
//
// A sample of n_all = finite + missing compared positions is allowed t(n_all)
// anomalous positions:
//
//	t(n) = v1LogprobAnomalyBudgetTable[n]   0 <= n <= 255
//	t(n) = floor(n / 5)                     n >= 256
//
// The table is min(n, max(c_B(n) - 1, floor(n * 2000 / 10000))), c_B(n) the
// least c in [1, n+1] with BinomTailExceeds(n, 500, c, 1, 10^10) false: a
// binomial bound on the number of anomalous positions at a 5% per-position
// rate and a 1e-10 tail (the chain's exact integer test, which errs towards a
// larger c), floored at a fifth of the positions to cover the spread of the
// honest rate between orders. TestV1LogprobAnomalyBudgetTable checks every
// entry against BinomTailExceeds.
//
// A missing position (the Worker gave no finite value; a Verifier that lacks
// its own value at a position the Worker filled does not commit a sample at
// all, cortex v1verify) uses the budget first (I8, audit H1): when
// missing > t(n_all) the sample is a hard reject; otherwise the budget left
// for anomalous values is b = t(n_all) - missing. The Verifier's summary
// (cortex metric.SummaryV1PanelV3) drops the b largest values from p95, p99
// and union JS p99 and caps every position at 1 nat in the mean; the chain
// discounts the b worst positions' largest share from the averaged metrics on
// the reject side only (v1AnomalyBudgetRejectSummary). The pass side is the
// I5 floor, unchanged.
//
// Consequences, all disclosed (I8 FIX_NOTES): an output of at most 7
// compared positions is never hard-rejected unless all of them are missing;
// t(16) = 10, t(32) = 14, t(64) = 19, t(128) = 27 positions of any value
// reach GRAY at most; with the I7 recommended calibration only the trimmed
// tails and union JS can hard-reject (shared.ValidateAnomalyBudgetRejectLines
// refuses such a profile at registration).
//
// The numbers are protocol constants of the judgment, not parameters.
const (
	V1LogprobAnomalyPBps        = uint32(500)
	V1LogprobAnomalyAlphaNum    = uint64(1)
	V1LogprobAnomalyAlphaDen    = uint64(10_000_000_000)
	V1LogprobAnomalyFractionBps = shared.V1LogprobAnomalyFractionBps
	V1LogprobAnomalyBinomMaxN   = uint32(255)
	V1LogprobMeanCapFp1e6       = shared.V1LogprobMeanCapFp1e6
)

// v1LogprobAnomalyBudgetTable is t(n) for n = 0..255 (see above).
var v1LogprobAnomalyBudgetTable = [256]uint8{
	0, 1, 2, 3, 4, 5, 6, 7, 7, 8, 8, 8, 9, 9, 9, 10,
	10, 10, 11, 11, 11, 11, 11, 12, 12, 12, 12, 13, 13, 13, 13, 13,
	14, 14, 14, 14, 14, 14, 15, 15, 15, 15, 15, 16, 16, 16, 16, 16,
	16, 17, 17, 17, 17, 17, 17, 17, 18, 18, 18, 18, 18, 18, 19, 19,
	19, 19, 19, 19, 19, 20, 20, 20, 20, 20, 20, 20, 20, 21, 21, 21,
	21, 21, 21, 21, 22, 22, 22, 22, 22, 22, 22, 22, 23, 23, 23, 23,
	23, 23, 23, 23, 24, 24, 24, 24, 24, 24, 24, 24, 25, 25, 25, 25,
	25, 25, 25, 25, 26, 26, 26, 26, 26, 26, 26, 26, 26, 27, 27, 27,
	27, 27, 27, 27, 27, 27, 28, 28, 28, 28, 28, 28, 28, 28, 28, 29,
	29, 29, 29, 29, 29, 29, 30, 30, 30, 30, 30, 31, 31, 31, 31, 31,
	32, 32, 32, 32, 32, 33, 33, 33, 33, 33, 34, 34, 34, 34, 34, 35,
	35, 35, 35, 35, 36, 36, 36, 36, 36, 37, 37, 37, 37, 37, 38, 38,
	38, 38, 38, 39, 39, 39, 39, 39, 40, 40, 40, 40, 40, 41, 41, 41,
	41, 41, 42, 42, 42, 42, 42, 43, 43, 43, 43, 43, 44, 44, 44, 44,
	44, 45, 45, 45, 45, 45, 46, 46, 46, 46, 46, 47, 47, 47, 47, 47,
	48, 48, 48, 48, 48, 49, 49, 49, 49, 49, 50, 50, 50, 50, 50, 51,
}

// v1LogprobAnomalyBudgetN is t(n) over a 64-bit count (n_all may be the sum
// of two uint32 counts).
func v1LogprobAnomalyBudgetN(n uint64) uint64 {
	if n < uint64(len(v1LogprobAnomalyBudgetTable)) {
		return uint64(v1LogprobAnomalyBudgetTable[n])
	}
	return n / 5 // = floor(n * 2000 / 10000)
}

// V1LogprobAnomalyBudget is t(n), the number of a sample's n compared
// positions that may be anomalous before the sample can be hard-rejected.
func V1LogprobAnomalyBudget(n uint32) uint32 {
	return uint32(v1LogprobAnomalyBudgetN(uint64(n)))
}

// V1LogprobEffectiveBudget is the budget a sample's anomalous values may use:
// t(n_all) - missing, n_all = finite + missing. over is true when the missing
// positions alone exceed t(n_all) (the sample is then a hard reject, and the
// Verifier drops nothing from its tails).
func V1LogprobEffectiveBudget(finite, missing uint32) (budget uint64, over bool) {
	t := v1LogprobAnomalyBudgetN(uint64(finite) + uint64(missing))
	if uint64(missing) > t {
		return 0, true
	}
	return t - uint64(missing), false
}

// validateV1AnomalyBudgetSummary is the range of a summary aggregated under
// shared.MetricAggregateProofVersionAnomalyBudgetV1 (I8, audit M1): with a
// finite position the capped mean is at most 1 nat, and when the budget
// covers every finite position the trimmed tails are 0. A Verifier that
// aggregated otherwise (one that predates the budget computes untrimmed,
// uncapped values) is refused at reveal instead of being judged under rules
// its summary does not follow.
func validateV1AnomalyBudgetSummary(m MetricSummaryV1, spec shared.MetricSpec) error {
	if m.FiniteCount == 0 {
		return nil
	}
	if spec.CompareLogprobDiff && m.MeanAbsLogprobDiffFp_1E6 > V1LogprobMeanCapFp1e6 {
		return fmt.Errorf("an anomaly-budget summary caps the mean at %d per position; it carries %d",
			V1LogprobMeanCapFp1e6, m.MeanAbsLogprobDiffFp_1E6)
	}
	budget, over := V1LogprobEffectiveBudget(m.FiniteCount, m.MissingComparedCount)
	if !over && budget >= uint64(m.FiniteCount) {
		if spec.CompareLogprobDiff && (m.AbsLogprobDiffP95Fp_1E6 != 0 || m.AbsLogprobDiffP99Fp_1E6 != 0) {
			return fmt.Errorf("an anomaly-budget summary whose budget covers every finite position has no abs diff tail")
		}
		if spec.CompareUnionJs && m.GetUnionJsP99Fp_1E6() != 0 {
			return fmt.Errorf("an anomaly-budget summary whose budget covers every finite position has no union JS tail")
		}
	}
	return nil
}

// v1AnomalyBudgetRejectSummary is the summary the reject lines of the
// anomaly-budget judgment read: the averaged metrics without the largest
// share the budget's worst positions can carry (each at most
// V1LogprobMeanCapFp1e6 of mean, one rank change, one unit of Jaccard
// deficit), over the denominator of the I5 floor (pass_min_finite_count for a
// short output, finite_count otherwise), rounded down. The tails are the
// Verifier's (already without the budget's largest values). A sample without
// a finite position is returned unchanged.
func v1AnomalyBudgetRejectSummary(m MetricSummaryV1, spec shared.MetricSpec, t shared.VerificationThresholds, budget uint64) MetricSummaryV1 {
	finite := uint64(m.FiniteCount)
	if finite == 0 {
		return m
	}
	den := finite
	if n, floor := finite+uint64(m.MissingComparedCount), uint64(t.PassMinFiniteCount); n < floor {
		den = floor
	}
	// discount is floor(max(0, v x finite - sub) / den) <= v (den >= finite).
	discount := func(v uint32, sub uint64) uint32 {
		total := uint64(v) * finite
		if total <= sub {
			return 0
		}
		return uint32((total - sub) / den)
	}
	out := m
	if spec.CompareLogprobDiff {
		out.MeanAbsLogprobDiffFp_1E6 = discount(m.MeanAbsLogprobDiffFp_1E6, budget*uint64(V1LogprobMeanCapFp1e6))
	}
	if spec.CompareRankDelta {
		out.RankDeltaNonzeroRateFp_1E6 = discount(m.RankDeltaNonzeroRateFp_1E6, budget*uint64(metricFixedPointOne))
	}
	if spec.CompareTopkJaccard && m.XTopkJaccardMeanFp_1E6 != nil {
		if value := m.GetTopkJaccardMeanFp_1E6(); value <= metricFixedPointOne {
			out.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{
				TopkJaccardMeanFp_1E6: metricFixedPointOne - discount(metricFixedPointOne-value, budget*uint64(metricFixedPointOne)),
			}
		}
	}
	return out
}

// judgeV1AnomalyBudget is the logprob branch of JudgeV1Sample under an
// anomaly-budget profile.
func (c V1JudgeConfig) judgeV1AnomalyBudget(m MetricSummaryV1) (V1SampleVerdictV1, error) {
	// PASS side: the I5 short-output floor.
	passSummary, passThresholds := v1ShortOutputSummary(m, c.Spec, c.Thresholds)
	if err := validateMetricJudgmentInputs(passSummary, c.Spec, passThresholds); err != nil {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_UNSPECIFIED, err
	}
	// I8 L4: a zero-token output (legal: a max_output_duration that ran out
	// before the first token) has no position to compare and bills nothing.
	// Its summary's empty ratios (Jaccard 0) must not read as a forgery.
	if m.FiniteCount == 0 && m.MissingComparedCount == 0 {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS, nil
	}
	// I8 H1: missing positions use the budget first.
	budget, over := V1LogprobEffectiveBudget(m.FiniteCount, m.MissingComparedCount)
	if over {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT, nil
	}
	if metricRejects(v1AnomalyBudgetRejectSummary(m, c.Spec, c.Thresholds, budget), c.Spec, c.Thresholds) {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT, nil
	}
	if metricPasses(passSummary, c.Spec, passThresholds) {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS, nil
	}
	return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_GRAY, nil
}
