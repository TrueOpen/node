package keeper

import (
	"context"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: the Verifier panel of a sampled task, the reference
// Verifier group and the Verifier faults.
//
// C3 is the panel side of C2 (V1PanelHooks) and completes the C1 hook set:
// NewV1AuditHooks wraps C2's consequences with the panel and marks the set
// as one that concludes every sampled task. A sampled task gets a panel
// drawn from the active pool of its model and environment class (or goes to
// the reference group), the panel commits and reveals through the existing
// verify commit and result messages, and the task concludes by two thirds,
// by the reference group, or without fault as UNVERIFIED_TIMEOUT. Nothing
// here runs while the V1 protocol is off for the task's frozen parameters.

// V1PanelHubKeeper is the part of the Hub the panel reads Verifiers through
// and penalises them with. The real Hub keeper implements it; it is reached
// by type assertion, like V1AuditHubKeeper.
type V1PanelHubKeeper interface {
	V1VerifierBond(ctx context.Context, operatorAddress string) (hubtypes.ServiceBondState, bool, error)
	SuspendV1Verifier(ctx context.Context, operatorAddress string, untilHeight uint64) error
	LiftV1VerifierSuspension(ctx context.Context, operatorAddress string, untilHeight uint64) error
	ApplyV1VerifierPenalty(ctx context.Context, operatorAddress string, taskID, sourceID []byte, requested, height uint64) (uint64, bool, error)
	V1BondSlashBase(ctx context.Context, operatorAddress string) (uint64, error)
	SetV1Tombstone(ctx context.Context, operatorAddress string, height uint64) error
	V1HubParams(ctx context.Context) (hubtypes.HubParamsV2, error)
}

func (k Keeper) v1C3Hub() (V1PanelHubKeeper, error) {
	hub, ok := k.hubKeeper.(V1PanelHubKeeper)
	if !ok {
		return nil, fmt.Errorf("the Hub keeper does not support the V1 Verifier panel")
	}
	return hub, nil
}

// v1PanelHooks implements V1PanelHooks.
type v1PanelHooks struct{ k Keeper }

// v1AuditHooks is the complete production hook set: C2's consequences with
// the C3 panel. It implements V1AuditConclusionHooks: every sampled task is
// concluded (by its panel, the reference group, a timeout without fault, or
// C2's material and life-cap rules).
type v1AuditHooks struct {
	V1ConsequenceHooks
}

// ConcludesEverySampledTask marks the complete set.
func (v1AuditHooks) ConcludesEverySampledTask() {}

// NewV1AuditHooks returns the complete V1 hook set of the app.
func NewV1AuditHooks(k Keeper) V1AuditConclusionHooks {
	return v1AuditHooks{V1ConsequenceHooks: NewV1ConsequenceHooks(k, v1PanelHooks{k: k})}
}

// WireV1Audit binds the complete hook set, registers the C3 parameter check
// and marks the audit wired, which is what lets the V1 protocol be switched
// on. The app calls it once at construction.
func (k Keeper) WireV1Audit() error {
	k.SetV1AuditHooks(NewV1AuditHooks(k))
	k.AddV1ParamsCheck(types.ValidateV1C3Lifecycle)
	return k.MarkV1AuditWired()
}

func (h v1PanelHooks) MaterialWindows(params types.TaskParamsV1) V1MaterialWindows {
	upload, reupload, verify, reference := params.Verification.V1MaterialWindowsOf()
	return V1MaterialWindows{Upload: upload, Reupload: reupload, Verify: verify, Reference: reference}
}

func (h v1PanelHooks) OnTaskSampled(ctx context.Context, meta types.TaskAuditMetaState) error {
	return h.k.v1PanelOnSampled(ctx, meta)
}

func (h v1PanelHooks) OnMaterialLocked(ctx context.Context, meta types.TaskAuditMetaState, lock types.MaterialLockState, verifyDeadline uint64) error {
	return h.k.v1PanelOnMaterialLocked(ctx, types.NewTaskKey(meta.TaskId), verifyDeadline)
}

func (h v1PanelHooks) InReferenceStage(ctx context.Context, taskKey types.TaskKey) (bool, error) {
	panel, err := h.k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return panel.Stage == types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, nil
}

func (h v1PanelHooks) OnFalseMaterialReport(ctx context.Context, taskKey types.TaskKey, verifier string) error {
	return h.k.v1PanelOnFalseReport(ctx, taskKey, verifier)
}

func (h v1PanelHooks) DataUnavailableReporter(ctx context.Context, taskKey types.TaskKey, submitter string, height uint64) (V1DataUnavailableReporter, error) {
	return h.k.v1PanelDataUnavailableReporter(ctx, taskKey, submitter, height)
}

func (h v1PanelHooks) OnWorkerEvidenceInvalid(ctx context.Context, taskKey types.TaskKey, reporter string) error {
	return h.k.v1PanelOnWorkerEvidenceInvalid(ctx, taskKey, reporter)
}

func (h v1PanelHooks) OnMaterialRecalled(ctx context.Context, taskKey types.TaskKey) error {
	return h.k.v1PanelOnMaterialRecalled(ctx, taskKey)
}

func (h v1PanelHooks) OnMaterialInfraOutage(ctx context.Context, taskKey types.TaskKey) error {
	panel, err := h.k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	panel.InfraOutageExcused = true
	return h.k.V1C3.Panel.Set(ctx, taskKey, panel)
}

func (h v1PanelHooks) OnAuditClosed(ctx context.Context, meta types.TaskAuditMetaState) error {
	taskKey := types.NewTaskKey(meta.TaskId)
	// Package B: the task's material-unavailable reports go (and a false
	// WORKER_EVIDENCE_INVALID report is charged) while the panel is still
	// there to tell whether it was excused.
	if err := h.k.v1DataUnavailableOnClose(ctx, meta); err != nil {
		return err
	}
	if err := h.k.V1C3.TaskEnv.Remove(ctx, taskKey); err != nil {
		return err
	}
	return h.k.v1PanelClose(ctx, taskKey)
}

// v1C3ValidateSwitch is the C3 part of the V1 switch check: the Hub panel
// support, Hub parameters at schema version 3 that enforce the third-party
// validator separation (two-way with the Hub check), and the complete life
// cap sum.
func (k Keeper) v1C3ValidateSwitch(ctx context.Context, params types.TaskParamsV1) error {
	hub, err := k.v1C3Hub()
	if err != nil {
		return err
	}
	hubParams, err := hub.V1HubParams(ctx)
	if err != nil {
		return err
	}
	if err := hubtypes.ValidateV1C3HubParamsForV1(hubParams); err != nil {
		return err
	}
	return types.ValidateV1C3Lifecycle(params)
}

// v1C3TaskParams returns the task's frozen parameters and whether the V1
// protocol is on for them.
func (k Keeper) v1C3TaskParams(ctx context.Context, taskKey types.TaskKey) (types.TaskParamsV1, bool, error) {
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return params, false, err
	}
	return params, v1TaskEnabled(params), nil
}

func (k Keeper) v1C3AddrKey(field, address string) (types.AddrKey, error) {
	key, err := k.sessionAddressToStore(field, address)
	if err != nil {
		return nil, errorsmod.Wrapf(types.ErrInvariantBroken, "%s %q is not a canonical address", field, address)
	}
	return key, nil
}

func (k Keeper) v1C3AddrString(key types.AddrKey) (string, error) {
	return k.addressCodec.BytesToString(sdk.AccAddress(key))
}
