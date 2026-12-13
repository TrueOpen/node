package types

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBillingAttestDigestV2GoldenVector(t *testing.T) {
	visible := []byte("你好，世界🌍！")
	reasoning := []byte("先思考再回答")
	calls := []V1ToolCallContent{{
		Name:             []byte("get_weather"),
		RawArgumentsUTF8: []byte(`{"city":"Tokyo"}`),
	}}
	contentHash := CanonicalV1TextContentHash(visible, reasoning, calls)

	// Recompute raw H_FIELDS_V1 frame directly to pin exact field ordering:
	// ("TRUEOPEN_BILLING_ATTEST_V2", chain_id, task_id, u32(unit_kind), u64(units), content_sha256, u32(rule_version))
	taskID := make([]byte, Hash32Len)
	for i := range taskID {
		taskID[i] = byte(i + 1)
	}
	digest, err := ComputeBillingAttestDigestV2(
		"trueopen-1", taskID, V1BillingUnitKindTextOutputTokens, 42, contentHash[:], 1,
	)
	require.NoError(t, err)
	require.Len(t, digest, Hash32Len)

	var rawPreimage []byte
	for _, field := range [][]byte{
		[]byte("TRUEOPEN_BILLING_ATTEST_V2"),
		[]byte("trueopen-1"),
		taskID,
		binary.BigEndian.AppendUint32(nil, 1),
		binary.BigEndian.AppendUint64(nil, 42),
		contentHash[:],
		binary.BigEndian.AppendUint32(nil, 1),
	} {
		rawPreimage = binary.BigEndian.AppendUint64(rawPreimage, uint64(len(field)))
		rawPreimage = append(rawPreimage, field...)
	}
	want := sha256.Sum256(rawPreimage)
	require.Equal(t, want[:], digest)

	// Swapping unit_kind (1) and billing_rule_version (2) must produce distinct digests.
	d1, err := ComputeBillingAttestDigestV2("trueopen-1", taskID, V1BillingUnitKindTextOutputTokens, 42, contentHash[:], 2)
	require.NoError(t, err)
	d2, err := ComputeBillingAttestDigestV2("trueopen-1", taskID, V1BillingUnitKindAudioDurationUnits, 42, contentHash[:], 1)
	require.NoError(t, err)
	require.NotEqual(t, d1, d2)

	// Negative input checks.
	_, err = ComputeBillingAttestDigestV2("", taskID, V1BillingUnitKindTextOutputTokens, 42, contentHash[:], 1)
	require.ErrorContains(t, err, "chain_id")
	_, err = ComputeBillingAttestDigestV2("trueopen-1", make([]byte, 32), V1BillingUnitKindTextOutputTokens, 42, contentHash[:], 1)
	require.ErrorContains(t, err, "task_id")
	_, err = ComputeBillingAttestDigestV2("trueopen-1", taskID, 0, 42, contentHash[:], 1)
	require.ErrorContains(t, err, "unit_kind")
	_, err = ComputeBillingAttestDigestV2("trueopen-1", taskID, 4, 42, contentHash[:], 1)
	require.ErrorContains(t, err, "unit_kind")
	_, err = ComputeBillingAttestDigestV2("trueopen-1", taskID, V1BillingUnitKindTextOutputTokens, 42, []byte{1, 2, 3}, 1)
	require.ErrorContains(t, err, "canonical_content_sha256")
}

func TestStripDanglingTrailingUTF8HalfCharBoundary(t *testing.T) {
	full := []byte("中文🌍")
	clean, stripped := StripDanglingTrailingUTF8(full)
	require.Zero(t, stripped)
	require.Equal(t, full, clean)

	for cut := 1; cut <= 3; cut++ {
		trunc := full[:len(full)-cut]
		clean, stripped := StripDanglingTrailingUTF8(trunc)
		require.Equal(t, 4-cut, stripped)
		require.Equal(t, []byte("中文"), clean)
	}
}

func TestValidateV1BillingAttestationFields(t *testing.T) {
	nonZeroDigest := make([]byte, Hash32Len)
	nonZeroDigest[0] = 0x5a
	zeroDigest := make([]byte, Hash32Len)

	// Positive: VERIFIED with empty or zero32 digest normalizes to nil.
	norm, err := ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, 100, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, nil,
	)
	require.NoError(t, err)
	require.Nil(t, norm)

	norm, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, 100, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, zeroDigest,
	)
	require.NoError(t, err)
	require.Nil(t, norm)

	// Negative: VERIFIED with mismatched units, non-zero anomaly class, or non-zero digest.
	_, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, 99, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, nil,
	)
	require.ErrorContains(t, err, "own quantity")
	_, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, 100, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, nonZeroDigest,
	)
	require.ErrorContains(t, err, "UNSPECIFIED")
	_, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, 100, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, nonZeroDigest,
	)
	require.ErrorContains(t, err, "empty or all-zero")

	// Positive: PENDING + SUSPECTED_MISMATCH with non-zero 32B digest.
	norm, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, 80, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, nonZeroDigest,
	)
	require.NoError(t, err)
	require.Equal(t, nonZeroDigest, norm)

	// Negative: PENDING + SUSPECTED_MISMATCH without digest or with zero32.
	_, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, 80, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, nil,
	)
	require.ErrorContains(t, err, "non-zero 32-byte")
	_, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, 80, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, zeroDigest,
	)
	require.ErrorContains(t, err, "non-zero 32-byte")

	// Positive & Negative (N-11): PENDING + RULE_UNCOVERED must leave digest empty/zero32.
	norm, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, 80, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED, zeroDigest,
	)
	require.NoError(t, err)
	require.Nil(t, norm)

	_, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, 80, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED, nonZeroDigest,
	)
	require.ErrorContains(t, err, "N-11")

	// Negative: PENDING + UNSPECIFIED.
	_, err = ValidateV1BillingAttestationFields(
		BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, 80, 100,
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, nil,
	)
	require.ErrorContains(t, err, "SUSPECTED_MISMATCH or RULE_UNCOVERED")
}

func TestN11VerifierBillingCheckAndPanelEscalation(t *testing.T) {
	dA := make([]byte, Hash32Len)
	dB := make([]byte, Hash32Len)
	dA[0], dB[0] = 0x11, 0x22

	// 1. N-11 Rule 1: RULE_UNCOVERED completely skips digest comparison even when dB != dA.
	verdict, err := EvaluateV1VerifierBillingCheck(
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED, nil, true, dB,
	)
	require.NoError(t, err)
	require.Equal(t, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, verdict)

	// 2. N-11 Rule 2: SUSPECTED_MISMATCH with self-consistent C4 bundle + digest mismatch
	// MUST return DIGEST_CLUE_REFER_ARB (3) and NEVER MISMATCH (2)!
	verdict, err = EvaluateV1VerifierBillingCheck(
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, dA, true, dB,
	)
	require.NoError(t, err)
	require.Equal(t, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB, verdict)
	require.NotEqual(t, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH, verdict)

	// Matching digest on SUSPECTED_MISMATCH -> PASSED.
	verdict, err = EvaluateV1VerifierBillingCheck(
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, dA, true, dA,
	)
	require.NoError(t, err)
	require.Equal(t, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, verdict)

	// Material bundle itself directly proves inflation -> MISMATCH (2).
	verdict, err = EvaluateV1VerifierBillingCheck(
		BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, dA, false, dA,
	)
	require.NoError(t, err)
	require.Equal(t, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH, verdict)

	// 3. N-11 Rule 3 & R3-04: Panel aggregation escalates ANY DIGEST_CLUE_REFER_ARB (even 3/3)
	// and ANY 2:1 or 1:1 billing split to reference arbitration.
	passed := BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED
	mismatch := BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH
	clue := BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB

	for _, panel := range [][]BillingCheckVerdictV1{
		{clue, clue, clue},
		{passed, passed, clue},
		{passed, passed, mismatch}, // R3-04 2:1 split
		{mismatch, mismatch, passed},
		{passed, mismatch}, // R3-04 1:1 split
		{passed},           // < 2 reveals
	} {
		cons, refer, err := AggregateV1PanelBillingVerdicts(panel)
		require.NoError(t, err)
		require.True(t, refer, "panel %v must escalate to reference arbitration", panel)
		require.Equal(t, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED, cons)
	}

	cons, refer, err := AggregateV1PanelBillingVerdicts([]BillingCheckVerdictV1{passed, passed, passed})
	require.NoError(t, err)
	require.False(t, refer)
	require.Equal(t, passed, cons)

	cons, refer, err = AggregateV1PanelBillingVerdicts([]BillingCheckVerdictV1{mismatch, mismatch, mismatch})
	require.NoError(t, err)
	require.False(t, refer)
	require.Equal(t, mismatch, cons)

	// Wrong-vote exemption for DIGEST_CLUE_REFER_ARB (3): 0 wrong votes under either reference ruling!
	require.False(t, IsV1BillingVerdictWrongVote(clue, passed))
	require.False(t, IsV1BillingVerdictWrongVote(clue, mismatch))
	require.True(t, IsV1BillingVerdictWrongVote(passed, mismatch))
	require.False(t, IsV1BillingVerdictWrongVote(mismatch, mismatch))
}

func TestAudioDurationHeaderToleranceAndInputTokenTolerance(t *testing.T) {
	// Short 10s audio: 2% of 10,000 ms is 200 ms < 500 ms floor -> 500 ms floor applies.
	ok, err := AudioDurationWithinHeaderTolerance(10_500, 10_000, RecommendedAudioDurationHeaderToleranceBps)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = AudioDurationWithinHeaderTolerance(10_501, 10_000, RecommendedAudioDurationHeaderToleranceBps)
	require.NoError(t, err)
	require.False(t, ok)

	// Long 100s audio: 2% of 100,000 ms is 2,000 ms > 500 ms floor.
	ok, err = AudioDurationWithinHeaderTolerance(102_000, 100_000, RecommendedAudioDurationHeaderToleranceBps)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = AudioDurationWithinHeaderTolerance(102_001, 100_000, RecommendedAudioDurationHeaderToleranceBps)
	require.NoError(t, err)
	require.False(t, ok)

	// Overflow safety on huge uint64 duration.
	ok, err = AudioDurationWithinHeaderTolerance(math.MaxUint64, math.MaxUint64-100, RecommendedAudioDurationHeaderToleranceBps)
	require.NoError(t, err)
	require.True(t, ok)

	// Out-of-range toleranceBps rejected.
	_, err = AudioDurationWithinHeaderTolerance(10_000, 10_000, 9)
	require.Error(t, err)
	_, err = AudioDurationWithinHeaderTolerance(10_000, 10_000, 2_001)
	require.Error(t, err)

	// Input token exact audit <= 2 tolerance (C6-03).
	require.True(t, InputTokensWithinV1AuditTolerance(512, 510))
	require.True(t, InputTokensWithinV1AuditTolerance(508, 510))
	require.False(t, InputTokensWithinV1AuditTolerance(513, 510))
}
