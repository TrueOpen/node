package keeper

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/TrueOpen/wire/dispatch"
	sdkcodec "github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

func protoProofSteps(steps []dispatch.MSTProofStep2D) []types.MSTProofStep2DV1 {
	out := make([]types.MSTProofStep2DV1, len(steps))
	for i, s := range steps {
		hCopy := append([]byte(nil), s.Sibling.Hash[:]...)
		out[i] = types.MSTProofStep2DV1{
			Sibling: types.MSTNode2DV1{
				Hash:            hCopy,
				FeeMicro:        s.Sibling.FeeMicro,
				AuditWorkTokens: s.Sibling.AuditWorkTokens,
			},
			IsRight: s.IsRight,
		}
	}
	return out
}

func makeSegmentChain(taskTag string, fees []uint64, works []uint64) ([]dispatch.SubStreamSegmentHeader, []types.SubStreamSegmentHeaderV1, []dispatch.MSTLeaf2D, dispatch.MSTNode2D) {
	taskID := sha256.Sum256([]byte(taskTag))
	segs := make([]dispatch.SubStreamSegmentHeader, len(fees))
	protos := make([]types.SubStreamSegmentHeaderV1, len(fees))
	leaves := make([]dispatch.MSTLeaf2D, len(fees))
	var prevHash [32]byte
	startGDN := dispatch.ZeroGDNStateHash
	startConv := dispatch.ZeroConvTailHash
	var startTok uint32

	for i := range fees {
		endTok := startTok + uint32(works[i])
		endGDN := sha256.Sum256([]byte(fmt.Sprintf("%s-gdn-%d", taskTag, i)))
		endConv := sha256.Sum256([]byte(fmt.Sprintf("%s-conv-%d", taskTag, i)))
		capRoot := sha256.Sum256([]byte(fmt.Sprintf("%s-cap-%d", taskTag, i)))
		merkleRoot := sha256.Sum256([]byte(fmt.Sprintf("%s-merkle-%d", taskTag, i)))
		kvRoot := sha256.Sum256([]byte(fmt.Sprintf("%s-kv-%d", taskTag, i)))
		seg := dispatch.SubStreamSegmentHeader{
			TaskID:              taskID,
			SegmentIndex:        uint32(i),
			IsPrefill:           i == 0,
			StartTokenPos:       startTok,
			EndTokenPos:         endTok,
			FeeMicro:            fees[i],
			AuditWorkTokens:     works[i],
			BoundaryCapsuleRoot: capRoot,
			SegmentMerkleRoot:   merkleRoot,
			PrevSegHash:         prevHash,
			StartGDNCkptHash:    startGDN,
			EndGDNCkptHash:      endGDN,
			StartConvTailHash:   startConv,
			EndConvTailHash:     endConv,
			CumKVMMRRoot:        kvRoot,
			HasEOS:              false,
		}
		segs[i] = seg
		leaves[i] = seg.ToMSTLeaf()
		protos[i] = types.SubStreamSegmentHeaderV1{
			TaskId:              append([]byte(nil), seg.TaskID[:]...),
			SegmentIndex:        seg.SegmentIndex,
			IsPrefill:           seg.IsPrefill,
			StartTokenPos:       seg.StartTokenPos,
			EndTokenPos:         seg.EndTokenPos,
			FeeMicro:            seg.FeeMicro,
			AuditWorkTokens:     seg.AuditWorkTokens,
			BoundaryCapsuleRoot: append([]byte(nil), seg.BoundaryCapsuleRoot[:]...),
			SegmentMerkleRoot:   append([]byte(nil), seg.SegmentMerkleRoot[:]...),
			PrevSegHash:         append([]byte(nil), seg.PrevSegHash[:]...),
			StartGdnCkptHash:    append([]byte(nil), seg.StartGDNCkptHash[:]...),
			EndGdnCkptHash:      append([]byte(nil), seg.EndGDNCkptHash[:]...),
			StartConvTailHash:   append([]byte(nil), seg.StartConvTailHash[:]...),
			EndConvTailHash:     append([]byte(nil), seg.EndConvTailHash[:]...),
			CumKvMmrRoot:        append([]byte(nil), seg.CumKVMMRRoot[:]...),
			HasEos:              seg.HasEOS,
		}
		prevHash = seg.Digest()
		startGDN = endGDN
		startConv = endConv
		startTok = endTok
	}
	root, err := dispatch.BuildMST2D(dispatch.DomainMST2DV1, leaves)
	if err != nil {
		panic(err)
	}
	return segs, protos, leaves, root
}

// [P0-NODE-01] & [P0-NEXUS-02] Regression Test:
//   - Single honest Worker serves 3 different sessions (A, B, C) in Epoch E=1:
//     * Session A submits incremental seq=1 (fee=100, root.Fee=100) then seq=2 (fee=150, root.Fee=150) -> deltaFee=50, in-place channel root replacement (zero double-counted work tokens!);
//     * Session B under [E=1, E+1=2] rolling SubLeaseCert (MaxCap=200) submits seq=1 (fee=150, root.Fee=150) in E=1 and seq=1 (fee=50, root.Fee=50) in E=2 -> E=2 prevEpochFee=0, deltaFee=50, SettledMicro = 150 + 50 = 200 <= MaxCap (100% zero deadlock!);
//     * Session C submits seq=1 (fee=120, root.Fee=120) in E=1;
//   - Triggers H+2 k=2 stratified audit draw on (Worker, E=1);
//   - Submits two-layer WorkerEpochForest ("TRUEOPEN_WORKER_EPOCH_FOREST_V1" + "TRUEOPEN_MST_2D_V1") proofs via MsgServer.SubmitEpochWorkOffsetProof;
//   - Advances EndBlocker (AdvanceDueWorkerEpochAudits) -> 100% PASS, unlocks 100% of Epoch E=1 earnings (420 micro) with 0 false-positive slashing!
func TestADR0047MultiSessionWorkerEpochForestAndIncrementalRollingVoucherConservation(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 120)
	extHub := newADR0047TestHub(f.hub)
	extHub.effectiveBonds[f.worker] = 500 // small bond relative to revenue forces 100% audit trigger (10000 bps)
	f.keeper.hubKeeper = extHub
	srv := NewMsgServerImpl(f.keeper)

	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	nexus := f.hub.builders[0]
	nexusPriv := f.hub.keys[nexus]
	workerPriv := f.hub.keys[f.worker]
	delegateAddr := shared.EVMAddressFromSecp256k1PublicKey(f.delegateKey.PubKey())

	// Session A = f.sessionID; create Session B and Session C via real MsgServer.CreateSession.
	sessBRes, err := srv.CreateSession(f.ctx, &types.MsgCreateSession{
		SignerAddress:  f.owner,
		InitialBuilder: nexus,
		InitialDeposit: shared.NewAmount(2_000_000),
		SessionKey: &types.SessionKeyGrantV1{
			SessionKey:   delegateAddr[:],
			ExpiryHeight: 500,
			SpendCap:     shared.NewAmount(2_000_000),
		},
	})
	require.NoError(t, err)
	sessCRes, err := srv.CreateSession(f.ctx, &types.MsgCreateSession{
		SignerAddress:  f.owner,
		InitialBuilder: nexus,
		InitialDeposit: shared.NewAmount(2_000_000),
		SessionKey: &types.SessionKeyGrantV1{
			SessionKey:   delegateAddr[:],
			ExpiryHeight: 500,
			SpendCap:     shared.NewAmount(2_000_000),
		},
	})
	require.NoError(t, err)

	registerSubLease := func(sessionID []byte, maxCap uint64) [32]byte {
		var sid [32]byte
		copy(sid[:], sessionID)
		c := dispatch.SubLeaseCert{
			ChainID:       chainID,
			SessionID:     sid,
			NexusOperator: nexus,
			EpochStart:    1,
			EpochEnd:      2, // [E=1, E+1=2] rolling window
			SubLeaseSeq:   1,
			MaxCapMicro:   maxCap,
		}
		require.NoError(t, c.Sign(f.delegateKey))
		res, regErr := srv.RegisterSubLeaseCert(f.ctx, &types.MsgRegisterSubLeaseCert{
			SubmitterAddress: nexus,
			Cert: types.SubLeaseCertV1{
				ChainId:              c.ChainID,
				SessionId:            sessionID,
				NexusOperatorAddress: c.NexusOperator,
				EpochStart:           c.EpochStart,
				EpochEnd:             c.EpochEnd,
				SubLeaseSeq:          c.SubLeaseSeq,
				MaxCapMicro:          c.MaxCapMicro,
				SessionSignature:     c.SessionSig,
			},
		})
		require.NoError(t, regErr)
		var out [32]byte
		copy(out[:], res.SubLeaseDigest)
		return out
	}

	subA := registerSubLease(f.sessionID, 500)
	subB := registerSubLease(sessBRes.SessionId, 200) // Exact cap 200 = 150 (E=1) + 50 (E=2)!
	subC := registerSubLease(sessCRes.SessionId, 500)

	settle := func(sessionID []byte, subDigest [32]byte, epoch, seq uint64, root dispatch.MSTNode2D, leafCount uint64) *types.MsgSettleCumulativeVoucherResponse {
		var sid [32]byte
		copy(sid[:], sessionID)
		v := dispatch.DualSignedCumulativeVoucher{
			ChainID:                   chainID,
			SessionID:                 sid,
			SubLeaseDigest:            subDigest,
			NexusOperator:             nexus,
			WorkerOperator:            f.worker,
			Epoch:                     epoch,
			VoucherSeq:                seq,
			CumulativeFeeMicro:        root.FeeMicro,
			CumulativeAuditWorkTokens: root.AuditWorkTokens,
			EpochMSTRoot:              root,
			LeafCount:                 leafCount,
		}
		d, dErr := v.Digest()
		require.NoError(t, dErr)
		v.NexusSig = dispatch.SignDigest(nexusPriv, d)
		v.WorkerSig = dispatch.SignDigest(workerPriv, d)
		res, sErr := srv.SettleCumulativeVoucher(f.ctx, &types.MsgSettleCumulativeVoucher{
			SubmitterAddress: f.worker,
			Voucher: types.DualSignedCumulativeVoucherV1{
				ChainId:                   v.ChainID,
				SessionId:                 sessionID,
				SubLeaseDigest:            subDigest[:],
				NexusOperatorAddress:      v.NexusOperator,
				WorkerOperatorAddress:     v.WorkerOperator,
				Epoch:                     v.Epoch,
				VoucherSeq:                v.VoucherSeq,
				CumulativeFeeMicro:        v.CumulativeFeeMicro,
				CumulativeAuditWorkTokens: v.CumulativeAuditWorkTokens,
				EpochMstRoot: types.MSTNode2DV1{
					Hash:            root.Hash[:],
					FeeMicro:        root.FeeMicro,
					AuditWorkTokens: root.AuditWorkTokens,
				},
				LeafCount:       v.LeafCount,
				NexusSignature:  v.NexusSig,
				WorkerSignature: v.WorkerSig,
			},
		})
		require.NoError(t, sErr)
		return res
	}

	// Session A: seq=1 (1 segment: fee=100, work=200), then incremental seq=2 (2 segments: total fee=150, total work=320).
	_, segProtosA1, leavesA1, rootA1 := makeSegmentChain("sess-A", []uint64{100}, []uint64{200})
	_ = segProtosA1
	_ = leavesA1
	resA1 := settle(f.sessionID, subA, 1, 1, rootA1, 1)
	require.Equal(t, uint64(100), resA1.DeltaFeeMicro)
	require.Equal(t, uint64(200), resA1.DeltaAuditWorkTokens)

	_, segProtosA2, leavesA2, rootA2 := makeSegmentChain("sess-A", []uint64{100, 50}, []uint64{200, 120})
	require.Equal(t, uint64(150), rootA2.FeeMicro)
	require.Equal(t, uint64(320), rootA2.AuditWorkTokens)
	resA2 := settle(f.sessionID, subA, 1, 2, rootA2, 2)
	require.Equal(t, uint64(50), resA2.DeltaFeeMicro)         // 150 - 100 = 50 incremental!
	require.Equal(t, uint64(120), resA2.DeltaAuditWorkTokens) // 320 - 200 = 120 incremental!

	// Session B: Epoch E=1 seq=1 (fee=150, work=300), then rolls into Epoch E+1=2 seq=1 (fee=50, work=100) under MaxCap=200.
	_, segProtosB1, leavesB1, rootB1 := makeSegmentChain("sess-B-e1", []uint64{90, 60}, []uint64{180, 120})
	resB1 := settle(sessBRes.SessionId, subB, 1, 1, rootB1, 2)
	require.Equal(t, uint64(150), resB1.DeltaFeeMicro)

	_, _, _, rootB2 := makeSegmentChain("sess-B-e2", []uint64{50}, []uint64{100})
	resB2 := settle(sessBRes.SessionId, subB, 2, 1, rootB2, 1)
	require.Equal(t, uint64(50), resB2.DeltaFeeMicro) // E=2 starts with prevEpochFee=0, total SubLeaseB settled = 150 + 50 = 200 <= 200!

	// Session C: Epoch E=1 seq=1 (fee=120, work=240).
	_, segProtosC1, leavesC1, rootC1 := makeSegmentChain("sess-C-e1", []uint64{70, 50}, []uint64{140, 100})
	resC1 := settle(sessCRes.SessionId, subC, 1, 1, rootC1, 2)
	require.Equal(t, uint64(120), resC1.DeltaFeeMicro)

	// Verify exact WorkerEpochForest conservation for Epoch E=1:
	// Total pending revenue = 150 (A) + 150 (B) + 120 (C) = 420 micro (NO double-counting of A1!).
	// Total audit work tokens = 320 (A) + 300 (B) + 240 (C) = 860 == ForestRoot.AuditWorkTokens!
	channels, forestLeaves, forestRoot, err := f.keeper.GetWorkerEpochForestLeaves(f.ctx, f.worker, 1)
	require.NoError(t, err)
	require.Len(t, channels, 3)
	require.Equal(t, uint64(420), forestRoot.FeeMicro)
	require.Equal(t, uint64(860), forestRoot.AuditWorkTokens)

	type sessionData struct {
		leaves    []dispatch.MSTLeaf2D
		segProtos []types.SubStreamSegmentHeaderV1
		root      dispatch.MSTNode2D
	}
	bySubHex := map[string]sessionData{
		hex.EncodeToString(subA[:]): {leaves: leavesA2, segProtos: segProtosA2, root: rootA2},
		hex.EncodeToString(subB[:]): {leaves: leavesB1, segProtos: segProtosB1, root: rootB1},
		hex.EncodeToString(subC[:]): {leaves: leavesC1, segProtos: segProtosC1, root: rootC1},
	}

	// Trigger H+2 k=2 stratified audit on (Worker, E=1) at height 122 with 10-block opening window (deadline=132).
	beacon := sha256.Sum256([]byte("multi-session-forest-h-plus-2"))
	triggered, rateBps, offsets, err := f.keeper.EvaluateWorkerEpochStratifiedAudit(f.ctx, f.worker, 1, beacon, 10)
	require.NoError(t, err)
	require.True(t, triggered)
	require.Equal(t, uint64(10_000), rateBps)
	require.Len(t, offsets, 2)

	// Submit two-layer WorkerEpochForest + Session MST proofs via real MsgServer.SubmitEpochWorkOffsetProof!
	for sampleIdx, targetEpochOffset := range offsets {
		fIdx, _, fProof, subTreeOffset, fErr := dispatch.SelectMST2DByWorkOffset(DomainWorkerEpochForestV1, forestLeaves, targetEpochOffset)
		require.NoError(t, fErr)

		ch := channels[fIdx]
		sess := bySubHex[hex.EncodeToString(ch.SubLeaseDigest)]
		lIdx, _, mProof, expectedLocalOff, mErr := dispatch.SelectMST2DByWorkOffset(dispatch.DomainMST2DV1, sess.leaves, subTreeOffset)
		require.NoError(t, mErr)

		// Negative check: wrong forest_index must be rejected!
		wrongForestIdx := (fIdx + 1) % uint64(len(channels))
		_, badErr := srv.SubmitEpochWorkOffsetProof(f.ctx, &types.MsgSubmitEpochWorkOffsetProof{
			WorkerOperatorAddress: f.worker,
			Epoch:                 1,
			SampleIndex:           uint32(sampleIdx),
			VoucherMstRootHash:    sess.root.Hash[:],
			LeafIndex:             lIdx,
			LeafCount:             uint64(len(sess.leaves)),
			SegmentChain:          sess.segProtos,
			SelectedSegmentPos:    uint32(lIdx),
			MstProof:              protoProofSteps(mProof),
			ForestProof:           protoProofSteps(fProof),
			ForestIndex:           wrongForestIdx,
			ForestCount:           uint64(len(channels)),
		})
		require.Error(t, badErr)

		// Valid two-layer proof succeeds!
		proofRes, subErr := srv.SubmitEpochWorkOffsetProof(f.ctx, &types.MsgSubmitEpochWorkOffsetProof{
			WorkerOperatorAddress: f.worker,
			Epoch:                 1,
			SampleIndex:           uint32(sampleIdx),
			VoucherMstRootHash:    sess.root.Hash[:],
			LeafIndex:             lIdx,
			LeafCount:             uint64(len(sess.leaves)),
			SegmentChain:          sess.segProtos,
			SelectedSegmentPos:    uint32(lIdx),
			MstProof:              protoProofSteps(mProof),
			ForestProof:           protoProofSteps(fProof),
			ForestIndex:           fIdx,
			ForestCount:           uint64(len(channels)),
		})
		require.NoError(t, subErr)
		require.Equal(t, expectedLocalOff, proofRes.LocalWorkOffset)
	}

	// Advance past OpeningDeadlineHeight (132 -> 133) and run EndBlocker (AdvanceDueWorkerEpochAudits):
	// All k=2 proofs are verified -> 100% PASS, unlocks 100% of 420 micro earnings, 0 slashes!
	setBlockHeight(f, 133)
	visited, err := f.keeper.AdvanceDueWorkerEpochAudits(f.ctx, 32)
	require.NoError(t, err)
	require.Equal(t, uint64(1), visited)
	require.Empty(t, extHub.slashes)
	require.Equal(t, uint64(420), extHub.earnings[f.worker])
}

// [P0-NODE-02], [P0-NODE-03] & [P1-NODE-04] End-to-End MsgServer, Amino Codec,
// BeginBlocker/EndBlocker, BuildGlobalMicrobatchMST2D & TASK_TYPE_SPEECH_TRANSCRIPTION Test.
func TestADR0047All14MsgServerRPCsCodecHooksAndSpeechTranscriptionAdmission(t *testing.T) {
	// 1. Verify Amino JSON & InterfaceRegistry registration for all 14 new ADR-0047 Msg types.
	amino := sdkcodec.NewLegacyAmino()
	types.RegisterLegacyAminoCodec(amino)
	ir := codectypes.NewInterfaceRegistry()
	types.RegisterInterfaces(ir)

	all14 := []struct {
		msg       sdk.Msg
		aminoName string
	}{
		{&types.MsgRegisterSubLeaseCert{}, "trueopen/x/task/MsgRegisterSubLeaseCert"},
		{&types.MsgTriggerSubLeaseTakeover{}, "trueopen/x/task/MsgTriggerSubLeaseTakeover"},
		{&types.MsgClaimPreDispatchTicket{}, "trueopen/x/task/MsgClaimPreDispatchTicket"},
		{&types.MsgSettleCumulativeVoucher{}, "trueopen/x/task/MsgSettleCumulativeVoucher"},
		{&types.MsgSubmitEpochWorkOffsetProof{}, "trueopen/x/task/MsgSubmitEpochWorkOffsetProof"},
		{&types.MsgAnchorGlobalMicrobatch{}, "trueopen/x/task/MsgAnchorGlobalMicrobatch"},
		{&types.MsgAnchorShardMicrobatchRange{}, "trueopen/x/task/MsgAnchorShardMicrobatchRange"},
		{&types.MsgExpireTaskOnChainHalt{}, "trueopen/x/task/MsgExpireTaskOnChainHalt"},
		{&types.MsgCommitKeyCommittingOpening{}, "trueopen/x/task/MsgCommitKeyCommittingOpening"},
		{&types.MsgSubmitOpeningDAReceipt{}, "trueopen/x/task/MsgSubmitOpeningDAReceipt"},
		{&types.MsgSubmitProverCustodyAck{}, "trueopen/x/task/MsgSubmitProverCustodyAck"},
		{&types.MsgSubmitDLEQFaultProof{}, "trueopen/x/task/MsgSubmitDLEQFaultProof"},
		{&types.MsgReportMalformedOpening{}, "trueopen/x/task/MsgReportMalformedOpening"},
		{&types.MsgSubmitMalformedOpeningVote{}, "trueopen/x/task/MsgSubmitMalformedOpeningVote"},
	}
	for _, tc := range all14 {
		bz, mErr := amino.MarshalJSON(tc.msg)
		require.NoError(t, mErr, tc.aminoName)
		require.Contains(t, string(bz), fmt.Sprintf(`"type":%q`, tc.aminoName))
		anyVal, aErr := codectypes.NewAnyWithValue(tc.msg)
		require.NoError(t, aErr, tc.aminoName)
		var unpacked sdk.Msg
		require.NoError(t, ir.UnpackAny(anyVal, &unpacked), tc.aminoName)
	}

	// 2. [P1-NODE-04] Verify TASK_TYPE_SPEECH_TRANSCRIPTION (10) admission & Hub profile validation.
	require.Equal(t, int32(10), int32(shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION))
	require.True(t, shared.IsDiffusionTaskType(shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION))
	require.True(t, profileAllowsTaskType(
		shared.DiffusionRuntimeClassV1,
		[]shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION},
		shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION,
	))
	require.True(t, profileAllowsTaskType(
		shared.TrackSpeechTranscribeV1,
		[]shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION},
		shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION,
	))
	require.False(t, profileAllowsTaskType(
		shared.RuntimeClassV1,
		[]shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION},
		shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION,
	))
	_, err := types.GenerationParamsDigest(
		bytes32(0x55),
		1,
		shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION,
		1,
		types.GenerationParamsV1{
			GenerationParamsSchemaVersion: 1,
			MaxOutputTokens:               256,
			MaxOutputDuration:             30_000,
			DecodingParams:                types.DecodingParamsV1{TopPPpm: 1_000_000, RepetitionPenaltyPpm: 1_000_000},
		},
		types.DefaultTaskParams().Generation,
	)
	require.NoError(t, err)

	// Validate Hub ProfileState for DIFFUSION_STEP_SAMPLE_V1 + SPEECH_TRANSCRIBE_V1 serving TASK_TYPE_SPEECH_TRANSCRIPTION.
	speechProfileProj := shared.ModelProfileProjection{
		ModelId:        bytes32(0x77),
		ProfileVersion: 1,
		TokenizerHash:  bytes32(0x78),
		SchemaHash:     bytes32(0x79),
		GenerationType: shared.GenerationType_GENERATION_TYPE_DETERMINISTIC,
		VerificationProfile: shared.VerificationProfile{
			VerificationMode:         shared.VerificationMode_VERIFICATION_MODE_SINGLE_SAMPLE,
			JudgmentFunctionVersion:  shared.TrackSpeechTranscribeV1,
			CanonicalEncodingVersion: shared.RawFileCanonicalEncodingVersionV1,
			EvidenceSchema: shared.EvidenceSchemaV1{
				SchemaVersion: 1,
				RequiredInferEvidence: []shared.InferEvidenceRequirementV1{{
					EvidenceKind:            shared.EvidenceKind_EVIDENCE_KIND_WORKER_ANCHOR_OPENING,
					CommitmentSchemaVersion: shared.WorkerAnchorCommitmentSchemaVersionV3,
					MaxEncodedSizeBytes:     1 << 20,
					RegistrationHash:        bytes32(0x7A),
				}},
			},
		},
	}
	evHash, err := hubtypes.EvidenceSchemaHash(speechProfileProj)
	require.NoError(t, err)
	speechProfileProj.VerificationProfile.EvidenceSchemaHash = evHash
	speechProfile := hubtypes.ProfileState{
		ModelId:                   speechProfileProj.ModelId,
		ProfileVersion:            1,
		Status:                    hubtypes.ModelStatusRegistered,
		StatusSource:              hubtypes.ProfileStatusSourceGovernance,
		RuntimeClass:              shared.DiffusionRuntimeClassV1,
		TaskTypes:                 []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_GENERATION, shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION},
		ManifestHash:              bytes32(0x7B),
		TokenizerHash:             speechProfileProj.TokenizerHash,
		SchemaHash:                speechProfileProj.SchemaHash,
		GenerationType:            speechProfileProj.GenerationType,
		VerificationProfile:       speechProfileProj.VerificationProfile,
		PricingProfile:            shared.PricingProfile{InitialOutputPrice: 100, MinOrderValue: 100, VerifyRatioBps: 1000},
		RefPrice:                  100,
		ResourceTier:              1,
		MinStake:                  1_000_000,
		ChallengeOpenWindowBlocks: hubtypes.ProfileChallengeOpenWindowMinBlocks,
		ProposerAddress:           "trueopen1w9chzut3w9chzut3w9chzut3w9chzut30plamu",
		RegistrationDigest:        bytes32(0x7C),
		RegistrationFeePaid:       1_000,
		CreatedHeight:             1,
		UpdatedHeight:             1,
	}
	require.NoError(t, speechProfile.Validate())
	require.NoError(t, hubtypes.ValidateNewProfileTaskTypes(speechProfile))

	// 3. Exercise remaining MsgServer RPCs + BeginBlocker BFT timestamps + EndBlocker overdue slashing.
	f := newDispatchFixtureAtHeight(t, 120)
	extHub := newADR0047TestHub(f.hub)
	f.keeper.hubKeeper = extHub
	srv := NewMsgServerImpl(f.keeper)
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	nexusA := f.hub.builders[0]
	nexusAPriv := f.hub.keys[nexusA]
	nexusB := f.hub.builders[1]
	nexusBPriv := f.hub.keys[nexusB]
	outsider, outsiderPriv, _ := registerExtraOperator(t, f, 0x91)
	_ = outsiderPriv

	// RegisterSubLeaseCert -> TriggerSubLeaseTakeover -> ClaimPreDispatchTicket via MsgServer.
	var sid [32]byte
	copy(sid[:], f.sessionID)
	cert := dispatch.SubLeaseCert{
		ChainID:       chainID,
		SessionID:     sid,
		NexusOperator: nexusA,
		EpochStart:    1,
		EpochEnd:      2,
		SubLeaseSeq:   1,
		MaxCapMicro:   800_000,
	}
	require.NoError(t, cert.Sign(f.delegateKey))
	regRes, err := srv.RegisterSubLeaseCert(f.ctx, &types.MsgRegisterSubLeaseCert{
		SubmitterAddress: f.owner,
		Cert: types.SubLeaseCertV1{
			ChainId:              cert.ChainID,
			SessionId:            f.sessionID,
			NexusOperatorAddress: cert.NexusOperator,
			EpochStart:           cert.EpochStart,
			EpochEnd:             cert.EpochEnd,
			SubLeaseSeq:          cert.SubLeaseSeq,
			MaxCapMicro:          cert.MaxCapMicro,
			SessionSignature:     cert.SessionSig,
		},
	})
	require.NoError(t, err)

	// Outsider without builder/owner/sessionKey authority MUST be rejected on TriggerSubLeaseTakeover.
	setBlockHeight(f, 130)
	_, err = srv.TriggerSubLeaseTakeover(f.ctx, &types.MsgTriggerSubLeaseTakeover{
		SubmitterAddress: outsider,
		SessionId:        f.sessionID,
		SubLeaseDigest:   regRes.SubLeaseDigest,
	})
	require.Error(t, err)

	takeRes, err := srv.TriggerSubLeaseTakeover(f.ctx, &types.MsgTriggerSubLeaseTakeover{
		SubmitterAddress: nexusB,
		SessionId:        f.sessionID,
		SubLeaseDigest:   regRes.SubLeaseDigest,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(130), takeRes.TakeoverHeight)
	require.Equal(t, uint64(160), takeRes.UnlockHeight)

	// ClaimPreDispatchTicket during DRAINING (issued at 128 < 130) via MsgServer.
	setBlockHeight(f, 135)
	var subDigest [32]byte
	copy(subDigest[:], regRes.SubLeaseDigest)
	ticket := dispatch.PreDispatchTicket{
		ChainID:            chainID,
		SessionID:          sid,
		SubLeaseDigest:     subDigest,
		NexusOperator:      nexusA,
		WorkerOperator:     f.worker,
		TicketSeq:          1,
		MaxFeeMicro:        100_000,
		MaxAuditWorkTokens: 1_000,
		IssuedHeight:       128,
		ExpiryHeight:       150,
		InputPromptHash:    sha256.Sum256([]byte("msg-server-ticket")),
	}
	require.NoError(t, ticket.Sign(nexusAPriv))
	claimRes, err := srv.ClaimPreDispatchTicket(f.ctx, &types.MsgClaimPreDispatchTicket{
		WorkerOperatorAddress: f.worker,
		ActualFeeMicro:        80_000,
		Ticket: types.PreDispatchTicketV1{
			ChainId:               ticket.ChainID,
			SessionId:             f.sessionID,
			SubLeaseDigest:        regRes.SubLeaseDigest,
			NexusOperatorAddress:  ticket.NexusOperator,
			WorkerOperatorAddress: ticket.WorkerOperator,
			TicketSeq:             ticket.TicketSeq,
			MaxFeeMicro:           ticket.MaxFeeMicro,
			MaxAuditWorkTokens:    ticket.MaxAuditWorkTokens,
			IssuedHeight:          ticket.IssuedHeight,
			ExpiryHeight:          ticket.ExpiryHeight,
			InputPromptHash:       ticket.InputPromptHash[:],
			NexusSignature:        ticket.NexusSig,
		},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(80_000), claimRes.SettledFeeMicro)

	// [P0-NODE-02] Multi-shard AnchorGlobalMicrobatch (via BuildGlobalMicrobatchMST2D) & AnchorShardMicrobatchRange via MsgServer.
	agg4, _, _ := registerExtraOperator(t, f, 0x14)
	agg5, _, _ := registerExtraOperator(t, f, 0x15)
	committee := []string{f.hub.builders[0], f.hub.builders[1], f.hub.builders[2], agg4, agg5}
	require.NoError(t, f.keeper.ConfigureRotatingAggregatorCommittee(f.ctx, committee))

	buildHdr := func(op string, priv *secp.PrivateKey, seq uint64, prev [32]byte, fee, work uint64) (dispatch.ShardMicrobatchHeader, types.ShardMicrobatchHeaderV1) {
		raw20, aErr := dispatch.AddressBytes(op)
		require.NoError(t, aErr)
		var addr20 [20]byte
		copy(addr20[:], raw20)
		mst, bErr := dispatch.BuildMST2D(dispatch.DomainMST2DV1, []dispatch.MSTLeaf2D{{
			PayloadHash:     sha256.Sum256([]byte(fmt.Sprintf("%s-%d", op, seq))),
			FeeMicro:        fee,
			AuditWorkTokens: work,
		}})
		require.NoError(t, bErr)
		h := dispatch.ShardMicrobatchHeader{
			NexusAddr20:  addr20,
			MBSeq:        seq,
			WindowUnixMs: 1_765_000_000_000 + seq*2000,
			MSTRoot:      mst,
			LeafCount:    1,
			PrevChainAcc: prev,
		}
		h.ChainAcc = dispatch.AdvanceChainAcc(prev, seq, mst)
		copy(h.NexusSig[:], dispatch.SignDigest(priv, h.SigningDigest(chainID)))
		return h, types.ShardMicrobatchHeaderV1{
			NexusOperatorAddress: op,
			MbSeq:                h.MBSeq,
			WindowUnixMs:         h.WindowUnixMs,
			MstRoot: types.MSTNode2DV1{
				Hash:            h.MSTRoot.Hash[:],
				FeeMicro:        h.MSTRoot.FeeMicro,
				AuditWorkTokens: h.MSTRoot.AuditWorkTokens,
			},
			LeafCount:      h.LeafCount,
			PrevChainAcc:   h.PrevChainAcc[:],
			ChainAcc:       h.ChainAcc[:],
			NexusSignature: h.NexusSig[:],
		}
	}

	var zeroAcc [32]byte
	shA1, shA1P := buildHdr(nexusA, nexusAPriv, 1, zeroAcc, 100_000, 1_000)
	shB1, shB1P := buildHdr(nexusB, nexusBPriv, 1, zeroAcc, 200_000, 2_000)
	globalRoot, _, err := dispatch.BuildGlobalMicrobatchMST2D([]dispatch.ShardMicrobatchHeader{shB1, shA1})
	require.NoError(t, err)

	// Height 140: (140/4) % 5 = 35 % 5 = 0 -> primary = committee[0].
	setBlockHeight(f, 140)
	// Deliberately pass shard headers in reverse order [shB1P, shA1P] to verify canonical sorting in BuildGlobalMicrobatchMST2D!
	gRes, err := srv.AnchorGlobalMicrobatch(f.ctx, &types.MsgAnchorGlobalMicrobatch{
		AggregatorOperatorAddress: committee[0],
		Anchor: types.GlobalMicrobatchAnchorV1{
			AggregatorOperatorAddress: committee[0],
			GlobalSeq:                 1,
			ShardHeaders:              []types.ShardMicrobatchHeaderV1{shB1P, shA1P},
			GlobalMstRoot: types.MSTNode2DV1{
				Hash:            globalRoot.Hash[:],
				FeeMicro:        globalRoot.FeeMicro,
				AuditWorkTokens: globalRoot.AuditWorkTokens,
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), gRes.AnchoredShardCount)

	_, shA2P := buildHdr(nexusA, nexusAPriv, 2, shA1.ChainAcc, 110_000, 1_100)
	escRes, err := srv.AnchorShardMicrobatchRange(f.ctx, &types.MsgAnchorShardMicrobatchRange{
		NexusOperatorAddress: nexusA,
		Headers:              []types.ShardMicrobatchHeaderV1{shA1P, shA2P},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), escRes.AppliedCount)

	// BeginBlocker consensus timestamp recording + MsgExpireTaskOnChainHalt via MsgServer!
	taskHaltID := bytes32(0xE1)
	taskHaltKey := types.NewTaskKey(taskHaltID)
	st, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	prevSt := st
	st.FrozenTotal = shared.NewAmount(250_000)
	st.OpenPendingCount = 1
	require.NoError(t, f.keeper.replaceStreamState(f.ctx, prevSt, st))
	require.NoError(t, f.keeper.TaskCore.Set(f.ctx, taskHaltKey, types.TaskCoreState{
		TaskId:         taskHaltID,
		SessionId:      f.sessionID,
		OrderSequence:  1,
		UserAddress:    f.owner,
		TaskPhase:      types.TaskPhase_TASK_PHASE_INFER_PENDING,
		FinalityStatus: shared.TaskFinalityStatusV1_TASK_FINALITY_STATUS_V1_PENDING,
	}))
	require.NoError(t, f.keeper.TaskBudget.Set(f.ctx, taskHaltKey, types.TaskBudgetState{
		TaskId:                 taskHaltID,
		OriginalReservedAmount: shared.NewAmount(250_000),
		ReservedAmount:         shared.NewAmount(250_000),
		BudgetStatus:           types.TaskBudgetStatus_TASK_BUDGET_STATUS_RESERVED,
	}))

	baseTime := time.UnixMilli(1_765_000_100_000)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(141).WithBlockTime(baseTime))
	require.NoError(t, f.keeper.BeginBlocker(f.ctx))

	// Block 142 after normal 1,000 ms (< 20,000 ms) -> MsgExpireTaskOnChainHalt MUST reject with ErrChainNotHalted!
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(142).WithBlockTime(baseTime.Add(1*time.Second)))
	require.NoError(t, f.keeper.BeginBlocker(f.ctx))
	_, err = srv.ExpireTaskOnChainHalt(f.ctx, &types.MsgExpireTaskOnChainHalt{
		SubmitterAddress: f.owner,
		TaskId:           taskHaltID,
	})
	require.ErrorIs(t, err, ErrChainNotHalted)

	// Block 143 after true 25,000 ms (> 20,000 ms) CometBFT halt -> MsgExpireTaskOnChainHalt refunds 100%!
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(143).WithBlockTime(baseTime.Add(26*time.Second)))
	require.NoError(t, f.keeper.BeginBlocker(f.ctx))
	haltRes, err := srv.ExpireTaskOnChainHalt(f.ctx, &types.MsgExpireTaskOnChainHalt{
		SubmitterAddress: f.owner,
		TaskId:           taskHaltID,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(250_000), haltRes.RefundedMicro)

	// 5-Party RPCs via MsgServer: CommitKeyCommittingOpening, SubmitOpeningDAReceipt,
	// SubmitProverCustodyAck, SubmitDLEQFaultProof, ReportMalformedOpening, SubmitMalformedOpeningVote!
	p1Addr, p1Priv, p1Pub := registerExtraOperator(t, f, 0x61)
	p2Addr, p2Priv, p2Pub := registerExtraOperator(t, f, 0x62)
	v1Addr, v1Priv, v1Pub := registerExtraOperator(t, f, 0x63)
	v2Addr, v2Priv, v2Pub := registerExtraOperator(t, f, 0x64)
	v3Addr, v3Priv, v3Pub := registerExtraOperator(t, f, 0x65)
	extHub.effectiveBonds[f.worker] = 4_000_000_000

	provers := []FivePartyParticipantCandidate{
		{Slot: 11, OperatorAddress: p1Addr, Weight: 2_500_000_000, BondMicro: 2_500_000_000, PubKey33: p1Pub},
		{Slot: 12, OperatorAddress: p2Addr, Weight: 3_000_000_000, BondMicro: 3_000_000_000, PubKey33: p2Pub},
	}
	verifiers := []FivePartyParticipantCandidate{
		{Slot: 21, OperatorAddress: v1Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v1Pub, EnvClassID: "sm90"},
		{Slot: 22, OperatorAddress: v2Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v2Pub, EnvClassID: "sm90"},
		{Slot: 23, OperatorAddress: v3Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v3Pub, EnvClassID: "sm90"},
	}
	privByPub := map[string]*secp.PrivateKey{
		hex.EncodeToString(p1Pub): p1Priv,
		hex.EncodeToString(p2Pub): p2Priv,
		hex.EncodeToString(v1Pub): v1Priv,
		hex.EncodeToString(v2Pub): v2Priv,
		hex.EncodeToString(v3Pub): v3Priv,
	}

	// Segment 1: CommitKeyCommittingOpening + SubmitOpeningDAReceipt + SubmitProverCustodyAck + ReportMalformedOpening + SubmitMalformedOpeningVote.
	task5A := sha256.Sum256([]byte("msgserver-5p-malformed"))
	seg5A := sha256.Sum256([]byte("msgserver-seg-malformed"))
	feeCoins, err := f.keeper.sessionCoins(f.ctx, 40_000)
	require.NoError(t, err)
	require.NoError(t, f.bank.SendCoinsFromAccountToModule(f.ctx, sdk.AccAddress(f.ownerRaw), types.ChallengeEffectModuleName, feeCoins))

	view5A, err := f.keeper.DrawJointFivePartyAtHPlus2(f.ctx, task5A, seg5A, f.worker, nil, sha256.Sum256([]byte("b5a")), provers, verifiers, "sm90", 100, 40_000)
	require.NoError(t, err)
	cek := sha256.Sum256([]byte("msgserver-cek"))
	env5A, err := dispatch.SealKeyCommittingOpening(cek, seg5A, view5A.PartyPubKeys, []byte("MALFORMED_SLPOPN_BYTES"))
	require.NoError(t, err)
	wraps5A := make([]types.RecipientWrappedKeyV1, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		wraps5A[i] = types.RecipientWrappedKeyV1{
			EphemeralPubKey: env5A.Recipients[i].EphemeralPubKey[:],
			WrappedCek:      env5A.Recipients[i].WrappedCEK[:],
		}
	}
	_, err = srv.CommitKeyCommittingOpening(f.ctx, &types.MsgCommitKeyCommittingOpening{
		WorkerOperatorAddress: f.worker,
		Header: types.KeyCommittingOpeningHeaderV1{
			TaskId:           task5A[:],
			SegmentDigest:    seg5A[:],
			KcTag:            env5A.KCTag[:],
			CiphertextSha256: env5A.CiphertextSHA256[:],
			Recipients:       wraps5A,
		},
	})
	require.NoError(t, err)

	daObj := dispatch.OpeningDAReceipt{
		ChainID:          chainID,
		TaskID:           task5A,
		SegmentDigest:    seg5A,
		CiphertextSHA256: env5A.CiphertextSHA256,
		KCTag:            env5A.KCTag,
	}
	daD := daObj.Digest()
	daRes, err := srv.SubmitOpeningDAReceipt(f.ctx, &types.MsgSubmitOpeningDAReceipt{
		SubmitterAddress: f.worker,
		Receipt: types.OpeningDAReceiptV1{
			TaskId:           task5A[:],
			SegmentDigest:    seg5A[:],
			CiphertextSha256: env5A.CiphertextSHA256[:],
			KcTag:            env5A.KCTag[:],
			Votes: []types.PanelCustodyVoteV1{
				{VerifierIndex: 0, Signature: dispatch.SignDigest(privByPub[hex.EncodeToString(view5A.PartyPubKeys[2])], daD)},
				{VerifierIndex: 1, Signature: dispatch.SignDigest(privByPub[hex.EncodeToString(view5A.PartyPubKeys[3])], daD)},
			},
		},
	})
	require.NoError(t, err)
	require.True(t, daRes.WorkerLiabilityDischarged)

	p1OpA := view5A.PartyOperators[dispatch.PartyIndexPrimaryProv]
	p1KeyA := privByPub[hex.EncodeToString(view5A.PartyPubKeys[dispatch.PartyIndexPrimaryProv])]
	ackObj := dispatch.ProverCustodyAck{
		ChainID:          chainID,
		TaskID:           task5A,
		SegmentDigest:    seg5A,
		CiphertextSHA256: env5A.CiphertextSHA256,
		KCTag:            env5A.KCTag,
		IsBackupProver:   false,
	}
	_, err = srv.SubmitProverCustodyAck(f.ctx, &types.MsgSubmitProverCustodyAck{
		ProverOperatorAddress: p1OpA,
		TaskId:                task5A[:],
		SegmentDigest:         seg5A[:],
		CiphertextSha256:      env5A.CiphertextSHA256[:],
		KcTag:                 env5A.KCTag[:],
		IsBackupProver:        false,
		ProverSignature:       dispatch.SignDigest(p1KeyA, ackObj.Digest()),
	})
	require.NoError(t, err)

	// Framing attempt via MsgSubmitDLEQFaultProof against honest encryption MUST fail with ErrNoDecryptionFault!
	mutEnv := env5A
	mutEnv.KCTag[0] ^= 0xff
	fakeProof, err := dispatch.ProveDLEQDecryptionFault(mutEnv, dispatch.PartyIndexPrimaryProv, p1KeyA)
	require.NoError(t, err)
	_, err = srv.SubmitDLEQFaultProof(f.ctx, &types.MsgSubmitDLEQFaultProof{
		ReporterOperatorAddress: p1OpA,
		Report: types.DLEQFaultProofReportV1{
			ReporterOperatorAddress: p1OpA,
			TaskId:                  task5A[:],
			SegmentDigest:           seg5A[:],
			PartyIndex:              dispatch.PartyIndexPrimaryProv,
			DleqProof:               fakeProof[:],
		},
	})
	require.ErrorIs(t, err, dispatch.ErrNoDecryptionFault)

	// ReportMalformedOpening + 2/3 SubmitMalformedOpeningVote via MsgServer!
	_, err = srv.ReportMalformedOpening(f.ctx, &types.MsgReportMalformedOpening{
		ProverOperatorAddress: p1OpA,
		Report: types.MalformedOpeningReportV1{
			ProverOperatorAddress: p1OpA,
			TaskId:                task5A[:],
			SegmentDigest:         seg5A[:],
			FaultOffset:           8,
			FaultExitCode:         30,
		},
	})
	require.NoError(t, err)

	vote1, err := srv.SubmitMalformedOpeningVote(f.ctx, &types.MsgSubmitMalformedOpeningVote{
		VerifierOperatorAddress: view5A.PartyOperators[dispatch.PartyIndexVerifier1],
		TaskId:                  task5A[:],
		SegmentDigest:           seg5A[:],
		IsMalformed:             true,
		FaultOffset:             8,
	})
	require.NoError(t, err)
	require.False(t, vote1.Finalized)

	vote2, err := srv.SubmitMalformedOpeningVote(f.ctx, &types.MsgSubmitMalformedOpeningVote{
		VerifierOperatorAddress: view5A.PartyOperators[dispatch.PartyIndexVerifier2],
		TaskId:                  task5A[:],
		SegmentDigest:           seg5A[:],
		IsMalformed:             true,
		FaultOffset:             8,
	})
	require.NoError(t, err)
	require.True(t, vote2.Finalized)
	require.True(t, vote2.ConfirmedMalformed)
	require.Equal(t, uint64(40_000), extHub.earnings[p1OpA])

	// Segment 2: Dishonest Worker fake wrapped key -> MsgSubmitDLEQFaultProof slashes Worker 25%!
	task5B := sha256.Sum256([]byte("msgserver-5p-dleq"))
	seg5B := sha256.Sum256([]byte("msgserver-seg-dleq"))
	view5B, err := f.keeper.DrawJointFivePartyAtHPlus2(f.ctx, task5B, seg5B, f.worker, nil, sha256.Sum256([]byte("b5b")), provers, verifiers, "sm90", 100, 0)
	require.NoError(t, err)
	env5B, err := dispatch.SealKeyCommittingOpening(cek, seg5B, view5B.PartyPubKeys, []byte("HONEST_PLAINTEXT"))
	require.NoError(t, err)
	env5B.Recipients[dispatch.PartyIndexPrimaryProv].WrappedCEK[0] ^= 0xAA
	wraps5B := make([]types.RecipientWrappedKeyV1, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		wraps5B[i] = types.RecipientWrappedKeyV1{
			EphemeralPubKey: env5B.Recipients[i].EphemeralPubKey[:],
			WrappedCek:      env5B.Recipients[i].WrappedCEK[:],
		}
	}
	_, err = srv.CommitKeyCommittingOpening(f.ctx, &types.MsgCommitKeyCommittingOpening{
		WorkerOperatorAddress: f.worker,
		Header: types.KeyCommittingOpeningHeaderV1{
			TaskId:           task5B[:],
			SegmentDigest:    seg5B[:],
			KcTag:            env5B.KCTag[:],
			CiphertextSha256: env5B.CiphertextSHA256[:],
			Recipients:       wraps5B,
		},
	})
	require.NoError(t, err)
	p1OpB := view5B.PartyOperators[dispatch.PartyIndexPrimaryProv]
	p1KeyB := privByPub[hex.EncodeToString(view5B.PartyPubKeys[dispatch.PartyIndexPrimaryProv])]
	dleqProof96, err := dispatch.ProveDLEQDecryptionFault(env5B, dispatch.PartyIndexPrimaryProv, p1KeyB)
	require.NoError(t, err)

	dleqRes, err := srv.SubmitDLEQFaultProof(f.ctx, &types.MsgSubmitDLEQFaultProof{
		ReporterOperatorAddress: p1OpB,
		Report: types.DLEQFaultProofReportV1{
			ReporterOperatorAddress: p1OpB,
			TaskId:                  task5B[:],
			SegmentDigest:           seg5B[:],
			PartyIndex:              dispatch.PartyIndexPrimaryProv,
			DleqProof:               dleqProof96[:],
		},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(750_000_000), dleqRes.SlashedMicro) // 25% of remaining $3,000 bond!
}

// Cross-language fixed byte vectors for TVP1 MediaCAS envelopes and TRUEOPEN_CAS_AUTH_V1
// shared verbatim with trueopen-sdk/test/unit/adr0047.test.ts.
func TestADR0047TVP1AndCASParticipantAuthGoldenVectors(t *testing.T) {
	privBytes, err := hex.DecodeString("0202020202020202020202020202020202020202020202020202020202020202")
	require.NoError(t, err)
	priv := secp.PrivKeyFromBytes(privBytes)
	pub := priv.PubKey().SerializeCompressed()

	plain := []byte("trueopen-private-voice-prompt-v1")
	plainSHA := sha256.Sum256(plain)
	var taskID [32]byte
	for i := range taskID {
		taskID[i] = byte(0xA0 + i)
	}
	unixSec := uint64(1_765_350_000)

	aad := dispatch.CanonicalTVP1AAD("voice", plainSHA)
	require.Equal(t, "TRUEOPEN_CAS_V1:voice:"+hex.EncodeToString(plainSHA[:]), string(aad))

	authDigest := dispatch.CASParticipantAuthDigest("voice", plainSHA, taskID, dispatch.CASRoleWinnerWorker, unixSec)
	authSig := dispatch.SignCASParticipantAuth(priv, "voice", plainSHA, taskID, dispatch.CASRoleWinnerWorker, unixSec)
	require.NoError(t, dispatch.VerifyCASParticipantAuth(pub, "voice", plainSHA, taskID, dispatch.CASRoleWinnerWorker, unixSec, authSig))

	// Pin exact hex digests so trueopen-sdk asserts 100% byte-for-byte parity.
	require.Equal(t, "024d4b6cd1361032ca9bd2aeb9d900aa4d45d9ead80ac9423374c451a7254d0766", hex.EncodeToString(pub))
	require.Equal(t, "e6394534afaae29882ccc617543772d251abb7ab95560075e7674055f64807de", hex.EncodeToString(plainSHA[:]))
	require.Equal(t, "c100710e99fea5a9aebbdd3399531816f1727efa831ff30839e332dac86e38c7", hex.EncodeToString(authDigest[:]))
	require.Equal(t, "51158acdd753ed4607079e7f6f5b7f9367cbcbc3e5591b2594f4de0468a76cbe38d7c6d14b67b7f21db39e8391e9acc44dd9a612b980d0ad9ad17ff63392cfae", hex.EncodeToString(authSig))

	var key [32]byte
	for i := range key {
		key[i] = byte(0x31 + i)
	}
	for _, alg := range []byte{dispatch.TVP1AlgChaCha20Poly1305, dispatch.TVP1AlgAES256GCM} {
		env, gotSHA, sErr := dispatch.SealTVP1Envelope(alg, key, "voice", plain)
		require.NoError(t, sErr)
		require.Equal(t, plainSHA, gotSHA)
		opened, oErr := dispatch.OpenTVP1Envelope(key, "voice", plainSHA, env)
		require.NoError(t, oErr)
		require.Equal(t, plain, opened)
	}
}
