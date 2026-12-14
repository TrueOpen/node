package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/cosmos/cosmos-sdk/types"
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

// CHAINFIX1 (package C round 3 R1): the operator or its current Cortex service
// address withdraws a model support declaration at once; nobody else can.
func TestCF1WithdrawModelSupportBySignerOfTheNode(t *testing.T) {
	f := initFixture(t)
	genesis := hubGenesisWithIndexes()
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))
	modelID := append([]byte(nil), genesis.Models[0].ModelId...)
	operator, service := hubAddress(t, 0x11), hubIdentity(t, 0x31)
	registerSupportOperatorForTest(t, f, operator, service)
	require.NotEqual(t, operator, service.Address, "the service address differs from the operator")
	_, err := f.keeper.DeclareModelSupport(f.ctx, operator, modelID, true, true, false, 10)
	require.NoError(t, err)
	other, otherService := hubAddress(t, 0x22), hubIdentity(t, 0x32)
	registerSupportOperatorForTest(t, f, other, otherService)
	ctx := sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(12))
	// Round 1 L3: a V1 message; with the protocol off it is refused and the
	// chain stays as it was.
	_, err = v1HubServer(f, staticTaskSafetyWindows{}).WithdrawModelSupport(ctx,
		&types.MsgWithdrawModelSupport{SubmitterAddress: operator, OperatorAddress: operator, ModelId: modelID})
	require.ErrorContains(t, err, "the V1 protocol is not enabled")
	server := v1HubServer(f, staticTaskSafetyWindows{V1ProtocolEnabled: true})

	for name, submitter := range map[string]string{
		"another operator":               other,
		"another node's service address": otherService.Address,
	} {
		_, err := server.WithdrawModelSupport(ctx, &types.MsgWithdrawModelSupport{SubmitterAddress: submitter, OperatorAddress: operator, ModelId: modelID})
		require.ErrorIs(t, err, types.ErrInvalidSigner, name)
	}
	support, err := f.keeper.GetModelSupportState(f.ctx, operator, modelID)
	require.NoError(t, err)
	require.True(t, support.DeclaredSupport, "a refused withdrawal changes nothing")

	_, err = server.WithdrawModelSupport(ctx, &types.MsgWithdrawModelSupport{SubmitterAddress: service.Address, OperatorAddress: operator, ModelId: []byte{1}})
	require.Error(t, err, "a short model id")
	response, err := server.WithdrawModelSupport(ctx, &types.MsgWithdrawModelSupport{SubmitterAddress: service.Address, OperatorAddress: operator, ModelId: modelID})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
	support, err = f.keeper.GetModelSupportState(f.ctx, operator, modelID)
	require.NoError(t, err)
	require.False(t, support.DeclaredSupport)
	require.False(t, support.SupportActive)
	require.Zero(t, support.SupportFreshUntilEpoch)
	require.Equal(t, response.SupportVersion, support.SupportVersion)

	again, err := server.WithdrawModelSupport(ctx, &types.MsgWithdrawModelSupport{SubmitterAddress: operator, OperatorAddress: operator, ModelId: modelID})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, again.Status, "the operator may sign too; a second withdrawal is a NOOP")
	_, err = server.WithdrawModelSupport(ctx, &types.MsgWithdrawModelSupport{SubmitterAddress: other, OperatorAddress: other, ModelId: modelID})
	require.Error(t, err, "no support row")
}

// Round 1 H1 ②: while the V1 protocol is on, a model that sets
// v1_audit_material_supported takes no new profile version accepting a
// media-input task type; the flag stays a promise the audit can keep without
// any check on the node start path.
func TestCF1ProfileRegistrationKeepsMediaOutOfAV1MaterialModel(t *testing.T) {
	f := initFixture(t)
	genesis := types.DefaultGenesis()
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))
	registrant := hubIdentity(t, 173)
	registerHubTestAccount(t, f, registrant)
	f.bank.seedAccount(registrant.Address, 10*types.ModelRegistrationFeeMinMicroUSDC)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithChainID("registration-chain").WithBlockHeight(31))
	denom := genesis.Params.Phase0.BusinessDenom
	updateFee, err := shared.ParseAmount(genesis.Params.Treasury.ProfileVersionUpdateFee)
	require.NoError(t, err)
	v1On := v1HubServer(f, staticTaskSafetyWindows{V1ProtocolEnabled: true})

	profile1 := testModelProfileProjection("registration-chain", registrant.Address, "model-cf1-media", 1, testServiceBondMinInitial)
	_, err = v1On.RegisterModelProfile(f.ctx, signedModelProfileRequest(t, f, registrant, profile1))
	require.NoError(t, err)
	require.NoError(t, f.keeper.ModelAuditConfig.Set(f.ctx, profile1.ModelId, types.ModelAuditConfigState{
		ModelId: profile1.ModelId, FloorTierAmount: shared.NewAmount(0), V1AuditMaterialSupported: true,
	}))

	media := testModelProfileProjection("registration-chain", registrant.Address, "model-cf1-media", 2, testServiceBondMinInitial)
	media.RegistrationFee = sdk.NewCoin(denom, sdkmath.NewIntFromUint64(updateFee))
	media.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_MULTIMODAL}
	_, err = v1On.RegisterModelProfile(f.ctx, signedModelProfileRequest(t, f, registrant, media))
	require.ErrorContains(t, err, "may not accept TASK_TYPE_MULTIMODAL")
	model, err := f.keeper.GetModel(f.ctx, profile1.ModelId)
	require.NoError(t, err)
	require.Equal(t, uint32(1), model.LatestProfileVersion, "the refused registration wrote nothing")

	// A text-only version is taken.
	plain := testModelProfileProjection("registration-chain", registrant.Address, "model-cf1-media", 2, testServiceBondMinInitial)
	plain.RegistrationFee = sdk.NewCoin(denom, sdkmath.NewIntFromUint64(updateFee))
	_, err = v1On.RegisterModelProfile(f.ctx, signedModelProfileRequest(t, f, registrant, plain))
	require.NoError(t, err)

	// With the protocol off the registration is not held to the V1 rule.
	media3 := testModelProfileProjection("registration-chain", registrant.Address, "model-cf1-media", 3, testServiceBondMinInitial)
	media3.RegistrationFee = sdk.NewCoin(denom, sdkmath.NewIntFromUint64(updateFee))
	media3.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_MULTIMODAL}
	_, err = v1HubServer(f, staticTaskSafetyWindows{}).RegisterModelProfile(f.ctx, signedModelProfileRequest(t, f, registrant, media3))
	require.NoError(t, err)
}
