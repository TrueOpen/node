package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

const (
	// DomainWorkerEpochForestV1 is the canonical 2D MST domain aggregating all settled
	// (SubLeaseDigest) session-channel MST roots for a single (Worker, Epoch) sorted
	// by ascending SubLeaseDigest bytes.
	DomainWorkerEpochForestV1 = "TRUEOPEN_WORKER_EPOCH_FOREST_V1"

	// DefaultLateGraceFeeBps is the small administrative penalty (0.50% = 50 bps)
	// charged on a Worker's one-time late submission inside AnchorLateWindow,
	// in contrast to the 25% (2500 bps) deterrent slash + Jail on refusal or FAIL.
	DefaultLateGraceFeeBps uint64 = 50

	// DefaultAnchorLateWindowBlocks is the default late-window duration (in blocks)
	// granted on a Worker's one-time grace transition during EndBlock sweeps.
	DefaultAnchorLateWindowBlocks uint64 = 15

	// DefaultRollingGraceEpochs bounds the one-time AnchorLateWindow grace period.
	DefaultRollingGraceEpochs uint64 = 60

	// DefaultMaxWorkerEpochAuditsPerBlock bounds per-block EndBlock audit deadline processing.
	DefaultMaxWorkerEpochAuditsPerBlock uint64 = 32
)

func decodeServicePubKeyBytes(rawHex string) ([]byte, error) {
	s := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rawHex), "0x"), "0X")
	bz, err := hex.DecodeString(s)
	if err != nil || len(bz) != 33 {
		return nil, fmt.Errorf("expected 33-byte compressed secp256k1 service pubkey hex")
	}
	return bz, nil
}

func mstNodeFromProto(p types.MSTNode2DV1) (dispatch.MSTNode2D, error) {
	if len(p.Hash) != types.Hash32Len {
		return dispatch.MSTNode2D{}, fmt.Errorf("mst_root.hash must be 32 bytes")
	}
	var h [32]byte
	copy(h[:], p.Hash)
	return dispatch.MSTNode2D{
		Hash:            h,
		FeeMicro:        p.FeeMicro,
		AuditWorkTokens: p.AuditWorkTokens,
	}, nil
}

func mstProofFromProto(steps []types.MSTProofStep2DV1) ([]dispatch.MSTProofStep2D, error) {
	out := make([]dispatch.MSTProofStep2D, len(steps))
	for i, s := range steps {
		sib, err := mstNodeFromProto(s.Sibling)
		if err != nil {
			return nil, fmt.Errorf("proof step %d: %w", i, err)
		}
		out[i] = dispatch.MSTProofStep2D{
			Sibling: sib,
			IsRight: s.IsRight,
		}
	}
	return out, nil
}

func segmentHeaderFromProto(p types.SubStreamSegmentHeaderV1) (dispatch.SubStreamSegmentHeader, error) {
	var out dispatch.SubStreamSegmentHeader
	fields := []struct {
		name string
		src  []byte
		dst  *[32]byte
	}{
		{"task_id", p.TaskId, &out.TaskID},
		{"boundary_capsule_root", p.BoundaryCapsuleRoot, &out.BoundaryCapsuleRoot},
		{"segment_merkle_root", p.SegmentMerkleRoot, &out.SegmentMerkleRoot},
		{"prev_seg_hash", p.PrevSegHash, &out.PrevSegHash},
		{"start_gdn_ckpt_hash", p.StartGdnCkptHash, &out.StartGDNCkptHash},
		{"end_gdn_ckpt_hash", p.EndGdnCkptHash, &out.EndGDNCkptHash},
		{"start_conv_tail_hash", p.StartConvTailHash, &out.StartConvTailHash},
		{"end_conv_tail_hash", p.EndConvTailHash, &out.EndConvTailHash},
		{"cum_kv_mmr_root", p.CumKvMmrRoot, &out.CumKVMMRRoot},
	}
	for _, f := range fields {
		if len(f.src) != types.Hash32Len {
			return out, fmt.Errorf("segment %s must be 32 bytes", f.name)
		}
		copy(f.dst[:], f.src)
	}
	out.SegmentIndex = p.SegmentIndex
	out.IsPrefill = p.IsPrefill
	out.StartTokenPos = p.StartTokenPos
	out.EndTokenPos = p.EndTokenPos
	out.FeeMicro = p.FeeMicro
	out.AuditWorkTokens = p.AuditWorkTokens
	out.HasEOS = p.HasEos
	return out, nil
}

func voucherFromProto(p types.DualSignedCumulativeVoucherV1) (dispatch.DualSignedCumulativeVoucher, error) {
	if len(p.SessionId) != types.Hash32Len || len(p.SubLeaseDigest) != types.Hash32Len {
		return dispatch.DualSignedCumulativeVoucher{}, fmt.Errorf("voucher requires 32-byte session_id and sub_lease_digest")
	}
	root, err := mstNodeFromProto(p.EpochMstRoot)
	if err != nil {
		return dispatch.DualSignedCumulativeVoucher{}, err
	}
	var sid, sld [32]byte
	copy(sid[:], p.SessionId)
	copy(sld[:], p.SubLeaseDigest)
	return dispatch.DualSignedCumulativeVoucher{
		ChainID:                   p.ChainId,
		SessionID:                 sid,
		SubLeaseDigest:            sld,
		NexusOperator:             p.NexusOperatorAddress,
		WorkerOperator:            p.WorkerOperatorAddress,
		Epoch:                     p.Epoch,
		VoucherSeq:                p.VoucherSeq,
		CumulativeFeeMicro:        p.CumulativeFeeMicro,
		CumulativeAuditWorkTokens: p.CumulativeAuditWorkTokens,
		EpochMSTRoot:              root,
		LeafCount:                 p.LeafCount,
		NexusSig:                  bytes.Clone(p.NexusSignature),
		WorkerSig:                 bytes.Clone(p.WorkerSignature),
	}, nil
}

func upsertWorkerEpochChannelRoot(
	existing []*internaltypes.WorkerEpochChannelRootRecord,
	subLeaseDigest [32]byte,
	subRoot dispatch.MSTNode2D,
	leafCount uint64,
) ([]*internaltypes.WorkerEpochChannelRootRecord, dispatch.MSTNode2D, error) {
	updated := make([]*internaltypes.WorkerEpochChannelRootRecord, 0, len(existing)+1)
	replaced := false
	entry := &internaltypes.WorkerEpochChannelRootRecord{
		SubLeaseDigest:     append([]byte(nil), subLeaseDigest[:]...),
		MstRootHash:        append([]byte(nil), subRoot.Hash[:]...),
		MstFeeMicro:        subRoot.FeeMicro,
		MstAuditWorkTokens: subRoot.AuditWorkTokens,
		LeafCount:          leafCount,
	}
	for _, ch := range existing {
		if ch == nil {
			continue
		}
		if bytes.Equal(ch.SubLeaseDigest, subLeaseDigest[:]) {
			// Replace same-channel root in-place so incremental same-epoch vouchers
			// never double-accumulate audit_work_tokens or fee_micro!
			updated = append(updated, entry)
			replaced = true
		} else {
			cp := *ch
			cp.SubLeaseDigest = bytes.Clone(ch.SubLeaseDigest)
			cp.MstRootHash = bytes.Clone(ch.MstRootHash)
			updated = append(updated, &cp)
		}
	}
	if !replaced {
		updated = append(updated, entry)
	}
	sort.Slice(updated, func(i, j int) bool {
		return bytes.Compare(updated[i].SubLeaseDigest, updated[j].SubLeaseDigest) < 0
	})

	forestLeaves := make([]dispatch.MSTLeaf2D, len(updated))
	for i, ch := range updated {
		if len(ch.MstRootHash) != types.Hash32Len {
			return nil, dispatch.MSTNode2D{}, fmt.Errorf("channel[%d] mst_root_hash must be 32 bytes", i)
		}
		var h [32]byte
		copy(h[:], ch.MstRootHash)
		forestLeaves[i] = dispatch.MSTLeaf2D{
			PayloadHash:     h,
			FeeMicro:        ch.MstFeeMicro,
			AuditWorkTokens: ch.MstAuditWorkTokens,
		}
	}
	forestRoot, err := dispatch.BuildMST2D(DomainWorkerEpochForestV1, forestLeaves)
	if err != nil {
		return nil, dispatch.MSTNode2D{}, err
	}
	return updated, forestRoot, nil
}

// GetWorkerEpochForestLeaves returns the SubLeaseDigest-sorted channel records
// and second-layer WorkerEpochForest MST2D leaves for (workerOperator, epoch).
func (k Keeper) GetWorkerEpochForestLeaves(
	ctx context.Context,
	workerOperator string,
	epoch uint64,
) ([]*internaltypes.WorkerEpochChannelRootRecord, []dispatch.MSTLeaf2D, dispatch.MSTNode2D, error) {
	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", workerOperator)
	if err != nil || canonicalWorker != workerOperator {
		return nil, nil, dispatch.MSTNode2D{}, fmt.Errorf("worker_operator_address must be canonical")
	}
	rec, err := k.WorkerEpochAudit.Get(ctx, collections.Join(types.AddrKey(workerBytes), epoch))
	if err != nil {
		return nil, nil, dispatch.MSTNode2D{}, err
	}
	leaves := make([]dispatch.MSTLeaf2D, len(rec.ChannelRoots))
	outChans := make([]*internaltypes.WorkerEpochChannelRootRecord, len(rec.ChannelRoots))
	for i, ch := range rec.ChannelRoots {
		var h [32]byte
		copy(h[:], ch.MstRootHash)
		leaves[i] = dispatch.MSTLeaf2D{
			PayloadHash:     h,
			FeeMicro:        ch.MstFeeMicro,
			AuditWorkTokens: ch.MstAuditWorkTokens,
		}
		cp := *ch
		cp.SubLeaseDigest = bytes.Clone(ch.SubLeaseDigest)
		cp.MstRootHash = bytes.Clone(ch.MstRootHash)
		outChans[i] = &cp
	}
	var rootHash [32]byte
	copy(rootHash[:], rec.EpochMstRootHash)
	root := dispatch.MSTNode2D{
		Hash:            rootHash,
		FeeMicro:        rec.EpochMstFeeMicro,
		AuditWorkTokens: rec.TotalAuditWorkTokens,
	}
	return outChans, leaves, root, nil
}

// SettleDualSignedCumulativeVoucher settles a high-water DualSignedCumulativeVoucherV1:
//   - Enforces ACTIVE or 30-block DRAINING SubLeaseCert lifecycle and MaxCapMicro bound;
//   - Verifies dual compressed secp256k1 signatures (Nexus + Worker);
//   - Enforces per-Epoch cumulative voucher conservation:
//     voucher.CumulativeFeeMicro == voucher.EpochMSTRoot.FeeMicro,
//     voucher.CumulativeAuditWorkTokens == voucher.EpochMSTRoot.AuditWorkTokens,
//     voucher.CumulativeFeeMicro >= prevEpochFee, and deducts incremental
//     deltaFee = voucher.CumulativeFeeMicro - prevEpochFee from session escrow and SubLease cap;
//   - Updates the two-layer WorkerEpochForest MST2D by replacing (SubLeaseDigest) in-place
//     and recomputing BuildMST2D("TRUEOPEN_WORKER_EPOCH_FOREST_V1", sessionLeaves).
func (k Keeper) SettleDualSignedCumulativeVoucher(
	ctx context.Context,
	voucherProto types.DualSignedCumulativeVoucherV1,
) (uint64, error) {
	deltaFee, _, err := k.settleDualSignedCumulativeVoucherWithWork(ctx, voucherProto)
	return deltaFee, err
}

func (k Keeper) settleDualSignedCumulativeVoucherWithWork(
	ctx context.Context,
	voucherProto types.DualSignedCumulativeVoucherV1,
) (uint64, uint64, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, 0, err
	}
	voucher, err := voucherFromProto(voucherProto)
	if err != nil {
		return 0, 0, err
	}
	if voucher.ChainID != sdkCtx.ChainID() {
		return 0, 0, fmt.Errorf("voucher chain_id %q != %q", voucher.ChainID, sdkCtx.ChainID())
	}
	if voucher.LeafCount == 0 {
		return 0, 0, fmt.Errorf("voucher leaf_count must be > 0")
	}

	nexusPub, err := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeBuilder, voucher.NexusOperator)
	if err != nil {
		return 0, 0, fmt.Errorf("resolve nexus service key: %w", err)
	}
	workerPub, err := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeCortexNode, voucher.WorkerOperator)
	if err != nil {
		return 0, 0, fmt.Errorf("resolve worker service key: %w", err)
	}
	if err := voucher.VerifyDual(nexusPub, workerPub); err != nil {
		return 0, 0, err
	}

	allocKey := collections.Join(types.Hash32Key(voucher.SessionID[:]), types.Hash32Key(voucher.SubLeaseDigest[:]))
	allocRec, err := k.SubLeaseAllocation.Get(ctx, allocKey)
	if err != nil {
		return 0, 0, fmt.Errorf("sublease allocation not found: %w", err)
	}
	alloc, err := k.subLeaseAllocToDispatch(allocRec)
	if err != nil {
		return 0, 0, err
	}
	if alloc.NexusOperator != voucher.NexusOperator {
		return 0, 0, fmt.Errorf("voucher nexus %s != sublease nexus %s", voucher.NexusOperator, alloc.NexusOperator)
	}
	if voucher.Epoch < allocRec.EpochStart || voucher.Epoch > allocRec.EpochEnd {
		return 0, 0, fmt.Errorf("voucher epoch %d outside sublease window [%d, %d]", voucher.Epoch, allocRec.EpochStart, allocRec.EpochEnd)
	}

	// Permit ACTIVE or 30-block DRAINING; reject RELEASED!
	if alloc.StatusAtHeight(height) == dispatch.SubLeaseStatusReleased {
		return 0, 0, fmt.Errorf("sublease %x is RELEASED past 30-block DRAINING freeze", voucher.SubLeaseDigest)
	}

	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", voucher.WorkerOperator)
	if err != nil || canonicalWorker != voucher.WorkerOperator {
		return 0, 0, fmt.Errorf("worker_operator_address must be canonical")
	}
	chanKey := collections.Join3(types.Hash32Key(voucher.SubLeaseDigest[:]), types.AddrKey(workerBytes), voucher.Epoch)
	var cursor internaltypes.VoucherChannelCursorRecord
	if existing, curErr := k.VoucherChannelCursor.Get(ctx, chanKey); curErr == nil {
		cursor = existing
	} else if !errors.Is(curErr, collections.ErrNotFound) {
		return 0, 0, curErr
	}

	if voucher.VoucherSeq <= cursor.LastVoucherSeq {
		return 0, 0, fmt.Errorf("voucher_seq must strictly increase: got %d <= %d", voucher.VoucherSeq, cursor.LastVoucherSeq)
	}
	if cursor.LastLeafCount > 0 && voucher.LeafCount < cursor.LastLeafCount {
		return 0, 0, fmt.Errorf("voucher leaf_count regressed: got %d < %d", voucher.LeafCount, cursor.LastLeafCount)
	}

	// Single-(SubLeaseDigest, Worker, Epoch) cumulative voucher conservation:
	// EpochMSTRoot commits ALL segment leaves of (SubLeaseDigest, Worker, Epoch) in this Epoch so far,
	// hence voucher.CumulativeFeeMicro == voucher.EpochMSTRoot.FeeMicro and
	// voucher.CumulativeAuditWorkTokens == voucher.EpochMSTRoot.AuditWorkTokens!
	if err := dispatch.AssertVoucherMSTConservation(0, voucher.CumulativeFeeMicro, voucher.EpochMSTRoot.FeeMicro); err != nil {
		return 0, 0, err
	}
	if voucher.CumulativeAuditWorkTokens != voucher.EpochMSTRoot.AuditWorkTokens {
		return 0, 0, fmt.Errorf("%w: cumulative_audit_work_tokens %d != epoch_mst_root.audit_work_tokens %d",
			dispatch.ErrVoucherConservationMismatch, voucher.CumulativeAuditWorkTokens, voucher.EpochMSTRoot.AuditWorkTokens)
	}
	if voucher.CumulativeFeeMicro < cursor.SettledFeeMicro {
		return 0, 0, fmt.Errorf("%w: cumulative_fee_micro %d < prev_epoch_fee %d",
			dispatch.ErrVoucherConservationMismatch, voucher.CumulativeFeeMicro, cursor.SettledFeeMicro)
	}
	if voucher.CumulativeAuditWorkTokens < cursor.SettledAuditWorkTokens {
		return 0, 0, fmt.Errorf("%w: cumulative_audit_work_tokens %d < prev_epoch_work %d",
			dispatch.ErrVoucherConservationMismatch, voucher.CumulativeAuditWorkTokens, cursor.SettledAuditWorkTokens)
	}

	deltaFee := voucher.CumulativeFeeMicro - cursor.SettledFeeMicro
	deltaWork := voucher.CumulativeAuditWorkTokens - cursor.SettledAuditWorkTokens

	nextAllocSettled, err := dispatch.CheckedAddUint64(allocRec.SettledMicro, deltaFee)
	if err != nil || nextAllocSettled > allocRec.MaxCapMicro {
		return 0, 0, fmt.Errorf("voucher settlement %d exceeds sublease max_cap_micro %d", nextAllocSettled, allocRec.MaxCapMicro)
	}

	// Update Worker-Epoch stratified audit accumulator and two-layer WorkerEpochForest MST2D first
	// (rejecting if audit draw already evaluated before mutating escrow balances).
	weKey := collections.Join(types.AddrKey(workerBytes), voucher.Epoch)
	var auditRec internaltypes.WorkerEpochAuditRecord
	if existingAudit, aErr := k.WorkerEpochAudit.Get(ctx, weKey); aErr == nil {
		if existingAudit.DrawEvaluated {
			return 0, 0, fmt.Errorf("worker %s epoch %d audit already evaluated; no further vouchers accepted", canonicalWorker, voucher.Epoch)
		}
		auditRec = existingAudit
	} else if !errors.Is(aErr, collections.ErrNotFound) {
		return 0, 0, aErr
	} else {
		auditRec = internaltypes.WorkerEpochAuditRecord{
			WorkerOperator: workerBytes,
			Epoch:          voucher.Epoch,
		}
	}

	nextRev, err := dispatch.CheckedAddUint64(auditRec.PendingRevenueMicro, deltaFee)
	if err != nil {
		return 0, 0, err
	}
	updatedChannels, forestRoot, err := upsertWorkerEpochChannelRoot(
		auditRec.ChannelRoots,
		voucher.SubLeaseDigest,
		voucher.EpochMSTRoot,
		voucher.LeafCount,
	)
	if err != nil {
		return 0, 0, err
	}

	// Debit session escrow and move deltaFee into pending Worker-Epoch custody (task_challenge_effect).
	if deltaFee > 0 {
		if err := k.debitSessionEscrowForADR0047(ctx, voucher.SessionID[:], deltaFee, allocRec.AuthorizedBySessionKey, height); err != nil {
			return 0, 0, err
		}
		coins, err := k.sessionCoins(ctx, deltaFee)
		if err != nil {
			return 0, 0, err
		}
		if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, shared.TaskEscrowModuleName, types.ChallengeEffectModuleName, coins); err != nil {
			return 0, 0, err
		}
	}

	allocRec.SettledMicro = nextAllocSettled
	if err := k.SubLeaseAllocation.Set(ctx, allocKey, allocRec); err != nil {
		return 0, 0, err
	}
	if err := k.VoucherChannelCursor.Set(ctx, chanKey, internaltypes.VoucherChannelCursorRecord{
		SubLeaseDigest:         voucher.SubLeaseDigest[:],
		WorkerOperator:         workerBytes,
		Epoch:                  voucher.Epoch,
		LastVoucherSeq:         voucher.VoucherSeq,
		SettledFeeMicro:        voucher.CumulativeFeeMicro,
		SettledAuditWorkTokens: voucher.CumulativeAuditWorkTokens,
		LastMstRootHash:        voucher.EpochMSTRoot.Hash[:],
		LastLeafCount:          voucher.LeafCount,
	}); err != nil {
		return 0, 0, err
	}

	auditRec.PendingRevenueMicro = nextRev
	auditRec.ChannelRoots = updatedChannels
	auditRec.TotalAuditWorkTokens = forestRoot.AuditWorkTokens
	auditRec.EpochMstRootHash = append([]byte(nil), forestRoot.Hash[:]...)
	auditRec.EpochMstFeeMicro = forestRoot.FeeMicro
	auditRec.LeafCount = uint64(len(updatedChannels))
	if err := k.WorkerEpochAudit.Set(ctx, weKey, auditRec); err != nil {
		return 0, 0, err
	}
	return deltaFee, deltaWork, nil
}

// EvaluateWorkerEpochStratifiedAudit runs the H+2 Worker-Epoch stratified sampler:
//   - Rate: dispatch.ComputeStratifiedAuditRateBps(deltaRev, lockedBond, gamma=3/1, slash=2500 bps, floor=10 bps)
//   - Draw: dispatch.DrawStratifiedWorkOffsets(..., sampleCount=2) over audit_work_tokens
//   - If NOT triggered: immediately unlocks 100% of pending Worker-Epoch earnings to Hub Rewards!
//   - If triggered: records the k=2 audit_work_tokens offsets, sets OpeningDeadlineHeight,
//     and indexes OpeningDeadlineHeight+1 in WorkerEpochAuditDueIndex.
func (k Keeper) EvaluateWorkerEpochStratifiedAudit(
	ctx context.Context,
	workerOperator string,
	epoch uint64,
	beaconHPlus2 [32]byte,
	openingWindowBlocks uint64,
) (triggered bool, rateBps uint64, offsets []uint64, err error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return false, 0, nil, err
	}
	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", workerOperator)
	if err != nil || canonicalWorker != workerOperator {
		return false, 0, nil, fmt.Errorf("worker_operator_address must be canonical")
	}
	weKey := collections.Join(types.AddrKey(workerBytes), epoch)
	rec, err := k.WorkerEpochAudit.Get(ctx, weKey)
	if err != nil {
		return false, 0, nil, fmt.Errorf("worker epoch audit record not found: %w", err)
	}
	if rec.DrawEvaluated {
		return rec.AuditTriggered, rec.AuditRateBps, append([]uint64(nil), rec.DrawnWorkOffsets...), nil
	}

	bondFacts := k.hubKeeper.GetServiceBondFacts(sdkCtx, canonicalWorker)
	lockedBond := bondFacts.ActiveBond
	if lockedBond == 0 {
		if snap, ok := k.hubKeeper.GetServiceBond(sdkCtx, sdk.AccAddress(workerBytes), 1, false); ok {
			lockedBond = snap.EffectiveActiveBond
		}
	}

	rateBps = dispatch.ComputeStratifiedAuditRateBps(
		rec.PendingRevenueMicro,
		lockedBond,
		3, 1,
		dispatch.DefaultDeterrentSlashBps,
		dispatch.DefaultAuditFloorBps,
	)
	triggered, offsets, err = dispatch.DrawStratifiedWorkOffsets(
		sdkCtx.ChainID(),
		beaconHPlus2,
		canonicalWorker,
		epoch,
		rateBps,
		rec.TotalAuditWorkTokens,
		dispatch.DefaultStratifiedSamples,
	)
	if err != nil {
		return false, 0, nil, err
	}

	rec.DrawEvaluated = true
	rec.AuditRateBps = rateBps
	rec.AuditTriggered = triggered
	if !triggered {
		payout := rec.PendingRevenueMicro
		rec.PendingRevenueMicro = 0
		rec.Finalized = true
		rec.Passed = true
		if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
			return false, 0, nil, err
		}
		if err := k.unlockWorkerEpochPendingEarnings(ctx, canonicalWorker, workerBytes, epoch, payout, height); err != nil {
			return false, 0, nil, err
		}
		return false, rateBps, nil, nil
	}

	if openingWindowBlocks == 0 {
		openingWindowBlocks = 20
	}
	rec.DrawnWorkOffsets = append([]uint64(nil), offsets...)
	rec.OffsetVerified = make([]bool, len(offsets))
	rec.OpeningDeadlineHeight = height + openingWindowBlocks
	if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
		return false, 0, nil, err
	}
	if err := k.WorkerEpochAuditDueIndex.Set(ctx, collections.Join3(rec.OpeningDeadlineHeight+1, types.AddrKey(workerBytes), epoch)); err != nil {
		return false, 0, nil, err
	}
	return true, rateBps, offsets, nil
}

// SubmitWorkerEpochWorkOffsetProof verifies a single-session (degenerate forestCount=1,
// empty forestProof) 2D Merkle-Sum Tree work-offset selection proof for offsetSlot in [0, k).
func (k Keeper) SubmitWorkerEpochWorkOffsetProof(
	ctx context.Context,
	workerOperator string,
	epoch uint64,
	offsetSlot int,
	leaf dispatch.MSTLeaf2D,
	leafIndex uint64,
	proofSteps []types.MSTProofStep2DV1,
	segmentChain []types.SubStreamSegmentHeaderV1,
) (uint64, error) {
	return k.SubmitWorkerEpochForestWorkOffsetProof(
		ctx,
		workerOperator,
		epoch,
		offsetSlot,
		0,
		0,
		nil,
		nil,
		leaf,
		leafIndex,
		0,
		proofSteps,
		segmentChain,
	)
}

// SubmitWorkerEpochForestWorkOffsetProof verifies the two-layer WorkerEpochForest MST2D
// work-offset proof:
//  1. Layer 1 ("TRUEOPEN_WORKER_EPOCH_FOREST_V1"): verifies forestRoot -> sessionLeaf at
//     (forestIndex, forestCount) for targetEpochWorkOffset, deriving subTreeWorkOffset;
//  2. Layer 2 ("TRUEOPEN_MST_2D_V1"): verifies subMSTRoot -> segLeaf at
//     (leafIndex, leafCount) for subTreeWorkOffset, deriving localTokenOffset!
//
// Single-session audits naturally degenerate with forestIndex=0, forestCount=1, len(forestProof)=0.
func (k Keeper) SubmitWorkerEpochForestWorkOffsetProof(
	ctx context.Context,
	workerOperator string,
	epoch uint64,
	offsetSlot int,
	forestIndex uint64,
	forestCount uint64,
	forestProofSteps []types.MSTProofStep2DV1,
	voucherMstRootHash []byte,
	segLeaf dispatch.MSTLeaf2D,
	leafIndex uint64,
	leafCount uint64,
	mstProofSteps []types.MSTProofStep2DV1,
	segmentChain []types.SubStreamSegmentHeaderV1,
) (uint64, error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", workerOperator)
	if err != nil || canonicalWorker != workerOperator {
		return 0, fmt.Errorf("worker_operator_address must be canonical")
	}
	weKey := collections.Join(types.AddrKey(workerBytes), epoch)
	rec, err := k.WorkerEpochAudit.Get(ctx, weKey)
	if err != nil {
		return 0, err
	}
	if !rec.DrawEvaluated || !rec.AuditTriggered || rec.Finalized {
		return 0, fmt.Errorf("worker epoch audit is not open for work-offset proof submission")
	}
	if offsetSlot < 0 || offsetSlot >= len(rec.DrawnWorkOffsets) {
		return 0, fmt.Errorf("invalid offset_slot %d", offsetSlot)
	}
	if !rec.InLateWindow && height > rec.OpeningDeadlineHeight {
		return 0, fmt.Errorf("opening deadline %d passed; late window transition required", rec.OpeningDeadlineHeight)
	}
	if rec.InLateWindow && height > rec.LateDeadlineHeight {
		return 0, fmt.Errorf("late deadline %d expired", rec.LateDeadlineHeight)
	}

	if len(segmentChain) > 0 {
		segs := make([]dispatch.SubStreamSegmentHeader, len(segmentChain))
		for i, sp := range segmentChain {
			segs[i], err = segmentHeaderFromProto(sp)
			if err != nil {
				return 0, err
			}
		}
		if err := dispatch.ValidateSegmentChain(segs, false); err != nil {
			return 0, fmt.Errorf("invalid segment chain: %w", err)
		}
	}

	numChannels := uint64(len(rec.ChannelRoots))
	if numChannels == 0 {
		return 0, fmt.Errorf("worker epoch audit has no committed channel roots")
	}
	if forestCount == 0 && numChannels == 1 && len(forestProofSteps) == 0 {
		forestCount = 1
	}
	if forestCount != numChannels {
		return 0, fmt.Errorf("forest_count %d != committed channel count %d", forestCount, numChannels)
	}
	if forestIndex >= forestCount {
		return 0, fmt.Errorf("forest_index %d out of range [0, %d)", forestIndex, forestCount)
	}

	ch := rec.ChannelRoots[forestIndex]
	if ch == nil || len(ch.MstRootHash) != types.Hash32Len {
		return 0, fmt.Errorf("corrupt channel root at forest_index %d", forestIndex)
	}
	if len(voucherMstRootHash) > 0 {
		if len(voucherMstRootHash) != types.Hash32Len || !bytes.Equal(voucherMstRootHash, ch.MstRootHash) {
			return 0, fmt.Errorf("voucher_mst_root_hash does not match committed channel root at forest_index %d", forestIndex)
		}
	}
	if leafCount == 0 {
		leafCount = ch.LeafCount
	} else if leafCount != ch.LeafCount {
		return 0, fmt.Errorf("leaf_count %d != committed channel leaf_count %d", leafCount, ch.LeafCount)
	}

	forestSteps, err := mstProofFromProto(forestProofSteps)
	if err != nil {
		return 0, fmt.Errorf("forest_proof: %w", err)
	}
	mstSteps, err := mstProofFromProto(mstProofSteps)
	if err != nil {
		return 0, fmt.Errorf("mst_proof: %w", err)
	}

	var forestHash [32]byte
	copy(forestHash[:], rec.EpochMstRootHash)
	forestRoot := dispatch.MSTNode2D{
		Hash:            forestHash,
		FeeMicro:        rec.EpochMstFeeMicro,
		AuditWorkTokens: rec.TotalAuditWorkTokens,
	}

	var subHash [32]byte
	copy(subHash[:], ch.MstRootHash)
	subMSTRoot := dispatch.MSTNode2D{
		Hash:            subHash,
		FeeMicro:        ch.MstFeeMicro,
		AuditWorkTokens: ch.MstAuditWorkTokens,
	}
	sessionLeaf := dispatch.MSTLeaf2D{
		PayloadHash:     subMSTRoot.Hash,
		FeeMicro:        subMSTRoot.FeeMicro,
		AuditWorkTokens: subMSTRoot.AuditWorkTokens,
	}

	targetEpochWorkOffset := rec.DrawnWorkOffsets[offsetSlot]
	okForest, subTreeWorkOffset := dispatch.VerifyMST2DWorkSelectionProof(
		DomainWorkerEpochForestV1,
		forestRoot,
		sessionLeaf,
		forestIndex,
		forestCount,
		targetEpochWorkOffset,
		forestSteps,
	)
	if !okForest {
		return 0, fmt.Errorf("VerifyMST2DWorkSelectionProof (forest) failed for epoch work offset %d", targetEpochWorkOffset)
	}

	okSub, localTokenOffset := dispatch.VerifyMST2DWorkSelectionProof(
		dispatch.DomainMST2DV1,
		subMSTRoot,
		segLeaf,
		leafIndex,
		leafCount,
		subTreeWorkOffset,
		mstSteps,
	)
	if !okSub {
		return 0, fmt.Errorf("VerifyMST2DWorkSelectionProof (session) failed for subtree work offset %d", subTreeWorkOffset)
	}

	rec.OffsetVerified[offsetSlot] = true
	if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
		return 0, err
	}
	return localTokenOffset, nil
}

// AdvanceDueWorkerEpochAudits performs bounded O(due) advancement of Worker-Epoch
// audits whose OpeningDeadlineHeight or LateDeadlineHeight has elapsed:
//   - If all drawn work offsets have been verified, finalizes PASS and unlocks 100% of remaining pending revenue;
//   - Otherwise transitions to one-time AnchorLateWindow grace or executes 25% deterrent slash + Jail.
func (k Keeper) AdvanceDueWorkerEpochAudits(ctx context.Context, maxItems uint64) (uint64, error) {
	if maxItems == 0 {
		maxItems = DefaultMaxWorkerEpochAuditsPerBlock
	}
	currentHeight, err := currentBlockHeight(ctx)
	if err != nil || currentHeight == 0 {
		return 0, nil
	}

	type dueAudit struct {
		dueHeight uint64
		workerRaw types.AddrKey
		epoch     uint64
	}
	due := make([]dueAudit, 0, maxItems)
	iter, err := k.WorkerEpochAuditDueIndex.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	for ; iter.Valid(); iter.Next() {
		key, kErr := iter.Key()
		if kErr != nil {
			_ = iter.Close()
			return 0, kErr
		}
		if key.K1() > currentHeight {
			break
		}
		due = append(due, dueAudit{
			dueHeight: key.K1(),
			workerRaw: bytes.Clone(key.K2()),
			epoch:     key.K3(),
		})
		if uint64(len(due)) >= maxItems {
			break
		}
	}
	if err := iter.Close(); err != nil {
		return 0, err
	}

	var visited uint64
	for _, row := range due {
		visited++
		if err := k.WorkerEpochAuditDueIndex.Remove(ctx, collections.Join3(row.dueHeight, row.workerRaw, row.epoch)); err != nil {
			return visited, err
		}
		rec, gErr := k.WorkerEpochAudit.Get(ctx, collections.Join(row.workerRaw, row.epoch))
		if errors.Is(gErr, collections.ErrNotFound) {
			continue
		}
		if gErr != nil {
			return visited, gErr
		}
		if !rec.DrawEvaluated || !rec.AuditTriggered || rec.Finalized {
			continue
		}
		workerAddr, aErr := k.sessionAddressFromStore("worker_operator", row.workerRaw)
		if aErr != nil {
			return visited, aErr
		}
		allVerified := len(rec.OffsetVerified) > 0
		for _, v := range rec.OffsetVerified {
			if !v {
				allVerified = false
				break
			}
		}
		if allVerified {
			if _, fErr := k.FinalizeWorkerEpochAuditVerdict(ctx, workerAddr, row.epoch, true); fErr != nil {
				return visited, fErr
			}
			continue
		}
		rollingPeriod := row.epoch / DefaultRollingGraceEpochs
		if _, _, _, dErr := k.AdvanceWorkerEpochAuditDeadline(
			ctx,
			workerAddr,
			row.epoch,
			DefaultAnchorLateWindowBlocks,
			rollingPeriod,
			DefaultLateGraceFeeBps,
		); dErr != nil {
			return visited, dErr
		}
	}
	return visited, nil
}

// AdvanceWorkerEpochAuditDeadline enforces the ADR-0047 AnchorLateWindow one-time
// grace and 25% (2500 bps) deterrent slashing + Jail escalation:
//   - First miss within rolling window when anchorLateWindowBlocks > 0: enters
//     AnchorLateWindow, charges only a small minor late fee (no 25% slash, no Jail).
//   - Overdue past AnchorLateWindow (or repeat miss after grace used): forfeits
//     pending Worker-Epoch revenue and slashes 25% (2500 bps) + Jail!
func (k Keeper) AdvanceWorkerEpochAuditDeadline(
	ctx context.Context,
	workerOperator string,
	epoch uint64,
	anchorLateWindowBlocks uint64,
	rollingGracePeriod uint64,
	minorLateFeeBps uint64,
) (inLateGrace bool, deterrentSlashed bool, slashedBondMicro uint64, err error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return false, false, 0, err
	}
	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", workerOperator)
	if err != nil || canonicalWorker != workerOperator {
		return false, false, 0, fmt.Errorf("worker_operator_address must be canonical")
	}
	weKey := collections.Join(types.AddrKey(workerBytes), epoch)
	rec, err := k.WorkerEpochAudit.Get(ctx, weKey)
	if err != nil {
		return false, false, 0, err
	}
	if !rec.DrawEvaluated || !rec.AuditTriggered || rec.Finalized {
		return false, false, 0, nil
	}
	allVerified := len(rec.OffsetVerified) > 0
	for _, v := range rec.OffsetVerified {
		if !v {
			allVerified = false
			break
		}
	}
	if allVerified {
		return false, false, 0, nil
	}

	if !rec.InLateWindow {
		if height <= rec.OpeningDeadlineHeight {
			return false, false, 0, nil
		}
		if rec.OpeningDeadlineHeight > 0 {
			_ = k.WorkerEpochAuditDueIndex.Remove(ctx, collections.Join3(rec.OpeningDeadlineHeight+1, types.AddrKey(workerBytes), epoch))
		}
		graceKey := collections.Join(types.AddrKey(workerBytes), rollingGracePeriod)
		graceUsed, gErr := k.WorkerLateGraceUsed.Has(ctx, graceKey)
		if gErr != nil {
			return false, false, 0, gErr
		}
		if !graceUsed && anchorLateWindowBlocks > 0 {
			if err := k.WorkerLateGraceUsed.Set(ctx, graceKey); err != nil {
				return false, false, 0, err
			}
			if minorLateFeeBps == 0 {
				minorLateFeeBps = DefaultLateGraceFeeBps
			}
			lateFee := (rec.PendingRevenueMicro * minorLateFeeBps) / 10_000
			if lateFee == 0 && rec.PendingRevenueMicro > 0 {
				lateFee = 1
			}
			if lateFee > rec.PendingRevenueMicro {
				lateFee = rec.PendingRevenueMicro
			}
			if lateFee > 0 {
				if err := k.forfeitHeldFundsToTreasury(ctx, workerBytes, epoch, lateFee, height); err != nil {
					return false, false, 0, err
				}
				rec.PendingRevenueMicro -= lateFee
				rec.LateFeeDeductedMicro = lateFee
			}
			rec.InLateWindow = true
			rec.LateDeadlineHeight = height + anchorLateWindowBlocks
			if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
				return false, false, 0, err
			}
			if err := k.WorkerEpochAuditDueIndex.Set(ctx, collections.Join3(rec.LateDeadlineHeight+1, types.AddrKey(workerBytes), epoch)); err != nil {
				return false, false, 0, err
			}
			return true, false, 0, nil
		}
		// Grace already consumed or AnchorLateWindow disabled -> 25% deterrent slash + Jail!
		slashedAmt, slashErr := k.forfeitAndDeterrentSlashWorkerEpoch(ctx, canonicalWorker, workerBytes, epoch, &rec, "EPOCH_AUDIT_REFUSED", height)
		if slashErr != nil {
			return false, false, 0, slashErr
		}
		return false, true, slashedAmt, nil
	}

	// Currently inside AnchorLateWindow: check if LateDeadlineHeight expired.
	if height <= rec.LateDeadlineHeight {
		return true, false, 0, nil
	}
	if rec.LateDeadlineHeight > 0 {
		_ = k.WorkerEpochAuditDueIndex.Remove(ctx, collections.Join3(rec.LateDeadlineHeight+1, types.AddrKey(workerBytes), epoch))
	}
	slashedAmt, err := k.forfeitAndDeterrentSlashWorkerEpoch(ctx, canonicalWorker, workerBytes, epoch, &rec, "ANCHOR_LATE_WINDOW_EXPIRED", height)
	if err != nil {
		return false, false, 0, err
	}
	return false, true, slashedAmt, nil
}

// FinalizeWorkerEpochAuditVerdict concludes a triggered Worker-Epoch audit once
// verification completes:
//   - passed == true (requires all drawn MST2D work offsets verified): unlocks remaining pending revenue!
//   - passed == false (FAIL / OBJECTIVE_FAULT): forfeits pending revenue and triggers 25% Slashing + Jail!
func (k Keeper) FinalizeWorkerEpochAuditVerdict(
	ctx context.Context,
	workerOperator string,
	epoch uint64,
	passed bool,
) (slashedBondMicro uint64, err error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", workerOperator)
	if err != nil || canonicalWorker != workerOperator {
		return 0, fmt.Errorf("worker_operator_address must be canonical")
	}
	weKey := collections.Join(types.AddrKey(workerBytes), epoch)
	rec, err := k.WorkerEpochAudit.Get(ctx, weKey)
	if err != nil {
		return 0, err
	}
	if rec.Finalized {
		if passed && rec.Passed {
			return 0, nil
		}
		return 0, fmt.Errorf("worker %s epoch %d audit already finalized", canonicalWorker, epoch)
	}
	if rec.OpeningDeadlineHeight > 0 {
		_ = k.WorkerEpochAuditDueIndex.Remove(ctx, collections.Join3(rec.OpeningDeadlineHeight+1, types.AddrKey(workerBytes), epoch))
	}
	if rec.LateDeadlineHeight > 0 {
		_ = k.WorkerEpochAuditDueIndex.Remove(ctx, collections.Join3(rec.LateDeadlineHeight+1, types.AddrKey(workerBytes), epoch))
	}
	if passed {
		for i, ok := range rec.OffsetVerified {
			if !ok {
				return 0, fmt.Errorf("cannot finalize PASS: drawn work offset slot %d has no verified MST2D proof", i)
			}
		}
		payout := rec.PendingRevenueMicro
		rec.PendingRevenueMicro = 0
		rec.Finalized = true
		rec.Passed = true
		if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
			return 0, err
		}
		return 0, k.unlockWorkerEpochPendingEarnings(ctx, canonicalWorker, workerBytes, epoch, payout, height)
	}
	return k.forfeitAndDeterrentSlashWorkerEpoch(ctx, canonicalWorker, workerBytes, epoch, &rec, "VERIFICATION_FAIL_OBJECTIVE_FAULT", height)
}

func (k Keeper) unlockWorkerEpochPendingEarnings(ctx context.Context, canonicalWorker string, workerBytes []byte, epoch uint64, amountMicro uint64, height uint64) error {
	if amountMicro == 0 {
		return nil
	}
	coins, err := k.sessionCoins(ctx, amountMicro)
	if err != nil {
		return err
	}
	if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, types.ChallengeEffectModuleName, hubtypes.RewardsModuleName, coins); err != nil {
		return err
	}
	synSession := sha256.Sum256(append([]byte("ADR0047_EPOCH_SESSION"), workerBytes...))
	synTask := sha256.Sum256(append(append([]byte("ADR0047_EPOCH_PAYOUT"), workerBytes...), dispatch.Uint64(epoch)...))
	return k.hubKeeper.CreditTaskSettlementEarnings(ctx, synSession[:], synTask[:], []hubtypes.TaskEarningsCredit{{
		Beneficiary: canonicalWorker,
		Amount:      shared.NewAmount(amountMicro),
	}}, height)
}

func (k Keeper) forfeitHeldFundsToTreasury(ctx context.Context, workerBytes []byte, epoch uint64, amountMicro uint64, height uint64) error {
	if amountMicro == 0 {
		return nil
	}
	coins, err := k.sessionCoins(ctx, amountMicro)
	if err != nil {
		return err
	}
	if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, types.ChallengeEffectModuleName, hubtypes.TreasuryModuleName, coins); err != nil {
		return err
	}
	sourceID := sha256.Sum256(append(append([]byte("ADR0047_EPOCH_FORFEIT"), workerBytes...), dispatch.Uint64(epoch)...))
	return k.hubKeeper.CreditTaskMaintenance(ctx, sourceID[:], shared.NewAmount(amountMicro), height)
}

func (k Keeper) forfeitAndDeterrentSlashWorkerEpoch(
	ctx context.Context,
	canonicalWorker string,
	workerBytes []byte,
	epoch uint64,
	rec *internaltypes.WorkerEpochAuditRecord,
	reason string,
	height uint64,
) (uint64, error) {
	if rec.OpeningDeadlineHeight > 0 {
		_ = k.WorkerEpochAuditDueIndex.Remove(ctx, collections.Join3(rec.OpeningDeadlineHeight+1, types.AddrKey(workerBytes), epoch))
	}
	if rec.LateDeadlineHeight > 0 {
		_ = k.WorkerEpochAuditDueIndex.Remove(ctx, collections.Join3(rec.LateDeadlineHeight+1, types.AddrKey(workerBytes), epoch))
	}
	if rec.PendingRevenueMicro > 0 {
		if err := k.forfeitHeldFundsToTreasury(ctx, workerBytes, epoch, rec.PendingRevenueMicro, height); err != nil {
			return 0, err
		}
		rec.PendingRevenueMicro = 0
	}
	rec.Finalized = true
	rec.Passed = false
	weKey := collections.Join(types.AddrKey(workerBytes), epoch)
	if err := k.WorkerEpochAudit.Set(ctx, weKey, *rec); err != nil {
		return 0, err
	}
	evidence := sha256.Sum256(append(append([]byte("ADR0047_EPOCH_FAULT:"+reason), workerBytes...), dispatch.Uint64(epoch)...))
	slashed, _, err := k.applyADR0047DeterrentSlashAndJail(ctx, canonicalWorker, shared.DutyWorker, reason, evidence[:], height)
	return slashed, err
}

func (k Keeper) applyADR0047DeterrentSlashAndJail(
	ctx context.Context,
	operatorAddress string,
	duty shared.Duty,
	reason string,
	evidenceDigest []byte,
	height uint64,
) (uint64, bool, error) {
	if ext, ok := k.hubKeeper.(types.ADR0047HubKeeper); ok {
		return ext.ApplyADR0047Slash(
			ctx,
			operatorAddress,
			duty,
			uint32(dispatch.DefaultDeterrentSlashBps),
			true,
			reason,
			evidenceDigest,
			height,
		)
	}
	// Fallback for unit-test stubs that do not implement ADR0047HubKeeper.
	synSession := sha256.Sum256([]byte("ADR0047_FALLBACK_SESSION:" + reason))
	synTask := sha256.Sum256(append([]byte("ADR0047_FALLBACK_TASK:"+operatorAddress), evidenceDigest...))
	var ev32 [32]byte
	if len(evidenceDigest) == 32 {
		copy(ev32[:], evidenceDigest)
	} else {
		ev32 = sha256.Sum256(evidenceDigest)
	}
	state, err := k.hubKeeper.ApplyTaskRoleFault(ctx, hubtypes.TaskRoleFaultFact{
		SessionID:            synSession[:],
		TaskID:               synTask[:],
		OperatorAddress:      operatorAddress,
		Duty:                 duty,
		FaultType:            hubtypes.FaultTypeAnchorReject,
		ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
		EvidenceDigest:       ev32[:],
		SlashBps:             uint32(dispatch.DefaultDeterrentSlashBps),
		Height:               height,
	})
	if err != nil {
		return 0, false, err
	}
	return 0, state.JailDelta > 0, nil
}
