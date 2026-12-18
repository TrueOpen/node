package types

import (
	"bytes"
	"fmt"
	"strings"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// the parameter tableregisters challenge_open_window_blocks_min/max as "pending
// parameter calibration"; the only hard boundary is `min>0 and min<=max`
// (the parameter table:63). The actual window is chosen by each Profile at
// registration time and frozen at Task admission, so these two constants are only
// the lower and upper bounds of the selectable range.
//
// min is 60 rather than the previous 1800: the challenge window is the one wait on
// the optimistic settlement path that no fast path can skip -- even if round 1
// closes within 5 blocks on a 3/3 reveal, the settle window still has to wait for
// `closed_height + challenge_open_window_blocks`. A lower bound of 1800 amounts to
// forcing every Profile (integration-testing Profiles included) to idle at least 30
// minutes per Task, and it is not derived from any specification. A production
// Profile is expected to pick a long enough window itself at registration time; the
// lower bound is not there to cover for it.
const (
	ProfileChallengeOpenWindowMinBlocks = uint64(60)
	ProfileChallengeOpenWindowMaxBlocks = uint64(28800)
)

func IsValidModelStatus(status ModelProfileStatus) bool {
	switch status {
	case ModelStatusRegistered, ModelStatusActive, ModelStatusFrozen, ModelStatusEmergencyFrozen, ModelStatusDelisted:
		return true
	default:
		return false
	}
}

func (s ModelState) Validate() error {
	if err := validateRequiredHash32("model model_id", s.ModelId); err != nil {
		return err
	}
	if !IsValidModelStatus(s.Status) {
		return fmt.Errorf("invalid model status %q for model_id %x", s.Status, s.ModelId)
	}
	if strings.TrimSpace(s.ProposerAddress) != s.ProposerAddress || s.ProposerAddress == "" {
		return fmt.Errorf("model proposer_address must be canonical and non-empty")
	}
	if s.RegistrationFeePaid == 0 {
		return fmt.Errorf("model registration_fee_paid must be greater than 0")
	}
	if s.CreatedHeight == 0 {
		return fmt.Errorf("model created_height must be greater than 0")
	}
	if s.UpdatedHeight < s.CreatedHeight {
		return fmt.Errorf("model %x updated_height must be >= created_height", s.ModelId)
	}
	if s.SupportMinStake == 0 {
		return fmt.Errorf("model support_min_stake must be positive")
	}
	if (s.PendingEffectiveHeight == 0) != (s.PendingSupportMinStake == 0) {
		return fmt.Errorf("model pending support threshold and effective height must be present together")
	}
	if s.PendingEffectiveHeight != 0 && s.PendingSupportMinStake <= s.SupportMinStake {
		return fmt.Errorf("pending support threshold must raise the effective threshold")
	}
	switch s.StatusSource {
	case ModelStatusSourceAutoSupport, ModelStatusSourceGovernance, ModelStatusSourceEmergency:
	default:
		return fmt.Errorf("invalid model status_source %q", s.StatusSource)
	}
	if !validModelStatusSource(s.Status, s.StatusSource) {
		return fmt.Errorf("model status %s is incompatible with status_source %s", s.Status, s.StatusSource)
	}
	return nil
}

func (s ProfileState) Validate() error {
	if err := validateRequiredHash32("profile model_id", s.ModelId); err != nil {
		return err
	}
	if s.ProfileVersion == 0 {
		return fmt.Errorf("profile profile_version must be greater than 0")
	}
	if !IsValidModelStatus(s.Status) {
		return fmt.Errorf("invalid profile status %q for %x/%d", s.Status, s.ModelId, s.ProfileVersion)
	}
	if err := validateRequiredHash32("profile manifest_hash", s.ManifestHash); err != nil {
		return err
	}
	if err := validateRequiredHash32("profile tokenizer_hash", s.TokenizerHash); err != nil {
		return err
	}
	if err := validateRequiredHash32("profile schema_hash", s.SchemaHash); err != nil {
		return err
	}
	if err := validateRequiredHash32("profile evidence_schema_hash", s.VerificationProfile.EvidenceSchemaHash); err != nil {
		return err
	}
	if err := shared.ValidateEvidenceSchemaV1(s.VerificationProfile.EvidenceSchema); err != nil {
		return fmt.Errorf("profile evidence_schema: %w", err)
	}
	// The runtime class selects the execution rules. A text profile keeps its
	// rules exactly as before; a diffusion profile takes fixed neutral values
	// for every text-only field (validateDiffusionExecution).
	if shared.IsDiffusionRuntimeClass(s.RuntimeClass) {
		if err := s.validateDiffusionExecution(); err != nil {
			return err
		}
	} else if err := s.validateTextExecution(); err != nil {
		return err
	}
	evidenceSchemaHash, err := EvidenceSchemaHash(shared.ModelProfileProjection{
		ModelId: s.ModelId, ProfileVersion: s.ProfileVersion,
		TokenizerHash: s.TokenizerHash, RequiredTopK: s.RequiredTopK, GenerationType: s.GenerationType,
		VerificationProfile: s.VerificationProfile, BatchVerification: s.BatchVerification, SchemaHash: s.SchemaHash,
	})
	if err != nil {
		return fmt.Errorf("profile evidence_schema_hash: %w", err)
	}
	if !bytes.Equal(evidenceSchemaHash, s.VerificationProfile.EvidenceSchemaHash) {
		return fmt.Errorf("profile evidence_schema_hash does not match evidence_schema")
	}
	if s.PricingProfile.InitialOutputPrice == 0 || s.PricingProfile.MinOrderValue == 0 ||
		s.PricingProfile.VerifyRatioBps == 0 || s.PricingProfile.VerifyRatioBps > 10_000 {
		return fmt.Errorf("invalid profile pricing configuration")
	}
	if err := ValidatePricingRoyalty(s.PricingProfile); err != nil {
		return err
	}
	if s.RefPrice == 0 {
		return fmt.Errorf("profile ref_price must be greater than 0")
	}
	if s.UpdatedHeight < s.CreatedHeight {
		return fmt.Errorf("profile %x/%d updated_height must be >= created_height", s.ModelId, s.ProfileVersion)
	}
	if s.ResourceTier == 0 {
		return fmt.Errorf("profile resource_tier must be greater than 0")
	}
	if s.MinStake == 0 {
		return fmt.Errorf("profile min_stake must be greater than 0")
	}
	if s.ChallengeOpenWindowBlocks < ProfileChallengeOpenWindowMinBlocks || s.ChallengeOpenWindowBlocks > ProfileChallengeOpenWindowMaxBlocks {
		return fmt.Errorf("profile challenge_open_window_blocks %d outside [%d, %d]", s.ChallengeOpenWindowBlocks, ProfileChallengeOpenWindowMinBlocks, ProfileChallengeOpenWindowMaxBlocks)
	}
	switch s.StatusSource {
	case ProfileStatusSourceGovernance, ProfileStatusSourceEmergency:
	default:
		return fmt.Errorf("invalid profile status_source %q", s.StatusSource)
	}
	if !validProfileStatusSource(s.Status, s.StatusSource) {
		return fmt.Errorf("profile status %s is incompatible with status_source %s", s.Status, s.StatusSource)
	}
	if s.ProfileVersion == 1 && s.PreviousProfileVersion != 0 {
		return fmt.Errorf("first profile previous_profile_version must be 0")
	}
	if s.ProfileVersion > 1 && s.PreviousProfileVersion+1 != s.ProfileVersion {
		return fmt.Errorf("profile version must immediately follow previous_profile_version")
	}
	if strings.TrimSpace(s.ProposerAddress) != s.ProposerAddress || s.ProposerAddress == "" {
		return fmt.Errorf("profile proposer_address must be canonical and non-empty")
	}
	if err := validateRequiredHash32("profile registration_digest", s.RegistrationDigest); err != nil {
		return err
	}
	if s.RegistrationFeePaid == 0 {
		return fmt.Errorf("profile registration_fee_paid must be greater than 0")
	}
	if s.CreatedHeight == 0 {
		return fmt.Errorf("profile created_height must be greater than 0")
	}
	return nil
}

// validateTextExecution checks the execution and verification fields of a
// text profile (runtime class CAUSAL_LM_PREFILL_LOGPROBS_V1).
func (s ProfileState) validateTextExecution() error {
	requirements := s.VerificationProfile.EvidenceSchema.RequiredInferEvidence
	if (len(requirements) != 2 && len(requirements) != 3) ||
		requirements[0].EvidenceKind != shared.EvidenceKind_EVIDENCE_KIND_WORKER_VALUE_OPENING ||
		requirements[0].CommitmentSchemaVersion != shared.WorkerValueCommitmentSchemaVersionV3 ||
		requirements[1].EvidenceKind != shared.EvidenceKind_EVIDENCE_KIND_WORKER_TOKEN_OPENING ||
		requirements[1].CommitmentSchemaVersion != shared.WorkerTokenCommitmentSchemaVersionV1 {
		return fmt.Errorf("Phase 0 text-LLM profile must require ordered Worker value V3 and Worker token V1 evidence")
	}
	// ADR-0040 (first slice): a profile may additionally require the Worker's
	// anchor commitment; the two Phase 0 kinds and their order are unchanged.
	if len(requirements) == 3 && (requirements[2].EvidenceKind != shared.EvidenceKind_EVIDENCE_KIND_WORKER_ANCHOR_OPENING ||
		!shared.IsWorkerAnchorCommitmentSchemaVersion(requirements[2].CommitmentSchemaVersion)) {
		return fmt.Errorf("the third required Worker evidence must be the anchor commitment V1 or V2 (ADR-0040)")
	}
	if strings.TrimSpace(s.RuntimeClass) != s.RuntimeClass || s.RuntimeClass == "" {
		return fmt.Errorf("profile runtime_class must be canonical and non-empty")
	}
	if !shared.IsTextRuntimeClass(s.RuntimeClass) {
		return fmt.Errorf("unsupported profile runtime_class %q", s.RuntimeClass)
	}
	if s.RequiredTopK == 0 || s.VerificationProfile.Metrics.ComparedTopK != s.RequiredTopK {
		return fmt.Errorf("profile required_top_k must be positive and match compared_top_k")
	}
	if len(s.TaskTypes) == 0 {
		return fmt.Errorf("profile task_types must be non-empty")
	}
	var previousTaskType shared.TaskType
	for index, taskType := range s.TaskTypes {
		if !isKnownTaskType(taskType) {
			return fmt.Errorf("profile task_types must be sorted, unique, and specified")
		}
		if index > 0 && taskType <= previousTaskType {
			return fmt.Errorf("profile task_types must be sorted, unique, and specified")
		}
		previousTaskType = taskType
	}
	if s.GenerationType != shared.GenerationType_GENERATION_TYPE_DETERMINISTIC &&
		s.GenerationType != shared.GenerationType_GENERATION_TYPE_SAMPLED {
		return fmt.Errorf("profile generation_type must be specified")
	}
	if s.VerificationProfile.VerificationMode != shared.VerificationMode_VERIFICATION_MODE_SINGLE_SAMPLE ||
		s.BatchVerification.Enabled || s.BatchVerification.MinSampleCount != 0 ||
		s.BatchVerification.MinValidSampleCount != 0 || s.BatchVerification.PassMinSamplePassRatioBps != 0 ||
		s.BatchVerification.RejectMinSampleRejectRatioBps != 0 {
		return fmt.Errorf("only SINGLE_SAMPLE with disabled zero batch configuration is supported")
	}
	if !shared.IsTextVerificationVersions(s.VerificationProfile.JudgmentFunctionVersion, s.VerificationProfile.MetricAggregateProofVersion) ||
		s.VerificationProfile.CanonicalEncodingVersion != shared.CanonicalEncodingVersionV1 {
		return fmt.Errorf("unsupported profile verification wire identifiers")
	}
	// I8 (audit M3): an anomaly-budget profile's averaged reject lines must
	// be reachable after the budget's discount.
	if shared.IsAnomalyBudgetJudgment(s.VerificationProfile.JudgmentFunctionVersion) {
		if err := shared.ValidateAnomalyBudgetRejectLines(s.VerificationProfile.Metrics, s.VerificationThresholds); err != nil {
			return err
		}
	}
	if s.VerificationProfile.TokenScope != shared.TokenScope_TOKEN_SCOPE_ALL_GENERATED_OUTPUT_TOKENS ||
		s.VerificationProfile.Metrics.NumericScale != shared.NumericScale_NUMERIC_SCALE_FP_1E6 {
		return fmt.Errorf("unsupported profile token scope or numeric scale")
	}
	return nil
}

// validateDiffusionExecution checks the execution and verification fields of
// a diffusion profile (runtime class DIFFUSION_STEP_SAMPLE_V1): exactly one
// requirement, the anchor commitment of schema version 3 with a registration
// hash; image or video task types only; and the fixed values of every
// text-only field. The registration hash is opaque here: the chain never
// fetches the step checker registry it names.
func (s ProfileState) validateDiffusionExecution() error {
	if _, ok := shared.DiffusionAnchorRequirement(s.VerificationProfile.EvidenceSchema); !ok {
		return fmt.Errorf("a diffusion profile must require exactly the Worker anchor commitment of schema version %d with a registration_hash",
			shared.WorkerAnchorCommitmentSchemaVersionV3)
	}
	if len(s.TaskTypes) == 0 {
		return fmt.Errorf("profile task_types must be non-empty")
	}
	for index, taskType := range s.TaskTypes {
		if !shared.IsDiffusionTaskType(taskType) || (index > 0 && taskType <= s.TaskTypes[index-1]) {
			return fmt.Errorf("a diffusion profile's task_types must be sorted, unique, and IMAGE_GENERATION, VIDEO_GENERATION, SPEECH_GENERATION or SPEECH_TRANSCRIPTION")
		}
	}
	verification := s.VerificationProfile
	if verification.JudgmentFunctionVersion == shared.TrackSpeechTranscribeV1 {
		if s.GenerationType != shared.GenerationType_GENERATION_TYPE_DETERMINISTIC &&
			s.GenerationType != shared.GenerationType_GENERATION_TYPE_SAMPLED {
			return fmt.Errorf("a speech transcription profile's generation_type must be DETERMINISTIC or SAMPLED")
		}
	} else if s.GenerationType != shared.GenerationType_GENERATION_TYPE_SAMPLED {
		return fmt.Errorf("a diffusion profile's generation_type must be SAMPLED")
	}
	if verification.VerificationMode != shared.VerificationMode_VERIFICATION_MODE_SINGLE_SAMPLE ||
		s.BatchVerification != (shared.BatchVerification{}) {
		return fmt.Errorf("only SINGLE_SAMPLE with disabled zero batch configuration is supported")
	}
	if !shared.IsDiffusionJudgmentFunctionVersion(verification.JudgmentFunctionVersion) ||
		verification.CanonicalEncodingVersion != shared.RawFileCanonicalEncodingVersionV1 ||
		verification.MetricAggregateProofVersion != "" {
		return fmt.Errorf("unsupported diffusion profile verification wire identifiers")
	}
	if s.RequiredTopK != 0 || verification.Metrics != (shared.MetricSpec{}) ||
		verification.TokenScope != shared.TokenScope_TOKEN_SCOPE_UNSPECIFIED ||
		verification.IncludeGeneratedSpecialTokens || verification.IncludePromptTokens || verification.IncludePaddingTokens ||
		verification.RequireOutputTokenIds || verification.RequireFinishReason ||
		s.VerificationThresholds != (shared.VerificationThresholds{}) {
		return fmt.Errorf("a diffusion profile has no token metrics: required_top_k, metrics, token scope, the include and require flags and the thresholds must be zero")
	}
	if s.ToolCallParser != (shared.ParserRefV1{}) || s.ReasoningParser != (shared.ParserRefV1{}) {
		return fmt.Errorf("a diffusion profile has no tool call or reasoning parser")
	}
	return nil
}

func (s RegistrationReceipt) Validate() error {
	if err := validateRequiredHash32("registration receipt model_id", s.ModelId); err != nil {
		return fmt.Errorf("registration receipt: %w", err)
	}
	if s.ProfileVersion == 0 {
		return fmt.Errorf("registration receipt profile_version must be greater than 0")
	}
	return nil
}

func validModelStatusSource(status ModelProfileStatus, source ModelStatusSource) bool {
	switch status {
	case ModelStatusRegistered, ModelStatusActive:
		return source == ModelStatusSourceAutoSupport
	case ModelStatusFrozen, ModelStatusDelisted:
		return source == ModelStatusSourceGovernance
	case ModelStatusEmergencyFrozen:
		return source == ModelStatusSourceEmergency
	default:
		return false
	}
}

func validProfileStatusSource(status ModelProfileStatus, source ProfileStatusSource) bool {
	switch status {
	case ModelStatusRegistered:
		return source == ProfileStatusSourceGovernance
	case ModelStatusFrozen, ModelStatusDelisted:
		return source == ProfileStatusSourceGovernance
	case ModelStatusEmergencyFrozen:
		return source == ProfileStatusSourceEmergency
	default:
		return false
	}
}

func isKnownTaskType(value shared.TaskType) bool {
	switch value {
	case shared.TaskType_TASK_TYPE_TEXT_GENERATION,
		shared.TaskType_TASK_TYPE_CHAT,
		shared.TaskType_TASK_TYPE_EMBEDDING,
		shared.TaskType_TASK_TYPE_CLASSIFICATION,
		shared.TaskType_TASK_TYPE_IMAGE_GENERATION,
		shared.TaskType_TASK_TYPE_MULTIMODAL:
		return true
	default:
		return false
	}
}

// ValidateNewProfileTaskTypes refuses a new text profile that declares an
// image, video or speech task type, which only a diffusion profile may serve. It is a
// registration rule, not part of Validate: a stored profile is never
// reinterpreted by a later rule.
func ValidateNewProfileTaskTypes(s ProfileState) error {
	if shared.IsDiffusionRuntimeClass(s.RuntimeClass) {
		return nil
	}
	for _, taskType := range s.TaskTypes {
		if shared.IsDiffusionTaskType(taskType) {
			return fmt.Errorf("a text profile cannot declare task type %s, which only a diffusion profile serves", taskTypeName(taskType))
		}
	}
	return nil
}

func taskTypeName(value shared.TaskType) string {
	return strings.TrimPrefix(value.String(), "TASK_TYPE_")
}

func validateRequiredHash32(name string, value []byte) error {
	if len(value) != 32 || bytes.Equal(value, make([]byte, 32)) {
		return fmt.Errorf("%s must be a non-zero 32-byte hash", name)
	}
	return nil
}
