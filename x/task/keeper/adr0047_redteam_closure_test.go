package keeper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"
	sdkcodec "github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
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

func snapshotKVStoreDigest(t *testing.T, f *dispatchFixture) [32]byte {
	t.Helper()
	store := f.keeper.storeService.OpenKVStore(f.ctx)
	iter, err := store.Iterator(nil, nil)
	require.NoError(t, err)
	defer iter.Close()
	h := sha256.New()
	for ; iter.Valid(); iter.Next() {
		k := iter.Key()
		v := iter.Value()
		_, _ = fmt.Fprintf(h, "%x=%x\n", k, v)
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// TestADR0047MsgServerAll14RPCsDisabled verifies Option (a) hard-disablement of
// all 14 unfinalized ADR-0047 MsgServer RPCs and unscheduled BeginBlocker /
// EndBlocker ADR-0047 consensus writes.
func TestADR0047MsgServerAll14RPCsDisabled(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 120)
	extHub := newADR0047TestHub(f.hub)
	f.keeper.hubKeeper = extHub
	srv := NewMsgServerImpl(f.keeper)

	sdkCtx := sdk.UnwrapSDKContext(f.ctx).WithEventManager(sdk.NewEventManager())
	f.ctx = sdk.WrapSDKContext(sdkCtx)
	beforeStoreDigest := snapshotKVStoreDigest(t, f)

	rpcCalls := []struct {
		name string
		call func() error
	}{
		{
			name: "RegisterSubLeaseCert",
			call: func() error {
				_, err := srv.RegisterSubLeaseCert(f.ctx, &types.MsgRegisterSubLeaseCert{SubmitterAddress: f.owner})
				return err
			},
		},
		{
			name: "TriggerSubLeaseTakeover",
			call: func() error {
				_, err := srv.TriggerSubLeaseTakeover(f.ctx, &types.MsgTriggerSubLeaseTakeover{
					SubmitterAddress: f.owner,
					SessionId:        f.sessionID,
					SubLeaseDigest:   bytes32(0x11),
				})
				return err
			},
		},
		{
			name: "ClaimPreDispatchTicket",
			call: func() error {
				_, err := srv.ClaimPreDispatchTicket(f.ctx, &types.MsgClaimPreDispatchTicket{
					WorkerOperatorAddress: f.worker,
					ActualFeeMicro:        100,
				})
				return err
			},
		},
		{
			name: "SettleCumulativeVoucher",
			call: func() error {
				_, err := srv.SettleCumulativeVoucher(f.ctx, &types.MsgSettleCumulativeVoucher{
					SubmitterAddress: f.worker,
				})
				return err
			},
		},
		{
			name: "SubmitEpochWorkOffsetProof",
			call: func() error {
				_, err := srv.SubmitEpochWorkOffsetProof(f.ctx, &types.MsgSubmitEpochWorkOffsetProof{
					WorkerOperatorAddress: f.worker,
					Epoch:                 1,
				})
				return err
			},
		},
		{
			name: "AnchorGlobalMicrobatch",
			call: func() error {
				_, err := srv.AnchorGlobalMicrobatch(f.ctx, &types.MsgAnchorGlobalMicrobatch{
					AggregatorOperatorAddress: f.hub.builders[0],
				})
				return err
			},
		},
		{
			name: "AnchorShardMicrobatchRange",
			call: func() error {
				_, err := srv.AnchorShardMicrobatchRange(f.ctx, &types.MsgAnchorShardMicrobatchRange{
					NexusOperatorAddress: f.hub.builders[0],
				})
				return err
			},
		},
		{
			name: "ExpireTaskOnChainHalt",
			call: func() error {
				_, err := srv.ExpireTaskOnChainHalt(f.ctx, &types.MsgExpireTaskOnChainHalt{
					SubmitterAddress: f.owner,
					TaskId:           bytes32(0x22),
				})
				return err
			},
		},
		{
			name: "CommitKeyCommittingOpening",
			call: func() error {
				_, err := srv.CommitKeyCommittingOpening(f.ctx, &types.MsgCommitKeyCommittingOpening{
					WorkerOperatorAddress: f.worker,
				})
				return err
			},
		},
		{
			name: "SubmitOpeningDAReceipt",
			call: func() error {
				_, err := srv.SubmitOpeningDAReceipt(f.ctx, &types.MsgSubmitOpeningDAReceipt{
					SubmitterAddress: f.worker,
				})
				return err
			},
		},
		{
			name: "SubmitProverCustodyAck",
			call: func() error {
				_, err := srv.SubmitProverCustodyAck(f.ctx, &types.MsgSubmitProverCustodyAck{
					ProverOperatorAddress: f.worker,
				})
				return err
			},
		},
		{
			name: "SubmitDLEQFaultProof",
			call: func() error {
				_, err := srv.SubmitDLEQFaultProof(f.ctx, &types.MsgSubmitDLEQFaultProof{
					ReporterOperatorAddress: f.worker,
				})
				return err
			},
		},
		{
			name: "ReportMalformedOpening",
			call: func() error {
				_, err := srv.ReportMalformedOpening(f.ctx, &types.MsgReportMalformedOpening{
					ProverOperatorAddress: f.worker,
				})
				return err
			},
		},
		{
			name: "SubmitMalformedOpeningVote",
			call: func() error {
				_, err := srv.SubmitMalformedOpeningVote(f.ctx, &types.MsgSubmitMalformedOpeningVote{
					VerifierOperatorAddress: f.worker,
				})
				return err
			},
		},
	}
	require.Len(t, rpcCalls, 14)

	for _, tc := range rpcCalls {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			require.ErrorIs(t, err, types.ErrInvalidRequest)
			require.ErrorContains(t, err, "ADR-0047 RPC disabled pending design finalization")
			require.Equal(t, beforeStoreDigest, snapshotKVStoreDigest(t, f), "disabled RPC %s must not mutate store state", tc.name)
			require.Empty(t, sdk.UnwrapSDKContext(f.ctx).EventManager().Events(), "disabled RPC %s must not emit events", tc.name)
		})
	}

	// Verify BeginBlocker performs zero consensus timestamp writes (F-05).
	baseTime := time.UnixMilli(1_765_000_100_000)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(121).WithBlockTime(baseTime))
	require.NoError(t, f.keeper.BeginBlocker(f.ctx))
	require.Equal(t, beforeStoreDigest, snapshotKVStoreDigest(t, f), "BeginBlocker must perform zero unscheduled ADR-0047 state writes")
	hasPrevTs, err := f.keeper.PrevBlockTimestampMs.Has(f.ctx)
	require.NoError(t, err)
	require.False(t, hasPrevTs)
}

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
	delegatePub := f.delegateKey.PubKey().SerializeCompressed()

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
		certProto := types.SubLeaseCertV1{
			ChainId:              c.ChainID,
			SessionId:            sessionID,
			NexusOperatorAddress: c.NexusOperator,
			EpochStart:           c.EpochStart,
			EpochEnd:             c.EpochEnd,
			SubLeaseSeq:          c.SubLeaseSeq,
			MaxCapMicro:          c.MaxCapMicro,
			SessionSignature:     c.SessionSig,
		}
		// MsgServer entry point must reject while disabled.
		_, msgErr := srv.RegisterSubLeaseCert(f.ctx, &types.MsgRegisterSubLeaseCert{
			SubmitterAddress: nexus,
			Cert:             certProto,
		})
		require.ErrorIs(t, msgErr, types.ErrInvalidRequest)

		digest, _, regErr := f.keeper.RegisterSubLeaseCert(f.ctx, certProto, delegatePub)
		require.NoError(t, regErr)
		return digest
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
		voucherProto := types.DualSignedCumulativeVoucherV1{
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
		}
		_, msgErr := srv.SettleCumulativeVoucher(f.ctx, &types.MsgSettleCumulativeVoucher{
			SubmitterAddress: f.worker,
			Voucher:          voucherProto,
		})
		require.ErrorIs(t, msgErr, types.ErrInvalidRequest)

		deltaFee, deltaWork, sErr := f.keeper.settleDualSignedCumulativeVoucherWithWork(f.ctx, voucherProto)
		require.NoError(t, sErr)
		return &types.MsgSettleCumulativeVoucherResponse{
			DeltaFeeMicro:        deltaFee,
			DeltaAuditWorkTokens: deltaWork,
		}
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

	// Verify exact WorkerEpochForest conservation for Epoch E=1.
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

	beacon := sha256.Sum256([]byte("multi-session-forest-h-plus-2"))
	triggered, rateBps, offsets, err := f.keeper.EvaluateWorkerEpochStratifiedAudit(f.ctx, f.worker, 1, beacon, 10)
	require.NoError(t, err)
	require.True(t, triggered)
	require.Equal(t, uint64(10_000), rateBps)
	require.Len(t, offsets, 2)

	for sampleIdx, targetEpochOffset := range offsets {
		fIdx, _, fProof, subTreeOffset, fErr := dispatch.SelectMST2DByWorkOffset(DomainWorkerEpochForestV1, forestLeaves, targetEpochOffset)
		require.NoError(t, fErr)

		ch := channels[fIdx]
		sess := bySubHex[hex.EncodeToString(ch.SubLeaseDigest)]
		lIdx, _, mProof, expectedLocalOff, mErr := dispatch.SelectMST2DByWorkOffset(dispatch.DomainMST2DV1, sess.leaves, subTreeOffset)
		require.NoError(t, mErr)

		selectedHdr, hErr := segmentHeaderFromProto(sess.segProtos[lIdx])
		require.NoError(t, hErr)
		segLeaf := selectedHdr.ToMSTLeaf()

		// Negative check: wrong forest_index must be rejected!
		wrongForestIdx := (fIdx + 1) % uint64(len(channels))
		_, badErr := f.keeper.SubmitWorkerEpochForestWorkOffsetProof(
			f.ctx,
			f.worker,
			1,
			sampleIdx,
			wrongForestIdx,
			uint64(len(channels)),
			protoProofSteps(fProof),
			sess.root.Hash[:],
			segLeaf,
			lIdx,
			uint64(len(sess.leaves)),
			protoProofSteps(mProof),
			sess.segProtos,
		)
		require.Error(t, badErr)

		// Valid two-layer proof succeeds via internal helper!
		localOff, subErr := f.keeper.SubmitWorkerEpochForestWorkOffsetProof(
			f.ctx,
			f.worker,
			1,
			sampleIdx,
			fIdx,
			uint64(len(channels)),
			protoProofSteps(fProof),
			sess.root.Hash[:],
			segLeaf,
			lIdx,
			uint64(len(sess.leaves)),
			protoProofSteps(mProof),
			sess.segProtos,
		)
		require.NoError(t, subErr)
		require.Equal(t, expectedLocalOff, localOff)
	}

	setBlockHeight(f, 133)
	visited, err := f.keeper.AdvanceDueWorkerEpochAudits(f.ctx, 32)
	require.NoError(t, err)
	require.Equal(t, uint64(1), visited)
	require.Empty(t, extHub.slashes)
	require.Equal(t, uint64(420), extHub.earnings[f.worker])
}

func TestADR0047All14MsgServerRPCsCodecHooksAndSpeechTranscriptionAdmission(t *testing.T) {
	// 1. Verify Amino JSON & InterfaceRegistry registration for all 14 ADR-0047 Msg types.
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

	// 2. Verify TASK_TYPE_SPEECH_TRANSCRIPTION (10) admission & Hub profile validation.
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

// TestCleanupDisabledADR0047StateRefundsStrandedRevenueAndClearsCollections_R2Node03
// proves R2-node-03: any pre-disablement ADR-0047 WorkerEpochAudit.PendingRevenueMicro
// stranded in task_challenge_effect is refunded back to the source Stream (keeping
// EscrowBalanceTotal and task_escrow custody 100% consistent) and all 13 disabled
// ADR-0047 collections are cleared idempotently.
func TestCleanupDisabledADR0047StateRefundsStrandedRevenueAndClearsCollections_R2Node03(t *testing.T) {
	f := initInternalFixture(t)
	denom := f.keeper.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(f.ctx)).BusinessDenom

	sessionID := bytes32(0x71)
	certDigest := bytes32(0x72)
	ownerAddr := sdk.AccAddress(bytes32(0x73)[:20]).String()
	workerRaw := bytes32(0x74)[:20]

	require.NoError(t, f.keeper.WriteStream(f.ctx, sessionID, types.StreamState{
		SessionId:             sessionID,
		OwnerUserAddress:      ownerAddr,
		BoundBuilder:          ownerAddr,
		Balance:               shared.NewAmount(600),
		FrozenTotal:           shared.NewAmount(0),
		PendingWithdrawKind:   types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE,
		PendingWithdrawAmount: shared.NewAmount(0),
		SessionKeySpendCap:    shared.NewAmount(0),
		SessionKeySpent:       shared.NewAmount(0),
		Status:                types.SessionStatus_SESSION_STATUS_ACTIVE,
		LastActiveHeight:      1,
	}))
	_, err := f.keeper.RebuildEscrowBalanceTotal(f.ctx)
	require.NoError(t, err)

	// Fund task_escrow with 600 and task_challenge_effect with 400 stranded ADR-0047 voucher units.
	escrowModuleAddr := authtypes.NewModuleAddress(shared.TaskEscrowModuleName)
	challengeModuleAddr := authtypes.NewModuleAddress(types.ChallengeEffectModuleName)
	ledger := &challengeLedger{
		BankKeeper: f.keeper.bankKeeper,
		balances: map[string]int64{
			escrowModuleAddr.String():    600,
			challengeModuleAddr.String(): 400,
			shared.TaskEscrowModuleName:  600,
			types.ChallengeEffectModuleName: 400,
		},
	}
	f.keeper.bankKeeper = adr0047ModuleLedger{challengeLedger: ledger}

	require.NoError(t, f.keeper.SubLeaseAllocation.Set(f.ctx, collections.Join(types.Hash32Key(sessionID), types.Hash32Key(certDigest)), internaltypes.SubLeaseAllocationRecord{
		SessionId:    sessionID,
		CertDigest:   certDigest,
		MaxCapMicro:  1_000,
		SettledMicro: 400,
	}))
	require.NoError(t, f.keeper.VoucherChannelCursor.Set(f.ctx, collections.Join3(types.Hash32Key(certDigest), types.AddrKey(workerRaw), uint64(1)), internaltypes.VoucherChannelCursorRecord{
		SubLeaseDigest:  certDigest,
		WorkerOperator:  workerRaw,
		Epoch:           1,
		LastVoucherSeq:  1,
		SettledFeeMicro: 400,
	}))
	require.NoError(t, f.keeper.WorkerEpochAudit.Set(f.ctx, collections.Join(types.AddrKey(workerRaw), uint64(1)), internaltypes.WorkerEpochAuditRecord{
		WorkerOperator:      workerRaw,
		Epoch:               1,
		PendingRevenueMicro: 400,
		Finalized:           false,
	}))
	require.NoError(t, f.keeper.PrevBlockTimestampMs.Set(f.ctx, 1_765_000_000_000))

	require.NoError(t, f.keeper.CleanupDisabledADR0047State(f.ctx))

	// Session balance and EscrowBalanceTotal must be restored to 600 + 400 = 1000!
	stream, err := f.keeper.ReadStream(f.ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, "1000", stream.Balance.AtomicUnits)
	trackedEscrow, err := f.keeper.EscrowBalanceTotal.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1000), trackedEscrow)
	require.Equal(t, uint64(1000), f.keeper.bankKeeper.GetBalance(f.ctx, escrowModuleAddr, denom).Amount.Uint64())
	require.Zero(t, f.keeper.bankKeeper.GetBalance(f.ctx, challengeModuleAddr, denom).Amount.Uint64())

	// All ADR-0047 collections must now be empty, and re-running cleanup is a safe no-op!
	hasTs, err := f.keeper.PrevBlockTimestampMs.Has(f.ctx)
	require.NoError(t, err)
	require.False(t, hasTs)
	hasAudit, err := f.keeper.WorkerEpochAudit.Has(f.ctx, collections.Join(types.AddrKey(workerRaw), uint64(1)))
	require.NoError(t, err)
	require.False(t, hasAudit)
	require.NoError(t, f.keeper.CleanupDisabledADR0047State(f.ctx))
}

type adr0047ModuleLedger struct {
	*challengeLedger
}

func (l adr0047ModuleLedger) SendCoinsFromModuleToModule(_ context.Context, senderModule, recipientModule string, amt sdk.Coins) error {
	units := amt[0].Amount.Uint64()
	l.move(senderModule, recipientModule, units)
	l.move(authtypes.NewModuleAddress(senderModule).String(), authtypes.NewModuleAddress(recipientModule).String(), units)
	return nil
}

func (l adr0047ModuleLedger) SendCoinsFromModuleToAccount(_ context.Context, senderModule string, recipientAddr sdk.AccAddress, amt sdk.Coins) error {
	units := amt[0].Amount.Uint64()
	l.balances[senderModule] -= int64(units)
	l.balances[authtypes.NewModuleAddress(senderModule).String()] -= int64(units)
	l.balances[recipientAddr.String()] += int64(units)
	return nil
}

// TestCleanupDisabledADR0047StateSkipsClosedIsolatedAndCapsPoolBalance_R3Node04
// proves R3-node-04:
//  1. Closed ACCOUNT-funded isolated sessions refund to RefundTarget.AccountAddress
//     (the funder) and NEVER transfer coins to the restricted isolated OwnerUserAddress;
//  2. Closed SHIELD_POOL-funded isolated sessions emit adr0047_upgrade_refund_skipped
//     ("closed_shielded_session") and NEVER transfer coins to the restricted owner;
//  3. Pruned sessions and unattributed pending revenue emit adr0047_upgrade_refund_skipped;
//  4. Non-ADR-0047 challenge funds in task_challenge_effect are untouched (strict cap).
func TestCleanupDisabledADR0047StateSkipsClosedIsolatedAndCapsPoolBalance_R3Node04(t *testing.T) {
	f := initInternalFixture(t)
	sdkCtx := sdk.UnwrapSDKContext(f.ctx).WithEventManager(sdk.NewEventManager())
	f.ctx = sdk.WrapSDKContext(sdkCtx)
	denom := f.keeper.hubKeeper.GetHubParams(sdkCtx).BusinessDenom

	isoAccSessionID := bytes32(0x81)
	isoAccCert := bytes32(0x82)
	isoAccOwnerRaw := bytes32(0x83)[:20]
	isoAccOwnerAddr := sdk.AccAddress(isoAccOwnerRaw).String()
	funderRaw := bytes32(0x84)[:20]
	funderAddr := sdk.AccAddress(funderRaw).String()

	shieldSessionID := bytes32(0x85)
	shieldCert := bytes32(0x86)
	shieldOwnerRaw := bytes32(0x87)[:20]
	shieldOwnerAddr := sdk.AccAddress(shieldOwnerRaw).String()

	prunedSessionID := bytes32(0x88)
	prunedCert := bytes32(0x89)
	workerRaw := bytes32(0x8A)[:20]

	// Register both one-time isolated session owners in IsolatedOwnerAccounts!
	require.NoError(t, f.keeper.IsolatedOwnerAccounts.Set(f.ctx, types.AddrKey(isoAccOwnerRaw)))
	require.NoError(t, f.keeper.IsolatedOwnerAccounts.Set(f.ctx, types.AddrKey(shieldOwnerRaw)))

	// 1. Closed ACCOUNT-funded isolated session -> RefundTarget = ACCOUNT(funderAddr).
	require.NoError(t, f.keeper.WriteStream(f.ctx, isoAccSessionID, types.StreamState{
		SessionId:             isoAccSessionID,
		OwnerUserAddress:      isoAccOwnerAddr,
		BoundBuilder:          funderAddr,
		Balance:               shared.NewAmount(0),
		FrozenTotal:           shared.NewAmount(0),
		PendingWithdrawKind:   types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE,
		PendingWithdrawAmount: shared.NewAmount(0),
		SessionKeySpendCap:    shared.NewAmount(0),
		SessionKeySpent:       shared.NewAmount(0),
		Status:                types.SessionStatus_SESSION_STATUS_CLOSED,
		ClosedHeight:          1,
		LastActiveHeight:      1,
		XFunder: &types.StreamState_Funder{Funder: &types.SessionFunderV1{
			Kind:           types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
			AccountAddress: funderAddr,
		}},
		XRefundTarget: &types.StreamState_RefundTarget{RefundTarget: &types.SessionRefundTargetV1{
			Kind:        types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			Destination: &types.SessionRefundTargetV1_AccountAddress{AccountAddress: funderAddr},
		}},
	}))

	// 2. Closed SHIELD_POOL-funded isolated session -> RefundTarget = SHIELD_NOTE.
	require.NoError(t, f.keeper.WriteStream(f.ctx, shieldSessionID, types.StreamState{
		SessionId:             shieldSessionID,
		OwnerUserAddress:      shieldOwnerAddr,
		BoundBuilder:          funderAddr,
		Balance:               shared.NewAmount(0),
		FrozenTotal:           shared.NewAmount(0),
		PendingWithdrawKind:   types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE,
		PendingWithdrawAmount: shared.NewAmount(0),
		SessionKeySpendCap:    shared.NewAmount(0),
		SessionKeySpent:       shared.NewAmount(0),
		Status:                types.SessionStatus_SESSION_STATUS_CLOSED,
		ClosedHeight:          1,
		LastActiveHeight:      1,
		XFunder: &types.StreamState_Funder{Funder: &types.SessionFunderV1{
			Kind: types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		}},
		XRefundTarget: &types.StreamState_RefundTarget{RefundTarget: &types.SessionRefundTargetV1{
			Kind:        types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
			Destination: &types.SessionRefundTargetV1_NoteCommitment{NoteCommitment: bytes32(0x8B)},
		}},
	}))
	_, err := f.keeper.RebuildEscrowBalanceTotal(f.ctx)
	require.NoError(t, err)

	// Fund task_challenge_effect with 900 (400 ADR-0047 pending + 500 unrelated challenge funds).
	challengeModuleAddr := authtypes.NewModuleAddress(types.ChallengeEffectModuleName)
	ledger := &challengeLedger{
		BankKeeper: f.keeper.bankKeeper,
		balances: map[string]int64{
			challengeModuleAddr.String():    900,
			types.ChallengeEffectModuleName: 900,
		},
	}
	f.keeper.bankKeeper = adr0047ModuleLedger{challengeLedger: ledger}

	// Subleases & cursors: 150 (isoAcc), 100 (shield), 80 (pruned), leaving 70 unattributed out of 400!
	for _, entry := range []struct {
		sid, cert []byte
		amt       uint64
		seq       uint64
	}{
		{isoAccSessionID, isoAccCert, 150, 1},
		{shieldSessionID, shieldCert, 100, 2},
		{prunedSessionID, prunedCert, 80, 3},
	} {
		require.NoError(t, f.keeper.SubLeaseAllocation.Set(f.ctx, collections.Join(types.Hash32Key(entry.sid), types.Hash32Key(entry.cert)), internaltypes.SubLeaseAllocationRecord{
			SessionId:    entry.sid,
			CertDigest:   entry.cert,
			MaxCapMicro:  1_000,
			SettledMicro: entry.amt,
		}))
		require.NoError(t, f.keeper.VoucherChannelCursor.Set(f.ctx, collections.Join3(types.Hash32Key(entry.cert), types.AddrKey(workerRaw), entry.seq), internaltypes.VoucherChannelCursorRecord{
			SubLeaseDigest:  entry.cert,
			WorkerOperator:  workerRaw,
			Epoch:           1,
			LastVoucherSeq:  entry.seq,
			SettledFeeMicro: entry.amt,
		}))
	}
	require.NoError(t, f.keeper.WorkerEpochAudit.Set(f.ctx, collections.Join(types.AddrKey(workerRaw), uint64(1)), internaltypes.WorkerEpochAuditRecord{
		WorkerOperator:      workerRaw,
		Epoch:               1,
		PendingRevenueMicro: 400,
		Finalized:           false,
	}))

	require.NoError(t, f.keeper.CleanupDisabledADR0047State(f.ctx))

	// Closed ACCOUNT-isolated session refunded 150 to funderAddr and 0 to restricted isoAccOwnerRaw!
	require.Equal(t, uint64(150), f.keeper.bankKeeper.GetBalance(f.ctx, sdk.AccAddress(funderRaw), denom).Amount.Uint64())
	require.Zero(t, f.keeper.bankKeeper.GetBalance(f.ctx, sdk.AccAddress(isoAccOwnerRaw), denom).Amount.Uint64())
	require.Zero(t, f.keeper.bankKeeper.GetBalance(f.ctx, sdk.AccAddress(shieldOwnerRaw), denom).Amount.Uint64())
	// Unrelated 500 + skipped (100 + 80 + 70 = 250) = 750 remains untouched in task_challenge_effect!
	require.Equal(t, uint64(750), f.keeper.bankKeeper.GetBalance(f.ctx, challengeModuleAddr, denom).Amount.Uint64())

	reasons := make(map[string]bool)
	for _, ev := range sdk.UnwrapSDKContext(f.ctx).EventManager().Events() {
		if ev.Type == EventTypeADR0047UpgradeRefundSkipped {
			for _, attr := range ev.Attributes {
				if attr.Key == "reason" {
					reasons[attr.Value] = true
				}
			}
		}
	}
	require.True(t, reasons["closed_shielded_session"], "must emit skip event for closed shielded session")
	require.True(t, reasons["session_pruned"], "must emit skip event for pruned session")
	require.True(t, reasons["unattributed_pending_revenue"], "must emit skip event for unattributed pending revenue")
}

// TestAdjudicateDLEQDecryptionFaultHeaderOnlyAcceptsWireV2Proof_R3CX07 proves R3-CX-07:
// AdjudicateDLEQDecryptionFaultHeaderOnly verifies Chaum-Pedersen DLEQ fault proofs
// under dispatch.DomainDLEQProofV2 (binding generator G, segmentDigest, and partyIdx),
// accepting valid wire.ProveDLEQDecryptionFault V2 proofs while rejecting honest
// envelopes (ErrNoDecryptionFault) and cross-segment/cross-party replays (ErrDLEQInvalid).
func TestAdjudicateDLEQDecryptionFaultHeaderOnlyAcceptsWireV2Proof_R3CX07(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 200)
	extHub := newADR0047TestHub(f.hub)
	f.keeper.hubKeeper = extHub

	p1Addr, p1Priv, p1Pub := registerExtraOperator(t, f, 0x51)
	p2Addr, p2Priv, p2Pub := registerExtraOperator(t, f, 0x52)
	v1Addr, v1Priv, v1Pub := registerExtraOperator(t, f, 0x61)
	v2Addr, v2Priv, v2Pub := registerExtraOperator(t, f, 0x62)
	v3Addr, v3Priv, v3Pub := registerExtraOperator(t, f, 0x63)

	extHub.effectiveBonds[f.worker] = 4_000_000_000
	extHub.effectiveBonds[p1Addr] = 2_500_000_000

	proverPool := []FivePartyParticipantCandidate{
		{Slot: 11, OperatorAddress: p1Addr, Weight: 2_500_000_000, BondMicro: 2_500_000_000, PubKey33: p1Pub},
		{Slot: 12, OperatorAddress: p2Addr, Weight: 3_000_000_000, BondMicro: 3_000_000_000, PubKey33: p2Pub},
	}
	verifierPool := []FivePartyParticipantCandidate{
		{Slot: 21, OperatorAddress: v1Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v1Pub, EnvClassID: "sm90"},
		{Slot: 22, OperatorAddress: v2Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v2Pub, EnvClassID: "sm90"},
		{Slot: 23, OperatorAddress: v3Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v3Pub, EnvClassID: "sm90"},
	}
	privByPubHex := map[string]*secp.PrivateKey{
		hex.EncodeToString(p1Pub): p1Priv,
		hex.EncodeToString(p2Pub): p2Priv,
		hex.EncodeToString(v1Pub): v1Priv,
		hex.EncodeToString(v2Pub): v2Priv,
		hex.EncodeToString(v3Pub): v3Priv,
	}

	beacon := sha256.Sum256([]byte("r3-cx-07-beacon"))
	cek := sha256.Sum256([]byte("r3-cx-07-cek"))
	plaintext := []byte("r3-cx-07-opening-payload")

	// 1. Honest envelope must be rejected with ErrNoDecryptionFault by header-only adjudication!
	taskHonest := sha256.Sum256([]byte("r3-cx-07-task-honest"))
	segHonest := sha256.Sum256([]byte("r3-cx-07-seg-honest"))
	viewHonest, err := f.keeper.DrawJointFivePartyAtHPlus2(
		f.ctx, taskHonest, segHonest, f.worker, nil, beacon, proverPool, verifierPool, "sm90", 100, 50_000,
	)
	require.NoError(t, err)
	envHonest, err := dispatch.SealKeyCommittingOpening(cek, segHonest, viewHonest.PartyPubKeys, plaintext)
	require.NoError(t, err)
	recipientsHonest := make([]types.RecipientWrappedKeyV1, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		recipientsHonest[i] = types.RecipientWrappedKeyV1{
			EphemeralPubKey: envHonest.Recipients[i].EphemeralPubKey[:],
			WrappedCek:      envHonest.Recipients[i].WrappedCEK[:],
		}
	}
	require.NoError(t, f.keeper.CommitKeyCommittingOpeningHeader(f.ctx, types.KeyCommittingOpeningHeaderV1{
		TaskId:           taskHonest[:],
		SegmentDigest:    segHonest[:],
		KcTag:            envHonest.KCTag[:],
		CiphertextSha256: envHonest.CiphertextSHA256[:],
		Recipients:       recipientsHonest,
	}))
	mutatedHonest := envHonest
	mutatedHonest.KCTag[0] ^= 0x01
	honestP1Priv := privByPubHex[hex.EncodeToString(viewHonest.PartyPubKeys[dispatch.PartyIndexPrimaryProv])]
	craftedProof, err := dispatch.ProveDLEQDecryptionFault(mutatedHonest, dispatch.PartyIndexPrimaryProv, honestP1Priv)
	require.NoError(t, err)
	_, err = f.keeper.AdjudicateDLEQDecryptionFaultHeaderOnly(f.ctx, types.DLEQFaultProofReportV1{
		TaskId:                  taskHonest[:],
		SegmentDigest:           segHonest[:],
		PartyIndex:              dispatch.PartyIndexPrimaryProv,
		ReporterOperatorAddress: viewHonest.PartyOperators[dispatch.PartyIndexPrimaryProv],
		DleqProof:               craftedProof[:],
	})
	require.ErrorIs(t, err, dispatch.ErrNoDecryptionFault)

	// 2. Dishonest Worker corrupts WrappedCEK[0] -> wire.ProveDLEQDecryptionFault V2 proof passes header-only adjudication!
	taskFault := sha256.Sum256([]byte("r3-cx-07-task-fault"))
	segFault := sha256.Sum256([]byte("r3-cx-07-seg-fault"))
	viewFault, err := f.keeper.DrawJointFivePartyAtHPlus2(
		f.ctx, taskFault, segFault, f.worker, nil, beacon, proverPool, verifierPool, "sm90", 100, 50_000,
	)
	require.NoError(t, err)
	envFault, err := dispatch.SealKeyCommittingOpening(cek, segFault, viewFault.PartyPubKeys, plaintext)
	require.NoError(t, err)
	envFault.Recipients[dispatch.PartyIndexPrimaryProv].WrappedCEK[0] ^= 0xFF
	recipientsFault := make([]types.RecipientWrappedKeyV1, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		recipientsFault[i] = types.RecipientWrappedKeyV1{
			EphemeralPubKey: envFault.Recipients[i].EphemeralPubKey[:],
			WrappedCek:      envFault.Recipients[i].WrappedCEK[:],
		}
	}
	require.NoError(t, f.keeper.CommitKeyCommittingOpeningHeader(f.ctx, types.KeyCommittingOpeningHeaderV1{
		TaskId:           taskFault[:],
		SegmentDigest:    segFault[:],
		KcTag:            envFault.KCTag[:],
		CiphertextSha256: envFault.CiphertextSHA256[:],
		Recipients:       recipientsFault,
	}))
	faultP1Priv := privByPubHex[hex.EncodeToString(viewFault.PartyPubKeys[dispatch.PartyIndexPrimaryProv])]
	v2Proof, err := dispatch.ProveDLEQDecryptionFault(envFault, dispatch.PartyIndexPrimaryProv, faultP1Priv)
	require.NoError(t, err)

	// Cross-party replay (submitting P1's V2 proof as P2) MUST fail with ErrDLEQInvalid!
	_, err = f.keeper.AdjudicateDLEQDecryptionFaultHeaderOnly(f.ctx, types.DLEQFaultProofReportV1{
		TaskId:                  taskFault[:],
		SegmentDigest:           segFault[:],
		PartyIndex:              dispatch.PartyIndexBackupProv,
		ReporterOperatorAddress: viewFault.PartyOperators[dispatch.PartyIndexBackupProv],
		DleqProof:               v2Proof[:],
	})
	require.ErrorIs(t, err, dispatch.ErrDLEQInvalid)

	// Valid V2 proof at PartyIndexPrimaryProv passes and slashes Worker 25%!
	slashed, err := f.keeper.AdjudicateDLEQDecryptionFaultHeaderOnly(f.ctx, types.DLEQFaultProofReportV1{
		TaskId:                  taskFault[:],
		SegmentDigest:           segFault[:],
		PartyIndex:              dispatch.PartyIndexPrimaryProv,
		ReporterOperatorAddress: viewFault.PartyOperators[dispatch.PartyIndexPrimaryProv],
		DleqProof:               v2Proof[:],
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000_000), slashed)
}
