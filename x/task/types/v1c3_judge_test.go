package types

import (
	"bytes"
	"encoding/hex"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func c3LogprobConfig() V1JudgeConfig {
	return V1JudgeConfig{
		Mode: V1JudgeLogprob,
		Spec: shared.MetricSpec{NumericScale: shared.NumericScale_NUMERIC_SCALE_FP_1E6, CompareLogprobDiff: true},
		Thresholds: shared.VerificationThresholds{
			PassMeanAbsLogprobDiffMax: 10_000, PassAbsLogprobDiffP95Max: 900_000, PassAbsLogprobDiffP99Max: 900_000,
			RejectMeanAbsLogprobDiffMin: 100_000, RejectAbsLogprobDiffP95Min: 1_000_000, RejectAbsLogprobDiffP99Min: 1_000_000,
		},
		Deviation: hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: 20_000},
	}
}

func c3Sample(mean uint32, billing BillingCheckVerdictV1) V1Sample {
	return V1Sample{MetricSummary: MetricSummaryV1{FiniteCount: 10, MeanAbsLogprobDiffFp_1E6: mean}, BillingCheckVerdict: billing}
}

const (
	c3Passed   = BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED
	c3Mismatch = BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH
	vPass      = V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS
	vGray      = V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_GRAY
	vReject    = V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT
)

func TestJudgeV1SampleLogprobAndBilling(t *testing.T) {
	c := c3LogprobConfig()
	for _, tc := range []struct {
		mean    uint32
		billing BillingCheckVerdictV1
		want    V1SampleVerdictV1
	}{
		{5_000, c3Passed, vPass},
		{50_000, c3Passed, vGray},
		// I7: 10 positions have an anomaly budget of 8, so a mean of 0.2
		// (at most 2 nat of capped deviation) is GRAY, never a hard reject.
		{200_000, c3Passed, vGray},
		{5_000, c3Mismatch, vReject},
	} {
		got, err := c.JudgeV1Sample(c3Sample(tc.mean, tc.billing))
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "mean %d billing %v", tc.mean, tc.billing)
	}
	// 100 positions (budget 24) at a mean of 0.5: (50 - 24) / 100 = 0.26 >= 0.1.
	long := c3Sample(500_000, c3Passed)
	long.MetricSummary.FiniteCount = 100
	got, err := c.JudgeV1Sample(long)
	require.NoError(t, err)
	require.Equal(t, vReject, got)
	_, err = c.JudgeV1Sample(c3Sample(5_000, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED))
	require.Error(t, err, "an explicit billing check is required")
	bad := c3Sample(5_000, c3Passed)
	bad.PrimaryMetrics = []uint32{1}
	_, err = c.JudgeV1Sample(bad)
	require.Error(t, err)
}

func TestJudgeV1SampleStepSlots(t *testing.T) {
	c := V1JudgeConfig{Mode: V1JudgeStep, Slots: []hubtypes.StepSlotThresholdV1{
		{SlotIndex: 0, PassMaxFp_1E6: 100, HardRejectMinFp_1E6: 1_000},
		{SlotIndex: 1, PassMaxFp_1E6: 200, HardRejectMinFp_1E6: 2_000},
	}}
	step := func(a, b uint32, breach bool) V1Sample {
		return V1Sample{PrimaryMetrics: []uint32{a, b}, IsolatedPositionBreach: breach, BillingCheckVerdict: c3Passed}
	}
	for _, tc := range []struct {
		s    V1Sample
		want V1SampleVerdictV1
	}{
		{step(50, 150, false), vPass},
		{step(50, 150, true), vGray},
		{step(101, 150, false), vGray},
		{step(50, 2_000, false), vReject},
	} {
		got, err := c.JudgeV1Sample(tc.s)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	_, err := c.JudgeV1Sample(V1Sample{PrimaryMetrics: []uint32{1}, BillingCheckVerdict: c3Passed})
	require.Error(t, err, "one value per slot")
	_, err = c.JudgeV1Sample(V1Sample{PrimaryMetrics: []uint32{1, 1}, MetricSummary: MetricSummaryV1{FiniteCount: 1}, BillingCheckVerdict: c3Passed})
	require.Error(t, err, "a step reveal carries no metric summary")
}

func verdictsOf(t *testing.T, c V1JudgeConfig, samples []V1Sample) []V1SampleVerdictV1 {
	out := make([]V1SampleVerdictV1, len(samples))
	for i, s := range samples {
		v, err := c.JudgeV1Sample(s)
		require.NoError(t, err)
		out[i] = v
	}
	return out
}

func TestAggregateV1PanelRules(t *testing.T) {
	c := c3LogprobConfig()
	agg := func(majority bool, samples ...V1Sample) V1PanelAggregate {
		return c.AggregateV1Panel(samples, verdictsOf(t, c, samples), majority)
	}
	// 3:0 agree.
	out := agg(false, c3Sample(1_000, c3Passed), c3Sample(2_000, c3Passed), c3Sample(3_000, c3Passed))
	require.True(t, out.Conclude)
	require.Equal(t, vPass, out.Verdict)
	require.False(t, out.Disagree)
	// One member deviates from both others: no direct finding (§14).
	out = agg(false, c3Sample(1_000, c3Passed), c3Sample(2_000, c3Passed), c3Sample(300_000, c3Passed))
	require.False(t, out.Conclude)
	require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_OUTLIER_DETECTED, out.ReferReason)
	require.True(t, out.Disagree)
	// Billing 2:1 with agreeing metrics: always the reference group (R3-04).
	out = agg(false, c3Sample(1_000, c3Passed), c3Sample(2_000, c3Passed), c3Sample(3_000, c3Mismatch))
	require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS, out.ReferReason)
	// Two reveals 1:1 in billing.
	out = agg(false, c3Sample(1_000, c3Passed), c3Sample(2_000, c3Mismatch))
	require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS, out.ReferReason)
	// Two reveals that deviate.
	out = agg(false, c3Sample(1_000, c3Passed), c3Sample(90_000, c3Passed))
	require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_OUTLIER_DETECTED, out.ReferReason)
	// Two agreeing reveals conclude.
	out = agg(false, c3Sample(1_000, c3Passed), c3Sample(2_000, c3Passed))
	require.True(t, out.Conclude)
	// One reveal is too few; it is not a disagreement (R4-1).
	out = agg(false, c3Sample(1_000, c3Passed))
	require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_INSUFFICIENT_REVEALS, out.ReferReason)
	require.False(t, out.Disagree)
	// 1:1:1 tiers without deviation beyond tolerance.
	out = agg(false, c3Sample(9_000, c3Passed), c3Sample(25_000, c3Passed), c3Sample(9_500, c3Mismatch))
	require.False(t, out.Conclude)

	// Reference majority: two agreeing references conclude and find the
	// independent member that deviates from both, or reports another billing.
	ref := func(mean uint32, billing BillingCheckVerdictV1) V1Sample {
		s := c3Sample(mean, billing)
		s.IsReference = true
		return s
	}
	out = agg(true, ref(1_000, c3Passed), ref(2_000, c3Passed), c3Sample(300_000, c3Passed))
	require.True(t, out.Conclude)
	require.Equal(t, []int{2}, out.WrongVoters)
	out = agg(true, ref(1_000, c3Passed), ref(2_000, c3Passed), c3Sample(1_500, c3Mismatch))
	require.Equal(t, []int{2}, out.WrongVoters)
	out = agg(true, ref(1_000, c3Passed), ref(2_000, c3Passed), c3Sample(1_500, c3Passed))
	require.Empty(t, out.WrongVoters)
	out = agg(true, ref(1_000, c3Passed), c3Sample(1_500, c3Passed))
	require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_INSUFFICIENT_REVEALS, out.ReferReason)
	out = agg(true, ref(1_000, c3Passed), ref(300_000, c3Passed), c3Sample(1_500, c3Passed))
	require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_OUTLIER_DETECTED, out.ReferReason)
}

func TestV1ReferenceWrongVote(t *testing.T) {
	c := c3LogprobConfig()
	ref := c3Sample(1_000, c3Passed)
	require.False(t, c.V1ReferenceWrongVote(c3Sample(20_000, c3Passed), ref))
	require.True(t, c.V1ReferenceWrongVote(c3Sample(30_000, c3Passed), ref))
	require.True(t, c.V1ReferenceWrongVote(c3Sample(1_000, c3Mismatch), ref))
}

// TestV1PanelValueRootFieldOrder pins the registered field order of
// TRUEOPEN_V1_PANEL_RESULT_V1.
func TestV1PanelValueRootFieldOrder(t *testing.T) {
	operator := c3TestOperator()
	in := V1PanelResultInput{ChainID: "c", TaskID: make([]byte, 32), VerifyRound: 1, VerifierOperatorAddress: operator,
		MetricSummary: MetricSummaryV1{FiniteCount: 3}, PrimaryMetrics: []uint32{7, 8}, IsolatedPositionBreach: true,
		BillingCheckVerdict: c3Mismatch, VerifiedBillingUnits: 9}
	got, err := V1PanelValueRoot(in)
	require.NoError(t, err)
	raw, err := CanonicalOperatorAddressBytes("op", operator)
	require.NoError(t, err)
	summary, err := MetricSummaryHash(in.MetricSummary)
	require.NoError(t, err)
	primary := append(append(shared.Uint32BE(2), shared.Uint32BE(7)...), shared.Uint32BE(8)...)
	want := shared.CanonicalHashBytes(shared.DomainV1PanelResultV1, []byte("c"), make([]byte, 32), shared.Uint32BE(1), raw, summary[:],
		primary, shared.Uint32BE(1), shared.Uint32BE(uint32(c3Mismatch)), shared.Uint64BE(9))
	require.Equal(t, want, got[:])
	in.VerifiedBillingUnits = 10
	other, err := V1PanelValueRoot(in)
	require.NoError(t, err)
	require.NotEqual(t, got, other, "the measured units are bound")
}

func TestResultReceiptSigningDigestFramesBillingOnlyAtSchemaFour(t *testing.T) {
	operator := c3TestOperator()
	h := make([]byte, 32)
	h[0] = 1
	receipt := ResultReceiptV3{SchemaVersion: ResultReceiptSchemaVersionV3, ChainId: "c", TaskId: h, VerifyRound: 1,
		VerifierOperatorAddress: operator, GenerationParamsDigest: h, MetricRoot: h, AggregateProofHash: h,
		VerifierEvidenceBundleHash: h, Salt: h, VerifierValueRoot: h, VerifierEvidenceKeyCommitment: make([]byte, 32)}
	base, err := ResultReceiptSigningDigest(receipt)
	require.NoError(t, err)
	receipt.BillingCheckVerdict, receipt.VerifiedBillingUnits = c3Passed, 5
	same, err := ResultReceiptSigningDigest(receipt)
	require.NoError(t, err)
	require.Equal(t, base, same, "schema 3 frames neither field: its digest is unchanged")
	receipt.SchemaVersion = ResultReceiptSchemaVersionV1Panel
	four, err := ResultReceiptSigningDigest(receipt)
	require.NoError(t, err)
	receipt.VerifiedBillingUnits = 6
	fourOther, err := ResultReceiptSigningDigest(receipt)
	require.NoError(t, err)
	require.NotEqual(t, four, fourOther, "schema 4 signs the measured units")
}

func c3TestOperator() string {
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = 0x5a
	}
	return sdk.AccAddress(raw).String()
}

// TestV1PanelValueRootMatchesWireVectors executes the producer on the inputs of
// Wire's testdata/v1/task/v1_panel_result_v1.json.
func TestV1PanelValueRootMatchesWireVectors(t *testing.T) {
	verifier, err := bech32.ConvertAndEncode("cosmos", bytes.Repeat([]byte{0x22}, 20))
	require.NoError(t, err)
	summary := bytes.Repeat([]byte{0x33}, 32)
	cases := []struct {
		primary []uint32
		breach  bool
		billing BillingCheckVerdictV1
		units   uint64
		want    string
	}{
		{nil, false, c3Passed, 10, "92842d3902fe726636cb5d33a8f351492a2df46edb6bb15d2390a700a661b68b"},
		{[]uint32{120, 4500}, true, c3Mismatch, 7, "ec1e41a126b9070c09d9f7bf209b9dd150e96a1b7aa2dc3d5473e20cb2ff3b1e"},
	}
	for _, c := range cases {
		got, err := V1PanelValueRootFromSummaryHash(V1PanelResultInput{ChainID: "trueopen-test-1", TaskID: bytes.Repeat([]byte{0x11}, 32),
			VerifyRound: 1, VerifierOperatorAddress: verifier, PrimaryMetrics: c.primary, IsolatedPositionBreach: c.breach,
			BillingCheckVerdict: c.billing, VerifiedBillingUnits: c.units}, summary)
		require.NoError(t, err)
		require.Equal(t, c.want, hex.EncodeToString(got[:]))
	}
}
