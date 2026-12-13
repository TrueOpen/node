package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/wire/dispatch"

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
