package types

import (
	shared "github.com/TrueOpen/node/x/shared/types"
)

// I7: the anomaly budget of the V1 logprob judge.
//
// On a real model an honest output carries a few isolated positions where the
// Worker's step-by-step decode and the Verifier's prefill disagree by several
// nats ("cliff" positions: about 0.5% of the positions of Qwen3.5-9B-FP8 on
// completion prompts, at any depth, in batched and unbatched runs alike, up to
// 7% of one order's positions). With nearest-rank tails, p95 of fewer than 20
// positions and p99 of at most 100 are the maximum, so one cliff
// hard-rejected an honest order; most honest orders of 32 or more tokens
// carried one (I7 FIX_NOTES).
//
// A sample of n compared (finite) positions is therefore allowed t(n)
// anomalous positions before anything can hard-reject it:
//
//	t(0) = 0
//	t(n) = min(n, max(c_B(n) - 1, floor(n * 2000 / 10000)))   1 <= n <= 255
//	t(n) = floor(n * 2000 / 10000)                               n >= 256
//
// c_B(n) is the least c in [1, n+1] with
// BinomTailExceeds(n, 500, c, 1, 10^10) false: a binomial bound on the number
// of anomalous positions at a 5% per-position rate and a 1e-10 tail (the
// chain's exact integer test, which errs towards a larger c). The 20% floor
// covers the spread of the honest rate between orders (prompt to prompt), which
// a binomial with one rate does not: at long n the count follows the order's own
// rate, and the honest per-order maximum seen is 7% (3x below the floor).
//
// The Verifier's summary (cortex metric.SummaryV1PanelV3, wire
// docs/V1_LOGPROB_JUDGE.md) applies the budget to the tails: p95, p99 and
// union JS p99 are taken after dropping the t(n) largest values, and the mean
// caps every position at V1LogprobMeanCapFp1e6. The chain applies it to the
// averaged metrics on the reject side only (v1AnomalyBudgetRejectSummary): the
// mean, rank-delta rate and top-k Jaccard reach their reject lines only after
// the t(n) worst positions' largest possible share is taken out. The pass side
// is unchanged (with the I5 floor), so anomalous positions still keep a
// sample out of PASS (GRAY), where repeated misbehaviour is caught by the gray
// count and the probes (§5.4), never by one sample.
//
// Consequences, all by design (V1.6 §13.x item 4): an output of at most 7
// compared positions is never hard-rejected (t(n) = n), whatever its values;
// one of 8 is only when all 8 are anomalous; and up to t(n) forged positions
// in a longer output reach GRAY at most.
//
// The four numbers are protocol constants of the judgment, not parameters:
// the profile has no field for them (a governance-set budget needs new proto
// fields, I7 FIX_NOTES "申请"). Model registration must calibrate the reject
// lines so that the honest count of positions beyond them stays within the
// budget (the I7 beta-binomial bound, at most 1e-7 per order and metric).
const (
	V1LogprobAnomalyPBps        = uint32(500)
	V1LogprobAnomalyAlphaNum    = uint64(1)
	V1LogprobAnomalyAlphaDen    = uint64(10_000_000_000)
	V1LogprobAnomalyFractionBps = uint32(2_000)
	V1LogprobAnomalyBinomMaxN   = uint32(255)
	V1LogprobMeanCapFp1e6       = uint32(1_000_000)
)

// V1LogprobAnomalyBudget is t(n), the number of a sample's n compared
// positions that may be anomalous before the sample can be hard-rejected.
func V1LogprobAnomalyBudget(n uint32) uint32 {
	if n == 0 {
		return 0
	}
	frac := uint32(uint64(n) * uint64(V1LogprobAnomalyFractionBps) / 10_000)
	if n > V1LogprobAnomalyBinomMaxN {
		return frac
	}
	// Least c in [1, n+1] whose tail is within the budget; the test is
	// monotone in c (a larger c sums fewer terms) and false at c = n+1.
	lo, hi := uint32(1), n+1
	for lo < hi {
		mid := lo + (hi-lo)/2
		if shared.BinomTailExceeds(n, V1LogprobAnomalyPBps, mid, V1LogprobAnomalyAlphaNum, V1LogprobAnomalyAlphaDen) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	t := max(lo-1, frac)
	return min(t, n)
}

// v1AnomalyBudgetRejectSummary is the summary the reject lines of the V1
// logprob judge read: the averaged metrics without the largest share the
// t(finite_count) worst positions can carry (each at most
// V1LogprobMeanCapFp1e6 of mean, one rank change, one unit of Jaccard
// deficit), over the denominator of the I5 floor (pass_min_finite_count for a
// short output, finite_count otherwise), rounded down. The tails are the
// Verifier's (already without the t largest values). A sample without a finite
// position is returned unchanged.
func v1AnomalyBudgetRejectSummary(m MetricSummaryV1, spec shared.MetricSpec, t shared.VerificationThresholds) MetricSummaryV1 {
	finite := uint64(m.FiniteCount)
	if finite == 0 {
		return m
	}
	budget := uint64(V1LogprobAnomalyBudget(m.FiniteCount))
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
