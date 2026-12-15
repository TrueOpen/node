package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCrossRepoFixedGoldenVectorsV2AndTokenIDsV1(t *testing.T) {
	// Vector 0: TRUEOPEN_GENERATED_TOKEN_IDS_V1 (H_FIELDS_V1) over [2, 257, 65535].
	vec0Digest, rawSize, err := GeneratedTokenIDsHashV1([]uint32{2, 257, 65535})
	require.NoError(t, err)
	require.Equal(t, uint64(16), rawSize)
	require.Equal(t,
		"057a76f605b3ba2fa26a92e379b5f0f802d97e379d4efc3a34e287f8e9e05efd",
		hex.EncodeToString(vec0Digest[:]),
	)

	const chainID = "trueopen-devnet-1"
	taskID := bytes.Repeat([]byte{0x11}, Hash32Len)

	// Vector 1: thinking_and_tool_calls (tool calls exclude id, index, type).
	v1Content := CanonicalV1TextContentHash(
		[]byte("Here is the weather query."),
		[]byte("User asked for Tokyo weather; call get_weather first."),
		[]V1ToolCallContent{
			{Name: []byte("get_weather"), RawArgumentsUTF8: []byte(`{"city":"Tokyo","unit":"celsius"}`)},
			{Name: []byte("get_time"), RawArgumentsUTF8: []byte(`{"tz":"Asia/Tokyo"}`)},
		},
	)
	require.Equal(t,
		"b4f2819337818fba64d7a9862829186d7114525a9670042565e14cba6e832367",
		hex.EncodeToString(v1Content[:]),
	)
	v1Digest, err := ComputeBillingAttestDigestV2(chainID, taskID, V1BillingUnitKindTextOutputTokens, 42, v1Content[:], 1)
	require.NoError(t, err)
	require.Equal(t,
		"f53c4e714dacb5759634fd152f2a1c01b79d2daf0b79cfa97f2561d57414a37a",
		hex.EncodeToString(v1Digest),
	)

	// Vector 2: thinking_only.
	v2Content := CanonicalV1TextContentHash([]byte("42"), []byte("6 * 7 = 42"), nil)
	require.Equal(t,
		"5dd65911c9c5a7edcdd5ea90b43b2a3546df647a46c74bdc65bda8236a5411ae",
		hex.EncodeToString(v2Content[:]),
	)
	v2Digest, err := ComputeBillingAttestDigestV2(chainID, taskID, V1BillingUnitKindTextOutputTokens, 9, v2Content[:], 1)
	require.NoError(t, err)
	require.Equal(t,
		"9d6851e3a4afce040797504da018d2d5956d2dc03c7af4f527432f16ca5652e8",
		hex.EncodeToString(v2Digest),
	)

	// Vector 3: truncation_dangling_utf8_and_ufffd (all three visible inputs must match).
	for idx, vis := range [][]byte{
		[]byte("你好"),
		append([]byte("你好"), 0xe4, 0xb8),
		append([]byte("你好"), 0xef, 0xbf, 0xbd),
	} {
		v3Content := CanonicalV1TextContentHash(vis, []byte(""), nil)
		require.Equal(t,
			"077fc51d4f42a171c1eb602bee88c86c3d29d318c3313e0801672aabca3e63d7",
			hex.EncodeToString(v3Content[:]),
			"variant %d content_sha256", idx,
		)
		v3Digest, err := ComputeBillingAttestDigestV2(chainID, taskID, V1BillingUnitKindTextOutputTokens, 3, v3Content[:], 1)
		require.NoError(t, err)
		require.Equal(t,
			"add0a173a2fc5bdb7aa249090710a3ceca75f871cc831ee0007ee45e80176a1c",
			hex.EncodeToString(v3Digest),
			"variant %d attested_billing_digest", idx,
		)
	}
}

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

	// Negative input checks (including billing_rule_version == 0 disallowed).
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
	_, err = ComputeBillingAttestDigestV2("trueopen-1", taskID, V1BillingUnitKindTextOutputTokens, 42, contentHash[:], 0)
	require.ErrorContains(t, err, "billing_rule_version")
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

		norm, normStripped := NormalizeCanonicalV1UTF8Tail(trunc)
		require.Equal(t, 4-cut, normStripped)
		require.Equal(t, []byte("中文"), norm)
	}
	withReplacement := append([]byte("中文"), 0xef, 0xbf, 0xbd)
	norm, stripped := NormalizeCanonicalV1UTF8Tail(withReplacement)
	require.Equal(t, 3, stripped)
	require.Equal(t, []byte("中文"), norm)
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
	// Round 3, second revision: under-reporting, however far, passes; only over-reporting fails.
	for _, under := range []uint64{0, 1, 5_000, 99_999} {
		ok, err = AudioDurationWithinHeaderTolerance(under, 100_000, RecommendedAudioDurationHeaderToleranceBps)
		if err != nil || !ok {
			t.Fatalf("under-report %d of 100000 ms must pass: %v %v", under, ok, err)
		}
	}
	ok, err = AudioDurationWithinHeaderTolerance(math.MaxUint64, math.MaxUint64-100, RecommendedAudioDurationHeaderToleranceBps)
	require.NoError(t, err)
	require.True(t, ok)

	// Out-of-range toleranceBps rejected.
	_, err = AudioDurationWithinHeaderTolerance(10_000, 10_000, 9)
	require.Error(t, err)
	_, err = AudioDurationWithinHeaderTolerance(10_000, 10_000, 2_001)
	require.Error(t, err)

	// Input token audit tolerance (Issue 10): only over-reporting by > 2 fails;
	// under-reporting by 0, 2, 3, 10+ tokens all pass!
	require.True(t, InputTokensWithinV1AuditTolerance(510, 510), "under-report by 0")
	require.True(t, InputTokensWithinV1AuditTolerance(508, 510), "under-report by 2")
	require.True(t, InputTokensWithinV1AuditTolerance(507, 510), "under-report by 3 must pass")
	require.True(t, InputTokensWithinV1AuditTolerance(500, 510), "under-report by 10 must pass")
	require.True(t, InputTokensWithinV1AuditTolerance(0, 510), "under-report to 0 must pass")
	require.True(t, InputTokensWithinV1AuditTolerance(511, 510), "over-report by 1")
	require.True(t, InputTokensWithinV1AuditTolerance(512, 510), "over-report by 2")
	require.False(t, InputTokensWithinV1AuditTolerance(513, 510), "over-report by 3 must fail")
	require.False(t, InputTokensWithinV1AuditTolerance(520, 510), "over-report by 10 must fail")
	require.True(t, InputTokensWithinV1AuditTolerance(math.MaxUint64, math.MaxUint64-2), "max uint64 +2 boundary")
	require.False(t, InputTokensWithinV1AuditTolerance(math.MaxUint64, math.MaxUint64-3), "max uint64 +3 boundary")
}
