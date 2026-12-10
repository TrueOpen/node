package keeper

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

func (m *msgServer) requireCanonicalSubmitter(field, addr string) ([]byte, string, error) {
	raw, canonical, err := m.k.canonicalAddress(field, addr)
	if err != nil || canonical != addr {
		return nil, "", errorsmod.Wrapf(types.ErrInvalidUserAddress, "%s must be a canonical Bech32 address", field)
	}
	return raw, canonical, nil
}

func (m *msgServer) recoverSubLeaseSignerPubKey(ctx context.Context, certProto types.SubLeaseCertV1) ([]byte, error) {
	cert, err := subLeaseCertFromProto(certProto)
	if err != nil {
		return nil, err
	}
	if len(cert.SessionSig) != dispatch.SignatureSize {
		return nil, fmt.Errorf("sublease session_signature must be %d bytes, got %d", dispatch.SignatureSize, len(cert.SessionSig))
	}
	digest, err := cert.Digest()
	if err != nil {
		return nil, err
	}
	stream, err := m.k.ReadStream(ctx, cert.SessionID[:])
	if err != nil {
		return nil, fmt.Errorf("load session stream: %w", err)
	}
	ownerBytes, err := m.k.sessionAddressToStore("session owner", stream.OwnerUserAddress)
	if err != nil {
		return nil, err
	}
	sessionKeyBytes := stream.GetSessionKey()

	for _, recV := range []byte{27, 28} {
		sig65 := make([]byte, shared.RecoverableSecp256k1SignatureBytes)
		copy(sig65[:dispatch.SignatureSize], cert.SessionSig)
		sig65[dispatch.SignatureSize] = recV
		recovered, recErr := shared.RecoverSecp256k1Signer(digest[:], sig65)
		if recErr != nil {
			continue
		}
		if bytes.Equal(recovered.Address, ownerBytes) ||
			(stream.XSessionKey != nil && bytes.Equal(recovered.Address, sessionKeyBytes)) {
			return recovered.PublicKey, nil
		}
	}
	return nil, types.ErrSessionKeyInvalid.Wrap("sublease signature recovers neither session owner nor registered session_key")
}

// 1. RegisterSubLeaseCert registers a 2-Epoch (120s) rolling SubLeaseCert for a custodial or x/shield session.
func (m *msgServer) RegisterSubLeaseCert(ctx context.Context, req *types.MsgRegisterSubLeaseCert) (*types.MsgRegisterSubLeaseCertResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	if _, _, err := m.requireCanonicalSubmitter("submitter_address", req.SubmitterAddress); err != nil {
		return nil, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	sessionPubCompressed, err := m.recoverSubLeaseSignerPubKey(wrapped, req.Cert)
	if err != nil {
		return nil, err
	}
	digest, alloc, err := m.k.RegisterSubLeaseCert(wrapped, req.Cert, sessionPubCompressed)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_sublease_registered",
		sdk.NewAttribute("submitter", req.SubmitterAddress),
		sdk.NewAttribute("session_id", hex.EncodeToString(req.Cert.SessionId)),
		sdk.NewAttribute("sub_lease_digest", hex.EncodeToString(digest[:])),
		sdk.NewAttribute("nexus_operator", alloc.NexusOperator),
		sdk.NewAttribute("sub_lease_seq", strconv.FormatUint(req.Cert.SubLeaseSeq, 10)),
		sdk.NewAttribute("max_cap_micro", strconv.FormatUint(alloc.MaxCapMicro, 10)),
	))
	commit()
	return &types.MsgRegisterSubLeaseCertResponse{
		SubLeaseDigest: append([]byte(nil), digest[:]...),
	}, nil
}

// 2. TriggerSubLeaseTakeover places an active SubLeaseCert into a 30-block DRAINING freeze.
func (m *msgServer) TriggerSubLeaseTakeover(ctx context.Context, req *types.MsgTriggerSubLeaseTakeover) (*types.MsgTriggerSubLeaseTakeoverResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	submitterBytes, canonicalSubmitter, err := m.requireCanonicalSubmitter("submitter_address", req.SubmitterAddress)
	if err != nil {
		return nil, err
	}
	if len(req.SessionId) != types.Hash32Len || len(req.SubLeaseDigest) != types.Hash32Len {
		return nil, fmt.Errorf("session_id and sub_lease_digest must be 32 bytes")
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)
	height, err := currentBlockHeight(wrapped)
	if err != nil {
		return nil, err
	}

	stream, err := m.k.ReadStream(wrapped, req.SessionId)
	if err != nil {
		return nil, fmt.Errorf("load session stream: %w", err)
	}
	allocKey := collections.Join(types.Hash32Key(req.SessionId), types.Hash32Key(req.SubLeaseDigest))
	allocRec, err := m.k.SubLeaseAllocation.Get(wrapped, allocKey)
	if err != nil {
		return nil, fmt.Errorf("sublease allocation not found: %w", err)
	}
	if allocRec.TakeoverHeight != 0 {
		return nil, fmt.Errorf("sublease %x is already draining since takeover_height %d", req.SubLeaseDigest, allocRec.TakeoverHeight)
	}

	isOwner := canonicalSubmitter == stream.OwnerUserAddress
	isActiveSessionKey := stream.XSessionKey != nil &&
		bytes.Equal(submitterBytes, stream.GetSessionKey()) &&
		height >= stream.SessionKeySetHeight &&
		height <= stream.SessionKeyExpiryHeight
	isBoundNexus := bytes.Equal(submitterBytes, allocRec.NexusOperator)
	isActiveBuilder := false
	if m.k.verifyActiveBuilderAuthority(wrapped, canonicalSubmitter) == nil {
		if set, bErr := m.k.hubKeeper.GetBuilderSetForHeight(cacheCtx, height); bErr == nil && len(set.ActiveBuilders) > 0 {
			for _, ab := range set.ActiveBuilders {
				if ab == canonicalSubmitter {
					isActiveBuilder = true
					break
				}
			}
		} else {
			isActiveBuilder = true
		}
	}
	if !isOwner && !isActiveSessionKey && !isBoundNexus && !isActiveBuilder {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress, "submitter %s is unauthorized to trigger takeover on session %x", canonicalSubmitter, req.SessionId)
	}

	allocRec.TakeoverHeight = height
	if err := m.k.SubLeaseAllocation.Set(wrapped, allocKey, allocRec); err != nil {
		return nil, err
	}
	if isActiveBuilder && !isBoundNexus && stream.BoundBuilder != canonicalSubmitter {
		prev := stream
		stream.BoundBuilder = canonicalSubmitter
		stream.BoundChangeHeight = height
		stream.LastActiveHeight = height
		if err := m.k.replaceStreamState(wrapped, prev, stream); err != nil {
			return nil, err
		}
	}

	unlockHeight := height + dispatch.SubLeaseDrainingBlocks
	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_sublease_takeover_triggered",
		sdk.NewAttribute("submitter", canonicalSubmitter),
		sdk.NewAttribute("session_id", hex.EncodeToString(req.SessionId)),
		sdk.NewAttribute("sub_lease_digest", hex.EncodeToString(req.SubLeaseDigest)),
		sdk.NewAttribute("takeover_height", strconv.FormatUint(height, 10)),
		sdk.NewAttribute("unlock_height", strconv.FormatUint(unlockHeight, 10)),
	))
	commit()
	return &types.MsgTriggerSubLeaseTakeoverResponse{
		TakeoverHeight: height,
		UnlockHeight:   unlockHeight,
	}, nil
}

// 3. ClaimPreDispatchTicket claims Worker compensation for an in-flight PreDispatchTicket.
func (m *msgServer) ClaimPreDispatchTicket(ctx context.Context, req *types.MsgClaimPreDispatchTicket) (*types.MsgClaimPreDispatchTicketResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalWorker, err := m.requireCanonicalSubmitter("worker_operator_address", req.WorkerOperatorAddress)
	if err != nil {
		return nil, err
	}
	if canonicalWorker != req.Ticket.WorkerOperatorAddress {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress, "signer %s != ticket worker %s", canonicalWorker, req.Ticket.WorkerOperatorAddress)
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	ticketDigest, err := m.k.ClaimPreDispatchTicket(wrapped, req.Ticket, req.ActualFeeMicro)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_predispatch_ticket_claimed",
		sdk.NewAttribute("worker", canonicalWorker),
		sdk.NewAttribute("ticket_digest", hex.EncodeToString(ticketDigest[:])),
		sdk.NewAttribute("session_id", hex.EncodeToString(req.Ticket.SessionId)),
		sdk.NewAttribute("sub_lease_digest", hex.EncodeToString(req.Ticket.SubLeaseDigest)),
		sdk.NewAttribute("settled_fee_micro", strconv.FormatUint(req.ActualFeeMicro, 10)),
	))
	commit()
	return &types.MsgClaimPreDispatchTicketResponse{
		SettledFeeMicro: req.ActualFeeMicro,
	}, nil
}

// 4. SettleCumulativeVoucher settles a DualSignedCumulativeVoucherV1 bound 1:1 to an Epoch 2D MST root.
func (m *msgServer) SettleCumulativeVoucher(ctx context.Context, req *types.MsgSettleCumulativeVoucher) (*types.MsgSettleCumulativeVoucherResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalSubmitter, err := m.requireCanonicalSubmitter("submitter_address", req.SubmitterAddress)
	if err != nil {
		return nil, err
	}
	if canonicalSubmitter != req.Voucher.WorkerOperatorAddress && canonicalSubmitter != req.Voucher.NexusOperatorAddress {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress,
			"submitter %s must match voucher worker %s or nexus %s",
			canonicalSubmitter, req.Voucher.WorkerOperatorAddress, req.Voucher.NexusOperatorAddress)
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	deltaFee, deltaWork, err := m.k.settleDualSignedCumulativeVoucherWithWork(wrapped, req.Voucher)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_cumulative_voucher_settled",
		sdk.NewAttribute("submitter", canonicalSubmitter),
		sdk.NewAttribute("worker", req.Voucher.WorkerOperatorAddress),
		sdk.NewAttribute("nexus", req.Voucher.NexusOperatorAddress),
		sdk.NewAttribute("session_id", hex.EncodeToString(req.Voucher.SessionId)),
		sdk.NewAttribute("sub_lease_digest", hex.EncodeToString(req.Voucher.SubLeaseDigest)),
		sdk.NewAttribute("epoch", strconv.FormatUint(req.Voucher.Epoch, 10)),
		sdk.NewAttribute("voucher_seq", strconv.FormatUint(req.Voucher.VoucherSeq, 10)),
		sdk.NewAttribute("delta_fee_micro", strconv.FormatUint(deltaFee, 10)),
		sdk.NewAttribute("delta_audit_work_tokens", strconv.FormatUint(deltaWork, 10)),
	))
	commit()
	return &types.MsgSettleCumulativeVoucherResponse{
		DeltaFeeMicro:        deltaFee,
		DeltaAuditWorkTokens: deltaWork,
	}, nil
}

// 5. SubmitEpochWorkOffsetProof submits the two-layer WorkerEpochForest + session 2D MST work-offset proof.
func (m *msgServer) SubmitEpochWorkOffsetProof(ctx context.Context, req *types.MsgSubmitEpochWorkOffsetProof) (*types.MsgSubmitEpochWorkOffsetProofResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalWorker, err := m.requireCanonicalSubmitter("worker_operator_address", req.WorkerOperatorAddress)
	if err != nil {
		return nil, err
	}
	if len(req.SegmentChain) == 0 {
		return nil, fmt.Errorf("segment_chain must contain at least the selected segment header")
	}
	if int(req.SelectedSegmentPos) >= len(req.SegmentChain) {
		return nil, fmt.Errorf("selected_segment_pos %d out of range [0, %d)", req.SelectedSegmentPos, len(req.SegmentChain))
	}
	selectedHdr, err := segmentHeaderFromProto(req.SegmentChain[req.SelectedSegmentPos])
	if err != nil {
		return nil, fmt.Errorf("selected segment header: %w", err)
	}
	segLeaf := selectedHdr.ToMSTLeaf()

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	localWorkOffset, err := m.k.SubmitWorkerEpochForestWorkOffsetProof(
		wrapped,
		canonicalWorker,
		req.Epoch,
		int(req.SampleIndex),
		req.ForestIndex,
		req.ForestCount,
		req.ForestProof,
		req.VoucherMstRootHash,
		segLeaf,
		req.LeafIndex,
		req.LeafCount,
		req.MstProof,
		req.SegmentChain,
	)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_epoch_work_offset_proof_verified",
		sdk.NewAttribute("worker", canonicalWorker),
		sdk.NewAttribute("epoch", strconv.FormatUint(req.Epoch, 10)),
		sdk.NewAttribute("sample_index", strconv.FormatUint(uint64(req.SampleIndex), 10)),
		sdk.NewAttribute("forest_index", strconv.FormatUint(req.ForestIndex, 10)),
		sdk.NewAttribute("leaf_index", strconv.FormatUint(req.LeafIndex, 10)),
		sdk.NewAttribute("local_work_offset", strconv.FormatUint(localWorkOffset, 10)),
	))
	commit()
	return &types.MsgSubmitEpochWorkOffsetProofResponse{
		LocalWorkOffset: localWorkOffset,
	}, nil
}

// 6. AnchorGlobalMicrobatch submits a 2s global microbatch root from the rotating M=5 committee.
func (m *msgServer) AnchorGlobalMicrobatch(ctx context.Context, req *types.MsgAnchorGlobalMicrobatch) (*types.MsgAnchorGlobalMicrobatchResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalAgg, err := m.requireCanonicalSubmitter("aggregator_operator_address", req.AggregatorOperatorAddress)
	if err != nil {
		return nil, err
	}
	if canonicalAgg != req.Anchor.AggregatorOperatorAddress {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress,
			"signer %s != anchor aggregator_operator_address %s", canonicalAgg, req.Anchor.AggregatorOperatorAddress)
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	appliedShards, err := m.k.AnchorGlobalMicrobatch(wrapped, req.Anchor)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_global_microbatch_anchored",
		sdk.NewAttribute("aggregator", canonicalAgg),
		sdk.NewAttribute("global_seq", strconv.FormatUint(req.Anchor.GlobalSeq, 10)),
		sdk.NewAttribute("anchored_shard_count", strconv.Itoa(appliedShards)),
		sdk.NewAttribute("global_mst_root", hex.EncodeToString(req.Anchor.GlobalMstRoot.Hash)),
	))
	commit()
	return &types.MsgAnchorGlobalMicrobatchResponse{
		AnchoredShardCount: uint64(appliedShards),
	}, nil
}

// 7. AnchorShardMicrobatchRange submits 1..4 consecutive shard microbatches via the 3s direct escape hatch.
func (m *msgServer) AnchorShardMicrobatchRange(ctx context.Context, req *types.MsgAnchorShardMicrobatchRange) (*types.MsgAnchorShardMicrobatchRangeResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalNexus, err := m.requireCanonicalSubmitter("nexus_operator_address", req.NexusOperatorAddress)
	if err != nil {
		return nil, err
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	applied, finalAcc, err := m.k.AnchorShardMicrobatchRange(wrapped, types.ShardMicrobatchRangeBundleV1{
		NexusOperatorAddress: canonicalNexus,
		Headers:              req.Headers,
	})
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_shard_microbatch_range_anchored",
		sdk.NewAttribute("nexus", canonicalNexus),
		sdk.NewAttribute("applied_count", strconv.Itoa(len(applied))),
		sdk.NewAttribute("final_chain_acc", hex.EncodeToString(finalAcc[:])),
	))
	commit()
	return &types.MsgAnchorShardMicrobatchRangeResponse{
		AppliedCount:  uint64(len(applied)),
		FinalChainAcc: append([]byte(nil), finalAcc[:]...),
	}, nil
}

// 8. ExpireTaskOnChainHalt triggers a zero-fault bidirectional refund strictly when CometBFT halted >20,000 ms.
func (m *msgServer) ExpireTaskOnChainHalt(ctx context.Context, req *types.MsgExpireTaskOnChainHalt) (*types.MsgExpireTaskOnChainHaltResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	submitterBytes, canonicalSubmitter, err := m.requireCanonicalSubmitter("submitter_address", req.SubmitterAddress)
	if err != nil {
		return nil, err
	}
	if len(req.TaskId) != types.Hash32Len {
		return nil, fmt.Errorf("task_id must be 32 bytes")
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	taskKey := types.NewTaskKey(req.TaskId)
	core, err := m.k.TaskCore.Get(wrapped, taskKey)
	if err != nil {
		return nil, fmt.Errorf("task %x not found: %w", req.TaskId, err)
	}

	authorized := canonicalSubmitter == core.UserAddress
	if !authorized {
		if stream, sErr := m.k.ReadStream(wrapped, core.SessionId); sErr == nil {
			if stream.BoundBuilder == canonicalSubmitter ||
				(stream.XSessionKey != nil && bytes.Equal(submitterBytes, stream.GetSessionKey())) {
				authorized = true
			}
		}
	}
	if !authorized {
		if assign, aErr := m.k.ReadTaskAssignment(wrapped, taskKey); aErr == nil && assign.WinnerWorker == canonicalSubmitter {
			authorized = true
		}
	}
	if !authorized {
		if sel, bErr := m.k.GetTaskBuilderSelection(wrapped, taskKey); bErr == nil {
			for _, b := range sel.SelectedTaskBuilders {
				if b == canonicalSubmitter {
					authorized = true
					break
				}
			}
		}
	}
	if !authorized {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress, "submitter %s is not a party to task %x", canonicalSubmitter, req.TaskId)
	}

	prevMs, curMs, err := m.k.ResolveBlockConsensusTimestampsMs(wrapped)
	if err != nil {
		return nil, err
	}
	if prevMs <= 0 {
		return nil, fmt.Errorf("%w: no prior block consensus timestamp recorded", ErrChainNotHalted)
	}

	refundedMicro, terminalStatus, err := m.k.ExpireTaskOnChainHalt(wrapped, req.TaskId, prevMs, curMs)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_task_expired_chain_halt",
		sdk.NewAttribute("submitter", canonicalSubmitter),
		sdk.NewAttribute("task_id", hex.EncodeToString(req.TaskId)),
		sdk.NewAttribute("refunded_micro", strconv.FormatUint(refundedMicro, 10)),
		sdk.NewAttribute("terminal_status", terminalStatus),
		sdk.NewAttribute("block_delta_ms", strconv.FormatInt(curMs-prevMs, 10)),
	))
	commit()
	return &types.MsgExpireTaskOnChainHaltResponse{
		RefundedMicro: refundedMicro,
	}, nil
}

// 9. CommitKeyCommittingOpening records the Worker's KC_tag and 5-party wraps for an H+2 sampled segment.
func (m *msgServer) CommitKeyCommittingOpening(ctx context.Context, req *types.MsgCommitKeyCommittingOpening) (*types.MsgCommitKeyCommittingOpeningResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalWorker, err := m.requireCanonicalSubmitter("worker_operator_address", req.WorkerOperatorAddress)
	if err != nil {
		return nil, err
	}
	if len(req.Header.TaskId) != types.Hash32Len || len(req.Header.SegmentDigest) != types.Hash32Len {
		return nil, fmt.Errorf("opening header requires 32-byte task_id and segment_digest")
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	var tid, sd [32]byte
	copy(tid[:], req.Header.TaskId)
	copy(sd[:], req.Header.SegmentDigest)
	view, _, err := m.k.GetFivePartySegmentAudit(wrapped, tid, sd)
	if err != nil {
		return nil, err
	}
	if canonicalWorker != view.WorkerOperator {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress,
			"signer %s != audited segment worker %s", canonicalWorker, view.WorkerOperator)
	}
	if err := m.k.CommitKeyCommittingOpeningHeader(wrapped, req.Header); err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_key_committing_opening_committed",
		sdk.NewAttribute("worker", canonicalWorker),
		sdk.NewAttribute("task_id", hex.EncodeToString(req.Header.TaskId)),
		sdk.NewAttribute("segment_digest", hex.EncodeToString(req.Header.SegmentDigest)),
		sdk.NewAttribute("kc_tag", hex.EncodeToString(req.Header.KcTag)),
	))
	commit()
	return &types.MsgCommitKeyCommittingOpeningResponse{}, nil
}

// 10. SubmitOpeningDAReceipt submits >= 2/3 staked Panel custody signatures discharging Worker timeout liability.
func (m *msgServer) SubmitOpeningDAReceipt(ctx context.Context, req *types.MsgSubmitOpeningDAReceipt) (*types.MsgSubmitOpeningDAReceiptResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalSubmitter, err := m.requireCanonicalSubmitter("submitter_address", req.SubmitterAddress)
	if err != nil {
		return nil, err
	}
	if len(req.Receipt.TaskId) != types.Hash32Len || len(req.Receipt.SegmentDigest) != types.Hash32Len {
		return nil, fmt.Errorf("opening DA receipt requires 32-byte task_id and segment_digest")
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	var tid, sd [32]byte
	copy(tid[:], req.Receipt.TaskId)
	copy(sd[:], req.Receipt.SegmentDigest)
	view, _, err := m.k.GetFivePartySegmentAudit(wrapped, tid, sd)
	if err != nil {
		return nil, err
	}
	authorized := canonicalSubmitter == view.WorkerOperator
	for _, partyOp := range view.PartyOperators {
		if canonicalSubmitter == partyOp {
			authorized = true
			break
		}
	}
	if !authorized {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress,
			"submitter %s is neither segment worker nor a drawn 5-party member", canonicalSubmitter)
	}

	if err := m.k.RecordOpeningDAReceipt(wrapped, req.Receipt); err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_opening_da_receipt_recorded",
		sdk.NewAttribute("submitter", canonicalSubmitter),
		sdk.NewAttribute("task_id", hex.EncodeToString(req.Receipt.TaskId)),
		sdk.NewAttribute("segment_digest", hex.EncodeToString(req.Receipt.SegmentDigest)),
		sdk.NewAttribute("worker_liability_discharged", "true"),
	))
	commit()
	return &types.MsgSubmitOpeningDAReceiptResponse{
		WorkerLiabilityDischarged: true,
	}, nil
}

// 11. SubmitProverCustodyAck records an explicit Prover custody receipt over an encrypted opening blob.
func (m *msgServer) SubmitProverCustodyAck(ctx context.Context, req *types.MsgSubmitProverCustodyAck) (*types.MsgSubmitProverCustodyAckResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalProver, err := m.requireCanonicalSubmitter("prover_operator_address", req.ProverOperatorAddress)
	if err != nil {
		return nil, err
	}
	if len(req.TaskId) != types.Hash32Len || len(req.SegmentDigest) != types.Hash32Len ||
		len(req.CiphertextSha256) != types.Hash32Len || len(req.KcTag) != types.Hash32Len {
		return nil, fmt.Errorf("prover custody ack requires 32-byte task_id, segment_digest, ciphertext_sha256, and kc_tag")
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	var tid, sd, csha, kct [32]byte
	copy(tid[:], req.TaskId)
	copy(sd[:], req.SegmentDigest)
	copy(csha[:], req.CiphertextSha256)
	copy(kct[:], req.KcTag)

	view, _, err := m.k.GetFivePartySegmentAudit(wrapped, tid, sd)
	if err != nil {
		return nil, err
	}
	expectedIdx := dispatch.PartyIndexPrimaryProv
	if req.IsBackupProver {
		expectedIdx = dispatch.PartyIndexBackupProv
	}
	if canonicalProver != view.PartyOperators[expectedIdx] {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress,
			"signer %s != drawn prover[%d] (%s)", canonicalProver, expectedIdx, view.PartyOperators[expectedIdx])
	}

	if err := m.k.RecordProverCustodyAck(wrapped, dispatch.ProverCustodyAck{
		ChainID:          sdkCtx.ChainID(),
		TaskID:           tid,
		SegmentDigest:    sd,
		CiphertextSHA256: csha,
		KCTag:            kct,
		IsBackupProver:   req.IsBackupProver,
		ProverSig:        bytes.Clone(req.ProverSignature),
	}); err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_prover_custody_ack_recorded",
		sdk.NewAttribute("prover", canonicalProver),
		sdk.NewAttribute("task_id", hex.EncodeToString(req.TaskId)),
		sdk.NewAttribute("segment_digest", hex.EncodeToString(req.SegmentDigest)),
		sdk.NewAttribute("is_backup_prover", strconv.FormatBool(req.IsBackupProver)),
	))
	commit()
	return &types.MsgSubmitProverCustodyAckResponse{}, nil
}

// 12. SubmitDLEQFaultProof submits a 96-byte Chaum-Pedersen DLEQ decryption fault proof against a Worker.
func (m *msgServer) SubmitDLEQFaultProof(ctx context.Context, req *types.MsgSubmitDLEQFaultProof) (*types.MsgSubmitDLEQFaultProofResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalReporter, err := m.requireCanonicalSubmitter("reporter_operator_address", req.ReporterOperatorAddress)
	if err != nil {
		return nil, err
	}
	if req.Report.ReporterOperatorAddress != "" && req.Report.ReporterOperatorAddress != canonicalReporter {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress,
			"signer %s != report.reporter_operator_address %s", canonicalReporter, req.Report.ReporterOperatorAddress)
	}
	report := req.Report
	report.ReporterOperatorAddress = canonicalReporter

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	slashedMicro, err := m.k.AdjudicateDLEQDecryptionFaultHeaderOnly(wrapped, report)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_dleq_fault_proof_adjudicated",
		sdk.NewAttribute("reporter", canonicalReporter),
		sdk.NewAttribute("task_id", hex.EncodeToString(report.TaskId)),
		sdk.NewAttribute("segment_digest", hex.EncodeToString(report.SegmentDigest)),
		sdk.NewAttribute("party_index", strconv.FormatUint(uint64(report.PartyIndex), 10)),
		sdk.NewAttribute("slashed_micro", strconv.FormatUint(slashedMicro, 10)),
	))
	commit()
	return &types.MsgSubmitDLEQFaultProofResponse{
		SlashedMicro: slashedMicro,
	}, nil
}

// 13. ReportMalformedOpening wakes the H+2 Panel to adjudicate a malformed opening blob via <0.5s CPU check.
func (m *msgServer) ReportMalformedOpening(ctx context.Context, req *types.MsgReportMalformedOpening) (*types.MsgReportMalformedOpeningResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalProver, err := m.requireCanonicalSubmitter("prover_operator_address", req.ProverOperatorAddress)
	if err != nil {
		return nil, err
	}
	if req.Report.ProverOperatorAddress != "" && req.Report.ProverOperatorAddress != canonicalProver {
		return nil, errorsmod.Wrapf(types.ErrInvalidUserAddress,
			"signer %s != report.prover_operator_address %s", canonicalProver, req.Report.ProverOperatorAddress)
	}
	report := req.Report
	report.ProverOperatorAddress = canonicalProver

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	if err := m.k.ReportMalformedOpening(wrapped, report); err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_malformed_opening_reported",
		sdk.NewAttribute("prover", canonicalProver),
		sdk.NewAttribute("task_id", hex.EncodeToString(report.TaskId)),
		sdk.NewAttribute("segment_digest", hex.EncodeToString(report.SegmentDigest)),
		sdk.NewAttribute("fault_offset", strconv.FormatUint(report.FaultOffset, 10)),
		sdk.NewAttribute("fault_exit_code", strconv.FormatUint(uint64(report.FaultExitCode), 10)),
	))
	commit()
	return &types.MsgReportMalformedOpeningResponse{}, nil
}

// 14. SubmitMalformedOpeningVote records one H+2 Panel member's <0.5s --check-opening-only verdict.
func (m *msgServer) SubmitMalformedOpeningVote(ctx context.Context, req *types.MsgSubmitMalformedOpeningVote) (*types.MsgSubmitMalformedOpeningVoteResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidUserAddress, "nil request")
	}
	_, canonicalVerifier, err := m.requireCanonicalSubmitter("verifier_operator_address", req.VerifierOperatorAddress)
	if err != nil {
		return nil, err
	}
	if len(req.TaskId) != types.Hash32Len || len(req.SegmentDigest) != types.Hash32Len {
		return nil, fmt.Errorf("malformed opening vote requires 32-byte task_id and segment_digest")
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	wrapped := sdk.WrapSDKContext(cacheCtx)

	var tid, sd [32]byte
	copy(tid[:], req.TaskId)
	copy(sd[:], req.SegmentDigest)

	finalized, confirmedMalformed, slashedMicro, paidMicro, err := m.k.SubmitMalformedOpeningVoteByOperator(
		wrapped,
		canonicalVerifier,
		tid,
		sd,
		req.IsMalformed,
	)
	if err != nil {
		return nil, err
	}

	cacheCtx.EventManager().EmitEvent(sdk.NewEvent(
		"adr0047_malformed_opening_vote_submitted",
		sdk.NewAttribute("verifier", canonicalVerifier),
		sdk.NewAttribute("task_id", hex.EncodeToString(req.TaskId)),
		sdk.NewAttribute("segment_digest", hex.EncodeToString(req.SegmentDigest)),
		sdk.NewAttribute("is_malformed", strconv.FormatBool(req.IsMalformed)),
		sdk.NewAttribute("fault_offset", strconv.FormatUint(req.FaultOffset, 10)),
		sdk.NewAttribute("finalized", strconv.FormatBool(finalized)),
		sdk.NewAttribute("confirmed_malformed", strconv.FormatBool(confirmedMalformed)),
		sdk.NewAttribute("slashed_worker_micro", strconv.FormatUint(slashedMicro, 10)),
		sdk.NewAttribute("prover_paid_micro", strconv.FormatUint(paidMicro, 10)),
	))
	commit()
	return &types.MsgSubmitMalformedOpeningVoteResponse{
		Finalized:          finalized,
		ConfirmedMalformed: confirmedMalformed,
	}, nil
}
