package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	// DefaultLateGraceFeeBps is the small administrative penalty (0.50% = 50 bps)
	// charged on a Worker's one-time late submission inside AnchorLateWindow,
	// in contrast to the 25% (2500 bps) deterrent slash + Jail on refusal or FAIL.
	DefaultLateGraceFeeBps uint64 = 50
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

// SettleDualSignedCumulativeVoucher settles a high-water DualSignedCumulativeVoucherV1:
//   - Enforces ACTIVE or 30-block DRAINING SubLeaseCert lifecycle and MaxCapMicro bound;
//   - Verifies dual compressed secp256k1 signatures (Nexus + Worker);
//   - Enforces exact 1:1 billing conservation via dispatch.AssertVoucherMSTConservation
//     (delta(CumulativeFeeMicro) == EpochMSTRoot.FeeMicro) and 2D work-token conservation;
//   - Deducts deltaFee from session escrow and moves it to pending Worker-Epoch custody
//     (task_challenge_effect) awaiting H+2 stratified audit resolution.
func (k Keeper) SettleDualSignedCumulativeVoucher(
	ctx context.Context,
	voucherProto types.DualSignedCumulativeVoucherV1,
) (uint64, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	voucher, err := voucherFromProto(voucherProto)
	if err != nil {
		return 0, err
	}
	if voucher.ChainID != sdkCtx.ChainID() {
		return 0, fmt.Errorf("voucher chain_id %q != %q", voucher.ChainID, sdkCtx.ChainID())
	}
	if voucher.LeafCount == 0 {
		return 0, fmt.Errorf("voucher leaf_count must be > 0")
	}

	nexusPub, err := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeBuilder, voucher.NexusOperator)
	if err != nil {
		return 0, fmt.Errorf("resolve nexus service key: %w", err)
	}
	workerPub, err := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeCortexNode, voucher.WorkerOperator)
	if err != nil {
		return 0, fmt.Errorf("resolve worker service key: %w", err)
	}
	if err := voucher.VerifyDual(nexusPub, workerPub); err != nil {
		return 0, err
	}

	allocKey := collections.Join(types.Hash32Key(voucher.SessionID[:]), types.Hash32Key(voucher.SubLeaseDigest[:]))
	allocRec, err := k.SubLeaseAllocation.Get(ctx, allocKey)
	if err != nil {
		return 0, fmt.Errorf("sublease allocation not found: %w", err)
	}
	alloc, err := k.subLeaseAllocToDispatch(allocRec)
	if err != nil {
		return 0, err
	}
	if alloc.NexusOperator != voucher.NexusOperator {
		return 0, fmt.Errorf("voucher nexus %s != sublease nexus %s", voucher.NexusOperator, alloc.NexusOperator)
	}
	if voucher.Epoch < allocRec.EpochStart || voucher.Epoch > allocRec.EpochEnd {
		return 0, fmt.Errorf("voucher epoch %d outside sublease window [%d, %d]", voucher.Epoch, allocRec.EpochStart, allocRec.EpochEnd)
	}

	// Permit ACTIVE or 30-block DRAINING; reject RELEASED!
	if alloc.StatusAtHeight(height) == dispatch.SubLeaseStatusReleased {
		return 0, fmt.Errorf("sublease %x is RELEASED past 30-block DRAINING freeze", voucher.SubLeaseDigest)
	}

	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", voucher.WorkerOperator)
	if err != nil || canonicalWorker != voucher.WorkerOperator {
		return 0, fmt.Errorf("worker_operator_address must be canonical")
	}
	chanKey := collections.Join3(types.Hash32Key(voucher.SubLeaseDigest[:]), types.AddrKey(workerBytes), voucher.Epoch)
	var cursor internaltypes.VoucherChannelCursorRecord
	if existing, curErr := k.VoucherChannelCursor.Get(ctx, chanKey); curErr == nil {
		cursor = existing
	} else if !errors.Is(curErr, collections.ErrNotFound) {
		return 0, curErr
	}

	if voucher.VoucherSeq <= cursor.LastVoucherSeq {
		return 0, fmt.Errorf("voucher_seq must strictly increase: got %d <= %d", voucher.VoucherSeq, cursor.LastVoucherSeq)
	}

	// Enforce 1:1 2D MST fee conservation invariant!
	if err := dispatch.AssertVoucherMSTConservation(cursor.SettledFeeMicro, voucher.CumulativeFeeMicro, voucher.EpochMSTRoot.FeeMicro); err != nil {
		return 0, err
	}
	if voucher.CumulativeAuditWorkTokens < cursor.SettledAuditWorkTokens {
		return 0, fmt.Errorf("cumulative_audit_work_tokens regressed")
	}
	deltaFee := voucher.CumulativeFeeMicro - cursor.SettledFeeMicro
	deltaWork := voucher.CumulativeAuditWorkTokens - cursor.SettledAuditWorkTokens
	if deltaWork != voucher.EpochMSTRoot.AuditWorkTokens {
		return 0, fmt.Errorf("voucher audit_work_tokens delta %d != epoch_mst_root.audit_work_tokens %d",
			deltaWork, voucher.EpochMSTRoot.AuditWorkTokens)
	}

	nextAllocSettled, err := dispatch.CheckedAddUint64(allocRec.SettledMicro, deltaFee)
	if err != nil || nextAllocSettled > allocRec.MaxCapMicro {
		return 0, fmt.Errorf("voucher settlement %d exceeds sublease max_cap_micro %d", nextAllocSettled, allocRec.MaxCapMicro)
	}

	// Debit session escrow and move deltaFee into pending Worker-Epoch custody (task_challenge_effect).
	if deltaFee > 0 {
		if err := k.debitSessionEscrowForADR0047(ctx, voucher.SessionID[:], deltaFee, allocRec.AuthorizedBySessionKey, height); err != nil {
			return 0, err
		}
		coins, err := k.sessionCoins(ctx, deltaFee)
		if err != nil {
			return 0, err
		}
		if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, shared.TaskEscrowModuleName, types.ChallengeEffectModuleName, coins); err != nil {
			return 0, err
		}
	}

	allocRec.SettledMicro = nextAllocSettled
	if err := k.SubLeaseAllocation.Set(ctx, allocKey, allocRec); err != nil {
		return 0, err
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
		return 0, err
	}

	// Update Worker-Epoch stratified audit accumulator.
	weKey := collections.Join(types.AddrKey(workerBytes), voucher.Epoch)
	var auditRec internaltypes.WorkerEpochAuditRecord
	if existingAudit, aErr := k.WorkerEpochAudit.Get(ctx, weKey); aErr == nil {
		if existingAudit.DrawEvaluated {
			return 0, fmt.Errorf("worker %s epoch %d audit already evaluated; no further vouchers accepted", canonicalWorker, voucher.Epoch)
		}
		auditRec = existingAudit
	} else if !errors.Is(aErr, collections.ErrNotFound) {
		return 0, aErr
	} else {
		auditRec = internaltypes.WorkerEpochAuditRecord{
			WorkerOperator: workerBytes,
			Epoch:          voucher.Epoch,
		}
	}
	nextRev, err := dispatch.CheckedAddUint64(auditRec.PendingRevenueMicro, deltaFee)
	if err != nil {
		return 0, err
	}
	// When a single Worker-Epoch aggregates across one or multiple vouchers, store the latest
	// committed 2D MST root when matching total work/fee, or accumulate exact 2D totals.
	nextWork, err := dispatch.CheckedAddUint64(auditRec.TotalAuditWorkTokens, deltaWork)
	if err != nil {
		return 0, err
	}
	auditRec.PendingRevenueMicro = nextRev
	auditRec.TotalAuditWorkTokens = nextWork
	auditRec.EpochMstRootHash = voucher.EpochMSTRoot.Hash[:]
	auditRec.EpochMstFeeMicro = voucher.EpochMSTRoot.FeeMicro
	auditRec.LeafCount = voucher.LeafCount
	if err := k.WorkerEpochAudit.Set(ctx, weKey, auditRec); err != nil {
		return 0, err
	}
	return deltaFee, nil
}

// EvaluateWorkerEpochStratifiedAudit runs the H+2 Worker-Epoch stratified sampler:
//   - Rate: dispatch.ComputeStratifiedAuditRateBps(deltaRev, lockedBond, gamma=3/1, slash=2500 bps, floor=10 bps)
//   - Draw: dispatch.DrawStratifiedWorkOffsets(..., sampleCount=2) over audit_work_tokens
//   - If NOT triggered: immediately unlocks 100% of pending Worker-Epoch earnings to Hub Rewards!
//   - If triggered: records the k=2 audit_work_tokens offsets and sets OpeningDeadlineHeight.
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
		rec.Finalized = true
		rec.Passed = true
		if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
			return false, 0, nil, err
		}
		if err := k.unlockWorkerEpochPendingEarnings(ctx, canonicalWorker, workerBytes, epoch, rec.PendingRevenueMicro, height); err != nil {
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
	return true, rateBps, offsets, nil
}

// SubmitWorkerEpochWorkOffsetProof verifies a 2D Merkle-Sum Tree work-offset selection
// proof (and optional SubStreamSegmentHeader chain) for drawn offsetSlot in [0, k).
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

	steps, err := mstProofFromProto(proofSteps)
	if err != nil {
		return 0, err
	}
	var rootHash [32]byte
	copy(rootHash[:], rec.EpochMstRootHash)
	root := dispatch.MSTNode2D{
		Hash:            rootHash,
		FeeMicro:        rec.EpochMstFeeMicro,
		AuditWorkTokens: rec.TotalAuditWorkTokens,
	}
	targetOffset := rec.DrawnWorkOffsets[offsetSlot]
	ok, localTokenOffset := dispatch.VerifyMST2DWorkSelectionProof(
		dispatch.DomainMST2DV1,
		root,
		leaf,
		leafIndex,
		rec.LeafCount,
		targetOffset,
		steps,
	)
	if !ok {
		return 0, fmt.Errorf("VerifyMST2DWorkSelectionProof failed for work offset %d", targetOffset)
	}

	rec.OffsetVerified[offsetSlot] = true
	if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
		return 0, err
	}
	return localTokenOffset, nil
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
		return 0, fmt.Errorf("worker %s epoch %d audit already finalized", canonicalWorker, epoch)
	}
	if passed {
		for i, ok := range rec.OffsetVerified {
			if !ok {
				return 0, fmt.Errorf("cannot finalize PASS: drawn work offset slot %d has no verified MST2D proof", i)
			}
		}
		rec.Finalized = true
		rec.Passed = true
		if err := k.WorkerEpochAudit.Set(ctx, weKey, rec); err != nil {
			return 0, err
		}
		return 0, k.unlockWorkerEpochPendingEarnings(ctx, canonicalWorker, workerBytes, epoch, rec.PendingRevenueMicro, height)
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
