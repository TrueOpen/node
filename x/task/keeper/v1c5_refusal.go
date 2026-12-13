package keeper

import (
	"bytes"
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/wire/dispatch"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C5 (C2 §2.1 第 3 条, C5 §3.1 第 3 条): the report that a Worker
// refused a probe order for a reason other than capacity.
//
// The chain accepts a report only when every one of these holds; otherwise
// it is refused and nothing is written:
//
//   - the probe order, its ticket and the Worker's signed reject name the same
//     task (task id and hash recomputed from the order), the ticket is the
//     Builder's own, round 0 rank 0, for the order's input, and the Builder
//     signed it;
//   - the Worker's service key signed the reject of exactly this ticket, and
//     the reason is INVALID_TICKET: NO_CAPACITY, PROFILE_UNAVAILABLE (model
//     switch, engine restart, health check), LIABILITY_EXHAUSTED, EXPIRED and
//     any reason not listed are capacity or operating reasons and are refused;
//   - the report arrives within record_deadline_blocks of the issue height
//     (order.earliest_submit_height, R3-10);
//   - the ticket's handraise root is the signed bound root, issued at most two
//     blocks before the issue height;
//   - the Worker signed a standing handraise to this Builder that covers the
//     issue height, the order's model and profile version, with a free slot;
//   - no infrastructure outage was in force at the issue height or now;
//   - the probe leaf (salt, the order's input hash, the ticket target, the
//     order's model, the kind) folds up its path to a root committed at or
//     before the issue height and valid at it, and the leaf salt of that root
//     was never used;
//   - the task was not reported before.
//
// The refusal is entered in the Worker's ledger. When probe_refusal_threshold
// refusals inside probe_refusal_window_blocks have not yet counted, they are
// consumed and count as one late submission (the 7-day late ledger of C2 §3.4
// 情形 1/2: the first anchor_timeout_free_count periods are free), and the
// Worker's active escalation phase or gray review of the model is extended
// by probe_refusal_window_blocks (a released gray review gate is closed
// again). The refusal does not count towards the escalation's 20 orders.

// ReportProbeRefusal enters a non-capacity refusal of a probe order.
func (m msgServer) ReportProbeRefusal(ctx context.Context, req *types.MsgReportProbeRefusal) (*types.MsgReportProbeRefusalResponse, error) {
	if err := v1RefusalShape(req); err != nil {
		return nil, err
	}
	params, err := m.k.v1RequireEnabled(ctx)
	if err != nil {
		return nil, err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	authority, err := m.k.dispatchSubmitterAuthority(ctx, req.SubmitterAddress, height)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	order, ticket, reject := req.SignedProbeOrder.Order, req.ProbeTicket, req.WorkerReject
	chainID := sdkChainID(ctx)
	issued := order.EarliestSubmitHeight

	// The order, the ticket and the reject name one task.
	taskID, taskHash, err := dispatchOrderIdentity(order)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, err.Error())
	}
	if order.ChainId != chainID || ticket.ChainId != chainID || !bytes.Equal(ticket.TaskId, taskID[:]) || !bytes.Equal(ticket.TaskHash, taskHash[:]) ||
		!bytes.Equal(ticket.SessionId, order.SessionId) || ticket.OrderSequence != order.OrderSequence || !bytes.Equal(ticket.InputHash, order.InputHash) {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the probe order and its ticket name different tasks")
	}
	if ticket.BuilderAddress != authority.Binding.OperatorAddress {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the ticket was issued by another Builder")
	}
	if ticket.DispatchRound != 0 || ticket.Rank != 0 {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "a probe ticket is round 0 rank 0")
	}
	if !sameCandidateMember(ticket.Target, reject.Member) || !sameCandidateMember(ticket.Target, req.StandingHandraise.Member) {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the reject, the handraise and the ticket name different Workers")
	}
	// The report comes while the order could still be recorded.
	deadline, overflow := checkedHeightAdd(issued, params.Dispatch.RecordDeadlineBlocks)
	if overflow || height < issued || height > deadline {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the report is outside the record deadline of the probe order")
	}
	if reject.RejectReason != types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_INVALID_TICKET {
		// Capacity, operating and unknown reasons are never a refusal.
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "only an INVALID_TICKET reject of a valid probe ticket is a refusal")
	}
	if !bytes.Equal(reject.TaskId, taskID[:]) || !bytes.Equal(reject.TaskHash, taskHash[:]) {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the reject names another task")
	}

	// Signatures: the Builder's ticket and root, the Worker's reject and
	// standing handraise.
	ticketHash, err := m.k.verifyDispatchMaterial(ctx, dispatchTicketMessageName, ticket, &issued, &ticket.BoundChangeHeight)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "probe ticket: "+err.Error())
	}
	if !bytes.Equal(reject.DispatchTicketHash, ticketHash[:]) {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the reject names another ticket")
	}
	if _, err := m.k.verifyDispatchMaterial(ctx, dispatchRejectMessageName, reject, &issued, &ticket.BoundChangeHeight); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "worker reject: "+err.Error())
	}
	root := req.BoundHandraiseRoot
	if root.BuilderAddress != ticket.BuilderAddress || root.ChainId != chainID {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the handraise root is another Builder's")
	}
	rootDigest, err := m.k.verifyDispatchMaterial(ctx, dispatchHandraiseRootMessageName, root, &issued, &ticket.BoundChangeHeight)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "handraise root: "+err.Error())
	}
	if !bytes.Equal(rootDigest[:], ticket.HandraiseRootDigest) {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the ticket names another handraise root")
	}
	if root.RootHeight > issued || issued-root.RootHeight > 2 {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the handraise root is not the one in force at the issue height")
	}
	if err := m.k.v1VerifyStandingHandraise(ctx, req.StandingHandraise, ticket.BuilderAddress, order, issued); err != nil {
		return nil, err
	}

	// No outage at the issue height or now.
	if paused, err := m.k.v1OutageAt(ctx, issued, height); err != nil {
		return nil, err
	} else if paused {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "an infrastructure outage was in force")
	}

	// The probe was committed before it was issued.
	probeRoot, err := m.k.V1C2.ProbeRoot.Get(ctx, req.RootId)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "probe root is unknown")
	}
	if probeRoot.CommittedHeight > issued || issued > probeRoot.ValidUntilHeight {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the order was not issued inside the root's validity")
	}
	worker := ticket.Target.OperatorAddress
	leaf := v1ProbeLeaf(chainID, req.Salt, order.InputHash, worker, order.ModelId, req.ProbeKind)
	if !bytes.Equal(v1ProbeRootOf(leaf, req.MerkleProof), probeRoot.CommitmentRoot) {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the Merkle path does not reach the root")
	}
	saltKey := collections.Join(req.RootId, types.Hash32Key(req.Salt))
	if has, err := m.k.V1C2.ProbeUsedSalt.Has(ctx, saltKey); err != nil {
		return nil, err
	} else if has {
		return nil, status.Error(codes.AlreadyExists, "the leaf salt was already used")
	}
	workerKey, err := m.k.v1WorkerKey(worker)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRefusal, "ticket target is not an address")
	}

	inWindow, booked, err := m.k.v1RecordProbeRefusal(ctx, params, workerKey, worker, taskID[:], order.ModelId, issued, height)
	if err != nil {
		return nil, err
	}
	if err := m.k.V1C2.ProbeUsedSalt.Set(ctx, saltKey, append([]byte(nil), taskID[:]...)); err != nil {
		return nil, err
	}
	if err := m.k.v1NoteBuilderTx(ctx, height); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventProbeRefusalRecorded{
		Worker: worker, TaskId: append([]byte(nil), taskID[:]...), IssueHeight: issued, RefusalsInWindow: inWindow, LateBooked: booked,
	}); err != nil {
		return nil, err
	}
	return &types.MsgReportProbeRefusalResponse{RefusalsInWindow: inWindow, LateBooked: booked}, nil
}

// v1RefusalShape checks the stateless shape of a refusal report.
func v1RefusalShape(req *types.MsgReportProbeRefusal) error {
	if req == nil || req.StandingHandraise == nil || req.ProbeTicket == nil || req.WorkerReject == nil ||
		req.SignedProbeOrder == nil || req.BoundHandraiseRoot == nil {
		return status.Error(codes.InvalidArgument, "standing handraise, probe ticket, worker reject, probe order and handraise root are required")
	}
	if req.ProbeTicket.Target == nil || req.WorkerReject.Member == nil || req.StandingHandraise.Member == nil {
		return status.Error(codes.InvalidArgument, "the ticket target, the reject member and the handraise member are required")
	}
	if len(req.Salt) != types.Hash32Len {
		return status.Error(codes.InvalidArgument, "salt must be Hash32")
	}
	if len(req.MerkleProof) > types.V1MaxProbeMerkleProofDepth {
		return status.Error(codes.InvalidArgument, "merkle_proof is too deep")
	}
	for _, node := range req.MerkleProof {
		if len(node) != types.Hash32Len {
			return status.Error(codes.InvalidArgument, "merkle_proof nodes must be Hash32")
		}
	}
	switch req.ProbeKind {
	case types.ProbeKindV1_PROBE_KIND_V1_ROUTINE, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW,
		types.ProbeKindV1_PROBE_KIND_V1_ESCALATION, types.ProbeKindV1_PROBE_KIND_V1_GRAY_WATCH:
	default:
		return status.Error(codes.InvalidArgument, "probe_kind is not registered")
	}
	return nil
}

// v1VerifyStandingHandraise checks that the Worker had a signed standing
// handraise to the ticket's Builder in force at the issue height, covering
// the order's model and profile version, with a free slot.
func (k Keeper) v1VerifyStandingHandraise(ctx context.Context, handraise *types.StandingHandraiseV1, builder string, order types.TaskOrderV3, issued uint64) error {
	if handraise.ChainId != sdkChainID(ctx) || handraise.BuilderAddress != builder {
		return errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the standing handraise is to another Builder")
	}
	if handraise.IssuedHeight > issued || issued >= handraise.ExpiryHeight {
		return errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the standing handraise was not in force at the issue height")
	}
	if handraise.FreeSlotCount == 0 {
		return errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the standing handraise had no free slot")
	}
	covered := false
	for _, profile := range handraise.Profiles {
		if profile != nil && profile.ProfileVersion == order.ProfileVersion && bytes.Equal(profile.ModelId, order.ModelId) {
			covered = true
			break
		}
	}
	if !covered {
		return errorsmod.Wrap(types.ErrInvalidProbeRefusal, "the standing handraise does not cover the order's model")
	}
	raw, err := proto.Marshal(handraise)
	if err != nil {
		return err
	}
	digest, err := dispatch.SigningDigest("task.v1.StandingHandraiseV1", raw)
	if err != nil {
		return errorsmod.Wrap(types.ErrInvalidProbeRefusal, err.Error())
	}
	signer := dispatch.ServiceProofSigner{
		ParticipantType: dispatch.ProofParticipantCortex, OperatorAddress: handraise.Member.OperatorAddress,
		ServiceAuthorizationNonce: handraise.ServiceAuthorizationNonce,
	}
	err = dispatch.VerifyServiceProofSignature(signer, digest, handraise.ServiceSignature, dispatch.ProofKeyOptions{
		OrderEarliestSubmitHeight: &issued,
		LookupProofKey: func(s dispatch.ServiceProofSigner) (dispatch.ProofKeyBinding, error) {
			return k.dispatchProofKey(ctx, s)
		},
	})
	if err != nil {
		return errorsmod.Wrap(types.ErrInvalidProbeRefusal, "standing handraise: "+err.Error())
	}
	return nil
}

// v1OutageAt reports whether an infrastructure outage is in force now or was
// at height issued. A height the clock's 300-block bitmap no longer covers
// counts as paused (the report is refused: the chain cannot rule it out).
func (k Keeper) v1OutageAt(ctx context.Context, issued, height uint64) (bool, error) {
	clock, found, err := k.v1Clock(ctx)
	if err != nil || !found {
		return false, err
	}
	if v1ClockPaused(clock) {
		return true, nil
	}
	if clock.BitmapTipHeight < issued {
		return false, nil
	}
	index := clock.BitmapTipHeight - issued
	if index >= v1BitmapBits {
		return true, nil
	}
	return v1BitmapGet(v1BitmapWords(&clock), index), nil
}

// v1RecordProbeRefusal enters one refusal and books the late submission when
// the unconsumed refusals inside the window reach the threshold. It returns
// the unconsumed refusals left inside the window and whether this one booked
// a late submission.
func (k Keeper) v1RecordProbeRefusal(ctx context.Context, params types.TaskParamsV1, workerKey types.AddrKey, worker string,
	taskID, modelID []byte, issued, height uint64,
) (uint32, bool, error) {
	v := params.Verification
	ledger, err := k.V1C5.ProbeRefusal.Get(ctx, workerKey)
	if err != nil && !errIsNotFound(err) {
		return 0, false, err
	}
	ledger.Worker = worker
	kept := ledger.Entries[:0:0]
	for _, entry := range ledger.Entries {
		if bytes.Equal(entry.TaskId, taskID) {
			return 0, false, status.Error(codes.AlreadyExists, "the probe order was already reported")
		}
		if height-min(height, entry.IssueHeight) < v.ProbeRefusalWindowBlocks {
			kept = append(kept, entry)
		}
	}
	if len(kept) >= types.V1ProbeRefusalEntriesMax {
		kept = kept[len(kept)-types.V1ProbeRefusalEntriesMax+1:]
	}
	kept = append(kept, types.ProbeRefusalEntryV1{TaskId: append([]byte(nil), taskID...), IssueHeight: issued, RecordedHeight: height})
	open := uint32(0)
	for _, entry := range kept {
		if !entry.Consumed {
			open++
		}
	}
	booked := v.ProbeRefusalThreshold > 0 && open >= v.ProbeRefusalThreshold
	if booked {
		for i := range kept {
			kept[i].Consumed = true
		}
		open = 0
	}
	ledger.Entries = kept
	if err := k.V1C5.ProbeRefusal.Set(ctx, workerKey, ledger); err != nil {
		return 0, false, err
	}
	if err := k.v1ScheduleFaultLedgerPrune(ctx, workerKey, issued, v.ProbeRefusalWindowBlocks); err != nil {
		return 0, false, err
	}
	if !booked {
		return open, false, nil
	}
	period, ok, err := k.periodOf(ctx, height, params)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		return 0, false, errorsmod.Wrap(types.ErrInvariantBroken, "the V1 protocol runs without a settlement period")
	}
	// One mild late submission: the 7-day ledger of C2 §3.4 情形 1/2, one
	// entry per settlement period, the first free periods free.
	if err := k.v1ChargeLateSubmission(ctx, params, types.MaterialLockState{Worker: worker, LatePeriod: period}, types.NewTaskKey(taskID), height); err != nil {
		return 0, false, err
	}
	if err := k.v1ExtendProbeObligations(ctx, params, workerKey, modelID, height); err != nil {
		return 0, false, err
	}
	return open, true, nil
}

// v1ExtendProbeObligations extends, after a booked refusal, the Worker's
// active escalation phase and its gray review of the model by
// probe_refusal_window_blocks; a gray review whose gate was released is
// gated again. A DRAIN escalation has no deadline and is left alone.
func (k Keeper) v1ExtendProbeObligations(ctx context.Context, params types.TaskParamsV1, workerKey types.AddrKey, modelID []byte, height uint64) error {
	extra := params.Verification.ProbeRefusalWindowBlocks
	escalation, active, err := k.v1Escalation(ctx, workerKey)
	if err != nil {
		return err
	}
	if active && escalation.Phase != types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN && escalation.PhaseDeadlineHeight != 0 {
		next, overflow := checkedHeightAdd(escalation.PhaseDeadlineHeight, extra)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "escalation deadline overflows")
		}
		if err := k.V1C2.EscalationDue.Remove(ctx, collections.Join(escalation.PhaseDeadlineHeight, workerKey)); err != nil {
			return err
		}
		escalation.PhaseDeadlineHeight = next
		if err := k.v1SetEscalation(ctx, workerKey, escalation); err != nil {
			return err
		}
	}
	key := v1ModelPair(workerKey, modelID)
	review, err := k.V1C2.GrayReview.Get(ctx, key)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	base := review.DeadlineHeight
	if review.UnbondGateReleased {
		base = max(base, height)
	} else if err := k.V1C2.GrayReviewDue.Remove(ctx, collections.Join3(review.DeadlineHeight, workerKey, types.Hash32Key(modelID))); err != nil {
		return err
	}
	next, overflow := checkedHeightAdd(base, extra)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "gray review deadline overflows")
	}
	review.DeadlineHeight, review.UnbondGateReleased = next, false
	if err := k.V1C2.GrayReviewDue.Set(ctx, collections.Join3(next, workerKey, types.Hash32Key(modelID))); err != nil {
		return err
	}
	return k.V1C2.GrayReview.Set(ctx, key, review)
}

// v1PruneProbeRefusals drops the refusals of a Worker whose issue height left
// the window, and the row with its last entry. Part of the C2 fault ledger
// pruning.
func (k Keeper) v1PruneProbeRefusals(ctx context.Context, workerKey types.AddrKey, height uint64, params types.TaskParamsV1) error {
	ledger, err := k.V1C5.ProbeRefusal.Get(ctx, workerKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	window := params.Verification.ProbeRefusalWindowBlocks
	kept := ledger.Entries[:0:0]
	for _, entry := range ledger.Entries {
		if window == 0 || height-min(height, entry.IssueHeight) < window {
			kept = append(kept, entry)
		}
	}
	if len(kept) == 0 {
		return k.V1C5.ProbeRefusal.Remove(ctx, workerKey)
	}
	ledger.Entries = kept
	return k.V1C5.ProbeRefusal.Set(ctx, workerKey, ledger)
}
