package types

import (
	"math/big"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// I5 item 1: the V1 judge of a short output.
//
// pass_min_finite_count is the number of compared positions a sample needs to
// pass. An output with fewer generated tokens can never reach it, so every
// honest answer shorter than it (16 in the shipped profiles) was INCONCLUSIVE
// -> GRAY: the user refunded and the Worker unpaid for work done right (I4
// Run A1: all 24 sampled 8-token orders of the honest Workers). The design
// (V1.6 §13.x item 2) floors the denominator of the averaged metrics instead
// of refusing short orders, and accepts that one short order carries little
// evidence (§13.x item 4: short cheats are caught by the gray count and
// probes, never by one sample).
//
// The rule (logprob judge only; n = finite_count + missing_compared_count, the
// output's compared positions, and N = pass_min_finite_count):
//
//   - n >= N, n = 0 (no output), or no finite position: unchanged.
//   - 0 < n < N: the order is judged as if it had N positions, the N - n it
//     lacks agreeing exactly. Every one of its n positions must be compared
//     (pass_min_finite_count becomes n), and the averaged metrics take the
//     denominator N instead of n: mean_abs_logprob_diff and
//     rank_delta_nonzero_rate are scaled by n / N, topk_jaccard_mean moves
//     toward 1 by the same share. The tail metrics (p95, p99, union JS p99)
//     are not touched: they stay those of the n real positions. For n < 20
//     the nearest-rank p95 / p99 of n values is their maximum, so every
//     position must stay within the pass line on its own -- a short order is
//     held to a per-position bar at least as strict as a long one's (which may
//     put 5% of its positions above the p95 line), and one forged position
//     still hard-rejects it through the p95 / p99 reject lines.
//
// I7 changed the tails and the reject side (i7_anomaly_budget.go): the
// Verifier's tails now drop the t(n) largest values (t(n) = n for n <= 7), and
// this floored summary is the PASS side only. A short output with a few
// anomalous positions is GRAY through its capped, floored mean; it is never
// hard-rejected by them.
//
// What it gives up is statistical power, not the bar: the mean and the rates
// of a few positions move with one position. In exchange a single rank flip
// in a 1- to 3-token honest answer (rate 1/3 or more, past the 30% reject
// line) no longer hard-rejects it: with the floor one flip is 1/N.
func v1ShortOutputSummary(m MetricSummaryV1, spec shared.MetricSpec, t shared.VerificationThresholds) (MetricSummaryV1, shared.VerificationThresholds) {
	floor := uint64(t.PassMinFiniteCount)
	finite := uint64(m.FiniteCount)
	n := finite + uint64(m.MissingComparedCount)
	if n == 0 || finite == 0 || n >= floor {
		return m, t
	}
	t.PassMinFiniteCount = uint32(n)
	scale := func(v uint32) uint32 { return v1ScaleHalfUp(v, finite, floor) }
	out := m
	if spec.CompareLogprobDiff {
		out.MeanAbsLogprobDiffFp_1E6 = scale(m.MeanAbsLogprobDiffFp_1E6)
	}
	if spec.CompareRankDelta {
		out.RankDeltaNonzeroRateFp_1E6 = scale(m.RankDeltaNonzeroRateFp_1E6)
	}
	if spec.CompareTopkJaccard && m.XTopkJaccardMeanFp_1E6 != nil {
		if value := m.GetTopkJaccardMeanFp_1E6(); value <= metricFixedPointOne {
			out.XTopkJaccardMeanFp_1E6 = &MetricSummaryV1_TopkJaccardMeanFp_1E6{
				TopkJaccardMeanFp_1E6: metricFixedPointOne - scale(metricFixedPointOne-value),
			}
		}
	}
	return out, t
}

// v1ScaleHalfUp is round_half_up(v * num / den) for 0 < num < den (so the
// result is at most v): floor((2 v num + den) / (2 den)).
func v1ScaleHalfUp(v uint32, num, den uint64) uint32 {
	x := new(big.Int).Mul(new(big.Int).SetUint64(uint64(v)), new(big.Int).SetUint64(2*num))
	x.Add(x, new(big.Int).SetUint64(den))
	x.Quo(x, new(big.Int).SetUint64(2*den))
	return uint32(x.Uint64())
}
