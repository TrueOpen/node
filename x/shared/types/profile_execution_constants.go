package types

import "fmt"

// The only values V1 accepts for the four execution and verification selectors
// carried by ProfileExecutionSnapshot and VerificationProfile.
//
// They are not version numbers but algorithm identifiers: each names one frozen
// procedure, and a future revision gets a new name rather than a higher number.
// They stay strings because the same names appear in the off-chain profile
// manifest that non-Go participants read, where a numeric enum would not be
// self-describing.
//
// Each value is part of the registration hash preimage, so the bytes are
// consensus-critical. They previously appeared as inline literals in both the
// registration path and the task admission path, which meant two independently
// typed copies of every string: a typo in one would let a profile register and
// then be refused at admission, with nothing to catch the divergence. Naming
// them gives the compiler that job.
const (
	// RuntimeClassV1 is the sole runtime class: causal LM prefill over the
	// worker's own output token ids, reporting logprobs.
	RuntimeClassV1 = "CAUSAL_LM_PREFILL_LOGPROBS_V1"
	// JudgmentFunctionVersionV1 names the metric comparison that turns a
	// verifier's prefill result into PASS or REJECT.
	JudgmentFunctionVersionV1 = "PREFILL_GENERATED_TOKEN_METRICS_V1"
	// CanonicalEncodingVersionV1 names the encoding that fixes committed output
	// text bytes before any hash is taken over them.
	CanonicalEncodingVersionV1 = "CANONICAL_OUTPUT_TEXT_V1"
	// MetricAggregateProofVersionV1 names the aggregation that reduces per-token
	// metrics to the committed summary a verifier signs.
	MetricAggregateProofVersionV1 = "PREFILL_METRIC_AGGREGATE_PROOF_V1"

	// JudgmentFunctionVersionAnomalyBudgetV1 names the V1 panel judgment of a
	// logprob sample with the anomaly budget (wire docs/V1_LOGPROB_JUDGE.md):
	// a budget t(n_all) over all n_all = finite + missing compared positions,
	// a hard reject when the missing positions alone exceed it, the rest of it
	// (t(n_all) - missing) discounted from the averaged metrics on the reject
	// side. A profile names it together with
	// MetricAggregateProofVersionAnomalyBudgetV1, never with the V1 pair.
	// Profiles that name JudgmentFunctionVersionV1 keep the judgment they had
	// before the budget existed, bit for bit.
	JudgmentFunctionVersionAnomalyBudgetV1 = "PREFILL_GENERATED_TOKEN_METRICS_ANOMALY_BUDGET_V1"
	// MetricAggregateProofVersionAnomalyBudgetV1 names the summary a Verifier
	// commits under that judgment: the mean capped at 1 nat per position, the
	// p95, p99 and union JS p99 taken after dropping the t(n_all) - missing
	// largest values (nothing dropped once the missing positions exceed
	// t(n_all)).
	MetricAggregateProofVersionAnomalyBudgetV1 = "PREFILL_METRIC_AGGREGATE_PROOF_ANOMALY_BUDGET_V1"
)

// The anomaly budget's single-order fraction floor and per-position mean cap
// (wire docs/V1_LOGPROB_JUDGE.md). The judgment (x/task/types) and the
// registration check of an anomaly-budget profile (ValidateAnomalyBudgetRejectLines)
// read the same two numbers. Protocol constants of the judgment, not parameters.
const (
	V1LogprobAnomalyFractionBps = uint32(2_000)
	V1LogprobMeanCapFp1e6       = uint32(1_000_000)
)

// IsTextVerificationVersions reports whether a text profile's judgment and
// aggregate proof selectors are one of the accepted pairs: both V1, or both
// the anomaly-budget names. A mixed pair would let the chain judge a summary
// under one rule that the Verifier aggregated under the other.
func IsTextVerificationVersions(judgment, aggregation string) bool {
	return (judgment == JudgmentFunctionVersionV1 && aggregation == MetricAggregateProofVersionV1) ||
		(judgment == JudgmentFunctionVersionAnomalyBudgetV1 && aggregation == MetricAggregateProofVersionAnomalyBudgetV1)
}

// IsTextMetricAggregateProofVersion reports whether a text profile's
// aggregate proof selector is one this chain accepts.
func IsTextMetricAggregateProofVersion(aggregation string) bool {
	return aggregation == MetricAggregateProofVersionV1 || aggregation == MetricAggregateProofVersionAnomalyBudgetV1
}

// IsAnomalyBudgetJudgment reports whether a profile's judgment function is the
// anomaly-budget judgment of a V1 panel logprob sample.
func IsAnomalyBudgetJudgment(judgment string) bool {
	return judgment == JudgmentFunctionVersionAnomalyBudgetV1
}

// ValidateAnomalyBudgetRejectLines is the registration check of an
// anomaly-budget profile (I8, audit M3): every averaged reject line of a
// compared metric must be reachable after the budget's discount. The reject
// side takes up to floor(n / 5) positions' largest share out of the mean
// (each capped at 1 nat), the rank-change rate and the Jaccard deficit, so
// their largest values are (1 - F) x 1 nat, (1 - F) x 1e6 and, for the
// Jaccard mean, F x 1e6 from below. A line beyond them can never hard-reject
// and would leave only the tails and union JS deciding, silently.
func ValidateAnomalyBudgetRejectLines(spec MetricSpec, t VerificationThresholds) error {
	keep := uint64(10_000 - V1LogprobAnomalyFractionBps)
	if spec.CompareLogprobDiff {
		if limit := keep * uint64(V1LogprobMeanCapFp1e6) / 10_000; uint64(t.RejectMeanAbsLogprobDiffMin) >= limit {
			return fmt.Errorf("anomaly-budget profile: reject_mean_abs_logprob_diff_min %d is unreachable; it must be below %d",
				t.RejectMeanAbsLogprobDiffMin, limit)
		}
	}
	if spec.CompareRankDelta {
		if limit := keep * 1_000_000 / 10_000; uint64(t.RejectRankDeltaNonzeroRateMin) >= limit {
			return fmt.Errorf("anomaly-budget profile: reject_rank_delta_nonzero_rate_min %d is unreachable; it must be below %d",
				t.RejectRankDeltaNonzeroRateMin, limit)
		}
	}
	if spec.CompareTopkJaccard {
		if limit := uint64(V1LogprobAnomalyFractionBps) * 1_000_000 / 10_000; uint64(t.RejectTopkJaccardMeanMax) <= limit {
			return fmt.Errorf("anomaly-budget profile: reject_topk_jaccard_mean_max %d is unreachable; it must be above %d",
				t.RejectTopkJaccardMeanMax, limit)
		}
	}
	return nil
}

// The selectors of a diffusion (image and video generation) profile. Such a
// profile is verified only by the anchor audit with commitment schema version
// 3: it has no token metrics, so its aggregate proof selector is empty and the
// text-only fields take fixed neutral values (hub ProfileState.Validate).
const (
	// DiffusionRuntimeClassV1 marks a profile whose Workers run the step
	// checker over a diffusion pipeline.
	DiffusionRuntimeClassV1 = "DIFFUSION_STEP_SAMPLE_V1"
	// DiffusionJudgmentFunctionVersionV1 names the panel check that recomputes
	// two sampled denoising steps bit for bit.
	DiffusionJudgmentFunctionVersionV1 = "IVC_STEP_SAMPLE_V1"
	// RawFileCanonicalEncodingVersionV1 names the output commitment of such a
	// profile: the SHA-256 of the delivered file's exact bytes.
	RawFileCanonicalEncodingVersionV1 = "RAW_FILE_SHA256_V1"
)

// ADR-0047 v4.0 verification tracks, activation quantization spheres, and
// homogeneous hardware/software environment class matching sentinel.
const (
	TrackSLP9               = "slp9"
	TrackSLP9VL             = "slp9-vl"
	TrackSLP9Enc            = "slp9-enc"
	TrackIVC4DistilledVideo = "ivc4"
	TrackSpeechTranscribeV1 = "SPEECH_TRANSCRIBE_V1"
	QuantSphereW8A16        = "W8A16"
	QuantSphereW8A8G128     = "W8A8_E4M3_G128"
	EnvClassMatchSentinel   = "IVC_ENV_CLASS_MATCH"
)

// IsADR0047TextTrack reports whether track names one of the ADR-0047 Pool-A/B
// text, VLM (E_vis), or encoder/moderation anchor verification tracks.
func IsADR0047TextTrack(track string) bool {
	switch track {
	case TrackSLP9, TrackSLP9VL, TrackSLP9Enc:
		return true
	default:
		return false
	}
}

// IsADR0047MultimodalTrack reports whether track names an ADR-0047 Pool-C/D
// multimodal panel track (distilled video ivc4 chunked 3D-VAE or greedy ASR).
func IsADR0047MultimodalTrack(track string) bool {
	switch track {
	case DiffusionJudgmentFunctionVersionV1, TrackIVC4DistilledVideo, TrackSpeechTranscribeV1:
		return true
	default:
		return false
	}
}

// IsADR0047Track reports whether track is a recognized ADR-0047 track identifier.
func IsADR0047Track(track string) bool {
	return IsADR0047TextTrack(track) || IsADR0047MultimodalTrack(track)
}

// IsADR0047QuantSphere reports whether sphere is a canonical activation
// quantization sphere (W8A16 lossless bf16-KV or W8A8_E4M3_G128 128-dim block).
func IsADR0047QuantSphere(sphere string) bool {
	return sphere == QuantSphereW8A16 || sphere == QuantSphereW8A8G128
}

// IsTextRuntimeClass reports whether runtimeClass executes the text/VLM/encoder
// prefill/anchor track family.
func IsTextRuntimeClass(runtimeClass string) bool {
	return runtimeClass == RuntimeClassV1 || IsADR0047TextTrack(runtimeClass)
}

// IsDiffusionJudgmentFunctionVersion reports whether jf is a valid panel
// judgment selector for image/video/speech/ASR multimodal profiles.
func IsDiffusionJudgmentFunctionVersion(jf string) bool {
	return IsADR0047MultimodalTrack(jf)
}

// IsDiffusionRuntimeClass reports whether a profile's runtime class is the
// diffusion / multimodal panel family.
func IsDiffusionRuntimeClass(runtimeClass string) bool {
	return runtimeClass == DiffusionRuntimeClassV1 ||
		runtimeClass == TrackIVC4DistilledVideo ||
		runtimeClass == TrackSpeechTranscribeV1
}

// IsDiffusionTaskType reports whether a task type is one only a diffusion
// profile serves: image, video or speech generation. A speech profile uses the
// same runtime class, evidence requirement and audit as an image or video
// profile (wire docs/ANCHOR_SPEECH_GENERATION_V1.md); what its checker
// recomputes is fixed off chain by the registry entry behind
// registration_hash. AUDIO_GENERATION is reserved and served by no profile.
func IsDiffusionTaskType(taskType TaskType) bool {
	return taskType == TaskType_TASK_TYPE_IMAGE_GENERATION ||
		taskType == TaskType_TASK_TYPE_VIDEO_GENERATION ||
		taskType == TaskType_TASK_TYPE_SPEECH_GENERATION ||
		taskType == TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION
}
