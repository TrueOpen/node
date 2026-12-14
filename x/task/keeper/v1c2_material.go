package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2 §2.1 第 1 条, §3.4, §6.1, §6.2: the Worker side of the audit
// material of a sampled task.
//
//	sampled ─► AWAITING_UPLOAD ─(receipt)─► LOCKED ─(dispute B, 1st)─► AWAITING_REUPLOAD ─(receipt)─► LOCKED
//	              │ (window out)                 │ (dispute B, after the re-upload)           │ (window out)
//	              ▼                              ▼                                            ▼
//	        AWAITING_LATE ◄──────────────── AWAITING_LATE ◄──────────────────────────── AWAITING_LATE
//	              │ (receipt) ─► LOCKED (the last verify window; dispute B again ─► MATERIAL_EXPIRED)
//	              └─(late window out) ─► WORKER_MATERIAL_EXPIRED
//
// Every Worker-side window is extended by the outage clock until the task's
// outage allowance is used up and then counts down normally; it never turns
// into a no-fault close. A dispute whose fetched bytes differ from the locked
// hash (cause A) is an infrastructure fault and never charges the Worker.

const v1LatePenaltyDomain = "TRUEOPEN_V1_LATE_PENALTY_SOURCE_V1"

// v1OpenMaterialWindow starts the upload window of a task the draw selected
// and schedules the audit life cap. It returns the upload deadline.
func (k Keeper) v1OpenMaterialWindow(ctx context.Context, meta types.TaskAuditMetaState, panel V1PanelHooks) (uint64, error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	taskKey := types.NewTaskKey(meta.TaskId)
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return 0, err
	}
	if !v1TaskEnabled(params) {
		return 0, nil
	}
	if has, err := k.V1C2.MaterialLock.Has(ctx, taskKey); err != nil || has {
		return 0, err
	}
	windows := panel.MaterialWindows(params)
	due, overflow := checkedHeightAdd(height, windows.Upload)
	if overflow {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "upload window overflows")
	}
	lock := types.MaterialLockState{
		TaskId: append([]byte(nil), meta.TaskId...), Worker: meta.Worker, Phase: types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD,
		DueHeight: due, SampledHeight: height, DispatchPeriod: meta.DispatchPeriod,
	}
	if err := k.v1SetMaterial(ctx, taskKey, lock, 0); err != nil {
		return 0, err
	}
	if cap := params.Verification.MaxAuditLifecycleBlocks; cap != 0 {
		end, overflow := checkedHeightAdd(meta.DrawHeight, cap)
		if overflow {
			return 0, errorsmod.Wrap(types.ErrInvariantBroken, "audit life cap overflows")
		}
		if err := k.V1C2.LifecycleCapDue.Set(ctx, types.NewDeadlineIndexKey(end, taskKey)); err != nil {
			return 0, err
		}
	}
	return due, nil
}

// v1SetMaterial stores the record and moves its due index from oldDue to the
// record's due height.
func (k Keeper) v1SetMaterial(ctx context.Context, taskKey types.TaskKey, lock types.MaterialLockState, oldDue uint64) error {
	if oldDue != 0 && oldDue != lock.DueHeight {
		if err := k.V1C2.MaterialDue.Remove(ctx, types.NewDeadlineIndexKey(oldDue, taskKey)); err != nil {
			return err
		}
	}
	if lock.DueHeight != 0 {
		if err := k.V1C2.MaterialDue.Set(ctx, types.NewDeadlineIndexKey(lock.DueHeight, taskKey)); err != nil {
			return err
		}
	}
	return k.V1C2.MaterialLock.Set(ctx, taskKey, lock)
}

// v1CloseMaterial marks the material of a concluded task closed, drops its
// deadlines and lifts the late pause it held.
func (k Keeper) v1CloseMaterial(ctx context.Context, taskKey types.TaskKey, meta types.TaskAuditMetaState, height uint64) error {
	lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return err
	}
	if lock.DueHeight != 0 {
		if err := k.V1C2.MaterialDue.Remove(ctx, types.NewDeadlineIndexKey(lock.DueHeight, taskKey)); err != nil {
			return err
		}
	}
	if cap := params.Verification.MaxAuditLifecycleBlocks; cap != 0 && meta.DrawHeight != 0 {
		if end, overflow := checkedHeightAdd(meta.DrawHeight, cap); !overflow {
			if err := k.V1C2.LifecycleCapDue.Remove(ctx, types.NewDeadlineIndexKey(end, taskKey)); err != nil {
				return err
			}
		}
	}
	wasLate := lock.Phase == types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE
	// Nothing reads the record after the conclusion: it goes (code audit
	// round 1, 问题 2).
	if err := k.V1C2.MaterialLock.Remove(ctx, taskKey); err != nil {
		return err
	}
	for _, kind := range []uint32{v1DeadlineMaterial, v1DeadlineLifeCap} {
		if err := k.v1ClearDeadlineRetry(ctx, kind, taskKey); err != nil {
			return err
		}
	}
	if wasLate {
		return k.v1SetLate(ctx, lock.Worker, taskKey, false, height)
	}
	return nil
}

// v1SetLate adds or removes a task from the Worker's V1 late list and keeps
// the late-submission pause reason set while any late audit (V1 or anchor)
// waits.
func (k Keeper) v1SetLate(ctx context.Context, worker string, taskKey types.TaskKey, late bool, height uint64) error {
	workerKey, err := k.v1WorkerKey(worker)
	if err != nil {
		return err
	}
	key := collections.Join(workerKey, types.Hash32Key(taskKey))
	if late {
		if err := k.V1C2.WorkerLateIdx.Set(ctx, key); err != nil {
			return err
		}
	} else if err := k.V1C2.WorkerLateIdx.Remove(ctx, key); err != nil {
		return err
	}
	return k.refreshAnchorLatePause(ctx, worker, taskKey, taskKey, late)
}

// v1HasV1Late reports whether the Worker has a V1 task waiting for a late
// submission other than skip.
func (k Keeper) v1HasV1Late(ctx context.Context, workerKey types.AddrKey, skip types.TaskKey) (bool, error) {
	iter, err := k.V1C2.WorkerLateIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](workerKey))
	if err != nil {
		return false, err
	}
	defer iter.Close()
	for visited := 0; iter.Valid() && visited < 2; iter.Next() {
		visited++
		key, err := iter.Key()
		if err != nil {
			return false, err
		}
		if string(key.K2()) != string(skip) {
			return true, nil
		}
	}
	return false, nil
}

// v1OpenLateWindow moves a task into the late window: the Worker is paused and
// its batch waits. due is the late deadline.
func (k Keeper) v1OpenLateWindow(ctx context.Context, taskKey types.TaskKey, lock types.MaterialLockState, due, height uint64) error {
	oldDue := lock.DueHeight
	lock.Phase, lock.DueHeight, lock.LateRecoveryUsed, lock.LateOpenedHeight =
		types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, due, true, height
	if lock.LatePeriod == 0 {
		lock.LatePeriod = lock.DispatchPeriod
	}
	if err := k.v1SetMaterial(ctx, taskKey, lock, oldDue); err != nil {
		return err
	}
	if err := k.V1StartOutageWindow(ctx, taskKey); err != nil {
		return err
	}
	if err := k.v1SetLate(ctx, lock.Worker, taskKey, true, height); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1MaterialWindowExpired{
		TaskId: append([]byte(nil), taskKey...), Worker: lock.Worker, ExpiredPhase: types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD,
		LateDeadlineHeight: due,
	})
}

// v1MaterialWindowDue handles a Worker-side window that fell due.
func (k Keeper) v1MaterialWindowDue(ctx context.Context, key types.DeadlineIndexKey, height uint64) error {
	if err := k.V1C2.MaterialDue.Remove(ctx, key); err != nil {
		return err
	}
	taskKey := types.NewTaskKey(key.K2())
	lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil || lock.DueHeight != key.K1() {
		return err
	}
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	if meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED || meta.ForceClosedHeight != 0 {
		// Concluded (a hold delays the hook) or force-closed: the Worker owes
		// nothing any more.
		return k.v1CloseMaterial(ctx, taskKey, meta, height)
	}
	due, outcome, err := k.V1ExtendWorkerSideWindow(ctx, taskKey, lock.DueHeight)
	if err != nil {
		return err
	}
	if outcome == V1WindowExtended {
		old := lock.DueHeight
		lock.DueHeight = due
		if lock.Phase == types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD {
			lock.ReuploadDeadlineHeight = due
		}
		return k.v1SetMaterial(ctx, taskKey, lock, old)
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return err
	}
	switch lock.Phase {
	case types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD:
		if lock.LateRecoveryUsed {
			return k.v1ExpireMaterial(ctx, taskKey)
		}
		late, overflow := checkedHeightAdd(height, params.Verification.AnchorLateWindowBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "late window overflows")
		}
		if err := k.v1NoteRecentLate(ctx, taskKey, height); err != nil {
			return err
		}
		return k.v1OpenLateWindow(ctx, taskKey, lock, late, height)
	case types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE:
		return k.v1ExpireMaterial(ctx, taskKey)
	}
	return nil
}

// v1ExpireMaterial concludes the audit WORKER_MATERIAL_EXPIRED; the
// conclusion hook books the pending penalty.
func (k Keeper) v1ExpireMaterial(ctx context.Context, taskKey types.TaskKey) error {
	return k.v1ApplyConclusion(ctx, taskKey, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED})
}

// v1LifecycleCapDue force-closes an audit that outlived
// max_audit_lifecycle_blocks (§6.1 第 4 条): WORKER_MATERIAL_EXPIRED while the
// Worker owes a usable material, UNVERIFIED_TIMEOUT once one is locked.
func (k Keeper) v1LifecycleCapDue(ctx context.Context, key types.DeadlineIndexKey) error {
	if err := k.V1C2.LifecycleCapDue.Remove(ctx, key); err != nil {
		return err
	}
	taskKey := types.NewTaskKey(key.K2())
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil || meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED || !meta.Sampled || meta.ForceClosedHeight != 0 {
		return err
	}
	lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	conclusion := types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED
	if err == nil && lock.Phase == types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED {
		conclusion = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT
	}
	return k.v1ApplyConclusion(ctx, taskKey, V1AuditOutcome{Conclusion: conclusion})
}

// v1MaterialLockInput is one material receipt, from the Task Builder batch or
// from the Worker's self-rescue.
type v1MaterialLockInput struct {
	taskID, bundleHash, keyFingerprint []byte
	sizeBytes                          uint64
	isReupload                         bool
	// lockedAt is the height the Task Builder locked the object at; a
	// re-upload must have been locked after the re-upload was requested.
	lockedAt uint64
	// holder is the operator address of the Task Builder that holds the
	// object (C4 code audit round 2 N1): the batch submitter's Task Builder,
	// or the signer of a self-rescued receipt.
	holder string
}

// v1LockMaterial applies the phase rules of §6.2 and locks the material.
func (k Keeper) v1LockMaterial(ctx context.Context, in v1MaterialLockInput, height uint64) (shared.MutationStatusV1, error) {
	rejected := shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED
	if len(in.taskID) != types.Hash32Len || len(in.bundleHash) != types.Hash32Len || len(in.keyFingerprint) != types.Hash32Len {
		return rejected, errorsmod.Wrap(types.ErrInvalidMaterialReceipt, "task_id, material_bundle_hash and audit_key_fingerprint must be Hash32")
	}
	taskKey := types.NewTaskKey(in.taskID)
	if frozen, err := k.ParamsForTask(ctx, taskKey); err != nil || !v1TaskEnabled(frozen) {
		return rejected, errorsmod.Wrap(types.ErrV1ProtocolDisabled, "the task's frozen parameters do not enable the V1 protocol")
	}
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil || !meta.Sampled || meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED {
		return rejected, errorsmod.Wrap(types.ErrInvalidMaterialReceipt, "task is not a sampled V1 audit without a conclusion")
	}
	lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
	if err != nil {
		return rejected, errorsmod.Wrap(types.ErrInvalidMaterialReceipt, "task has no material record")
	}
	awaitingLate := lock.Phase == types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE
	if !in.isReupload {
		switch {
		case lock.AwaitingReuploadReceipt:
			return rejected, status.Error(codes.InvalidArgument, "a re-upload is awaited; a first-upload receipt is refused")
		case lock.LockedHeight != 0:
			if bytes.Equal(lock.BundleHash, in.bundleHash) {
				return shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, nil
			}
			return rejected, status.Error(codes.AlreadyExists, "a different material is already locked")
		case lock.Phase != types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD && !awaitingLate:
			return rejected, status.Error(codes.FailedPrecondition, "no first upload is awaited")
		}
	} else {
		switch {
		case !lock.ReuploadUsed:
			return rejected, status.Error(codes.FailedPrecondition, "no re-upload was requested")
		case lock.AwaitingReuploadReceipt && in.lockedAt <= lock.ReuploadRequestedHeight:
			// §6.2 第 5 条: a re-upload receipt locked before the request is a
			// replay of an older lock.
			return rejected, status.Error(codes.InvalidArgument, "a re-upload must be locked after the re-upload was requested")
		case !lock.AwaitingReuploadReceipt:
			if bytes.Equal(lock.BundleHash, in.bundleHash) {
				return shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, nil
			}
			return rejected, status.Error(codes.AlreadyExists, "a different re-upload is already locked")
		}
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return rejected, err
	}
	// C4 code audit round 1 M1: a receipt the Task Builder received before a
	// timed-out window closed (its signed height is not after the height the
	// late window opened at) is on time; only its chain submission was late.
	// This applies only to a late window opened by a timeout, never to one
	// opened because a re-upload was unusable (that one records the dispute
	// height as both the re-upload request and the late opening).
	onTime := awaitingLate && lock.LateOpenedHeight != lock.ReuploadRequestedHeight && in.lockedAt <= lock.LateOpenedHeight
	panel := k.v1PanelOf()
	windows := panel.MaterialWindows(params)
	oldDue := lock.DueHeight
	lock.BundleHash, lock.SizeBytes, lock.KeyFingerprint = append([]byte(nil), in.bundleHash...), in.sizeBytes, append([]byte(nil), in.keyFingerprint...)
	lock.LockedHeight, lock.Phase, lock.DueHeight, lock.AwaitingReuploadReceipt = height, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, 0, false
	lock.HolderBuilder = in.holder
	if onTime {
		// Undo the late window: no late period, no forced last verify window.
		if err := k.V1C2.RecentLate.Remove(ctx, types.NewDeadlineIndexKey(lock.LateOpenedHeight, taskKey)); err != nil {
			return rejected, err
		}
		lock.LateRecoveryUsed, lock.LateOpenedHeight, lock.LatePeriod = false, 0, 0
	} else if awaitingLate || lock.LateRecoveryUsed {
		// After a late window only one last verify window is left (§6.1).
		lock.ReuploadUsed = true
	}
	if oldDue != 0 {
		if err := k.V1C2.MaterialDue.Remove(ctx, types.NewDeadlineIndexKey(oldDue, taskKey)); err != nil {
			return rejected, err
		}
	}
	if err := k.V1C2.MaterialLock.Set(ctx, taskKey, lock); err != nil {
		return rejected, err
	}
	if awaitingLate {
		if err := k.v1SetLate(ctx, lock.Worker, taskKey, false, height); err != nil {
			return rejected, err
		}
		if !onTime {
			if err := k.v1ChargeLateSubmission(ctx, params, lock, taskKey, height); err != nil {
				return rejected, err
			}
		}
	}
	if err := k.V1StartOutageWindow(ctx, taskKey); err != nil {
		return rejected, err
	}
	verifyDeadline, overflow := checkedHeightAdd(height, windows.Verify)
	if overflow {
		return rejected, errorsmod.Wrap(types.ErrInvariantBroken, "verify window overflows")
	}
	meta, err = k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return rejected, err
	}
	if err := panel.OnMaterialLocked(ctx, meta, lock, verifyDeadline); err != nil {
		return rejected, err
	}
	return shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, emitTypedEvent(ctx, &types.EventV1MaterialLocked{
		TaskId: append([]byte(nil), taskKey...), Worker: lock.Worker, BundleHash: append([]byte(nil), lock.BundleHash...),
		VerifyDeadlineHeight: verifyDeadline, IsReupload: in.isReupload,
	})
}

// v1ChargeLateSubmission books a late submission in the 7-day ledger (§3.4
// 情形 1/2): one entry per settlement period; the first
// anchor_timeout_free_count periods in the window are free, every later one
// is charged anchor_timeout_slash_bps of the bond, into the security fund. The
// batch is not forfeited.
func (k Keeper) v1ChargeLateSubmission(ctx context.Context, params types.TaskParamsV1, lock types.MaterialLockState, taskKey types.TaskKey, height uint64) error {
	v := params.Verification
	workerKey, err := k.v1WorkerKey(lock.Worker)
	if err != nil {
		return err
	}
	ledger, err := k.V1C2.LateLedger.Get(ctx, workerKey)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	ledger.Worker = lock.Worker
	kept := ledger.LatePeriods[:0:0]
	listed := false
	for _, entry := range ledger.LatePeriods {
		if v.AnchorTimeoutRollingWindowBlocks != 0 && height-min(height, entry.Height) >= v.AnchorTimeoutRollingWindowBlocks {
			continue
		}
		kept = append(kept, entry)
		// C5: a booked probe refusal is its own entry, never the period's.
		listed = listed || (entry.Period == lock.LatePeriod && !entry.ProbeRefusal)
	}
	if listed {
		ledger.LatePeriods = kept
		return k.V1C2.LateLedger.Set(ctx, workerKey, ledger)
	}
	if len(kept) >= types.V1LateLedgerEntriesMax {
		kept = kept[1:]
	}
	count := uint32(len(kept)) + 1
	charged := count > v.AnchorTimeoutFreeCount
	kept = append(kept, types.V1LatePeriodEntryV1{Period: lock.LatePeriod, Height: height, Charged: charged})
	ledger.LatePeriods = kept
	if err := k.V1C2.LateLedger.Set(ctx, workerKey, ledger); err != nil {
		return err
	}
	if err := k.v1ScheduleFaultLedgerPrune(ctx, workerKey, height, v.AnchorTimeoutRollingWindowBlocks); err != nil {
		return err
	}
	slashed := uint64(0)
	bps := uint32(0)
	if charged {
		bps = v.AnchorTimeoutSlashBps
		hub, ok := k.v1C2Hub()
		if !ok {
			return errorsmod.Wrap(types.ErrInvariantBroken, "the Hub keeper does not support V1 penalties")
		}
		base, err := hub.V1BondSlashBase(ctx, lock.Worker)
		if err != nil {
			return err
		}
		amount, ok := mulDivFloorRound(base, uint64(bps), uint64(types.BasisPointsMaximum))
		if !ok {
			return errorsmod.Wrap(types.ErrInvariantBroken, "late slash overflows")
		}
		if amount > 0 {
			sum := sha256.Sum256(append(append([]byte(v1LatePenaltyDomain+sdkChainID(ctx)), workerKey...), shared.Uint64BE(lock.LatePeriod)...))
			result, err := k.v1ApplyPenalty(ctx, hub, hubtypes.V1WorkerPenaltyRequest{
				OperatorAddress: lock.Worker, TaskID: append([]byte(nil), taskKey...), SourceID: sum[:], Requested: amount, Height: height,
				Destination: hubtypes.SlashDestination_SLASH_DESTINATION_SECURITY_FUND,
			})
			if err != nil {
				return err
			}
			slashed = result.Applied
		}
	}
	return emitTypedEvent(ctx, &types.EventV1LateSubmissionCharged{
		Worker: lock.Worker, Period: lock.LatePeriod, LatePeriodsInWindow: count, SlashBps: bps, Slashed: shared.NewAmount(slashed),
	})
}

// BatchAttestMaterialReceipts locks material receipts of sampled tasks. Items
// are independent: a refused one is reported REJECTED and leaves the others.
func (m msgServer) BatchAttestMaterialReceipts(ctx context.Context, req *types.MsgBatchAttestMaterialReceipts) (*types.MsgBatchAttestMaterialReceiptsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "material receipt batch is required")
	}
	if _, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(req.Items) == 0 || len(req.Items) > types.V1MaxMaterialItemsPerTx {
		return nil, status.Error(codes.InvalidArgument, "material receipt batch must hold 1..256 items")
	}
	// Whether a task is a V1 audit is fixed by its frozen parameters (checked
	// per item in v1LockMaterial), never by the parameters in force: a task
	// sampled before a change of the switch is still served.
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := m.k.dispatchSubmitterAuthority(ctx, req.SubmitterAddress, height); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	results := make([]types.BatchItemResultV1, len(req.Items))
	for index, item := range req.Items {
		results[index] = types.BatchItemResultV1{
			ItemIndex: uint32(index), ObjectId: append([]byte(nil), item.TaskId...), Status: shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED,
		}
		if len(item.TaskId) != types.Hash32Len || item.LockedAtHeight == 0 || item.LockedAtHeight > height {
			continue
		}
		itemCtx, commit := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(itemCtx)
		holder, err := m.k.taskBuilderOfSubmitter(cache, types.NewTaskKey(item.TaskId), item.TaskId, req.SubmitterAddress)
		if err != nil || holder == "" {
			continue
		}
		mutation, err := m.k.v1LockMaterial(cache, v1MaterialLockInput{
			taskID: item.TaskId, bundleHash: item.MaterialBundleHash, keyFingerprint: item.AuditKeyFingerprint,
			sizeBytes: item.MaterialSizeBytes, isReupload: item.IsReupload, lockedAt: item.LockedAtHeight, holder: holder,
		}, height)
		if err != nil {
			sdkCtx.Logger().Debug("V1 material receipt refused", "index", index, "error", err.Error())
			continue
		}
		if mutation == shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED && m.k.v1TaskBudgetReserved(cache, types.NewTaskKey(item.TaskId)) {
			// The Task Builder's gas for an item that changed the lock is
			// reimbursed from the task's reserve, keyed by the item's index
			// (CHAINFIX1; C4 §3.3 row 1). As for the Worker's self-rescue,
			// an item whose budget is no longer reserved is simply not
			// reimbursed: the post handler would refuse the whole
			// transaction.
			if err := m.k.recordTaskGasReimbursementIntent(cache, item.TaskId, uint32(index),
				types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_MATERIAL_ATTEST); err != nil {
				sdkCtx.Logger().Debug("V1 material receipt refused", "index", index, "error", err.Error())
				continue
			}
		}
		commit()
		results[index].Status = mutation
	}
	if err := m.k.v1NoteBuilderTx(ctx, height); err != nil {
		return nil, err
	}
	return &types.MsgBatchAttestMaterialReceiptsResponse{Results: results}, nil
}

// ResolveMaterialDispute is the Task Builder's ruling on a report that the
// locked material is unusable (§6.1 第 3 条). The chain cannot fetch the
// object; it checks the ruling against the facts it states and refuses an
// inconsistent one. The ruling applies atomically: package B closes the
// answered report before the ruling's consequences read it.
func (m msgServer) ResolveMaterialDispute(ctx context.Context, req *types.MsgResolveMaterialDispute) (*types.MsgResolveMaterialDisputeResponse, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	response, err := m.resolveMaterialDispute(sdk.WrapSDKContext(cacheCtx), req)
	if err != nil {
		return nil, err
	}
	write()
	return response, nil
}

func (m msgServer) resolveMaterialDispute(ctx context.Context, req *types.MsgResolveMaterialDispute) (*types.MsgResolveMaterialDisputeResponse, error) {
	if req == nil || len(req.TaskId) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "task_id must be Hash32")
	}
	if len(req.ObservedBundleHash) != 0 && len(req.ObservedBundleHash) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "observed_bundle_hash must be empty or Hash32")
	}
	if len(req.UsedKeyFingerprint) != 0 && len(req.UsedKeyFingerprint) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "used_key_fingerprint must be empty or Hash32")
	}
	if req.FailedCheckItem > 5 {
		return nil, status.Error(codes.InvalidArgument, "failed_check_item must be 0..5")
	}
	if _, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, _, err := m.k.canonicalAddress("reporter_verifier", req.ReporterVerifier); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	taskKey := types.NewTaskKey(req.TaskId)
	params, err := m.k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return nil, status.Error(codes.NotFound, "task is unknown")
	}
	if !v1TaskEnabled(params) {
		return nil, errorsmod.Wrap(types.ErrV1ProtocolDisabled, "material disputes require the V1 protocol")
	}
	ruler, err := m.k.taskBuilderOfSubmitter(ctx, taskKey, req.TaskId, req.SubmitterAddress)
	if err != nil || ruler == "" {
		return nil, status.Error(codes.PermissionDenied, "submitter is not a Task Builder of the task")
	}
	meta, err := m.k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil || !meta.Sampled || meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED {
		return nil, errorsmod.Wrap(types.ErrInvalidMaterialDispute, "task is not a sampled V1 audit without a conclusion")
	}
	lock, err := m.k.V1C2.MaterialLock.Get(ctx, taskKey)
	if err != nil || lock.Phase != types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED {
		return nil, errorsmod.Wrap(types.ErrInvalidMaterialDispute, "no locked material is under verification")
	}
	// C4 code audit round 2 N1: only the Task Builder that holds the locked
	// object can see it, so only it rules on it. A Task Builder that never
	// received the object would rule cause A and let a split upload escape.
	// Package B (audit round 1, 问题 6): a lock that names no holder (written
	// before the field existed) takes no ruling at all; the task runs out its
	// windows instead.
	if lock.HolderBuilder == "" {
		return nil, status.Error(codes.FailedPrecondition, "the locked material names no holding Task Builder")
	}
	if ruler != lock.HolderBuilder {
		return nil, status.Error(codes.PermissionDenied, "only the Task Builder holding the locked material rules on it")
	}
	panel := m.k.v1PanelOf()
	inReference, err := panel.InReferenceStage(ctx, taskKey)
	if err != nil {
		return nil, err
	}
	// Package B (第 9 项): a ruling answers an open BUILDER_UNAVAILABLE report
	// of reporter_verifier in the current stage on this locked material, and
	// closes it.
	if err := m.k.v1TakeOpenBuilderReport(ctx, taskKey, req.ReporterVerifier, inReference, lock, req.Outcome, height); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	hashMatches := bytes.Equal(req.ObservedBundleHash, lock.BundleHash)
	keyMatches := len(req.UsedKeyFingerprint) == types.Hash32Len && bytes.Equal(req.UsedKeyFingerprint, lock.KeyFingerprint)
	causeB := hashMatches && req.FailedCheckItem >= 1 && keyMatches && !lock.BundleVerifiedFetched && !inReference
	switch req.Outcome {
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND:
		if req.FailedCheckItem != 0 {
			return nil, errorsmod.Wrap(types.ErrInvalidMaterialDispute, "an infrastructure ruling carries no failed check item")
		}
		if err := panel.OnMaterialInfraOutage(ctx, taskKey); err != nil {
			return nil, err
		}
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_VALID_FALSE_REPORT:
		if !hashMatches || req.FailedCheckItem != 0 {
			return nil, errorsmod.Wrap(types.ErrInvalidMaterialDispute, "a false-report ruling needs the locked hash and no failed check")
		}
		lock.BundleVerifiedFetched = true
		if err := m.k.V1C2.MaterialLock.Set(ctx, taskKey, lock); err != nil {
			return nil, err
		}
		if err := panel.OnFalseMaterialReport(ctx, taskKey, req.ReporterVerifier); err != nil {
			return nil, err
		}
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD:
		if !causeB || lock.LateRecoveryUsed {
			return nil, status.Error(codes.FailedPrecondition, "a re-upload ruling needs cause B (locked hash, a failed check under the locked key), before any verified fetch or reference stage, and before a late window")
		}
		// Package B (audit round 1, 问题 2): the panel waits for the new
		// material; no seat's commit deadline runs out meanwhile.
		if err := panel.OnMaterialRecalled(ctx, taskKey); err != nil {
			return nil, err
		}
		windows := panel.MaterialWindows(params)
		if !lock.ReuploadUsed {
			deadline, overflow := checkedHeightAdd(height, windows.Reupload)
			if overflow {
				return nil, errorsmod.Wrap(types.ErrInvariantBroken, "re-upload window overflows")
			}
			lock.ReuploadUsed, lock.AwaitingReuploadReceipt = true, true
			lock.ReuploadRequestedHeight, lock.ReuploadDeadlineHeight = height, deadline
			lock.Phase, lock.DueHeight = types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD, deadline
			if err := m.k.v1SetMaterial(ctx, taskKey, lock, 0); err != nil {
				return nil, err
			}
			if err := m.k.V1StartOutageWindow(ctx, taskKey); err != nil {
				return nil, err
			}
			break
		}
		// The re-upload is unusable too: the late window, counted from the
		// re-upload deadline (§6.1 第 3 条).
		late, overflow := checkedHeightAdd(lock.ReuploadDeadlineHeight, params.Verification.AnchorLateWindowBlocks)
		if overflow {
			return nil, errorsmod.Wrap(types.ErrInvariantBroken, "late window overflows")
		}
		late = max(late, height+1)
		lock.AwaitingReuploadReceipt, lock.ReuploadRequestedHeight = true, height
		if err := m.k.v1OpenLateWindow(ctx, taskKey, lock, late, height); err != nil {
			return nil, err
		}
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_SECOND_CORRUPT_EXPIRED:
		if !causeB || !lock.LateRecoveryUsed {
			return nil, status.Error(codes.FailedPrecondition, "an expiry ruling needs cause B after the late window, before any verified fetch or reference stage")
		}
		if err := m.k.v1ExpireMaterial(ctx, taskKey); err != nil {
			return nil, err
		}
	default:
		return nil, errorsmod.Wrap(types.ErrInvalidMaterialDispute, "outcome is not registered")
	}
	if err := m.k.v1CountDispute(ctx, lock, req.Outcome); err != nil {
		return nil, err
	}
	if err := m.k.v1NoteBuilderTx(ctx, height); err != nil {
		return nil, err
	}
	return &types.MsgResolveMaterialDisputeResponse{}, emitTypedEvent(ctx, &types.EventV1MaterialDisputeResolved{
		TaskId: append([]byte(nil), req.TaskId...), Worker: lock.Worker, ReporterVerifier: req.ReporterVerifier, Outcome: req.Outcome,
		ObservedBundleHash: append([]byte(nil), req.ObservedBundleHash...), FailedCheckItem: req.FailedCheckItem,
		UsedKeyFingerprint: append([]byte(nil), req.UsedKeyFingerprint...),
	})
}

func (k Keeper) v1CountDispute(ctx context.Context, lock types.MaterialLockState, outcome types.MaterialDisputeOutcomeV1) error {
	workerKey, err := k.v1WorkerKey(lock.Worker)
	if err != nil {
		return err
	}
	key := collections.Join(workerKey, lock.DispatchPeriod)
	counts, err := k.V1C2.DisputeCounts.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	counts.Worker, counts.Period = lock.Worker, lock.DispatchPeriod
	switch outcome {
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND:
		counts.InfraOutage++
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD:
		counts.ObjectCorrupt++
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_VALID_FALSE_REPORT:
		counts.FalseReport++
	case types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_SECOND_CORRUPT_EXPIRED:
		counts.SecondCorrupt++
	}
	return k.V1C2.DisputeCounts.Set(ctx, key, counts)
}

// V1MarkMaterialVerifiedFetched is C3's call once a Verifier revealed a valid
// result on the locked material: from then on no dispute can blame the
// Worker for it.
func (k Keeper) V1MarkMaterialVerifiedFetched(ctx context.Context, taskKey types.TaskKey) error {
	lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil || lock.BundleVerifiedFetched {
		return err
	}
	lock.BundleVerifiedFetched = true
	return k.V1C2.MaterialLock.Set(ctx, taskKey, lock)
}

// ---- back-dated outages (C1 OnRetroactiveOutage, R3-06) ---------------------

// v1NoteRecentLate remembers a late window opened by a window expiry, so that
// a back-dated outage can give the window back.
func (k Keeper) v1NoteRecentLate(ctx context.Context, taskKey types.TaskKey, height uint64) error {
	return k.V1C2.RecentLate.Set(ctx, types.NewDeadlineIndexKey(height, taskKey))
}

// v1OnRetroactiveOutage rolls back the late windows that the back-dated
// outage [fromHeight, height) would have prevented: a window that expired
// inside the range and opened the late window is reopened, extended by the
// newly paused blocks (within the task's outage allowance). Bounded by the
// late windows opened in the last V1OutageRetroactiveMaxBlocks blocks.
func (k Keeper) v1OnRetroactiveOutage(ctx context.Context, fromHeight, height, added uint64) error {
	if added == 0 {
		return nil
	}
	// Range iteration over the back-dated heights only (code audit round 1,
	// 问题 3): at most V1OutageRetroactiveMaxBlocks heights.
	var keys []types.DeadlineIndexKey
	for at := fromHeight; at < height; at++ {
		iter, err := k.V1C2.RecentLate.Iterate(ctx, collections.NewPrefixedPairRange[uint64, types.Hash32Key](at))
		if err != nil {
			return err
		}
		for ; iter.Valid(); iter.Next() {
			key, err := iter.Key()
			if err != nil {
				iter.Close()
				return err
			}
			keys = append(keys, types.NewDeadlineIndexKey(key.K1(), append(types.TaskKey(nil), key.K2()...)))
		}
		if err := iter.Close(); err != nil {
			return err
		}
	}
	for _, key := range keys {
		if err := k.V1C2.RecentLate.Remove(ctx, key); err != nil {
			return err
		}
		taskKey := types.NewTaskKey(key.K2())
		lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
		if err != nil || lock.Phase != types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE || lock.LateOpenedHeight != key.K1() {
			continue
		}
		meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
		if err != nil || meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED {
			continue
		}
		params, err := k.ParamsForTask(ctx, taskKey)
		if err != nil {
			return err
		}
		allowance := uint64(0)
		if params.Verification.OutageExtensionMaxBlocks > meta.OutageExtUsed {
			allowance = params.Verification.OutageExtensionMaxBlocks - meta.OutageExtUsed
		}
		extension := min(added, allowance)
		if extension == 0 {
			continue
		}
		meta.OutageExtUsed += extension
		if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
			return err
		}
		due, overflow := checkedHeightAdd(height, extension)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "reopened window overflows")
		}
		old := lock.DueHeight
		lock.Phase, lock.DueHeight, lock.LateRecoveryUsed, lock.LateOpenedHeight = types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, due, false, 0
		if lock.ReuploadUsed && lock.AwaitingReuploadReceipt {
			lock.Phase, lock.ReuploadDeadlineHeight = types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD, due
		}
		if err := k.v1SetMaterial(ctx, taskKey, lock, old); err != nil {
			return err
		}
		if err := k.v1SetLate(ctx, lock.Worker, taskKey, false, height); err != nil {
			return err
		}
	}
	return nil
}

// v1PruneRecentLate drops the late windows too old to be rolled back.
func (k Keeper) v1PruneRecentLate(ctx context.Context, height uint64, limit int) error {
	if height <= types.V1OutageRetroactiveMaxBlocks {
		return nil
	}
	keys, err := v1DueTasks(ctx, k.V1C2.RecentLate, height-types.V1OutageRetroactiveMaxBlocks-1, uint32(limit))
	if err != nil {
		return err
	}
	if len(keys) > limit {
		keys = keys[:limit]
	}
	for _, key := range keys {
		if err := k.V1C2.RecentLate.Remove(ctx, key); err != nil {
			return err
		}
	}
	return nil
}
