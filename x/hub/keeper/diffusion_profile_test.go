package keeper_test

import (
	"bytes"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// diffusionProjectionForTest is a valid diffusion profile projection (image
// and video generation, anchor commitment schema version 3), with edit
// applied before the evidence schema hash is recomputed.
func diffusionProjectionForTest(t *testing.T, chainID, proposer, label string, edit func(*shared.ModelProfileProjection)) shared.ModelProfileProjection {
	t.Helper()
	projection := testModelProfileProjection(chainID, proposer, label, 1, testServiceBondMinInitial)
	projection.RuntimeClass = shared.DiffusionRuntimeClassV1
	projection.RequiredTopK = 0
	projection.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_IMAGE_GENERATION, shared.TaskType_TASK_TYPE_VIDEO_GENERATION}
	projection.GenerationType = shared.GenerationType_GENERATION_TYPE_SAMPLED
	projection.VerificationThresholds = shared.VerificationThresholds{}
	projection.ToolCallParser, projection.ReasoningParser = shared.ParserRefV1{}, shared.ParserRefV1{}
	verification := &projection.VerificationProfile
	verification.JudgmentFunctionVersion = shared.DiffusionJudgmentFunctionVersionV1
	verification.CanonicalEncodingVersion = shared.RawFileCanonicalEncodingVersionV1
	verification.MetricAggregateProofVersion = ""
	verification.TokenScope = shared.TokenScope_TOKEN_SCOPE_UNSPECIFIED
	verification.IncludeGeneratedSpecialTokens, verification.IncludePromptTokens, verification.IncludePaddingTokens = false, false, false
	verification.RequireOutputTokenIds, verification.RequireFinishReason = false, false
	verification.Metrics = shared.MetricSpec{}
	verification.EvidenceSchema = shared.EvidenceSchemaV1{
		SchemaVersion: shared.EvidenceSchemaVersionV1,
		RequiredInferEvidence: []shared.InferEvidenceRequirementV1{{
			EvidenceKind:            shared.EvidenceKind_EVIDENCE_KIND_WORKER_ANCHOR_OPENING,
			CommitmentSchemaVersion: shared.WorkerAnchorCommitmentSchemaVersionV3, MaxEncodedSizeBytes: 1 << 30,
			RegistrationHash: bytes.Repeat([]byte{0x5e}, 32),
		}},
	}
	if edit != nil {
		edit(&projection)
	}
	verification.EvidenceSchemaHash = nil
	if schemaHash, err := types.EvidenceSchemaHash(projection); err == nil {
		verification.EvidenceSchemaHash = schemaHash
	} else {
		verification.EvidenceSchemaHash = bytes.Repeat([]byte{0x01}, 32)
	}
	return projection
}

func registerProjectionForTest(t *testing.T, f *fixture, proposer string, projection shared.ModelProfileProjection) error {
	t.Helper()
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	digest, _, err := types.ModelRegistrationDigest(chainID, proposer, projection)
	if err != nil {
		return err
	}
	_, _, _, _, err = f.keeper.RegisterModelProfileState(f.ctx, proposer, projection, digest, testServiceBondMinInitial, types.ModelRegistrationFeeMinMicroUSDC, 5)
	return err
}

// A diffusion profile registers with its fixed values, is read back by the
// Task module with its runtime class and its one version-3 requirement, and
// survives an export and an import.
func TestDiffusionProfileRegistersAndRoundTrips(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	proposer := hubAddress(t, 250)
	projection := diffusionProjectionForTest(t, chainID, proposer, "diffusion-model", nil)
	require.NoError(t, registerProjectionForTest(t, f, proposer, projection))

	snapshot, found := f.keeper.GetProfileState(sdk.UnwrapSDKContext(f.ctx), projection.ModelId, 1)
	require.True(t, found)
	require.Equal(t, shared.DiffusionRuntimeClassV1, snapshot.ExecutionSnapshot.RuntimeClass)
	requirement, ok := shared.DiffusionAnchorRequirement(snapshot.ExecutionSnapshot.VerificationProfile.EvidenceSchema)
	require.True(t, ok)
	require.Equal(t, bytes.Repeat([]byte{0x5e}, 32), requirement.RegistrationHash)

	exported, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, exported.Validate())
	restarted := initFixture(t)
	require.NoError(t, restarted.keeper.InitGenesis(restarted.ctx, *exported))
	again, found := restarted.keeper.GetProfileState(sdk.UnwrapSDKContext(restarted.ctx), projection.ModelId, 1)
	require.True(t, found)
	require.Equal(t, snapshot.ExecutionSnapshotHash, again.ExecutionSnapshotHash)
}

// Every text-only field of a diffusion profile must take its fixed value, and
// its evidence must be exactly the version-3 anchor requirement.
func TestDiffusionProfileRuleViolationsAreRefused(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	proposer := hubAddress(t, 251)
	textValue := testModelProfileProjection(chainID, proposer, "text-values", 1, testServiceBondMinInitial)
	for name, edit := range map[string]func(*shared.ModelProfileProjection){
		"text task type": func(p *shared.ModelProfileProjection) {
			p.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT}
		},
		"no task type":   func(p *shared.ModelProfileProjection) { p.TaskTypes = nil },
		"unsorted types": func(p *shared.ModelProfileProjection) { p.TaskTypes = []shared.TaskType{7, 5} },
		"deterministic": func(p *shared.ModelProfileProjection) {
			p.GenerationType = shared.GenerationType_GENERATION_TYPE_DETERMINISTIC
		},
		"top k":   func(p *shared.ModelProfileProjection) { p.RequiredTopK = 20 },
		"metrics": func(p *shared.ModelProfileProjection) { p.VerificationProfile.Metrics.CompareLogprobDiff = true },
		"numeric scale": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.Metrics.NumericScale = shared.NumericScale_NUMERIC_SCALE_FP_1E6
		},
		"token scope": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.TokenScope = textValue.VerificationProfile.TokenScope
		},
		"include flag": func(p *shared.ModelProfileProjection) { p.VerificationProfile.IncludePromptTokens = true },
		"require flag": func(p *shared.ModelProfileProjection) { p.VerificationProfile.RequireFinishReason = true },
		"thresholds":   func(p *shared.ModelProfileProjection) { p.VerificationThresholds.PassMinFiniteCount = 16 },
		"judgment": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.JudgmentFunctionVersion = shared.JudgmentFunctionVersionV1
		},
		"encoding": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.CanonicalEncodingVersion = shared.CanonicalEncodingVersionV1
		},
		"aggregate proof": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.MetricAggregateProofVersion = shared.MetricAggregateProofVersionV1
		},
		"parser": func(p *shared.ModelProfileProjection) {
			p.ToolCallParser = shared.ParserRefV1{Name: "hermes", Version: 1}
		},
		"batch": func(p *shared.ModelProfileProjection) { p.BatchVerification.Enabled = true },
		"text evidence": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.EvidenceSchema = textValue.VerificationProfile.EvidenceSchema
		},
		"no registration": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.EvidenceSchema.RequiredInferEvidence[0].RegistrationHash = nil
		},
		"anchor version 1": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.EvidenceSchema.RequiredInferEvidence[0].CommitmentSchemaVersion = 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			projection := diffusionProjectionForTest(t, chainID, proposer, "refused-"+strings.ReplaceAll(name, " ", "-"), edit)
			require.Error(t, registerProjectionForTest(t, f, proposer, projection))
		})
	}
}

// A text profile never declares an image or video task type and never
// requires the anchor commitment of version 3.
func TestTextProfileCannotTakeDiffusionValues(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	proposer := hubAddress(t, 252)
	for name, edit := range map[string]func(*shared.ModelProfileProjection){
		"image task type": func(p *shared.ModelProfileProjection) {
			p.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_IMAGE_GENERATION}
		},
		"video task type": func(p *shared.ModelProfileProjection) {
			p.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_VIDEO_GENERATION}
		},
		"speech task type": func(p *shared.ModelProfileProjection) {
			p.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_SPEECH_GENERATION}
		},
		"anchor version 3": func(p *shared.ModelProfileProjection) {
			p.VerificationProfile.EvidenceSchema.RequiredInferEvidence = append(p.VerificationProfile.EvidenceSchema.RequiredInferEvidence,
				shared.InferEvidenceRequirementV1{
					EvidenceKind:            shared.EvidenceKind_EVIDENCE_KIND_WORKER_ANCHOR_OPENING,
					CommitmentSchemaVersion: shared.WorkerAnchorCommitmentSchemaVersionV3, MaxEncodedSizeBytes: 1 << 20,
					RegistrationHash: bytes.Repeat([]byte{0x5e}, 32),
				})
		},
	} {
		t.Run(name, func(t *testing.T) {
			projection := testModelProfileProjection(chainID, proposer, "text-"+strings.ReplaceAll(name, " ", "-"), 1, testServiceBondMinInitial)
			edit(&projection)
			projection.VerificationProfile.EvidenceSchemaHash = nil
			schemaHash, err := types.EvidenceSchemaHash(projection)
			require.NoError(t, err)
			projection.VerificationProfile.EvidenceSchemaHash = schemaHash
			require.Error(t, registerProjectionForTest(t, f, proposer, projection))
		})
	}
	// The same text profile without them registers.
	plain := testModelProfileProjection(chainID, proposer, "text-plain", 1, testServiceBondMinInitial)
	require.NoError(t, registerProjectionForTest(t, f, proposer, plain))
}

// A model never moves between text and diffusion: a new profile version must
// keep the runtime class of the model's previous version, in either
// direction, and a version of the same class registers as before.
func TestProfileVersionKeepsTheRuntimeClass(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	proposer := hubAddress(t, 253)
	secondVersion := func(p *shared.ModelProfileProjection) { p.ProfileVersion, p.PreviousProfileVersion = 2, 1 }

	require.NoError(t, registerProjectionForTest(t, f, proposer, testModelProfileProjection(chainID, proposer, "class-text", 1, testServiceBondMinInitial)))
	toDiffusion := diffusionProjectionForTest(t, chainID, proposer, "class-text", secondVersion)
	require.ErrorContains(t, registerProjectionForTest(t, f, proposer, toDiffusion), "runtime_class")
	require.NoError(t, registerProjectionForTest(t, f, proposer, testModelProfileProjection(chainID, proposer, "class-text", 2, testServiceBondMinInitial)))

	require.NoError(t, registerProjectionForTest(t, f, proposer, diffusionProjectionForTest(t, chainID, proposer, "class-image", nil)))
	toText := testModelProfileProjection(chainID, proposer, "class-image", 2, testServiceBondMinInitial)
	require.ErrorContains(t, registerProjectionForTest(t, f, proposer, toText), "runtime_class")
	require.NoError(t, registerProjectionForTest(t, f, proposer, diffusionProjectionForTest(t, chainID, proposer, "class-image", secondVersion)))
}

// A diffusion-class profile may declare SPEECH_GENERATION, alone or after the
// image and video task types; the reserved AUDIO_GENERATION registers nowhere.
func TestSpeechProfileRegistration(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	proposer := hubAddress(t, 249)
	withTypes := func(taskTypes ...shared.TaskType) func(*shared.ModelProfileProjection) {
		return func(p *shared.ModelProfileProjection) { p.TaskTypes = taskTypes }
	}
	speech, image, video, audio := shared.TaskType_TASK_TYPE_SPEECH_GENERATION, shared.TaskType_TASK_TYPE_IMAGE_GENERATION,
		shared.TaskType_TASK_TYPE_VIDEO_GENERATION, shared.TaskType_TASK_TYPE_AUDIO_GENERATION

	require.NoError(t, registerProjectionForTest(t, f, proposer, diffusionProjectionForTest(t, chainID, proposer, "speech-only", withTypes(speech))))
	require.NoError(t, registerProjectionForTest(t, f, proposer, diffusionProjectionForTest(t, chainID, proposer, "all-three", withTypes(image, video, speech))))
	for name, edit := range map[string]func(*shared.ModelProfileProjection){
		"unsorted":        withTypes(speech, image),
		"repeated":        withTypes(speech, speech),
		"reserved audio":  withTypes(audio),
		"speech and text": withTypes(shared.TaskType_TASK_TYPE_CHAT, speech),
	} {
		t.Run(name, func(t *testing.T) {
			label := "speech-" + strings.ReplaceAll(name, " ", "-")
			require.Error(t, registerProjectionForTest(t, f, proposer, diffusionProjectionForTest(t, chainID, proposer, label, edit)))
		})
	}
}
