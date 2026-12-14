package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// CHAINFIX1 (package C round 2 N3): a model whose profiles accept a media-input
// task type cannot set v1_audit_material_supported while the V1 protocol is
// on (SetModelAuditConfig and the Task module's V1 switch check call this).
func TestCF1V1MaterialSupportRefusesMediaInputProfiles(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Set(f.ctx, types.DefaultHubParams()))
	proposer := hubAddress(t, 241)
	text := mustTestProfileState("model-cf1-text", proposer, 1, testServiceBondMinInitial, 1)
	require.NoError(t, f.keeper.Profile.Set(f.ctx, types.NewProfileStateKey(text.ModelId, 1), text))
	config := types.ModelAuditConfigState{ModelId: text.ModelId, FloorTierAmount: shared.NewAmount(0), V1AuditMaterialSupported: true}
	require.NoError(t, f.keeper.ValidateV1AuditMaterialSupport(f.ctx, config))

	// A later profile version of the same model that accepts multimodal tasks.
	media := mustTestProfileState("model-cf1-text", proposer, 2, testServiceBondMinInitial, 1)
	media.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_MULTIMODAL}
	require.NoError(t, f.keeper.Profile.Set(f.ctx, types.NewProfileStateKey(media.ModelId, 2), media))
	require.Equal(t, text.ModelId, media.ModelId)
	require.ErrorContains(t, f.keeper.ValidateV1AuditMaterialSupport(f.ctx, config), "TASK_TYPE_MULTIMODAL")
	config.V1AuditMaterialSupported = false
	require.NoError(t, f.keeper.ValidateV1AuditMaterialSupport(f.ctx, config), "only the flag is gated")

	// The predicate covers speech transcription as well.
	require.True(t, types.V1MediaInputTaskType(shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION))
	require.True(t, types.V1MediaInputTaskType(shared.TaskType_TASK_TYPE_MULTIMODAL))
	for _, taskType := range []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_TEXT_GENERATION,
		shared.TaskType_TASK_TYPE_IMAGE_GENERATION, shared.TaskType_TASK_TYPE_VIDEO_GENERATION, shared.TaskType_TASK_TYPE_SPEECH_GENERATION} {
		require.False(t, types.V1MediaInputTaskType(taskType), taskType.String())
	}
}
