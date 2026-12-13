package types

import (
	"fmt"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C3: the pure rules of a panel — the value root a reveal binds,
// the single-sample judge (JudgeV1Sample), the metric deviation between two
// samples, the two-thirds aggregation and the reference arbitration.

// V1PanelResultInput is what a V1 panel reveal binds into verifier_value_root.
type V1PanelResultInput struct {
	ChainID                 string
	TaskID                  []byte
	VerifyRound             uint32
	VerifierOperatorAddress string
	MetricSummary           MetricSummaryV1
	PrimaryMetrics          []uint32
	IsolatedPositionBreach  bool
	BillingCheckVerdict     BillingCheckVerdictV1
	VerifiedBillingUnits    uint64
}

// V1PanelValueRoot is H_FIELDS_V1("TRUEOPEN_V1_PANEL_RESULT_V1", chain_id,
// task_id, uint32_be(verify_round), verifier raw20, metric_summary_hash,
// primary_metrics, uint32_be(isolated_position_breach),
// uint32_be(billing_check_verdict), uint64_be(verified_billing_units)).
func V1PanelValueRoot(in V1PanelResultInput) ([32]byte, error) {
	chainID, err := canonicalUTF8Field("chain_id", in.ChainID)
	if err != nil {
		return [32]byte{}, err
	}
	taskID, err := canonicalHash32("task_id", in.TaskID)
	if err != nil {
		return [32]byte{}, err
	}
	verifier, err := CanonicalOperatorAddressBytes("verifier_operator_address", in.VerifierOperatorAddress)
	if err != nil {
		return [32]byte{}, err
	}
	summaryHash, err := MetricSummaryHash(in.MetricSummary)
	if err != nil {
		return [32]byte{}, err
	}
	if len(in.PrimaryMetrics) > V1PanelMaxStepSlots {
		return [32]byte{}, fmt.Errorf("at most %d primary metrics", V1PanelMaxStepSlots)
	}
	primary := shared.Uint32BE(uint32(len(in.PrimaryMetrics)))
	for _, value := range in.PrimaryMetrics {
		primary = append(primary, shared.Uint32BE(value)...)
	}
	breach := uint32(0)
	if in.IsolatedPositionBreach {
		breach = 1
	}
	return canonicalTaskDigestV1(shared.DomainV1PanelResultV1,
		chainID, taskID, shared.Uint32BE(in.VerifyRound), verifier, summaryHash[:], primary,
		shared.Uint32BE(breach), shared.Uint32BE(uint32(in.BillingCheckVerdict)), shared.Uint64BE(in.VerifiedBillingUnits),
	)
}

// V1JudgeMode is how a model's samples are judged and compared.
type V1JudgeMode uint8

const (
	// V1JudgeLogprob judges MetricSummaryV1 with the frozen profile
	// thresholds (text and ASR profiles).
	V1JudgeLogprob V1JudgeMode = iota + 1
	// V1JudgeStep judges the primary metric slots of a step-sampled profile.
	V1JudgeStep
)

// V1JudgeConfig is everything JudgeV1Sample and the deviation check read.
type V1JudgeConfig struct {
	Mode       V1JudgeMode
	Spec       shared.MetricSpec
	Thresholds shared.VerificationThresholds
	Slots      []hubtypes.StepSlotThresholdV1
	Deviation  hubtypes.VerifierDeviationConfigV1
}

// V1JudgeConfigFor derives the judge configuration of a model from its audit
// configuration and the task's frozen profile.
func V1JudgeConfigFor(config hubtypes.ModelAuditConfigState, spec shared.MetricSpec, thresholds shared.VerificationThresholds) V1JudgeConfig {
	judge := V1JudgeConfig{Mode: V1JudgeLogprob, Spec: spec, Thresholds: thresholds, Slots: config.StepSlotThresholds}
	if config.DeviationConfig != nil {
		judge.Deviation = *config.DeviationConfig
	}
	if len(config.StepSlotThresholds) > 0 {
		judge.Mode = V1JudgeStep
	}
	return judge
}

// V1Sample is one revealed (or reference) sample.
type V1Sample struct {
	MetricSummary          MetricSummaryV1
	PrimaryMetrics         []uint32
	IsolatedPositionBreach bool
	BillingCheckVerdict    BillingCheckVerdictV1
	IsReference            bool
}

// ValidateV1SampleShape checks that a sample carries the fields of its mode.
func (c V1JudgeConfig) ValidateV1SampleShape(s V1Sample) error {
	switch s.BillingCheckVerdict {
	case BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH:
	default:
		return fmt.Errorf("billing_check_verdict must be PASSED or MISMATCH")
	}
	switch c.Mode {
	case V1JudgeStep:
		if len(s.PrimaryMetrics) != len(c.Slots) {
			return fmt.Errorf("a step-sampled reveal carries exactly %d primary metrics", len(c.Slots))
		}
		if !IsEmptyMetricSummary(s.MetricSummary) {
			return fmt.Errorf("a step-sampled reveal carries no metric summary")
		}
	case V1JudgeLogprob:
		if len(s.PrimaryMetrics) != 0 || s.IsolatedPositionBreach {
			return fmt.Errorf("a logprob reveal carries no primary metrics")
		}
	default:
		return fmt.Errorf("judge mode is not configured")
	}
	return nil
}

// JudgeV1Sample is the single-sample judge of every modality (C3 §3.2): a
// MISMATCH billing check is a hard reject; a logprob sample follows
// JudgeMetricSample (PASS / INCONCLUSIVE -> GRAY / REJECT -> HARD_REJECT); a
// step sample is a hard reject when a slot reaches its hard-reject line, GRAY
// when a slot exceeds its pass line or an isolated position is out of bounds,
// PASS otherwise.
func (c V1JudgeConfig) JudgeV1Sample(s V1Sample) (V1SampleVerdictV1, error) {
	if err := c.ValidateV1SampleShape(s); err != nil {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_UNSPECIFIED, err
	}
	if s.BillingCheckVerdict == BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT, nil
	}
	if c.Mode == V1JudgeStep {
		gray := s.IsolatedPositionBreach
		for index, slot := range c.Slots {
			value := s.PrimaryMetrics[index]
			if value >= slot.HardRejectMinFp_1E6 {
				return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT, nil
			}
			if value > slot.PassMaxFp_1E6 {
				gray = true
			}
		}
		if gray {
			return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_GRAY, nil
		}
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS, nil
	}
	verdict, err := JudgeMetricSample(s.MetricSummary, c.Spec, c.Thresholds)
	if err != nil {
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_UNSPECIFIED, err
	}
	switch verdict {
	case MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_PASS:
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS, nil
	case MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_INCONCLUSIVE:
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_GRAY, nil
	case MetricSampleVerdictV1_METRIC_SAMPLE_VERDICT_V1_REJECT:
		return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT, nil
	}
	return V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_UNSPECIFIED, fmt.Errorf("metric judge returned no verdict")
}

// IsEmptyMetricSummary reports whether a metric summary is the zero value.
func IsEmptyMetricSummary(m MetricSummaryV1) bool {
	return m.FiniteCount == 0 && m.MissingComparedCount == 0 && m.MeanAbsLogprobDiffFp_1E6 == 0 &&
		m.AbsLogprobDiffP95Fp_1E6 == 0 && m.AbsLogprobDiffP99Fp_1E6 == 0 && m.RankDeltaNonzeroRateFp_1E6 == 0 &&
		m.XTopkJaccardMeanFp_1E6 == nil && m.XUnionJsP99Fp_1E6 == nil && m.ComparedTopkCount == 0 && m.ComparedRankCount == 0
}

func absDiff32(a, b uint32) uint32 {
	if a >= b {
		return a - b
	}
	return b - a
}

// MetricsDeviate reports whether two samples' recomputed metrics differ
// beyond the tolerance on any enabled slot. The billing check never takes
// part. A logprob profile compares the capped mean (field 3) and, when their
// tolerances are non-zero, fields 6 and 7; fields 4, 5 and 8 are never
// compared (isolated batching spikes, K-07).
func (c V1JudgeConfig) MetricsDeviate(a, b V1Sample) bool {
	if c.Mode == V1JudgeStep {
		for index := range c.Slots {
			if index >= len(c.Deviation.StepPrimaryTolerancesFp_1E6) || index >= len(a.PrimaryMetrics) || index >= len(b.PrimaryMetrics) {
				continue
			}
			if absDiff32(a.PrimaryMetrics[index], b.PrimaryMetrics[index]) > c.Deviation.StepPrimaryTolerancesFp_1E6[index] {
				return true
			}
		}
		return false
	}
	d := c.Deviation
	if absDiff32(a.MetricSummary.MeanAbsLogprobDiffFp_1E6, b.MetricSummary.MeanAbsLogprobDiffFp_1E6) > d.TolMeanLogprobDiffFp_1E6 {
		return true
	}
	if d.TolRankDeltaRateFp_1E6 != 0 &&
		absDiff32(a.MetricSummary.RankDeltaNonzeroRateFp_1E6, b.MetricSummary.RankDeltaNonzeroRateFp_1E6) > d.TolRankDeltaRateFp_1E6 {
		return true
	}
	if d.TolTopkJaccardMeanFp_1E6 != 0 && a.MetricSummary.XTopkJaccardMeanFp_1E6 != nil && b.MetricSummary.XTopkJaccardMeanFp_1E6 != nil &&
		absDiff32(a.MetricSummary.GetTopkJaccardMeanFp_1E6(), b.MetricSummary.GetTopkJaccardMeanFp_1E6()) > d.TolTopkJaccardMeanFp_1E6 {
		return true
	}
	return false
}

// V1PanelAggregate is the result of aggregating a panel's reveals.
type V1PanelAggregate struct {
	// Conclude is set when the panel concludes on its own.
	Conclude bool
	Verdict  V1SampleVerdictV1
	// ReferReason is set otherwise: the task goes to the reference group.
	ReferReason ReferenceArbReasonV1
	// WrongVoters lists, by index into the samples, the independent members
	// a reference-majority panel finds wrong directly (§14).
	WrongVoters []int
	// Disagree reports a metric deviation, a tier split or a billing split
	// among the reveals: the R3-01 (b) escalation condition for an unrevealed
	// commit (R4-1: too few reveals alone is not one).
	Disagree bool
}

// RevealsDisagree reports whether any two samples deviate, judge different
// tiers or carry different billing checks.
func (c V1JudgeConfig) RevealsDisagree(samples []V1Sample, verdicts []V1SampleVerdictV1) bool {
	for i := range samples {
		for j := i + 1; j < len(samples); j++ {
			if c.MetricsDeviate(samples[i], samples[j]) || verdicts[i] != verdicts[j] ||
				samples[i].BillingCheckVerdict != samples[j].BillingCheckVerdict {
				return true
			}
		}
	}
	return false
}

// AggregateV1Panel applies the panel rules (C3 §3.2 第 2 条, §3.3 第 1 条,
// R3-04, §14) to the valid reveals and their single-sample verdicts.
//
//   - Reference-majority panel: fewer than two reference reveals goes to the
//     reference group (INSUFFICIENT_REVEALS). Reference reveals that agree
//     (no deviation, one billing check, one tier) conclude the task; an
//     independent reveal that deviates from every reference reveal or
//     carries another billing check is a wrong vote. Reference reveals that
//     disagree go to the reference group.
//   - Otherwise: fewer than two reveals -> INSUFFICIENT_REVEALS; a member
//     that deviates from both others (or two reveals that deviate) ->
//     OUTLIER_DETECTED; billing checks not unanimous -> SPLIT_VERDICTS (R3-04);
//     no tier with two votes -> SPLIT_VERDICTS; else that tier.
func (c V1JudgeConfig) AggregateV1Panel(samples []V1Sample, verdicts []V1SampleVerdictV1, referenceMajority bool) V1PanelAggregate {
	out := V1PanelAggregate{Disagree: c.RevealsDisagree(samples, verdicts)}
	if referenceMajority {
		var refs []int
		for index, sample := range samples {
			if sample.IsReference {
				refs = append(refs, index)
			}
		}
		if len(refs) < 2 {
			out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_INSUFFICIENT_REVEALS
			return out
		}
		for i := range refs {
			for j := i + 1; j < len(refs); j++ {
				a, b := refs[i], refs[j]
				if c.MetricsDeviate(samples[a], samples[b]) {
					out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_OUTLIER_DETECTED
					return out
				}
				if samples[a].BillingCheckVerdict != samples[b].BillingCheckVerdict || verdicts[a] != verdicts[b] {
					out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS
					return out
				}
			}
		}
		base := refs[0]
		for index, sample := range samples {
			if sample.IsReference {
				continue
			}
			deviatesFromAll := true
			for _, ref := range refs {
				if !c.MetricsDeviate(sample, samples[ref]) {
					deviatesFromAll = false
					break
				}
			}
			if deviatesFromAll || sample.BillingCheckVerdict != samples[base].BillingCheckVerdict {
				out.WrongVoters = append(out.WrongVoters, index)
			}
		}
		out.Conclude, out.Verdict = true, verdicts[base]
		return out
	}
	if len(samples) < 2 {
		out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_INSUFFICIENT_REVEALS
		return out
	}
	if len(samples) == 2 {
		if c.MetricsDeviate(samples[0], samples[1]) {
			out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_OUTLIER_DETECTED
			return out
		}
	} else {
		for i := range samples {
			deviatesFromAll := true
			for j := range samples {
				if i != j && !c.MetricsDeviate(samples[i], samples[j]) {
					deviatesFromAll = false
					break
				}
			}
			if deviatesFromAll {
				out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_OUTLIER_DETECTED
				return out
			}
		}
	}
	for _, sample := range samples[1:] {
		if sample.BillingCheckVerdict != samples[0].BillingCheckVerdict {
			out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS
			return out
		}
	}
	for _, candidate := range verdicts {
		votes := 0
		for _, verdict := range verdicts {
			if verdict == candidate {
				votes++
			}
		}
		if votes >= 2 {
			out.Conclude, out.Verdict = true, candidate
			return out
		}
	}
	out.ReferReason = ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS
	return out
}

// V1ReferenceWrongVote reports whether a revealed member is a wrong voter
// against the reference group's sample (§3.3 第 1 条, §14): its metrics
// deviate from the reference beyond the tolerance, or its billing check
// differs.
func (c V1JudgeConfig) V1ReferenceWrongVote(member, reference V1Sample) bool {
	return c.MetricsDeviate(member, reference) || member.BillingCheckVerdict != reference.BillingCheckVerdict
}

// V1ConclusionOf maps a sample verdict to the audit conclusion.
func V1ConclusionOf(verdict V1SampleVerdictV1) AuditConclusionV1 {
	switch verdict {
	case V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_PASS:
		return AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS
	case V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_GRAY:
		return AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY
	case V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT:
		return AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT
	}
	return AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED
}
