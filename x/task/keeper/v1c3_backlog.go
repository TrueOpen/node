package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: the reference backlog of a (model, environment class),
// the dispatch pause it triggers, lost reference coverage, and the dispatch
// admission rules that follow from them (§3.1 第 4 条, R3-08, R3-10).

func v1BacklogKey(modelID []byte, env string) collections.Pair[types.Hash32Key, types.Hash32Key] {
	return collections.Join(types.Hash32Key(modelID), types.Hash32Key(types.V1EnvClassHash(env)))
}

// v1Backlog reads the backlog row of a pair (a fresh row when none).
func (k Keeper) v1Backlog(ctx context.Context, modelID []byte, env string) (types.ModelEnvVerifyBacklogState, error) {
	backlog, err := k.V1C3.Backlog.Get(ctx, v1BacklogKey(modelID, env))
	if errIsNotFound(err) {
		return types.ModelEnvVerifyBacklogState{ModelId: v1CloneBytes(modelID), EnvClassId: env}, nil
	}
	return backlog, err
}

func (k Keeper) v1SetBacklog(ctx context.Context, backlog types.ModelEnvVerifyBacklogState) error {
	return k.V1C3.Backlog.Set(ctx, v1BacklogKey(backlog.ModelId, backlog.EnvClassId), backlog)
}

// v1PauseLine is T_pause = max(min_ref_backlog_pause_floor, C_ref).
func (k Keeper) v1PauseLine(ctx context.Context, modelID []byte, env string, params types.TaskParamsV1) (line, capacity uint64, err error) {
	refs, err := k.v1CoveringReferences(ctx, modelID, env)
	if err != nil {
		return 0, 0, err
	}
	hub, err := k.v1C3Hub()
	if err != nil {
		return 0, 0, err
	}
	for _, ref := range refs {
		bond, exists, err := hub.V1VerifierBond(ctx, ref.OperatorAddress)
		if err != nil {
			return 0, 0, err
		}
		capacity += v1VerifierCapacity(bond, exists, params)
	}
	return max(uint64(params.Verification.MinRefBacklogPauseFloor), capacity), capacity, nil
}

// v1BacklogReferenceEnter counts a task entering the reference stage and
// pauses new dispatch of the pair once ref_arb_inflight reaches T_pause.
func (k Keeper) v1BacklogReferenceEnter(ctx context.Context, modelID []byte, env string, params types.TaskParamsV1, height uint64) error {
	backlog, err := k.v1Backlog(ctx, modelID, env)
	if err != nil {
		return err
	}
	backlog.RefArbInflight++
	line, _, err := k.v1PauseLine(ctx, modelID, env, params)
	if err != nil {
		return err
	}
	if !backlog.PausedNewDispatch && backlog.RefArbInflight >= line {
		backlog.PausedNewDispatch, backlog.PausedAtHeight = true, height
		backlog.PauseReason = types.V1BacklogPauseReasonReference
		backlog.PauseSeq++
		if err := emitTypedEvent(ctx, &types.EventModelEnvDispatchPaused{
			ModelId: v1CloneBytes(modelID), EnvClassId: env, Reason: types.V1BacklogPauseReasonReference, Height: height,
		}); err != nil {
			return err
		}
	}
	return k.v1SetBacklog(ctx, backlog)
}

// v1BacklogReferenceTimeout counts a reference arbitration that timed out.
func (k Keeper) v1BacklogReferenceTimeout(ctx context.Context, modelID []byte, env string) error {
	backlog, err := k.v1Backlog(ctx, modelID, env)
	if err != nil {
		return err
	}
	backlog.ReferenceTimeouts++
	return k.v1SetBacklog(ctx, backlog)
}

// v1BacklogPanelClosed releases a concluded panel's counts and lifts the
// backlog pause once C_ref > 0 and ref_arb_inflight <= T_pause / 2.
func (k Keeper) v1BacklogPanelClosed(ctx context.Context, panel types.V1PanelAssignmentState, params types.TaskParamsV1, height uint64) error {
	backlog, err := k.v1Backlog(ctx, panel.ModelId, panel.RequiredEnvClassId)
	if err != nil {
		return err
	}
	if backlog.InflightPanels > 0 {
		backlog.InflightPanels--
	}
	if panel.Stage == types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE && backlog.RefArbInflight > 0 {
		backlog.RefArbInflight--
	}
	if backlog.PausedNewDispatch {
		line, capacity, err := k.v1PauseLine(ctx, panel.ModelId, panel.RequiredEnvClassId, params)
		if err != nil {
			return err
		}
		if capacity > 0 && backlog.RefArbInflight <= line/2 {
			backlog.PausedNewDispatch, backlog.PausedAtHeight, backlog.PauseReason = false, 0, 0
			if err := emitTypedEvent(ctx, &types.EventModelEnvDispatchResumed{
				ModelId: v1CloneBytes(panel.ModelId), EnvClassId: panel.RequiredEnvClassId, Reason: types.V1BacklogPauseReasonReference, Height: height,
			}); err != nil {
				return err
			}
		}
	}
	return k.v1SetBacklog(ctx, backlog)
}

// v1RefreshCoverage updates the coverage of one pair after the reference
// registry changed: covered sets ever_covered and clears the lost-coverage
// height; a pair that was covered and lost its last active reference records
// the height (R3-08) and counts a pause.
func (k Keeper) v1RefreshCoverage(ctx context.Context, modelID []byte, env string, height uint64) error {
	refs, err := k.v1CoveringReferences(ctx, modelID, env)
	if err != nil {
		return err
	}
	backlog, err := k.v1Backlog(ctx, modelID, env)
	if err != nil {
		return err
	}
	switch {
	case len(refs) > 0:
		if backlog.EverCovered && backlog.UncoveredSinceHeight == 0 {
			return nil
		}
		wasUncovered := backlog.UncoveredSinceHeight != 0
		backlog.EverCovered, backlog.UncoveredSinceHeight = true, 0
		if wasUncovered {
			if err := emitTypedEvent(ctx, &types.EventModelEnvDispatchResumed{
				ModelId: v1CloneBytes(modelID), EnvClassId: env, Reason: types.V1BacklogPauseReasonUncovered, Height: height,
			}); err != nil {
				return err
			}
		}
	case backlog.EverCovered && backlog.UncoveredSinceHeight == 0:
		backlog.UncoveredSinceHeight = height
		backlog.PauseSeq++
		if err := emitTypedEvent(ctx, &types.EventModelEnvDispatchPaused{
			ModelId: v1CloneBytes(modelID), EnvClassId: env, Reason: types.V1BacklogPauseReasonUncovered, Height: height,
		}); err != nil {
			return err
		}
	default:
		return nil
	}
	return k.v1SetBacklog(ctx, backlog)
}

// v1OperatorEnvClass is the environment class an operator declared, or "".
func (k Keeper) v1OperatorEnvClass(ctx context.Context, operator string) (string, error) {
	raw, err := k.addressCodec.StringToBytes(operator)
	if err != nil {
		return "", nil
	}
	state, err := k.V1C3.EnvClass.Get(ctx, raw)
	if errIsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return state.EnvClassId, nil
}

// v1AdmitDispatch is the C3 part of V1 dispatch admission:
//
//   - the Worker is not locked to the Verifier role;
//   - with service.enforce_third_party_validator_miner_sep, the Worker's
//     address set touches no bonded validator outside the operator's exempt
//     list;
//   - the Worker declared an environment class the model allows, which a
//     reference Verifier has covered;
//   - while the pair is paused (backlog) or lost its coverage, only an order
//     issued by the cut-off height H_cut (the smaller non-zero of the two)
//     plus pause_propagation_grace_blocks is admitted, and only until
//     H_cut + grace + record_deadline_blocks (R3-08; the issue height is the
//     order's earliest_submit_height, R3-10).
//
// A refused record is MODEL_PROFILE_UNAVAILABLE: no code is registered for
// an uncovered environment class.
func (k Keeper) v1AdmitDispatch(ctx context.Context, worker string, modelID []byte, earliestSubmitHeight, height uint64, params types.TaskParamsV1) error {
	unavailable := types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_PROFILE_UNAVAILABLE
	hub, err := k.v1C3Hub()
	if err != nil {
		return rejectDispatch(unavailable, err)
	}
	bond, _, err := hub.V1VerifierBond(ctx, worker)
	if err != nil {
		return err
	}
	if bond.RoleLock == hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER {
		return rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_WINNER_NOT_ELIGIBLE,
			fmt.Errorf("an operator locked to the Verifier role takes no Worker order"))
	}
	hubParams, err := hub.V1HubParams(ctx)
	if err != nil {
		return err
	}
	if hubParams.Service.EnforceThirdPartyValidatorMinerSep {
		if err := k.v1RequireWorkerValidatorSeparation(ctx, hub, worker); err != nil {
			return rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_WINNER_NOT_ELIGIBLE, err)
		}
	}
	env, err := k.v1OperatorEnvClass(ctx, worker)
	if err != nil {
		return err
	}
	audit, ok := k.v1Hub()
	if !ok {
		return rejectDispatch(unavailable, fmt.Errorf("the Hub keeper does not support the V1 audit"))
	}
	config, found, err := audit.GetModelAuditConfig(ctx, modelID)
	if err != nil {
		return err
	}
	allowed := false
	if found {
		for _, id := range config.AllowedEnvClassIds {
			if id == env && env != "" {
				allowed = true
			}
		}
	}
	if !allowed {
		return rejectDispatch(unavailable, fmt.Errorf("the Worker's environment class is not allowed for the model"))
	}
	backlog, err := k.v1Backlog(ctx, modelID, env)
	if err != nil {
		return err
	}
	if !backlog.EverCovered {
		return rejectDispatch(unavailable, fmt.Errorf("no reference Verifier ever covered the model and environment class"))
	}
	cut := uint64(0)
	if backlog.PausedNewDispatch {
		cut = backlog.PausedAtHeight
	}
	if backlog.UncoveredSinceHeight != 0 && (cut == 0 || backlog.UncoveredSinceHeight < cut) {
		cut = backlog.UncoveredSinceHeight
	}
	if cut == 0 {
		return nil
	}
	grace, overflow := checkedHeightAdd(cut, params.Verification.PausePropagationGraceBlocks)
	if overflow {
		return rejectDispatch(unavailable, fmt.Errorf("pause grace overflows"))
	}
	last, overflow := checkedHeightAdd(grace, params.Dispatch.RecordDeadlineBlocks)
	if overflow || earliestSubmitHeight > grace || height > last {
		return rejectDispatch(unavailable, fmt.Errorf("new dispatch of the model and environment class is paused"))
	}
	return nil
}
