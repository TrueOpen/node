package keeper

import (
	"context"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/wire/dispatch"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// SubmitSignedMaterialReceipt is the Worker's self-rescue (C4 §2.1 第 1 条,
// C2 §6.2): the Task Builder signed a material receipt but did not get it on
// chain in time, so the winner Worker submits it itself.
//
// Admission, in order, all stateless or read-only before the lock:
//   - the receipt is schema 1, for this chain, with Hash32 task, bundle and key
//     fingerprint, a 64-byte signature and 0 < received_height_hint <= height;
//   - the submitter is the current ACTIVE Cortex service address of the task's
//     winner Worker;
//   - builder_operator_address is one of the task's selected Task Builders and
//     the receipt verifies under its service key of the signed nonce: the
//     current ACTIVE key, or the previous generation of a rotation when the
//     receipt was received before that key retired. A revoked key is refused.
//
// The lock itself is the same state transition as the Task Builder batch
// (v1LockMaterial): the two-phase rules of C2 §6.2 (a first-upload receipt only
// while no material is locked and no re-upload is awaited; a re-upload receipt
// only while a re-upload is awaited and only if it was received after the
// re-upload was requested), NOOP for the material already locked, refusal of a
// different one. Only a receipt that changed the lock (APPLIED) records a gas
// reimbursement intent; a NOOP never does.
func (m msgServer) SubmitSignedMaterialReceipt(ctx context.Context, req *types.MsgSubmitSignedMaterialReceipt) (*types.MsgSubmitSignedMaterialReceiptResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "signed material receipt is required")
	}
	receipt := req.Receipt
	if receipt.SchemaVersion != types.SignedMaterialReceiptSchemaVersion {
		return nil, status.Error(codes.InvalidArgument, "signed material receipt schema_version must be 1")
	}
	if len(receipt.TaskId) != types.Hash32Len || len(receipt.MaterialBundleHash) != types.Hash32Len ||
		len(receipt.AuditKeyFingerprint) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "task_id, material_bundle_hash and audit_key_fingerprint must be Hash32")
	}
	if len(receipt.BuilderServiceSignature) != types.SignedMaterialReceiptSignatureSize {
		return nil, status.Error(codes.InvalidArgument, "builder_service_signature must be 64-byte compact R||S")
	}
	if _, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	_, builder, err := m.k.canonicalAddress("builder_operator_address", receipt.BuilderOperatorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if receipt.ChainId != sdkCtx.ChainID() {
		return nil, status.Error(codes.InvalidArgument, "signed material receipt is for another chain")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	if receipt.ReceivedHeightHint == 0 || receipt.ReceivedHeightHint > height {
		return nil, status.Error(codes.InvalidArgument, "received_height_hint must be in (0, current height]")
	}
	taskKey := types.NewTaskKey(receipt.TaskId)
	frozen, err := m.k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return nil, status.Error(codes.NotFound, "task is unknown")
	}
	if !v1TaskEnabled(frozen) {
		return nil, errorsmod.Wrap(types.ErrV1ProtocolDisabled, "the task's frozen parameters do not enable the V1 protocol")
	}
	assignment, err := m.k.ReadTaskAssignment(ctx, taskKey)
	if err != nil || assignment.WinnerWorker == "" {
		return nil, status.Error(codes.FailedPrecondition, "task has no winner Worker")
	}
	if err := m.k.RequireCurrentServiceSubmitter(ctx, shared.ParticipantTypeCortexNode, assignment.WinnerWorker, req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.PermissionDenied, "submitter is not the current service address of the task's winner Worker")
	}
	if err := m.k.v1VerifyMaterialReceiptSignature(ctx, taskKey, builder, receipt); err != nil {
		return nil, err
	}
	itemCtx, commit := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(itemCtx)
	mutation, err := m.k.v1LockMaterial(cache, v1MaterialLockInput{
		taskID: receipt.TaskId, bundleHash: receipt.MaterialBundleHash, keyFingerprint: receipt.AuditKeyFingerprint,
		sizeBytes: receipt.MaterialSizeBytes, isReupload: receipt.IsReupload, lockedAt: receipt.ReceivedHeightHint,
		holder: builder,
	}, height)
	if err != nil {
		return nil, err
	}
	if mutation == shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED && m.k.v1TaskBudgetReserved(cache, taskKey) {
		// The post handler refuses an intent whose budget is no longer
		// reserved and would fail the whole transaction; a lock must never
		// depend on its reimbursement, so such a receipt is simply not
		// reimbursed.
		if err := m.k.recordTaskGasReimbursementIntent(cache, receipt.TaskId, 0,
			types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_MATERIAL_SELF_RESCUE); err != nil {
			return nil, err
		}
	}
	commit()
	return &types.MsgSubmitSignedMaterialReceiptResponse{Status: mutation}, nil
}

// v1VerifyMaterialReceiptSignature checks that builder is one of the task's
// selected Task Builders and that the receipt verifies under its service key
// of the signed nonce.
func (k Keeper) v1VerifyMaterialReceiptSignature(ctx context.Context, taskKey types.TaskKey, builder string, receipt types.SignedMaterialReceiptV1) error {
	selection, err := k.loadActiveTaskBuilderSelection(ctx, taskKey, receipt.TaskId)
	if err != nil {
		return status.Error(codes.FailedPrecondition, "active Task Builder selection is unavailable")
	}
	selected := false
	for _, candidate := range selection.SelectedTaskBuilders {
		if candidate == builder {
			selected = true
			break
		}
	}
	if !selected {
		return status.Error(codes.PermissionDenied, "builder_operator_address is not a Task Builder of the task")
	}
	if receipt.ServiceAuthorizationNonce == 0 {
		return status.Error(codes.InvalidArgument, "service_authorization_nonce must be positive")
	}
	binding, err := k.hubKeeper.GetDispatchServiceProofKey(ctx, shared.ParticipantType_PARTICIPANT_TYPE_BUILDER, builder)
	if err != nil || binding.OperatorAddress != builder {
		return status.Error(codes.PermissionDenied, "the Task Builder's service key is unavailable")
	}
	if binding.PreviousRevoked && binding.PreviousAuthorizationNonce == receipt.ServiceAuthorizationNonce {
		// C4 code audit round 1 M2: a generation retired by a revocation may be
		// in other hands; it signs no material receipt.
		return status.Error(codes.PermissionDenied, "the receipt's key generation was revoked")
	}
	key, err := binding.ResolveProofKey(receipt.ServiceAuthorizationNonce)
	if err != nil {
		return status.Error(codes.PermissionDenied, "the receipt's service authorization nonce selects no usable key")
	}
	switch key.Status {
	case dispatch.ProofKeyActive:
		if key.RevokedHeight != 0 || key.PreviousRetiredHeight != 0 {
			return status.Error(codes.PermissionDenied, "the Task Builder's current key is not cleanly active")
		}
	case dispatch.ProofKeyPrevious:
		// A rotation, never a revocation: the receipt must have been received
		// before the old key retired.
		if key.RevokedHeight != 0 || key.PreviousRetiredHeight == 0 || receipt.ReceivedHeightHint >= key.PreviousRetiredHeight {
			return status.Error(codes.PermissionDenied, "the receipt was not signed while its key was current")
		}
	default:
		return status.Error(codes.PermissionDenied, "a revoked Task Builder key signs no material receipt")
	}
	digest, err := types.SignedMaterialReceiptSigningDigest(receipt)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if err := dispatch.VerifyDigestSignature(key.PublicKey, digest[:], receipt.BuilderServiceSignature); err != nil {
		return status.Error(codes.Unauthenticated, "builder_service_signature does not verify")
	}
	return nil
}

func (k Keeper) v1TaskBudgetReserved(ctx context.Context, taskKey types.TaskKey) bool {
	budget, err := k.TaskBudget.Get(ctx, taskKey)
	return err == nil && budget.BudgetStatus == types.TaskBudgetStatus_TASK_BUDGET_STATUS_RESERVED
}

// v1ModelDeliversAuditMaterial reports whether the model is registered as able
// to deliver V1 audit material (ModelAuditConfigState.v1_audit_material_supported,
// C4 code audit round 1 S2). A Hub keeper without the V1 interface supports
// nothing.
func (k Keeper) v1ModelDeliversAuditMaterial(ctx context.Context, modelID []byte) (bool, error) {
	hub, ok := k.v1Hub()
	if !ok {
		return false, nil
	}
	config, found, err := hub.GetModelAuditConfig(ctx, modelID)
	if err != nil {
		return false, err
	}
	return found && config.V1AuditMaterialSupported, nil
}

// v1ConclusionPaysWorker reports the conclusions under which the Worker is
// paid for the task (C4 code audit round 1 L1: only these reimburse the
// Worker's self-rescue gas from the user's reserve).
func v1ConclusionPaysWorker(conclusion types.AuditConclusionV1) bool {
	switch conclusion {
	case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT:
		return true
	default:
		return false
	}
}

// v1ReverseSelfRescueGas returns every MATERIAL_SELF_RESCUE reimbursement of
// the task to its tx fee reserve before settlement: the receipt row keeps its
// facts with a zero amount, the reserve and the running total move back, so
// the settlement neither pays it to the Worker nor charges it to the user. It
// runs once per task (at its conclusion) and visits only this task's receipts.
func (k Keeper) v1ReverseSelfRescueGas(ctx context.Context, taskKey types.TaskKey) error {
	items, err := k.collectTaskGasReimbursements(ctx, taskKey)
	if err != nil {
		return err
	}
	budget, err := k.TaskBudget.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	reserve, err := shared.ParseAmount(budget.TxFeeReserveRemaining)
	if err != nil {
		return err
	}
	total, err := shared.ParseAmount(budget.GasReimbursedTotal)
	if err != nil {
		return err
	}
	moved := false
	for _, item := range items {
		if item.ReimbursementKind != types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_MATERIAL_SELF_RESCUE {
			continue
		}
		amount, err := shared.ParseAmount(item.ReimbursedAmount)
		if err != nil {
			return err
		}
		if amount == 0 {
			continue
		}
		if amount > total {
			return errorsmod.Wrap(types.ErrInvariantBroken, "self-rescue reimbursement exceeds the task's reimbursed total")
		}
		next, overflow := checkedAddUint64(reserve, amount)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "tx fee reserve overflows")
		}
		reserve, total = next, total-amount
		item.ReimbursedAmount = shared.NewAmount(0)
		if err := k.WriteGasReimbursement(ctx, types.NewTaskGasReimbursementKey(taskKey, item.TxHash, item.ItemIndex), item); err != nil {
			return err
		}
		moved = true
	}
	if !moved {
		return nil
	}
	budget.TxFeeReserveRemaining, budget.GasReimbursedTotal = shared.NewAmount(reserve), shared.NewAmount(total)
	return k.TaskBudget.Set(ctx, taskKey, budget)
}

// v1AdmitModelAudit is the C4 dispatch admission rule of a V1 task: a sampled
// task must be able to deliver its audit material, so an order of a model not
// registered for it is refused (otherwise the Worker could not upload and
// would be penalised for it).
func (k Keeper) v1AdmitModelAudit(ctx context.Context, modelID []byte, taskType shared.TaskType) error {
	supported, err := k.v1ModelDeliversAuditMaterial(ctx, modelID)
	if err != nil {
		return err
	}
	if !supported {
		return rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_V1_AUDIT_UNSUPPORTED,
			fmt.Errorf("the model is not registered as delivering V1 audit material"))
	}
	// CHAINFIX1 (package C round 2 N3): a V1 Verifier recomputes from token
	// ids alone; a task that feeds the model audio or images cannot be judged,
	// and every seat drawn for it would be charged a miss.
	if hubtypes.V1MediaInputTaskType(taskType) {
		return rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_V1_AUDIT_UNSUPPORTED,
			fmt.Errorf("a %s task has media input, which the V1 audit cannot judge", taskType))
	}
	return nil
}
