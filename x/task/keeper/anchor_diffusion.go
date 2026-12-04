package keeper

import (
	"context"
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Diffusion step sampling: the anchor audit of image and video generation
// profiles (anchor commitment schema version 3).
//
// Such a task differs from a text anchor-only task in a few places, and only
// there:
//
//   - its receipt carries the delivered file's SHA-256, the spec's work units
//     as its count and the step checker's Merkle root as its only commitment,
//     and only a Task Builder submits it (msg_server_receipt.go);
//   - its audit always uses the Verifier panel and one-step sampling, its two
//     positions are the raw values of DiffusionSamplePositions, and its
//     opening deadline is the opening plus the proof window (anchor.go);
//   - the opening is the whole submission: every accepted opening is recorded
//     as the proof too (anchor.go);
//   - a panel member may abstain with a reason, and a REJECT may leave
//     positions unjudged (anchor_panel_rules.go). An abstention counts as a
//     revealed vote toward no side, earns no seat fee and is never reliable.
//
// The audit row carries no marker of its own. The accepted receipt says which
// kind it is (receiptIsDiffusion): admission checked it one for one against
// the locked Profile, and a Profile version never changes.

// receiptIsDiffusion reports whether an accepted receipt belongs to a
// diffusion profile: it carries the Worker anchor commitment and nothing else.
// A text receipt always carries its value and token commitments too.
func receiptIsDiffusion(commitments []types.EvidenceCommitmentV1) bool {
	return len(commitments) == 1 && commitments[0].EvidenceKind == shared.EvidenceKind_EVIDENCE_KIND_WORKER_ANCHOR_OPENING
}

// anchorTaskIsDiffusion reports whether the audit belongs to a version-3
// receipt. Such an audit is always a panel audit, so any other audit is
// answered without a read. The receipt outlives every step of its audit
// (cleanup waits for the audit, anchor_proof_group.go); were it ever missing,
// the handler keeps the rules it had before version 3 existed, so a text
// audit never depends on this read. Only a store failure is an error.
func (k Keeper) anchorTaskIsDiffusion(ctx context.Context, taskKey types.TaskKey, state types.AnchorAuditState) (bool, error) {
	if !isAnchorPanelAudit(state) {
		return false, nil
	}
	receipt, err := k.ReadInferReceipt(ctx, taskKey)
	if err != nil {
		if errIsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("accepted infer receipt is unavailable: %w", err)
	}
	return receiptIsDiffusion(receipt.RequiredEvidenceCommitments), nil
}

// diffusionPanelParams is the task's parameter body read with the Verifier
// panel audit mode: an audit of version 3 always uses the panel, whatever the
// network's anchor_audit_mode.
func diffusionPanelParams(params types.TaskParamsV1) types.TaskParamsV1 {
	params.Verification.AnchorAuditMode = types.AnchorAuditModePanel
	return params
}

// validateDiffusionPanelParams refuses the admission of an order of a
// diffusion profile when the task parameters, read with the panel audit mode,
// are not a valid panel-mode body: panel size, threshold and vote window, and
// a task retention that outlasts the panel audit.
func validateDiffusionPanelParams(params types.TaskParamsV1) error {
	if err := diffusionPanelParams(params).Validate(); err != nil {
		return fmt.Errorf("the Verifier panel an image or video task needs is not configured: %w", err)
	}
	return nil
}
