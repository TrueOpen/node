package keeper_test

import (
	"crypto/sha256"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func adr0047TestPub33(seed uint32) []byte {
	var sc secp.ModNScalar
	sc.SetInt(seed)
	return secp.NewPrivateKey(&sc).PubKey().SerializeCompressed()
}

func TestADR0047CapabilityTracksFromHeightPoolPAnd25PctDeterrentSlash(t *testing.T) {
	f := initCandidatePoolFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	proposer := hubAddress(t, 250)

	workerID := hubIdentity(t, 211)
	verifierMatchID := hubIdentity(t, 212)
	verifierOtherID := hubIdentity(t, 213)
	prover1ID := hubIdentity(t, 221)
	prover2ID := hubIdentity(t, 222)
	proverUnderID := hubIdentity(t, 223)

	// Register and activate ServiceBonds for worker, verifiers, and Pool-P provers.
	for _, entry := range []struct {
		id    hubTestIdentity
		stake uint64
	}{
		{workerID, 4_000_000_000},        // $4,000
		{verifierMatchID, 2_000_000_000}, // $2,000
		{verifierOtherID, 2_000_000_000}, // $2,000
		{prover1ID, 2_500_000_000},       // $2,500 >= $2,000 floor
		{prover2ID, 3_000_000_000},       // $3,000 >= $2,000 floor
		{proverUnderID, 1_500_000_000},   // $1,500 < $2,000 floor
	} {
		registerCortexNodeIdentityForTest(t, f, entry.id.Address, entry.id, entry.stake, 1, 0)
		activateServiceBondForTest(t, f, entry.id.Address, 0)
	}

	// 1. Register new ADR-0047 model profiles across tracks: slp9-vl, slp9-enc, ivc4, SPEECH_TRANSCRIBE_V1.
	vlProj := testModelProfileProjection(chainID, proposer, "qwen35-vl", 1, testServiceBondMinInitial)
	vlProj.RuntimeClass = shared.TrackSLP9VL
	vlProj.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_MULTIMODAL}
	vlHash, err := types.EvidenceSchemaHash(vlProj)
	require.NoError(t, err)
	vlProj.VerificationProfile.EvidenceSchemaHash = vlHash
	require.NoError(t, registerProjectionForTest(t, f, proposer, vlProj))

	encProj := testModelProfileProjection(chainID, proposer, "bge-m3-enc", 1, testServiceBondMinInitial)
	encProj.RuntimeClass = shared.TrackSLP9Enc
	encProj.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_EMBEDDING, shared.TaskType_TASK_TYPE_CLASSIFICATION}
	encHash, err := types.EvidenceSchemaHash(encProj)
	require.NoError(t, err)
	encProj.VerificationProfile.EvidenceSchemaHash = encHash
	require.NoError(t, registerProjectionForTest(t, f, proposer, encProj))

	ivc4Proj := diffusionProjectionForTest(t, chainID, proposer, "ltx2-ivc4", func(p *shared.ModelProfileProjection) {
		p.RuntimeClass = shared.TrackIVC4DistilledVideo
		p.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_VIDEO_GENERATION}
		p.VerificationProfile.JudgmentFunctionVersion = shared.TrackIVC4DistilledVideo
	})
	require.NoError(t, registerProjectionForTest(t, f, proposer, ivc4Proj))

	asrProj := diffusionProjectionForTest(t, chainID, proposer, "qwen3-asr-transcribe", func(p *shared.ModelProfileProjection) {
		p.RuntimeClass = shared.TrackSpeechTranscribeV1
		p.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_GENERATION}
		p.VerificationProfile.JudgmentFunctionVersion = shared.TrackSpeechTranscribeV1
	})
	require.NoError(t, registerProjectionForTest(t, f, proposer, asrProj))

	// 2. Configure ProfileVersion / from_height gate + IVC_ENV_CLASS_MATCH + W8A8_E4M3_G128.
	require.NoError(t, f.keeper.SetProfileADR0047Gate(f.ctx, types.ProfileADR0047Gate{
		ModelID:                    ivc4Proj.ModelId,
		ProfileVersion:             1,
		TrackID:                    shared.TrackIVC4DistilledVideo,
		QuantSphere:                shared.QuantSphereW8A8G128,
		RequiredEnvClassID:         shared.EnvClassMatchSentinel,
		RequireWorkerEnvClassMatch: true,
		BaselineVerifyWorkUnits:    1_000,
		FromHeight:                 100,
	}))

	// Before from_height=100, admission must reject!
	require.ErrorContains(t, f.keeper.CheckProfileADR0047Admission(f.ctx, ivc4Proj.ModelId, 1, 99), "from_height 100")
	// At height=100, admission succeeds!
	require.NoError(t, f.keeper.CheckProfileADR0047Admission(f.ctx, ivc4Proj.ModelId, 1, 100))

	// 3. Operator capabilities: homogeneous env_class_id + 60% handraise capacity + $2,000 ProverBond floor.
	require.NoError(t, f.keeper.SetOperatorADR0047Capability(f.ctx, types.OperatorADR0047Capability{
		OperatorAddress:       workerID.Address,
		EnvClassID:            "sm90-h100-cuda12.6-driver560",
		SupportedTracks:       []string{shared.TrackIVC4DistilledVideo, shared.TrackSLP9VL},
		SupportedQuantSpheres: []string{shared.QuantSphereW8A8G128, shared.QuantSphereW8A16},
	}))
	require.NoError(t, f.keeper.SetOperatorADR0047Capability(f.ctx, types.OperatorADR0047Capability{
		OperatorAddress:             verifierMatchID.Address,
		EnvClassID:                  "sm90-h100-cuda12.6-driver560",
		SupportedTracks:             []string{shared.TrackIVC4DistilledVideo, shared.TrackSpeechTranscribeV1},
		SupportedQuantSpheres:       []string{shared.QuantSphereW8A8G128},
		MaxEpochVerifyCapacityUnits: 10_000,
		InFlightVerifyWorkUnits:     4_000,
	}))
	require.NoError(t, f.keeper.SetOperatorADR0047Capability(f.ctx, types.OperatorADR0047Capability{
		OperatorAddress:             verifierOtherID.Address,
		EnvClassID:                  "sm89-l40s-cuda12.6-driver560",
		SupportedTracks:             []string{shared.TrackIVC4DistilledVideo},
		SupportedQuantSpheres:       []string{shared.QuantSphereW8A8G128},
		MaxEpochVerifyCapacityUnits: 10_000,
	}))

	// Matching env_class_id + 4000+2000 <= 60% of 10000 (6000) -> ELIGIBLE!
	require.NoError(t, f.keeper.CheckOperatorADR0047ProfileEligibility(
		f.ctx, verifierMatchID.Address, ivc4Proj.ModelId, 1,
		"sm90-h100-cuda12.6-driver560", 2_000, 100,
	))
	// 4000+2001 = 6001 > 60% of 10000 -> REJECTED by 60% handraise admission gate!
	require.ErrorContains(t, f.keeper.CheckOperatorADR0047ProfileEligibility(
		f.ctx, verifierMatchID.Address, ivc4Proj.ModelId, 1,
		"sm90-h100-cuda12.6-driver560", 2_001, 100,
	), "60%")
	// Different env_class_id -> REJECTED by homogeneous env_class_id rule!
	require.ErrorContains(t, f.keeper.CheckOperatorADR0047ProfileEligibility(
		f.ctx, verifierOtherID.Address, ivc4Proj.ModelId, 1,
		"sm90-h100-cuda12.6-driver560", 500, 100,
	), "env_class_id")

	// 4. Pool-P staked Prover $2,000 floor enforcement.
	require.ErrorContains(t, f.keeper.SetOperatorADR0047Capability(f.ctx, types.OperatorADR0047Capability{
		OperatorAddress: proverUnderID.Address,
		IsProver:        true,
		ProverBondMicro: 1_500_000_000,
		HPKEPubKey:      adr0047TestPub33(11),
	}), "2000000000")

	require.NoError(t, f.keeper.SetOperatorADR0047Capability(f.ctx, types.OperatorADR0047Capability{
		OperatorAddress: prover1ID.Address,
		IsProver:        true,
		ProverBondMicro: 2_500_000_000,
		HPKEPubKey:      adr0047TestPub33(12),
	}))
	require.NoError(t, f.keeper.SetOperatorADR0047Capability(f.ctx, types.OperatorADR0047Capability{
		OperatorAddress: prover2ID.Address,
		IsProver:        true,
		ProverBondMicro: 3_000_000_000,
		HPKEPubKey:      adr0047TestPub33(13),
	}))
	poolP, err := f.keeper.EligibleStakedProverPool(f.ctx, types.MinimumProverBondMicro)
	require.NoError(t, err)
	require.Len(t, poolP, 2)

	// 5. 25% (2500 bps) deterrent Slashing + Jail on Worker objective fault.
	sdkCtx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(105)
	srcDigest := sha256.Sum256([]byte("DLEQ_FAULT_EVIDENCE"))
	slashed, jailed, err := f.keeper.ApplyADR0047Slash(
		sdk.WrapSDKContext(sdkCtx), workerID.Address, shared.DutyWorker, 2500, true, "DLEQ_FAULT", srcDigest[:], 105,
	)
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000_000), slashed) // 25% of $4,000 = $1,000
	require.True(t, jailed)

	bondFacts := f.keeper.GetServiceBondFacts(sdkCtx, workerID.Address)
	require.Equal(t, uint64(3_000_000_000), bondFacts.ActiveBond)
}
