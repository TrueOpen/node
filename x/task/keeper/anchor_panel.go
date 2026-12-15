package keeper

import (
	"context"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"

	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Verifier-panel audit: three Verifiers check the Worker's proof and vote.
//
//	proof recorded ─► round 2 (the panel round) ─► PASS / REJECT ─► provisional verdict
//	                    │  (no panel yet: a new window every           │ publication window
//	                    │   hand-raise window, until its formation      │
//	                    │   deadline)                                  │
//	                    ├─ no decision ─► ends without a verdict      ├─ nobody asks ─► final
//	                    │   (task refunded)                           └─ re-audit (other members)
//	                    └─ threshold UNAVAILABLE ─► Worker timeout:        ├─ opposite decision ─► that one is final
//	                         late submission ─► one late round             └─ anything else ─► provisional stands
//
// An audit has one automatic panel round, as a verification round of the
// logprob flow has no automatic repetition. Drawn members that do not respond
// are their own miss. The later rounds are the one a late submission of the
// Worker opens and the one re-audit somebody pays for.
//
// The audit row records a result (result_height, task_verdict) only when the
// verdict is final, so settlement reads it exactly as it reads any audit and
// holds a PASS round until then. An absent vote is that member's own miss and
// is never read as a statement about the Worker.

// anchorPanelOpenRound returns the index of the audit's open panel round.
func anchorPanelOpenRound(state types.AnchorAuditState) (int, bool) {
	last := len(state.PanelRounds) - 1
	if last < 0 || state.PanelRounds[last].ClosedHeight != 0 {
		return 0, false
	}
	return last, true
}

func anchorOpenChallengeRound(state types.AnchorAuditState) (int, bool) {
	index, open := anchorPanelOpenRound(state)
	return index, open && state.PanelRounds[index].Kind == types.AnchorPanelRoundKindV1_ANCHOR_PANEL_ROUND_KIND_V1_REAUDIT
}

func isAnchorDecision(v types.AnchorVerdictV1) bool {
	return v == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS || v == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT
}

// anchorPanelDueVerdict is the final verdict an audit has reached at height
// without it being recorded yet: a provisional verdict whose publication
// window has ended with no re-audit running. Settlement and the sweep both
// read it, so a late sweep never delays or changes an outcome.
func anchorPanelDueVerdict(state types.AnchorAuditState, height uint64) (types.AnchorVerdictV1, types.AnchorResultSourceV1, bool) {
	if state.ResultHeight != 0 || !isAnchorDecision(state.ProvisionalVerdict) {
		return 0, 0, false
	}
	if _, open := anchorPanelOpenRound(state); open {
		return 0, 0, false
	}
	if state.ReauditRequested && len(state.PanelRounds) > 0 &&
		state.PanelRounds[len(state.PanelRounds)-1].Kind == types.AnchorPanelRoundKindV1_ANCHOR_PANEL_ROUND_KIND_V1_REAUDIT {
		// A closed re-audit records its outcome when it closes.
		return 0, 0, false
	}
	if height < state.PublicationEndHeight {
		return 0, 0, false
	}
	return state.ProvisionalVerdict, types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_VERIFIER_PANEL, true
}

// anchorPanelFee is the fee of one panel round of a task: the share of the
// price a verification round takes. It is recorded on each round; it is paid
// out with the batch settlement, not here.
func (k Keeper) anchorPanelFee(ctx context.Context, taskKey types.TaskKey) uint64 {
	budget, err := k.TaskBudget.Get(ctx, taskKey)
	if err != nil {
		return 0
	}
	receipt, err := k.ReadInferReceipt(ctx, taskKey)
	if err != nil {
		return 0
	}
	priceBid, err := shared.ParseAmount(budget.PriceBid)
	if err != nil {
		return 0
	}
	workerGross, ok := mulDivFloorRound(receipt.GeneratedTokenCount, priceBid, 1_000_000)
	if !ok {
		return 0
	}
	fee, ok := mulDivFloorRound(workerGross, uint64(budget.VerifyRatioBpsSnapshot), uint64(types.BasisPointsMaximum))
	if !ok {
		return 0
	}
	return fee
}

func (k Keeper) setAnchorPanelDue(ctx context.Context, taskKey types.TaskKey, height uint64) error {
	if err := k.clearAnchorPanelDue(ctx, taskKey); err != nil {
		return err
	}
	if height == 0 {
		return nil
	}
	if err := k.AnchorPanelDueIndex.Set(ctx, types.NewDeadlineIndexKey(height, taskKey)); err != nil {
		return err
	}
	return k.AnchorPanelDueHeight.Set(ctx, taskKey, height)
}

func (k Keeper) clearAnchorPanelDue(ctx context.Context, taskKey types.TaskKey) error {
	height, err := k.AnchorPanelDueHeight.Get(ctx, taskKey)
	if err != nil {
		if errIsNotFound(err) {
			return nil
		}
		return err
	}
	if err := removeDeadlineIndex(ctx, k.AnchorPanelDueIndex, taskKey, height); err != nil {
		return err
	}
	return k.AnchorPanelDueHeight.Remove(ctx, taskKey)
}

func (k Keeper) setAnchorPanelMemberIndex(ctx context.Context, taskKey types.TaskKey, members []string, present bool) error {
	var (
		ext       types.ADR0047HubKeeper
		hasExt    bool
		workUnits uint64
	)
	if adr0047LiveHooksEnabled {
		ext, hasExt = k.hubKeeper.(types.ADR0047HubKeeper)
		if hasExt {
			workUnits = k.taskVerifyWorkUnits(ctx, taskKey)
		}
	}
	for _, member := range members {
		raw, err := k.sessionAddressToStore("panel member index", member)
		if err != nil {
			return err
		}
		key := types.NewVerifierActiveJobKey(raw, taskKey)
		var alreadyPresent bool
		if hasExt {
			var hasErr error
			alreadyPresent, hasErr = k.AnchorPanelMemberIndex.Has(ctx, key)
			if hasErr != nil {
				return hasErr
			}
		}
		if present {
			err = k.AnchorPanelMemberIndex.Set(ctx, key)
		} else {
			err = k.AnchorPanelMemberIndex.Remove(ctx, key)
		}
		if err != nil {
			return err
		}
		if hasExt && workUnits > 0 && workUnits <= uint64(1<<62) {
			if present && !alreadyPresent {
				if adjErr := ext.AdjustVerifierInFlightWorkUnits(ctx, member, int64(workUnits)); adjErr != nil {
					return adjErr
				}
			} else if !present && alreadyPresent {
				if adjErr := ext.AdjustVerifierInFlightWorkUnits(ctx, member, -int64(workUnits)); adjErr != nil {
					return adjErr
				}
			}
		}
	}
	return nil
}

// ComputeTaskScaledVerifyVoteWindowBlocks computes the ADR-0047 ceil(3.5 * W)
// scaled verification vote window for heavy multimodal tasks when a baseline
// work-unit threshold is configured on the profile's ADR0047 gate.
func (k Keeper) ComputeTaskScaledVerifyVoteWindowBlocks(ctx context.Context, taskKey types.TaskKey, baseWindowBlocks uint64) uint64 {
	if baseWindowBlocks == 0 || baseWindowBlocks > uint64(^uint32(0)) {
		return baseWindowBlocks
	}
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return baseWindowBlocks
	}
	assignment, _ := k.ReadTaskAssignment(ctx, taskKey)
	_, baselineWorkUnits, _, reqErr := k.resolveTaskADR0047PanelRequirements(ctx, core, assignment)
	if reqErr != nil || baselineWorkUnits == 0 {
		return baseWindowBlocks
	}
	workUnits := k.taskVerifyWorkUnits(ctx, taskKey)
	if workUnits == 0 {
		return baseWindowBlocks
	}
	return uint64(dispatch.ComputeScaledVerifyDeadlineBlocks(uint32(baseWindowBlocks), workUnits, baselineWorkUnits))
}

// retireAnchorPanelWork removes every working row and index of a task's panel
// audit. It runs when the verdict becomes final and again at cleanup.
func (k Keeper) retireAnchorPanelWork(ctx context.Context, taskKey types.TaskKey, state types.AnchorAuditState) error {
	if err := k.dropAnchorPanelSelection(ctx, taskKey); err != nil {
		return err
	}
	if err := k.clearAnchorPanelDue(ctx, taskKey); err != nil {
		return err
	}
	for _, round := range state.PanelRounds {
		if err := k.setAnchorPanelMemberIndex(ctx, taskKey, round.Members, false); err != nil {
			return err
		}
	}
	if err := k.retireAnchorLateWork(ctx, taskKey, state); err != nil {
		return err
	}
	if err := k.clearAnchorPanelExcluded(ctx, taskKey); err != nil {
		return err
	}
	return k.AnchorUnderReviewIndex.Remove(ctx, taskKey)
}

// openAnchorPanelRound appends a new panel round to the audit and freezes its
// candidate window. When no panel can be formed yet, the first panel round
// keeps trying until its formation deadline (formAnchorPanelSelection); any
// other round, or the first one past that deadline, is closed with no
// conclusion and the audit moves on from there. The caller stores the audit
// row.
func (k Keeper) openAnchorPanelRound(
	ctx context.Context,
	taskKey types.TaskKey,
	audit *types.AnchorAuditState,
	kind types.AnchorPanelRoundKindV1,
	height uint64,
) error {
	panelRound := anchorPanelFirstRound + uint32(len(audit.PanelRounds))
	round := types.AnchorPanelRoundState{
		PanelRound: panelRound, Kind: kind, OpenHeight: height,
		PanelFee: strconv.FormatUint(k.anchorPanelFee(ctx, taskKey), 10),
	}
	if audit.LateState != lateStateNone {
		round.Attempt = 1
	}
	audit.PanelRound = panelRound
	audit.PanelRounds = append(audit.PanelRounds, round)
	if err := emitTypedEvent(ctx, &types.EventAnchorPanelRoundOpened{
		TaskId: append([]byte(nil), audit.TaskId...), PanelRound: panelRound, Kind: kind, OpenHeight: height,
	}); err != nil {
		return err
	}
	if err := k.dropAnchorPanelSelection(ctx, taskKey); err != nil {
		return err
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return k.closeAnchorPanelRound(ctx, taskKey, audit, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT, height)
	}
	return k.formAnchorPanelSelection(ctx, taskKey, audit, params, height)
}

// formAnchorPanelSelection freezes the candidate window of the audit's open
// round at height and schedules the round's next step. When the chain does
// not hold enough eligible operators for a panel it hands the round to
// retryOrCloseUnformedAnchorPanel. The caller stores the audit row.
func (k Keeper) formAnchorPanelSelection(
	ctx context.Context,
	taskKey types.TaskKey,
	audit *types.AnchorAuditState,
	params types.TaskParamsV1,
	height uint64,
) error {
	index, open := anchorPanelOpenRound(*audit)
	if !open {
		return nil
	}
	selection, formed, err := k.freezeAnchorPanelSelection(ctx, taskKey, *audit, audit.PanelRounds[index].PanelRound, params, height)
	if err != nil {
		return err
	}
	if !formed {
		return k.retryOrCloseUnformedAnchorPanel(ctx, taskKey, audit, params, height)
	}
	consumer := fmt.Sprintf("%x", []byte(taskKey))
	if err := k.hubKeeper.AcquireBeaconConsumerRef(ctx, selection.Window.WindowRandomnessHeight,
		hubtypes.BeaconConsumerKindVerifierWindow, consumer); err != nil {
		return err
	}
	if err := k.hubKeeper.AcquireBeaconConsumerRef(ctx, selection.Window.SelectionRandomnessHeight,
		hubtypes.BeaconConsumerKindVerifierSelection, consumer); err != nil {
		return err
	}
	if err := k.saveAnchorPanelSelection(ctx, taskKey, selection); err != nil {
		return err
	}
	return k.setAnchorPanelDue(ctx, taskKey, selection.Window.WindowRandomnessHeight)
}

// anchorPanelFormationDeadline is the last height at which the first panel
// round of an audit (kind INITIAL, not the round of a late submission) may
// still form its panel; zero for every other round, which is given one
// attempt.
//
// The panel part of an audit's life (AnchorEffectiveVerdictWindowBlocks) is
// the verdict window, then the panel round, a re-audit, the publication
// window and, with late submission, the late window and its round. The first
// round may use the verdict window to form: from the proof deadline plus the
// verdict window, what is left until the verdict deadline still holds one full
// round span (selection and vote window) and everything after it, so the task
// retention the parameters were validated against is never outlived.
func anchorPanelFormationDeadline(audit types.AnchorAuditState, round types.AnchorPanelRoundState, params types.TaskParamsV1) uint64 {
	if round.Kind != types.AnchorPanelRoundKindV1_ANCHOR_PANEL_ROUND_KIND_V1_INITIAL || round.Attempt != 0 ||
		audit.ProofDeadlineHeight == 0 || audit.VerdictDeadlineHeight == 0 {
		return 0
	}
	params.Verification.AnchorAuditMode = types.AnchorAuditModePanel
	if _, ok := params.AnchorPanelRoundSpanBlocks(); !ok {
		return 0
	}
	effective := params.AnchorEffectiveVerdictWindowBlocks()
	if effective < params.Verification.AnchorVerdictWindowBlocks {
		return 0
	}
	rest := effective - params.Verification.AnchorVerdictWindowBlocks
	if audit.VerdictDeadlineHeight <= rest {
		return 0
	}
	deadline, overflow := checkedHeightAdd(audit.ProofDeadlineHeight, params.Verification.AnchorVerdictWindowBlocks)
	if overflow {
		return 0
	}
	if limit := audit.VerdictDeadlineHeight - rest; deadline > limit {
		deadline = limit
	}
	return deadline
}

// anchorPanelFormationRetryBlocks is how long an unformed first round waits
// before it freezes a new candidate window: one hand-raise window, the time a
// window takes to collect hand-raises anyway.
func anchorPanelFormationRetryBlocks(params types.TaskParamsV1) uint64 {
	if params.Challenge.HandraiseWindowBlocks == 0 {
		return 1
	}
	return params.Challenge.HandraiseWindowBlocks
}

// retryOrCloseUnformedAnchorPanel handles an open round whose panel could not
// be formed: too few eligible operators, too few hand-raises, a draw beacon
// that never came, or a drawn member that could not take its liability. The
// first panel round drops its working row and tries again after
// anchorPanelFormationRetryBlocks, up to its formation deadline: Verifiers
// that were busy, jailed or out of liability at one attempt may serve at the
// next, and nobody is at fault while it waits. Past the deadline, and for any
// other round, the round is closed without a conclusion, as before. The
// caller stores the audit row.
func (k Keeper) retryOrCloseUnformedAnchorPanel(
	ctx context.Context,
	taskKey types.TaskKey,
	audit *types.AnchorAuditState,
	params types.TaskParamsV1,
	height uint64,
) error {
	_, err := k.retryOrCloseUnformedAnchorPanelClosed(ctx, taskKey, audit, params, height)
	return err
}

// retryOrCloseUnformedAnchorPanelClosed is retryOrCloseUnformedAnchorPanel
// that also reports whether it closed the round.
func (k Keeper) retryOrCloseUnformedAnchorPanelClosed(
	ctx context.Context,
	taskKey types.TaskKey,
	audit *types.AnchorAuditState,
	params types.TaskParamsV1,
	height uint64,
) (bool, error) {
	index, open := anchorPanelOpenRound(*audit)
	if !open {
		return false, nil
	}
	deadline := anchorPanelFormationDeadline(*audit, audit.PanelRounds[index], params)
	next, overflow := checkedHeightAdd(height, anchorPanelFormationRetryBlocks(params))
	if deadline == 0 || overflow || height >= deadline {
		return true, k.closeAnchorPanelRound(ctx, taskKey, audit, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT, height)
	}
	if err := k.dropAnchorPanelSelection(ctx, taskKey); err != nil {
		return false, err
	}
	if next > deadline {
		next = deadline
	}
	return false, k.setAnchorPanelDue(ctx, taskKey, next)
}

// closeAnchorPanelRound closes the audit's open round with result and takes
// the step that follows from it. The caller stores the audit row.
func (k Keeper) closeAnchorPanelRound(
	ctx context.Context,
	taskKey types.TaskKey,
	audit *types.AnchorAuditState,
	result types.AnchorVerdictV1,
	height uint64,
) error {
	index, open := anchorPanelOpenRound(*audit)
	if !open {
		return nil
	}
	round := &audit.PanelRounds[index]
	if result == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT && !anchorPanelRejectBacked(*round) {
		// Members without a bond can outvote but not convict on their own.
		result = types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
		round.RejectUnbacked = true
	}
	round.Result = result
	round.ClosedHeight = height
	if err := k.dropAnchorPanelSelection(ctx, taskKey); err != nil {
		return err
	}
	if err := k.setAnchorPanelMemberIndex(ctx, taskKey, round.Members, false); err != nil {
		return err
	}
	if err := emitTypedEvent(ctx, &types.EventAnchorPanelRoundClosed{
		TaskId: append([]byte(nil), audit.TaskId...), PanelRound: round.PanelRound, Result: result,
		VoteCount: uint32(len(round.Votes)), RejectUnbacked: round.RejectUnbacked,
	}); err != nil {
		return err
	}
	step, reason := anchorPanelStepAfter(round.Kind, result)
	provisional := result
	if step == anchorPanelStepNoVerdict && anchorPanelEndorsed(*round) {
		// A member revealed PASS and nobody stated anything against the
		// Worker: a provisional PASS, published and open to a re-audit like a
		// decided one. The round itself keeps its result (no decision).
		step, provisional = anchorPanelStepProvisional, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS
	}
	switch step {
	case anchorPanelStepProvisional:
		params, err := k.ParamsForTask(ctx, taskKey)
		publication := uint64(0)
		if err == nil {
			publication = params.Verification.AnchorPublicationWindowBlocks
		}
		end, overflow := checkedHeightAdd(height, publication)
		if overflow {
			end = height
		}
		audit.ProvisionalVerdict = provisional
		audit.ProvisionalHeight = height
		audit.PublicationEndHeight = end
		if err := k.AnchorUnderReviewIndex.Set(ctx, taskKey); err != nil {
			return err
		}
		if err := emitTypedEvent(ctx, &types.EventAnchorProvisionalVerdict{
			TaskId: append([]byte(nil), audit.TaskId...), Verdict: provisional, PublicationEndHeight: end,
		}); err != nil {
			return err
		}
		return k.setAnchorPanelDue(ctx, taskKey, end)
	case anchorPanelStepNoVerdict:
		// No decision and no endorsement: fewer than the threshold of equal
		// votes by the vote deadline and no lone PASS, or no panel could be
		// formed. There is no second automatic round. Silence of the drawn
		// members says nothing about the Worker either way.
		audit.TimeoutReason = reason
		return k.finalizeAnchorPanelAudit(ctx, taskKey, audit, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT,
			types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_VERIFIER_PANEL,
			"the panel round ended without a decision", height)
	case anchorPanelStepWorkerTimeout:
		closed := *round
		if handled, err := k.recordAnchorWorkerTimeout(ctx, taskKey, audit, reason, height); err != nil || handled {
			if err == nil {
				// The round of a late submission may follow: the members
				// that revealed have done their duty on this task.
				k.releaseAnchorPanelRevealed(ctx, audit.TaskId, closed, height)
			}
			return err
		}
		// Without a late window the material the members could not obtain
		// ends the audit like a missed deadline.
		audit.TimeoutReason = reason
		return k.finalizeAnchorPanelAudit(ctx, taskKey, audit, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT,
			types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_MATERIAL_UNAVAILABLE,
			"panel members could not obtain the recorded material", height)
	case anchorPanelStepReauditDone:
		final, overturned, source := anchorReauditOutcome(audit.ProvisionalVerdict, result)
		if err := k.resolveAnchorChallengeFunding(ctx, taskKey, audit, *round, height); err != nil {
			return err
		}
		reasonText := "the challenge round confirmed the published verdict"
		if overturned {
			reasonText = "the challenge round reached the opposite decision"
		} else if !isAnchorDecision(result) {
			reasonText = "the challenge round ended without a decision; the published verdict stands"
		}
		return k.finalizeAnchorPanelAudit(ctx, taskKey, audit, final, source, reasonText, height)
	}
	return nil
}

// finalizeAnchorPanelAudit records the final verdict. From here settlement
// reads the audit like any other. The caller stores the audit row.
func (k Keeper) finalizeAnchorPanelAudit(
	ctx context.Context,
	taskKey types.TaskKey,
	audit *types.AnchorAuditState,
	verdict types.AnchorVerdictV1,
	source types.AnchorResultSourceV1,
	reason string,
	height uint64,
) error {
	audit.TaskVerdict = verdict
	audit.ResultSource = source
	audit.ResultReason = truncateAnchorReason(reason)
	audit.ResultHeight = height
	audit.FinalHeight = height
	if err := k.retireAnchorPanelWork(ctx, taskKey, *audit); err != nil {
		return err
	}
	return emitAnchorVerdictEvent(ctx, *audit)
}

// advanceAnchorPanel moves one task's panel audit as far as it can go at
// height and schedules the next height it has to be looked at. It never fails
// for a reason that lies in the task's own rows: such a round is closed with
// no decision.
func (k Keeper) advanceAnchorPanel(ctx context.Context, taskKey types.TaskKey, height uint64) error {
	audit, err := k.AnchorAudit.Get(ctx, taskKey)
	if err != nil {
		if errIsNotFound(err) {
			return k.clearAnchorPanelDue(ctx, taskKey)
		}
		return err
	}
	if !isAnchorPanelAudit(audit) || audit.ResultHeight != 0 {
		return k.retireAnchorPanelWork(ctx, taskKey, audit)
	}
	noConclusion := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
	index, open := anchorPanelOpenRound(audit)
	switch {
	case open && len(audit.PanelRounds[index].Members) == 0:
		round := &audit.PanelRounds[index]
		params, paramsErr := k.ParamsForTask(ctx, taskKey)
		if paramsErr != nil {
			err = k.closeAnchorPanelRound(ctx, taskKey, &audit, noConclusion, height)
			break
		}
		selection, found, loadErr := k.loadAnchorPanelSelection(ctx, taskKey)
		if loadErr != nil || (found && selection.PanelRound != round.PanelRound) {
			err = k.closeAnchorPanelRound(ctx, taskKey, &audit, noConclusion, height)
			break
		}
		if !found {
			// A first round waiting to form its panel (or one imported without
			// its working row) freezes a new candidate window now, up to its
			// formation deadline; any other round has had its one attempt.
			if deadline := anchorPanelFormationDeadline(audit, *round, params); deadline != 0 && height <= deadline {
				err = k.formAnchorPanelSelection(ctx, taskKey, &audit, params, height)
			} else {
				err = k.closeAnchorPanelRound(ctx, taskKey, &audit, noConclusion, height)
			}
			break
		}
		window := selection.Window
		if window.Status == types.VerifierCandidateWindowStatusV1_VERIFIER_CANDIDATE_WINDOW_STATUS_V1_SOURCE_FROZEN {
			if height < window.WindowRandomnessHeight {
				err = k.setAnchorPanelDue(ctx, taskKey, window.WindowRandomnessHeight)
				break
			}
			ready, materializeErr := k.materializeAnchorPanelWindow(ctx, &selection, height)
			switch {
			case materializeErr != nil:
				err = k.closeAnchorPanelRound(ctx, taskKey, &audit, noConclusion, height)
			case !ready && height >= window.AssignmentDeadlineHeight:
				err = k.retryOrCloseUnformedAnchorPanel(ctx, taskKey, &audit, params, height)
			case !ready:
				err = k.setAnchorPanelDue(ctx, taskKey, height+1)
			default:
				if height > window.WindowRandomnessHeight {
					// P-02: Under EndBlock backlog, measure the hand-raise window and draw
					// retry deadline from the actual materialization visit height rather
					// than the original enqueue height so Builders/Verifiers still get a
					// full hand-raise window and draw beacon deadline.
					handraiseClose, o1 := checkedHeightAdd(height, params.Challenge.HandraiseWindowBlocks)
					selectionHeight, o2 := checkedHeightAdd(handraiseClose, params.Challenge.AssignmentDelayBlocks)
					assignmentDeadline, o3 := checkedHeightAdd(selectionHeight, params.Challenge.AssignmentDelayBlocks)
					if o1 || o2 || o3 {
						err = k.closeAnchorPanelRound(ctx, taskKey, &audit, noConclusion, height)
						break
					}
					oldSelectionHeight := selection.Window.SelectionRandomnessHeight
					if selectionHeight != oldSelectionHeight {
						consumer := fmt.Sprintf("%x", []byte(taskKey))
						if err = k.hubKeeper.AcquireBeaconConsumerRef(ctx, selectionHeight,
							hubtypes.BeaconConsumerKindVerifierSelection, consumer); err != nil {
							break
						}
						if err = k.hubKeeper.ReleaseBeaconConsumerRef(ctx, oldSelectionHeight,
							hubtypes.BeaconConsumerKindVerifierSelection, consumer); err != nil {
							break
						}
					}
					selection.Window.HandraiseCloseHeight = handraiseClose
					selection.Window.BuilderProposalCloseHeight = handraiseClose
					selection.Window.SelectionRandomnessHeight = selectionHeight
					selection.Window.AssignmentDeadlineHeight = assignmentDeadline
				}
				if err = k.saveAnchorPanelSelection(ctx, taskKey, selection); err == nil {
					err = k.setAnchorPanelDue(ctx, taskKey, selection.Window.SelectionRandomnessHeight)
				}
			}
			break
		}
		if height < window.SelectionRandomnessHeight {
			err = k.setAnchorPanelDue(ctx, taskKey, window.SelectionRandomnessHeight)
			break
		}
		members, selectedHash, beaconFound, drawn := k.drawAnchorPanel(ctx, selection, params, k.anchorPanelRoundSize(ctx, audit, params), height)
		// The hand-raises of a window are counted once per round: for the
		// window that forms the panel, or the one at which the round gives
		// up. A window that is tried again is not counted, so a Verifier at
		// capacity is not marked as not raising once per retry of the same
		// task (plan v0.6.10-audit3, audit 3 finding 11).
		countWindow := func() {
			if beaconFound {
				k.recordVerifierWindowPerformance(ctx, audit.TaskId, selection.Members, selection.Facts, height)
			}
		}
		switch {
		case !beaconFound && height < window.AssignmentDeadlineHeight:
			err = k.setAnchorPanelDue(ctx, taskKey, height+1)
		case !beaconFound || !drawn:
			// Fewer hand-raises than seats, or no draw beacon in time.
			var closed bool
			if closed, err = k.retryOrCloseUnformedAnchorPanelClosed(ctx, taskKey, &audit, params, height); err == nil && closed {
				countWindow()
			}
		default:
			voteWindowBlocks := params.Verification.AnchorPanelVoteWindowBlocks
			if adr0047LiveHooksEnabled {
				voteWindowBlocks = k.ComputeTaskScaledVerifyVoteWindowBlocks(ctx, taskKey, voteWindowBlocks)
			}
			deadline, overflow := checkedHeightAdd(height, voteWindowBlocks)
			if overflow {
				err = k.closeAnchorPanelRound(ctx, taskKey, &audit, noConclusion, height)
				break
			}
			minStakeMet, metErr := anchorPanelMinStakeMet(members, selection.Facts)
			failed, reserveErr := "", error(nil)
			if metErr == nil {
				failed, reserveErr = k.reserveAnchorPanelLiabilities(ctx, taskKey, selection, members, height)
			}
			if metErr != nil || reserveErr != nil {
				// A drawn member cannot take the Verifier liability: the
				// panel cannot be formed from this draw. That member is kept
				// out of every later window of the task: the draw can be
				// visited after its beacon is public (a backlog in the
				// queue), and a member that saw it could otherwise fail its
				// own reservation on purpose (a bond change) to buy a
				// redraw (audit 3 finding 12).
				if failed != "" {
					if err = k.excludeAnchorPanelMember(ctx, taskKey, failed); err != nil {
						break
					}
				}
				var closed bool
				if closed, err = k.retryOrCloseUnformedAnchorPanelClosed(ctx, taskKey, &audit, params, height); err == nil && closed {
					countWindow()
				}
				break
			}
			countWindow()
			round.Members = members
			round.MemberMinStakeMet = minStakeMet
			round.AssignmentHeight = height
			round.VoteDeadlineHeight = deadline
			round.SelectedVerifiersHash = selectedHash
			if err = k.dropAnchorPanelSelection(ctx, taskKey); err != nil {
				break
			}
			if err = k.setAnchorPanelMemberIndex(ctx, taskKey, members, true); err != nil {
				break
			}
			if err = k.noteAnchorPanelDrawn(ctx, taskKey, members, height, params); err != nil {
				break
			}
			if err = emitTypedEvent(ctx, &types.EventAnchorPanelAssigned{
				TaskId: append([]byte(nil), audit.TaskId...), PanelRound: round.PanelRound,
				Members: append([]string(nil), members...), VoteDeadlineHeight: deadline,
			}); err != nil {
				break
			}
			// The next visit is the block after the commit deadline.
			err = k.setAnchorPanelDue(ctx, taskKey, deadline-anchorPanelRevealWindow(params)+1)
		}
	case open:
		err = k.advanceAnchorPanelRound(ctx, taskKey, &audit, index, height)
	case audit.LateState == lateStateAwaiting:
		err = k.expireAnchorLate(ctx, taskKey, &audit, height)
	case len(audit.PanelRounds) == 0:
		err = k.advanceAnchorWorkerDeadlines(ctx, taskKey, &audit, height)
	default:
		if verdict, source, due := anchorPanelDueVerdict(audit, height); due {
			err = k.finalizeAnchorPanelAudit(ctx, taskKey, &audit, verdict, source, "publication window ended without a re-audit", height)
		} else if isAnchorDecision(audit.ProvisionalVerdict) {
			err = k.setAnchorPanelDue(ctx, taskKey, audit.PublicationEndHeight)
		} else {
			err = k.clearAnchorPanelDue(ctx, taskKey)
		}
	}
	if err != nil {
		return err
	}
	return k.AnchorAudit.Set(ctx, taskKey, audit)
}

// anchorPanelSweepConservativeBytesV1 is charged per visited panel audit: the
// audit row, its working selection row and the index rows it rewrites.
const anchorPanelSweepConservativeBytesV1 = uint64(64 << 10)

// processAnchorPanelDue is the EndBlock queue of panel audits. Each visited
// task is advanced inside its own cache; a task whose step fails is taken off
// the queue and left to its verdict deadline, where it ends without a verdict.
// One failing task therefore never stops the block or the tasks behind it.
func (k Keeper) processAnchorPanelDue(ctx context.Context, currentHeight, limit uint64) (uint64, error) {
	var visited uint64
	for visited < limit {
		head, found, err := firstDueTaskDeadline(ctx, k.AnchorPanelDueIndex, currentHeight)
		if err != nil || !found {
			return visited, err
		}
		taskKey := types.TaskKey(head.primaryID)
		visited++
		sdkCtx := sdk.UnwrapSDKContext(ctx)
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.advanceAnchorPanel(sdk.WrapSDKContext(cacheCtx), taskKey, currentHeight); err != nil {
			sdkCtx.Logger().Error("panel audit step failed; the task is left to its verdict deadline",
				"task", fmt.Sprintf("%x", []byte(taskKey)), "err", err)
			if err := removeDeadlineIndex(ctx, k.AnchorPanelDueIndex, taskKey, head.deadline); err != nil {
				return visited, err
			}
			if err := k.AnchorPanelDueHeight.Remove(ctx, taskKey); err != nil && !errIsNotFound(err) {
				return visited, err
			}
			continue
		}
		write()
	}
	return visited, nil
}

// anchorPanelHasWork reports whether any working row or index of a task's
// panel audit is still stored.
func (k Keeper) anchorPanelHasWork(ctx context.Context, taskKey types.TaskKey, state types.AnchorAuditState) (bool, error) {
	if has, err := k.AnchorPanelSelection.Has(ctx, taskKey); err != nil || has {
		return has, err
	}
	if has, err := k.AnchorPanelDueHeight.Has(ctx, taskKey); err != nil || has {
		return has, err
	}
	if has, err := k.AnchorUnderReviewIndex.Has(ctx, taskKey); err != nil || has {
		return has, err
	}
	iter, err := k.AnchorPanelExcluded.Iterate(ctx, collections.NewPrefixedPairRange[types.TaskKey, types.AddrKey](taskKey))
	if err != nil {
		return false, err
	}
	excluded := iter.Valid()
	iter.Close()
	if excluded {
		return true, nil
	}
	for _, round := range state.PanelRounds {
		for _, member := range round.Members {
			raw, err := k.sessionAddressToStore("panel member index", member)
			if err != nil {
				continue
			}
			if has, err := k.AnchorPanelMemberIndex.Has(ctx, types.NewVerifierActiveJobKey(raw, taskKey)); err != nil || has {
				return has, err
			}
		}
	}
	return false, nil
}

// rebuildAnchorPanelIndexes restores the derived rows of an imported panel
// audit that is not final: the open assignments of its members, its place in
// the under-review list, and a visit by the sweep in the first block. The
// working selection row of a round that was still choosing its members is not
// part of the exported state; that first visit freezes a new candidate window
// for such a round (formAnchorPanelSelection), or closes it with no conclusion
// when it may not try again.
func (k Keeper) rebuildAnchorPanelIndexes(ctx context.Context, taskKey types.TaskKey, state types.AnchorAuditState) error {
	if isAnchorPanelAudit(state) {
		// The proof listing is kept for final audits too: a sibling may still
		// be open.
		if err := k.setAnchorProofGroup(ctx, taskKey, nil, state.WorkerProofHash); err != nil {
			return err
		}
	}
	if !isAnchorPanelAudit(state) || state.ResultHeight != 0 || !state.Selected {
		return nil
	}
	if state.LateState == lateStateAwaiting || state.LateState == lateStateSubmitted {
		if err := k.setWorkerLateIndex(ctx, state.WinnerWorker, taskKey, true); err != nil {
			return err
		}
	}
	if index, open := anchorPanelOpenRound(state); open {
		if err := k.setAnchorPanelMemberIndex(ctx, taskKey, state.PanelRounds[index].Members, true); err != nil {
			return err
		}
	}
	if isAnchorDecision(state.ProvisionalVerdict) {
		if err := k.AnchorUnderReviewIndex.Set(ctx, taskKey); err != nil {
			return err
		}
	}
	height := uint64(1)
	if current := sdk.UnwrapSDKContext(ctx).BlockHeight(); current > 1 {
		height = uint64(current)
	}
	return k.setAnchorPanelDue(ctx, taskKey, height)
}
