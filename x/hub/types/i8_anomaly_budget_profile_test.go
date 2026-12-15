package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// i8Profile is validProfileState under the given verification selectors and
// metrics, with its evidence schema hash recomputed.
func i8Profile(t *testing.T, judgment, aggregation string, metrics shared.MetricSpec, thresholds shared.VerificationThresholds) ProfileState {
	t.Helper()
	s := validProfileState("model-i8-anomaly-budget", 1)
	s.VerificationProfile.JudgmentFunctionVersion = judgment
	s.VerificationProfile.MetricAggregateProofVersion = aggregation
	s.VerificationProfile.Metrics = metrics
	s.VerificationThresholds = thresholds
	hash, err := EvidenceSchemaHash(shared.ModelProfileProjection{
		ModelId: s.ModelId, ProfileVersion: s.ProfileVersion, TokenizerHash: s.TokenizerHash, RequiredTopK: s.RequiredTopK,
		GenerationType: s.GenerationType, VerificationProfile: s.VerificationProfile, BatchVerification: s.BatchVerification,
		SchemaHash: s.SchemaHash,
	})
	require.NoError(t, err)
	s.VerificationProfile.EvidenceSchemaHash = hash
	return s
}

// I8 (audit M1, M3): a text profile names the V1 pair or the anomaly-budget
// pair; a mixed pair is refused; an anomaly-budget profile registers only
// with reachable averaged reject lines; a V1 profile is not checked.
func TestI8AnomalyBudgetProfileValidation(t *testing.T) {
	all := shared.MetricSpec{ComparedTopK: 8, NumericScale: shared.NumericScale_NUMERIC_SCALE_FP_1E6,
		CompareLogprobDiff: true, CompareRankDelta: true, CompareTopkJaccard: true, CompareUnionJs: true}
	seed := shared.VerificationThresholds{PassMinFiniteCount: 16,
		PassMeanAbsLogprobDiffMax: 50_000, PassAbsLogprobDiffP95Max: 100_000, PassAbsLogprobDiffP99Max: 200_000,
		PassRankDeltaNonzeroRateMax: 50_000, PassTopkJaccardMeanMin: 900_000, PassUnionJsP99Max: 50_000,
		RejectMeanAbsLogprobDiffMin: 300_000, RejectAbsLogprobDiffP95Min: 500_000, RejectAbsLogprobDiffP99Min: 800_000,
		RejectRankDeltaNonzeroRateMin: 300_000, RejectTopkJaccardMeanMax: 600_000, RejectUnionJsP99Min: 200_000}
	// The I7 recommended calibration (Qwen3.5-9B-FP8): mean, rank and Jaccard
	// reject lines beyond reach after the discount.
	recommended := seed
	recommended.RejectMeanAbsLogprobDiffMin, recommended.RejectRankDeltaNonzeroRateMin, recommended.RejectTopkJaccardMeanMax = 1_025_457, 937_500, 0
	recommended.PassTopkJaccardMeanMin = 634_068

	jV1, aV1 := shared.JudgmentFunctionVersionV1, shared.MetricAggregateProofVersionV1
	jAB, aAB := shared.JudgmentFunctionVersionAnomalyBudgetV1, shared.MetricAggregateProofVersionAnomalyBudgetV1

	require.NoError(t, i8Profile(t, jV1, aV1, all, seed).Validate())
	require.NoError(t, i8Profile(t, jV1, aV1, all, recommended).Validate(), "a V1 profile keeps its rules")
	require.NoError(t, i8Profile(t, jAB, aAB, all, seed).Validate())
	require.ErrorContains(t, i8Profile(t, jAB, aV1, all, seed).Validate(), "unsupported profile verification wire identifiers")
	require.ErrorContains(t, i8Profile(t, jV1, aAB, all, seed).Validate(), "unsupported profile verification wire identifiers")
	require.ErrorContains(t, i8Profile(t, jAB, aAB, all, recommended).Validate(), "reject_mean_abs_logprob_diff_min 1025457 is unreachable")

	for _, tc := range []struct {
		name string
		edit func(*shared.VerificationThresholds)
		want string
	}{
		{"mean at the limit", func(t *shared.VerificationThresholds) { t.RejectMeanAbsLogprobDiffMin = 800_000 }, "reject_mean_abs_logprob_diff_min"},
		{"rank at the limit", func(t *shared.VerificationThresholds) { t.RejectRankDeltaNonzeroRateMin = 800_000 }, "reject_rank_delta_nonzero_rate_min"},
		{"jaccard at the limit", func(t *shared.VerificationThresholds) { t.RejectTopkJaccardMeanMax = 200_000 }, "reject_topk_jaccard_mean_max"},
		{"mean just below", func(t *shared.VerificationThresholds) { t.RejectMeanAbsLogprobDiffMin = 799_999 }, ""},
		{"jaccard just above", func(t *shared.VerificationThresholds) { t.RejectTopkJaccardMeanMax = 200_001 }, ""},
	} {
		th := seed
		tc.edit(&th)
		err := i8Profile(t, jAB, aAB, all, th).Validate()
		if tc.want == "" {
			require.NoError(t, err, tc.name)
		} else {
			require.ErrorContains(t, err, tc.want, tc.name)
		}
	}
	// A metric that is not compared is not checked.
	meanOnly := all
	meanOnly.CompareRankDelta, meanOnly.CompareTopkJaccard = false, false
	th := recommended
	th.RejectMeanAbsLogprobDiffMin = 700_000
	require.NoError(t, i8Profile(t, jAB, aAB, meanOnly, th).Validate())
}
