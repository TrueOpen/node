package keeper

import (
	"bytes"
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 §2.1 第 2 条 and §6.3: probe commitment roots, the reveal of
// probes that ended GRAY or HARD_REJECT, and the declared batch totals.
//
// A probe is an ordinary forced audit on chain: nothing marks it before its
// conclusion. The Task Builder commits a network-wide root every
// probe_root_cadence_blocks (blinded empty roots included). After the
// conclusion only the GRAY and HARD_REJECT probes are revealed, by their leaf
// and Merkle path; the passed ones never are. A gray review or watch batch is
// closed by the Task Builder's declaration of its total, bounded by the forced
// audits of the Worker and model that the chain saw pass.
//
// Leaf and path (the contract C5's nexus must follow):
//
//	leaf = H_FIELDS_V1("TRUEOPEN_PROBE_LEAF_V2", chain_id, salt_32, input_hash,
//	                   target_worker (bech32 bytes), model_id, uint32_be(kind))
//	node = H_FIELDS_V1("TRUEOPEN_PROBE_NODE_V1", min(a, b), max(a, b))
//
// The node hash sorts its two children, so the path needs no left/right bits.

func v1ProbeLeaf(chainID string, salt, inputHash []byte, worker string, modelID []byte, kind types.ProbeKindV1) []byte {
	return v1ProbeHash(types.V1ProbeLeafDomain, []byte(chainID), salt, inputHash, []byte(worker), modelID, shared.Uint32BE(uint32(kind)))
}

// v1ProbeHash is H_FIELDS_V1 under a probe domain. The two probe domains are
// valid canonical domains; a builder error cannot occur for them.
func v1ProbeHash(domain string, fields ...[]byte) []byte {
	digest, err := shared.NewCanonicalHashBuilderV1(domain).Raw(fields...).Sum()
	if err != nil {
		return make([]byte, types.Hash32Len)
	}
	return digest
}

func v1ProbeNode(a, b []byte) []byte {
	if bytes.Compare(a, b) > 0 {
		a, b = b, a
	}
	return v1ProbeHash(types.V1ProbeNodeDomain, a, b)
}

// v1ProbeRootOf folds a leaf up its path.
func v1ProbeRootOf(leaf []byte, path [][]byte) []byte {
	node := leaf
	for _, sibling := range path {
		node = v1ProbeNode(node, sibling)
	}
	return node
}

func (k Keeper) v1RequireBuilder(ctx context.Context, submitter string, height uint64) error {
	if _, _, err := k.canonicalAddress("submitter_address", submitter); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := k.dispatchSubmitterAuthority(ctx, submitter, height); err != nil {
		return status.Error(codes.PermissionDenied, err.Error())
	}
	return nil
}

func (k Keeper) v1RequireEnabled(ctx context.Context) (types.TaskParamsV1, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return params, err
	}
	if !v1TaskEnabled(params) {
		return params, errorsmod.Wrap(types.ErrV1ProtocolDisabled, "this message requires the V1 protocol")
	}
	return params, nil
}

// CommitProbeBatchRoot stores one probe commitment root.
func (m msgServer) CommitProbeBatchRoot(ctx context.Context, req *types.MsgCommitProbeBatchRoot) (*types.MsgCommitProbeBatchRootResponse, error) {
	if req == nil || len(req.CommitmentRoot) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "commitment_root must be Hash32")
	}
	params, err := m.k.v1RequireEnabled(ctx)
	if err != nil {
		return nil, err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.v1RequireBuilder(ctx, req.SubmitterAddress, height); err != nil {
		return nil, err
	}
	if req.SlotHeight == 0 || req.SlotHeight > height || height-req.SlotHeight > params.Verification.ProbeRootTtlBlocks {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeRoot, "slot_height must be in (height - probe_root_ttl_blocks, height]")
	}
	id, err := m.k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextProbeRootSeq })
	if err != nil {
		return nil, err
	}
	validUntil, overflow := checkedHeightAdd(height, params.Verification.ProbeRootTtlBlocks)
	if overflow {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "probe root validity overflows")
	}
	prune, overflow := v1ProbeRootPruneHeight(validUntil, params)
	if overflow {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "probe root prune height overflows")
	}
	root := types.ProbeBatchRootState{
		RootId: id, SlotHeight: req.SlotHeight, CommitmentRoot: append([]byte(nil), req.CommitmentRoot...),
		Issuer: req.SubmitterAddress, CommittedHeight: height, ValidUntilHeight: validUntil, PruneHeight: prune,
	}
	if err := m.k.V1C2.ProbeRoot.Set(ctx, id, root); err != nil {
		return nil, err
	}
	if err := m.k.v1NoteProbeRootRetention(ctx, prune-validUntil); err != nil {
		return nil, err
	}
	if err := m.k.V1C2.ProbeRootPruneDue.Set(ctx, collections.Join(prune, id)); err != nil {
		return nil, err
	}
	if err := m.k.v1NoteBuilderTx(ctx, height); err != nil {
		return nil, err
	}
	if err := emitTypedEvent(ctx, &types.EventProbeRootCommitted{
		RootId: id, SlotHeight: req.SlotHeight, CommitmentRoot: append([]byte(nil), req.CommitmentRoot...), ValidUntilHeight: validUntil,
	}); err != nil {
		return nil, err
	}
	return &types.MsgCommitProbeBatchRootResponse{RootId: id}, nil
}

// RevealProbeTask opens the commitment of a probe that ended GRAY or
// HARD_REJECT and applies what its kind means (§3.1 第 5 条).
func (m msgServer) RevealProbeTask(ctx context.Context, req *types.MsgRevealProbeTask) (*types.MsgRevealProbeTaskResponse, error) {
	if req == nil || len(req.TaskId) != types.Hash32Len || len(req.Salt) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "task_id and salt must be Hash32")
	}
	if len(req.MerkleProof) > types.V1MaxProbeMerkleProofDepth {
		return nil, status.Error(codes.InvalidArgument, "merkle_proof is too deep")
	}
	for _, node := range req.MerkleProof {
		if len(node) != types.Hash32Len {
			return nil, status.Error(codes.InvalidArgument, "merkle_proof nodes must be Hash32")
		}
	}
	switch req.ProbeKind {
	case types.ProbeKindV1_PROBE_KIND_V1_ROUTINE, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW,
		types.ProbeKindV1_PROBE_KIND_V1_ESCALATION, types.ProbeKindV1_PROBE_KIND_V1_GRAY_WATCH:
	default:
		return nil, status.Error(codes.InvalidArgument, "probe_kind is not registered")
	}
	params, err := m.k.v1RequireEnabled(ctx)
	if err != nil {
		return nil, err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.v1RequireBuilder(ctx, req.SubmitterAddress, height); err != nil {
		return nil, err
	}
	taskKey := types.NewTaskKey(req.TaskId)
	meta, err := m.k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "task has no V1 audit record")
	}
	if meta.IsProbeRevealed {
		return nil, status.Error(codes.AlreadyExists, "the probe was already revealed")
	}
	if meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY && meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT {
		return nil, status.Error(codes.FailedPrecondition, "only a probe that ended GRAY or HARD_REJECT is revealed")
	}
	root, err := m.k.V1C2.ProbeRoot.Get(ctx, req.RootId)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "probe root is unknown")
	}
	issued, err := m.k.v1OrderIssueHeight(ctx, req.TaskId)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "task has no dispatch record")
	}
	if root.CommittedHeight > issued || issued > root.ValidUntilHeight {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "the order was not issued inside the root's validity")
	}
	// The Worker's reviews and watches were judged at its gate and its bond
	// may be gone: no reveal changes them afterwards (code audit round 2).
	if workerKey, err := m.k.v1WorkerKey(meta.Worker); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "task worker is invalid")
	} else if holds, err := m.k.v1GateHolds(ctx, workerKey); err != nil {
		return nil, err
	} else if !holds {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "the Worker's probe gate was already judged")
	}
	core, err := m.k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "task core is unavailable")
	}
	leaf := v1ProbeLeaf(sdkChainID(ctx), req.Salt, core.AcceptedInputHash, meta.Worker, core.ModelId, req.ProbeKind)
	if !bytes.Equal(v1ProbeRootOf(leaf, req.MerkleProof), root.CommitmentRoot) {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeReveal, "the Merkle path does not reach the root")
	}
	saltKey := collections.Join(req.RootId, types.Hash32Key(req.Salt))
	if has, err := m.k.V1C2.ProbeUsedSalt.Has(ctx, saltKey); err != nil {
		return nil, err
	} else if has {
		return nil, status.Error(codes.AlreadyExists, "the leaf salt was already used")
	}
	if err := m.k.V1C2.ProbeUsedSalt.Set(ctx, saltKey, append([]byte(nil), req.TaskId...)); err != nil {
		return nil, err
	}
	meta.IsProbeRevealed = true
	if err := m.k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return nil, err
	}
	if err := m.k.v1ApplyProbeReveal(ctx, params, meta, core.ModelId, req.ProbeKind, height); err != nil {
		return nil, err
	}
	if err := m.k.v1NoteBuilderTx(ctx, height); err != nil {
		return nil, err
	}
	return &types.MsgRevealProbeTaskResponse{}, emitTypedEvent(ctx, &types.EventProbeTaskRevealed{
		TaskId: append([]byte(nil), req.TaskId...), Worker: meta.Worker, ProbeKind: req.ProbeKind, Conclusion: meta.Conclusion, RootId: req.RootId,
	})
}

// v1ApplyProbeReveal is §3.1 第 5 条 for one revealed probe.
func (k Keeper) v1ApplyProbeReveal(ctx context.Context, params types.TaskParamsV1, meta types.TaskAuditMetaState, modelID []byte, kind types.ProbeKindV1, height uint64) error {
	worker, err := k.v1WorkerKey(meta.Worker)
	if err != nil {
		return err
	}
	hardReject := meta.Conclusion == types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT
	escalation, active, err := k.v1Escalation(ctx, worker)
	if err != nil {
		return err
	}
	switch kind {
	case types.ProbeKindV1_PROBE_KIND_V1_ROUTINE:
		return nil
	case types.ProbeKindV1_PROBE_KIND_V1_ESCALATION:
		if !hardReject || !active {
			return nil
		}
		if bytes.Equal(escalation.OriginTaskId, meta.TaskId) {
			// The escalation began with a probe: any later hard reject counts.
			escalation.OriginSessionId = make([]byte, types.Hash32Len)
			return k.V1C2.Escalation.Set(ctx, worker, escalation)
		}
		if meta.RecordHeight >= escalation.StartedHeight {
			return k.v1ConfirmCheat(ctx, params, meta.Worker, modelID, meta.DispatchPeriod, types.NewTaskKey(meta.TaskId), height)
		}
		return nil
	case types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, types.ProbeKindV1_PROBE_KIND_V1_GRAY_WATCH:
		key := v1ModelPair(worker, modelID)
		var parent uint64
		if kind == types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW {
			review, err := k.V1C2.GrayReview.Get(ctx, key)
			if err != nil {
				return errorsmod.Wrap(types.ErrInvalidProbeReveal, "the Worker has no gray review for the model")
			}
			parent = review.IncidentId
			if review.BadProbes < ^uint32(0) {
				review.BadProbes++
			}
			if err := k.V1C2.GrayReview.Set(ctx, key, review); err != nil {
				return err
			}
		} else {
			watch, err := k.V1C2.GrayWatch.Get(ctx, key)
			if err != nil {
				return errorsmod.Wrap(types.ErrInvalidProbeReveal, "the Worker has no gray watch for the model")
			}
			parent = watch.BatchIncidentId
			if watch.WatchBadCount < ^uint32(0) {
				watch.WatchBadCount++
			}
			if err := k.V1C2.GrayWatch.Set(ctx, key, watch); err != nil {
				return err
			}
		}
		if !hardReject {
			return nil
		}
		// The hard reject of a review or watch probe and its escalation are one
		// incident: at most one sporadic hit for both.
		if active && bytes.Equal(escalation.OriginTaskId, meta.TaskId) {
			escalation.IncidentId = parent
			escalation.OriginSessionId = make([]byte, types.Hash32Len)
			if err := k.V1C2.Escalation.Set(ctx, worker, escalation); err != nil {
				return err
			}
		}
		return k.v1RehomeSporadicHit(ctx, worker, meta.TaskId, parent)
	}
	return nil
}

// DeclareProbeBatch closes a gray review or gray watch batch with the total the
// Task Builder declares (§6.3 第 4 条).
func (m msgServer) DeclareProbeBatch(ctx context.Context, req *types.MsgDeclareProbeBatch) (*types.MsgDeclareProbeBatchResponse, error) {
	if req == nil || len(req.ModelId) != types.Hash32Len || len(req.LeafSetRoot) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "model_id and leaf_set_root must be Hash32")
	}
	if req.ProbeKind != types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW && req.ProbeKind != types.ProbeKindV1_PROBE_KIND_V1_GRAY_WATCH {
		return nil, status.Error(codes.InvalidArgument, "probe_kind must be GRAY_REVIEW or GRAY_WATCH")
	}
	if req.DeclaredTotal == 0 {
		return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "declared_total must be positive")
	}
	params, err := m.k.v1RequireEnabled(ctx)
	if err != nil {
		return nil, err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.k.v1RequireBuilder(ctx, req.SubmitterAddress, height); err != nil {
		return nil, err
	}
	worker, err := m.k.sessionAddressToStore("worker", req.Worker)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "worker is not an address")
	}
	key := v1ModelPair(worker, req.ModelId)
	orders, period := params.Verification.GrayProbeOrders, params.Verification.BatchSettlementPeriodBlocks
	partialAllowed := func(start uint64) bool {
		end, overflow := checkedHeightAdd(start, period)
		return !overflow && height >= end
	}
	event := &types.EventProbeBatchDeclared{
		Worker: req.Worker, ModelId: append([]byte(nil), req.ModelId...), ProbeKind: req.ProbeKind, BatchRef: req.BatchRef,
		DeclaredTotal: req.DeclaredTotal, LeafSetRoot: append([]byte(nil), req.LeafSetRoot...),
	}
	if req.ProbeKind == types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW {
		review, err := m.k.V1C2.GrayReview.Get(ctx, key)
		if err != nil || review.ReviewId != req.BatchRef {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "batch_ref does not name the Worker's gray review for the model")
		}
		remaining := uint32(0)
		if review.TargetProbes > review.CompletedProbes {
			remaining = review.TargetProbes - review.CompletedProbes
		}
		if req.DeclaredTotal > remaining || (req.DeclaredTotal < remaining && !partialAllowed(review.BatchStartHeight)) {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "declared_total must complete the review, or be partial only after a whole settlement period")
		}
		newBad := uint32(0)
		if review.BadProbes > review.DeclaredBadProbes {
			newBad = review.BadProbes - review.DeclaredBadProbes
		}
		if newBad > req.DeclaredTotal {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "more bad probes were revealed than the batch declares")
		}
		passes := req.DeclaredTotal - newBad
		if passes > review.ForcedPassUnclaimed {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "the declared passes exceed the forced audits that passed")
		}
		event.Bad, event.ForcedPassUnclaimedBefore = newBad, review.ForcedPassUnclaimed
		review.ForcedPassUnclaimed -= passes
		review.CompletedProbes += req.DeclaredTotal
		review.DeclaredBadProbes = review.BadProbes
		review.BatchStartHeight = height
		if review.CompletedProbes >= review.TargetProbes {
			if err := m.k.v1CompleteGrayReview(ctx, params, worker, review, height); err != nil {
				return nil, err
			}
		} else if err := m.k.V1C2.GrayReview.Set(ctx, key, review); err != nil {
			return nil, err
		}
	} else {
		watch, err := m.k.V1C2.GrayWatch.Get(ctx, key)
		if err != nil || watch.BatchIncidentId != req.BatchRef {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "batch_ref does not name the current batch of the Worker's gray watch")
		}
		if req.DeclaredTotal > orders || (req.DeclaredTotal < orders && !partialAllowed(watch.BatchStartHeight)) {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "declared_total must be gray_probe_orders, or partial only after a whole settlement period")
		}
		if watch.WatchBadCount > req.DeclaredTotal {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "more bad probes were revealed than the batch declares")
		}
		passes := req.DeclaredTotal - watch.WatchBadCount
		if passes > watch.ForcedPassUnclaimed {
			return nil, errorsmod.Wrap(types.ErrInvalidProbeDeclaration, "the declared passes exceed the forced audits that passed")
		}
		event.Bad, event.ForcedPassUnclaimedBefore = watch.WatchBadCount, watch.ForcedPassUnclaimed
		if err := m.k.v1CompleteWatchBatch(ctx, params, worker, watch, passes, req.DeclaredTotal, height); err != nil {
			return nil, err
		}
	}
	if err := m.k.v1NoteBuilderTx(ctx, height); err != nil {
		return nil, err
	}
	return &types.MsgDeclareProbeBatchResponse{}, emitTypedEvent(ctx, event)
}

// v1CompleteWatchBatch closes one gray watch batch: over the trigger count it
// books one sporadic hit and restarts the 30-day watch; otherwise the batch
// counts and, after gray_watch_max_batches clean batches, the watch ends.
func (k Keeper) v1CompleteWatchBatch(ctx context.Context, params types.TaskParamsV1, worker types.AddrKey, watch types.MinerGrayWatchState,
	passes, declared uint32, height uint64,
) error {
	rates, err := k.v1ModelGrayRates(ctx, params, watch.ModelId)
	if err != nil {
		return err
	}
	key := v1ModelPair(worker, watch.ModelId)
	watch.ForcedPassUnclaimed -= passes
	watch.WatchSampleCount += declared
	exceeded := watch.WatchBadCount > rates.WatchTriggerCount
	parent := watch.BatchIncidentId
	if exceeded {
		until, overflow := checkedHeightAdd(height, params.Verification.GrayWatchBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "gray watch end overflows")
		}
		if err := k.V1C2.GrayWatchDue.Remove(ctx, collections.Join3(watch.WatchUntilHeight, worker, types.Hash32Key(watch.ModelId))); err != nil {
			return err
		}
		watch.WatchUntilHeight, watch.BatchCount = until, 0
		if err := k.V1C2.GrayWatchDue.Set(ctx, collections.Join3(until, worker, types.Hash32Key(watch.ModelId))); err != nil {
			return err
		}
	} else {
		watch.BatchCount++
		if watch.BatchCount >= params.Verification.GrayWatchMaxBatches {
			return k.v1CloseGrayWatch(ctx, worker, watch)
		}
	}
	incident, err := k.v1NextSeq(ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextIncidentSeq })
	if err != nil {
		return err
	}
	watch.BatchIncidentId, watch.WatchBadCount, watch.BatchStartHeight = incident, 0, height
	if err := k.V1C2.GrayWatch.Set(ctx, key, watch); err != nil {
		return err
	}
	if exceeded {
		if err := emitTypedEvent(ctx, &types.EventMinerGrayWatchOpened{
			Worker: watch.Worker, ModelId: append([]byte(nil), watch.ModelId...), WatchUntilHeight: watch.WatchUntilHeight, BatchIncidentId: incident,
		}); err != nil {
			return err
		}
		return k.v1RecordSporadicHit(ctx, params, watch.Worker, parent, nil, 0, watch.ModelId, height)
	}
	return nil
}

// v1PruneProbeRoots removes the probe roots, and their used salts, that are
// past valid_until_height + max_audit_lifecycle_blocks. At most limit keys
// (roots and salts together) per block.
func (k Keeper) v1PruneProbeRoots(ctx context.Context, height uint64, limit int) error {
	keys, err := v1DueHead(ctx, func(c context.Context) (collections.KeySetIterator[collections.Pair[uint64, uint64]], error) {
		return k.V1C2.ProbeRootPruneDue.Iterate(c, nil)
	}, func(key collections.Pair[uint64, uint64]) uint64 { return key.K1() },
		func(key collections.Pair[uint64, uint64]) collections.Pair[uint64, uint64] { return key }, height, limit)
	if err != nil {
		return err
	}
	budget := limit
	for _, key := range keys {
		if budget <= 0 {
			return nil
		}
		// C5: a root that covers the issue height of a task drawn late stays
		// until that task can no longer be revealed.
		if deferred, err := k.v1DeferHeldProbeRoot(ctx, key, height); err != nil {
			return err
		} else if deferred {
			budget--
			continue
		}
		iter, err := k.V1C2.ProbeUsedSalt.Iterate(ctx, collections.NewPrefixedPairRange[uint64, types.Hash32Key](key.K2()))
		if err != nil {
			return err
		}
		var salts []collections.Pair[uint64, types.Hash32Key]
		for ; iter.Valid() && len(salts) < budget; iter.Next() {
			saltKey, err := iter.Key()
			if err != nil {
				iter.Close()
				return err
			}
			salts = append(salts, collections.Join(saltKey.K1(), types.Hash32Key(v1CloneBytes(saltKey.K2()))))
		}
		more := iter.Valid()
		iter.Close()
		for _, saltKey := range salts {
			if err := k.V1C2.ProbeUsedSalt.Remove(ctx, saltKey); err != nil {
				return err
			}
		}
		budget -= len(salts)
		if more || budget <= 0 {
			return nil
		}
		if err := k.V1C2.ProbeRootPruneDue.Remove(ctx, key); err != nil {
			return err
		}
		if err := k.V1C2.ProbeRoot.Remove(ctx, key.K2()); err != nil {
			return err
		}
		budget--
	}
	return nil
}

// v1OrderIssueHeight is the earliest_submit_height of the task's signed order,
// read from its dispatch record (R3-10: the issue height, not the epoch start).
func (k Keeper) v1OrderIssueHeight(ctx context.Context, taskID []byte) (uint64, error) {
	key, err := taskStoreKey(taskID)
	if err != nil {
		return 0, err
	}
	stored, err := k.DispatchRecord.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(stored.TaskId, key) {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "dispatch record key/task mismatch")
	}
	return stored.EarliestSubmitHeight, nil
}
