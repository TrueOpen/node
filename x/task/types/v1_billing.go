package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/bits"
	"unicode/utf8"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C6: canonical content billing attestation digest
// (TRUEOPEN_BILLING_ATTEST_V2), ruling N-11 verdict rules, R3-04 panel billing
// aggregation, and integer basis-point duration/token tolerance checks.

const (
	// V1BillingAttestDomain is the registered Wire domain for C6 billing digests.
	V1BillingAttestDomain = shared.DomainBillingAttestV2

	V1BillingUnitKindTextOutputTokens = uint32(1)
	// V1BillingUnitKindAudioDurationUnits identifies audio tasks (TTS and ASR);
	// both InferReceiptV3.generated_token_count and attested_billing_units MUST
	// be measured in milliseconds (ms).
	V1BillingUnitKindAudioDurationUnits = uint32(2)
	V1BillingUnitKindMediaSpecUnits     = uint32(3)

	// V1AudioDurationFloorMs is the minimum 500 ms absolute tolerance floor
	// paired with audio_duration_header_tolerance_bps (C6 §2.3 & §3.2).
	V1AudioDurationFloorMs = uint64(500)

	// V1InputTokenExactTolerance is the exact prompt-token over-reporting
	// tolerance (minerReportedInputTokens <= verifierInputTokens + 2) when
	// decoded prompt text matches input.bin (C6 §3.2 / C6-03).
	V1InputTokenExactTolerance = uint64(2)
)

var v1UTF8ReplacementChar = []byte{0xef, 0xbf, 0xbd}

// V1ToolCallContent holds one canonical tool call's function name and raw UTF-8
// arguments in stream order.
type V1ToolCallContent struct {
	Name             []byte
	RawArgumentsUTF8 []byte
}

func v1FieldFrame(parts ...[]byte) []byte {
	var out []byte
	for _, part := range parts {
		out = binary.BigEndian.AppendUint64(out, uint64(len(part)))
		out = append(out, part...)
	}
	return out
}

// CanonicalV1ToolCallsBytes deterministically frames (name, raw_arguments_utf8)
// pairs with u64 big-endian length prefixes, matching wire/billingattest.
func CanonicalV1ToolCallsBytes(calls []V1ToolCallContent) []byte {
	if len(calls) == 0 {
		return nil
	}
	parts := make([][]byte, 0, 2*len(calls))
	for _, call := range calls {
		parts = append(parts, call.Name, call.RawArgumentsUTF8)
	}
	return v1FieldFrame(parts...)
}

// CanonicalV1TextContentHash computes canonical_content_sha256 for text
// inference (unit_kind == 1), completely free of SSE framing and timestamps:
//
//	SHA-256(FieldFrame(norm_visible_utf8, norm_reasoning_utf8, canonical_tool_calls_utf8))
//
// Both visibleUTF8 and reasoningUTF8 are normalized via
// NormalizeCanonicalV1UTF8Tail before framing, and toolCalls frames flat
// (name, raw_arguments_utf8) pairs without server-random tool-call IDs, indices
// or type tags, matching wire/billingattest byte-for-byte.
func CanonicalV1TextContentHash(visibleUTF8, reasoningUTF8 []byte, toolCalls []V1ToolCallContent) [32]byte {
	normVisible, _ := NormalizeCanonicalV1UTF8Tail(visibleUTF8)
	normReasoning, _ := NormalizeCanonicalV1UTF8Tail(reasoningUTF8)
	return sha256.Sum256(v1FieldFrame(normVisible, normReasoning, CanonicalV1ToolCallsBytes(toolCalls)))
}

// NormalizeCanonicalV1UTF8Tail strips a single trailing U+FFFD replacement
// character when the preceding prefix is valid UTF-8, or else strips 1..3
// incomplete trailing UTF-8 prefix bytes via StripDanglingTrailingUTF8.
func NormalizeCanonicalV1UTF8Tail(raw []byte) (clean []byte, stripped int) {
	if len(raw) >= 3 && bytes.HasSuffix(raw, v1UTF8ReplacementChar) {
		prefix := raw[:len(raw)-3]
		if utf8.Valid(prefix) {
			return prefix, 3
		}
	}
	return StripDanglingTrailingUTF8(raw)
}

// CanonicalV1MediaContentHash computes canonical_content_sha256 for audio and
// image/video files (unit_kind == 2 or 3): SHA-256 of the raw file bytes.
func CanonicalV1MediaContentHash(rawBytes []byte) [32]byte {
	return sha256.Sum256(rawBytes)
}

// StripDanglingTrailingUTF8 strips 1..3 legal incomplete trailing UTF-8 bytes
// when max_output_tokens truncates a multi-byte character (C6 §2.2 ②).
func StripDanglingTrailingUTF8(raw []byte) (clean []byte, stripped int) {
	n := len(raw)
	if n == 0 || utf8.Valid(raw) {
		return raw, 0
	}
	maxCheck := 3
	if n < maxCheck {
		maxCheck = n
	}
	for k := 1; k <= maxCheck; k++ {
		prefix := raw[:n-k]
		tail := raw[n-k:]
		if !utf8.Valid(prefix) {
			continue
		}
		if isV1IncompleteUTF8Prefix(tail) {
			return prefix, k
		}
	}
	return raw, 0
}

func isV1IncompleteUTF8Prefix(tail []byte) bool {
	if len(tail) == 0 || len(tail) > 3 {
		return false
	}
	b0 := tail[0]
	var expectedLen int
	switch {
	case b0 >= 0xC2 && b0 <= 0xDF:
		expectedLen = 2
	case b0 >= 0xE0 && b0 <= 0xEF:
		expectedLen = 3
	case b0 >= 0xF0 && b0 <= 0xF4:
		expectedLen = 4
	default:
		return false
	}
	if len(tail) >= expectedLen {
		return false
	}
	for i := 1; i < len(tail); i++ {
		bi := tail[i]
		if bi < 0x80 || bi > 0xBF {
			return false
		}
		if i == 1 {
			switch b0 {
			case 0xE0:
				if bi < 0xA0 {
					return false
				}
			case 0xED:
				if bi > 0x9F {
					return false
				}
			case 0xF0:
				if bi < 0x90 {
					return false
				}
			case 0xF4:
				if bi > 0x8F {
					return false
				}
			}
		}
	}
	return true
}

func isZeroHash32Bytes(b []byte) bool {
	if len(b) != Hash32Len {
		return false
	}
	var acc byte
	for _, v := range b {
		acc |= v
	}
	return acc == 0
}

// ComputeBillingAttestDigestV2 computes the 32-byte attested_billing_digest
// over the registered Wire domain TRUEOPEN_BILLING_ATTEST_V2:
//
//	H_FIELDS_V1("TRUEOPEN_BILLING_ATTEST_V2",
//	  chain_id, task_id, u32(unit_kind), u64(attested_billing_units),
//	  canonical_content_sha256, u32(billing_rule_version))
//
// billingRuleVersion MUST be > 0 (0 is disallowed). For audio tasks (TTS / ASR,
// unit_kind == 2), both receipt generated_token_count and attestedBillingUnits
// are measured in milliseconds (ms).
func ComputeBillingAttestDigestV2(
	chainID string,
	taskID []byte,
	unitKind uint32,
	attestedBillingUnits uint64,
	canonicalContentSHA256 []byte,
	billingRuleVersion uint32,
) ([]byte, error) {
	if chainID == "" {
		return nil, fmt.Errorf("chain_id is required")
	}
	if len(taskID) != Hash32Len || isZeroHash32Bytes(taskID) {
		return nil, fmt.Errorf("task_id must be a non-zero 32-byte digest")
	}
	switch unitKind {
	case V1BillingUnitKindTextOutputTokens, V1BillingUnitKindAudioDurationUnits, V1BillingUnitKindMediaSpecUnits:
	default:
		return nil, fmt.Errorf("invalid billing unit_kind %d", unitKind)
	}
	if len(canonicalContentSHA256) != Hash32Len {
		return nil, fmt.Errorf("canonical_content_sha256 must be 32 bytes")
	}
	if billingRuleVersion == 0 {
		return nil, fmt.Errorf("billing_rule_version must be > 0")
	}
	return shared.NewCanonicalHashBuilderV1(shared.MustDomain(V1BillingAttestDomain)).Raw(
		[]byte(chainID),
		taskID,
		shared.Uint32BE(unitKind),
		shared.Uint64BE(attestedBillingUnits),
		canonicalContentSHA256,
		shared.Uint32BE(billingRuleVersion),
	).Sum()
}

// ValidateV1BillingAttestationFields checks the C6 billing check invariants on
// a fast-channel receipt entry or slow-channel attestation and returns the
// normalized digest stored in TaskAuditMetaState (nil for VERIFIED and
// RULE_UNCOVERED; a non-zero 32-byte copy for SUSPECTED_MISMATCH).
func ValidateV1BillingAttestationFields(
	status BillingCheckStatusV1,
	attestedUnits uint64,
	receiptUnits uint64,
	anomalyClass BillingAnomalyClassV1,
	digest []byte,
) ([]byte, error) {
	switch status {
	case BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED:
		if attestedUnits != receiptUnits {
			return nil, fmt.Errorf("a verified billing check must attest the receipt's own quantity")
		}
		if anomalyClass != BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED {
			return nil, fmt.Errorf("a verified billing check requires billing_anomaly_class UNSPECIFIED")
		}
		if len(digest) != 0 && !isZeroHash32Bytes(digest) {
			return nil, fmt.Errorf("a verified billing check must leave attested_billing_digest empty or all-zero")
		}
		return nil, nil

	case BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING:
		switch anomalyClass {
		case BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED:
			if len(digest) != 0 && !isZeroHash32Bytes(digest) {
				return nil, fmt.Errorf("RULE_UNCOVERED billing check must leave attested_billing_digest empty or all-zero (N-11)")
			}
			return nil, nil
		case BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH:
			if len(digest) != Hash32Len || isZeroHash32Bytes(digest) {
				return nil, fmt.Errorf("SUSPECTED_MISMATCH billing check requires a non-zero 32-byte attested_billing_digest")
			}
			return append([]byte(nil), digest...), nil
		default:
			return nil, fmt.Errorf("a pending billing check requires billing_anomaly_class SUSPECTED_MISMATCH or RULE_UNCOVERED")
		}

	default:
		return nil, fmt.Errorf("billing_status must be VERIFIED or PENDING")
	}
}

// EvaluateV1VerifierBillingCheck implements the three N-11 hard rules for a
// Verifier evaluating a sampled V1 task (C6 §2.1):
//  1. When the C4 material bundle itself directly proves inflated/invalid
//     billing (!materialSelfConsistent), return MISMATCH (2).
//  2. When anomalyClass == RULE_UNCOVERED (2), completely skip
//     attested_billing_digest comparison and return PASSED (1).
//  3. When anomalyClass == SUSPECTED_MISMATCH (1) and the material bundle is
//     internally self-consistent, a mismatch against onChainAttestedDigest
//     returns DIGEST_CLUE_REFER_ARB (3) — never MISMATCH (2)!
func EvaluateV1VerifierBillingCheck(
	anomalyClass BillingAnomalyClassV1,
	onChainAttestedDigest []byte,
	materialSelfConsistent bool,
	recomputedAttestedDigest []byte,
) (BillingCheckVerdictV1, error) {
	if !materialSelfConsistent {
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH, nil
	}
	switch anomalyClass {
	case BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED:
		// N-11 Rule 1: completely skip digest comparison on RULE_UNCOVERED.
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, nil

	case BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH:
		if len(onChainAttestedDigest) != Hash32Len || isZeroHash32Bytes(onChainAttestedDigest) {
			return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED,
				fmt.Errorf("SUSPECTED_MISMATCH task lacks a valid 32-byte on-chain attested_billing_digest")
		}
		if len(recomputedAttestedDigest) != Hash32Len || isZeroHash32Bytes(recomputedAttestedDigest) {
			return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED,
				fmt.Errorf("recomputed attested_billing_digest must be a non-zero 32-byte digest")
		}
		if bytes.Equal(onChainAttestedDigest, recomputedAttestedDigest) {
			return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, nil
		}
		// N-11 Rule 2: clue only — escalate to reference arbitration, never direct MISMATCH.
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB, nil

	case BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED:
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, nil

	default:
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED,
			fmt.Errorf("unknown billing_anomaly_class %d", anomalyClass)
	}
}

// AggregateV1PanelBillingVerdicts enforces C6 §2.1 Rule 3 (N-11) and C3 §3.2
// (R3-04) across the revealed billing_check_verdict votes of a V1 panel:
//   - Any DIGEST_CLUE_REFER_ARB (3) vote (even 3/3 unanimous) MUST escalate to
//     the reference verifier group (referToReferenceArb = true) and never
//     settle directly as HARD_REJECT.
//   - Any 2:1 or 1:1 split between PASSED (1) and MISMATCH (2), or fewer than 2
//     reveals, MUST escalate to the reference verifier group.
//   - Only unanimous PASSED (1) or unanimous material-bundle MISMATCH (2) with
//     at least 2 reveals concludes without reference arbitration.
func AggregateV1PanelBillingVerdicts(verdicts []BillingCheckVerdictV1) (consensus BillingCheckVerdictV1, referToReferenceArb bool, err error) {
	if len(verdicts) == 0 {
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED, true, nil
	}
	var passedCount, mismatchCount, clueCount int
	for i, v := range verdicts {
		switch v {
		case BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED:
			passedCount++
		case BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH:
			mismatchCount++
		case BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB:
			clueCount++
		default:
			return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED, false,
				fmt.Errorf("verdicts[%d] carries invalid billing_check_verdict %d", i, v)
		}
	}
	if len(verdicts) < 2 || clueCount > 0 || (passedCount > 0 && mismatchCount > 0) {
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_UNSPECIFIED, true, nil
	}
	if mismatchCount == len(verdicts) {
		return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH, false, nil
	}
	return BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, false, nil
}

// IsV1BillingVerdictWrongVote reports whether a panel Verifier's revealed
// billing_check_verdict counts as a wrong vote against the reference group's
// authoritative verdict (PASSED or MISMATCH). Per N-11 (C6 §2.1 Rule 3),
// DIGEST_CLUE_REFER_ARB (3) never incurs a wrong-vote penalty regardless of
// whether the reference group rules PASSED or MISMATCH.
func IsV1BillingVerdictWrongVote(panelVerdict, referenceVerdict BillingCheckVerdictV1) bool {
	if panelVerdict == BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB {
		return false
	}
	if referenceVerdict != BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED &&
		referenceVerdict != BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH {
		return false
	}
	return panelVerdict != referenceVerdict
}

// AudioDurationWithinHeaderTolerance checks using pure integer arithmetic
// whether minerDurationMs exceeds scannedDurationMs by no more than
// max(500 ms, floor(scannedDurationMs * toleranceBps / 10000)) (C6 §2.3 & §3.2);
// any minerDurationMs at or below the scan passes (only over-reporting fails).
func AudioDurationWithinHeaderTolerance(minerDurationMs, scannedDurationMs uint64, toleranceBps uint32) (bool, error) {
	if toleranceBps < v1AudioDurationToleranceMinBps || toleranceBps > v1AudioDurationToleranceMaxBps {
		return false, fmt.Errorf("audio_duration_header_tolerance_bps %d outside [%d, %d]",
			toleranceBps, v1AudioDurationToleranceMinBps, v1AudioDurationToleranceMaxBps)
	}
	hi, lo := bits.Mul64(scannedDurationMs, uint64(toleranceBps))
	bpsAllow, _ := bits.Div64(hi, lo, uint64(BasisPointsMaximum))
	allow := max(V1AudioDurationFloorMs, bpsAllow)
	// Only over-reporting fails (D5/C6 round 3, second revision): reporting less than the scan only
	// bills the Worker less, as the Builder's check (wire CheckAudioDurationBilling) also judges.
	if minerDurationMs <= scannedDurationMs {
		return true, nil
	}
	return minerDurationMs-scannedDurationMs <= allow, nil
}

// InputTokensWithinV1AuditTolerance checks the C6 §3.2 (C6-03) Verifier prompt
// token rule: when decoded text equals input.bin, only over-reporting by more
// than V1InputTokenExactTolerance (2 tokens) fails (MISMATCH -> HARD_REJECT);
// any minerReportedInputTokens <= verifierInputTokens + 2 (including
// under-reporting by 3 or more tokens) passes.
// Note: library helper awaiting C3 panel wiring.
func InputTokensWithinV1AuditTolerance(minerReportedInputTokens, verifierInputTokens uint64) bool {
	if minerReportedInputTokens <= verifierInputTokens {
		return true
	}
	return minerReportedInputTokens-verifierInputTokens <= V1InputTokenExactTolerance
}

// IsV1SpeechTaskType reports whether a task type is billed by audio duration
// under the V1 protocol: speech generation (TTS) and speech transcription
// (ASR). For such a task the receipt's generated_token_count is the audio
// duration in milliseconds (unit kind 2), not a count of the order's work
// units.
func IsV1SpeechTaskType(taskType shared.TaskType) bool {
	return taskType == shared.TaskType_TASK_TYPE_SPEECH_GENERATION ||
		taskType == shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION
}

// V1SpeechMaxBillingDurationMs is the bound a V1 speech receipt's duration is
// checked against: verification.speech_max_billing_duration_ms, or its
// Recommended value for a parameter body frozen before the field existed.
func V1SpeechMaxBillingDurationMs(params TaskParamsV1) uint64 {
	if params.Verification.SpeechMaxBillingDurationMs == 0 {
		return RecommendedSpeechMaxBillingDurationMs
	}
	return params.Verification.SpeechMaxBillingDurationMs
}

// V1SpeechPayableWorkUnits converts the duration a V1 speech task is settled
// at into the work units its price applies to. The order's price, budget and
// reservation are stated in work units (max_output_tokens, W); the receipt and
// the billing check state milliseconds. A task settled at its full receipt
// duration is paid W units, exactly what it was paid before the receipt
// carried milliseconds; one settled at a smaller duration (the minimum of the
// receipt and a Task Builder or audit figure) is paid
// floor(W * settledMs / receiptMs). The result never exceeds W, so the
// settlement stays inside the task's reservation.
func V1SpeechPayableWorkUnits(orderWorkUnits, receiptDurationMs, settledDurationMs uint64) (uint64, error) {
	if settledDurationMs > receiptDurationMs {
		return 0, fmt.Errorf("settled duration %d ms exceeds the receipt duration %d ms", settledDurationMs, receiptDurationMs)
	}
	if settledDurationMs == 0 {
		return 0, nil
	}
	if settledDurationMs == receiptDurationMs {
		return orderWorkUnits, nil
	}
	hi, lo := bits.Mul64(orderWorkUnits, settledDurationMs)
	// settledDurationMs < receiptDurationMs, so hi < receiptDurationMs and the
	// quotient fits in 64 bits.
	quotient, _ := bits.Div64(hi, lo, receiptDurationMs)
	return quotient, nil
}
