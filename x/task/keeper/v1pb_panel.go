package keeper

import (
	"context"

	"cosmossdk.io/collections"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 off-chain wiring, package B (第 9 项): the panel side of a V1
// "material unavailable" report. Who may report (a seat occupant or a covering
// reference Verifier), the hand-over to the reference group on
// WORKER_EVIDENCE_INVALID, the miss of a seat whose BUILDER_UNAVAILABLE report
// was never ruled on, and the miss of a seat whose WORKER_EVIDENCE_INVALID
// report the reference group found false.

func v1DataUnavailableKey(taskKey types.TaskKey, reporter types.AddrKey, stage types.V1DataUnavailableStageV1) collections.Triple[types.Hash32Key, types.AddrKey, uint32] {
	return collections.Join3(types.Hash32Key(taskKey), reporter, uint32(stage))
}

// v1DataUnavailableReport reads the report of (task, reporter, stage).
func (k Keeper) v1DataUnavailableReport(ctx context.Context, taskKey types.TaskKey, reporter string, stage types.V1DataUnavailableStageV1) (types.V1DataUnavailableReportState, bool, error) {
	raw, err := k.addressCodec.StringToBytes(reporter)
	if err != nil {
		return types.V1DataUnavailableReportState{}, false, nil
	}
	report, err := k.V1PB.DataUnavailable.Get(ctx, v1DataUnavailableKey(taskKey, raw, stage))
	if errIsNotFound(err) {
		return report, false, nil
	}
	return report, err == nil, err
}

func (k Keeper) v1SetDataUnavailableReport(ctx context.Context, report types.V1DataUnavailableReportState) error {
	raw, err := k.v1C3AddrKey("reporter", report.Reporter)
	if err != nil {
		return err
	}
	return k.V1PB.DataUnavailable.Set(ctx, v1DataUnavailableKey(types.NewTaskKey(report.TaskId), raw, report.Stage), report)
}

// v1PanelDataUnavailableReporter implements V1PanelHooks.DataUnavailableReporter.
func (k Keeper) v1PanelDataUnavailableReporter(ctx context.Context, taskKey types.TaskKey, submitter string, height uint64) (V1DataUnavailableReporter, error) {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return V1DataUnavailableReporter{}, status.Error(codes.PermissionDenied, "the task has no Verifier panel")
	}
	if err != nil {
		return V1DataUnavailableReporter{}, err
	}
	if panel.MaterialLockedHeight == 0 {
		return V1DataUnavailableReporter{}, status.Error(codes.FailedPrecondition, "the panel has no locked material")
	}
	excused, err := k.v1PanelExcused(ctx, panel)
	if err != nil {
		return V1DataUnavailableReporter{}, err
	}
	switch panel.Stage {
	case types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING:
		if panel.EarlyRevealOpen {
			return V1DataUnavailableReporter{}, status.Error(codes.FailedPrecondition, "the reveals are open: the commit windows are over")
		}
		// At most V1PanelPrimarySeats occupants.
		for seat, occupant := range panel.SeatOccupants {
			if occupant == "" || k.RequireCurrentServiceSubmitter(ctx, shared.ParticipantTypeCortexNode, occupant, submitter) != nil {
				continue
			}
			vote, found, err := k.v1GetVote(ctx, panel.TaskId, occupant)
			if err != nil {
				return V1DataUnavailableReporter{}, err
			}
			if !found || vote.Missed || vote.Revealed || !v1IsOccupant(panel, vote) {
				return V1DataUnavailableReporter{}, status.Error(codes.PermissionDenied, "the signer's seat is not open")
			}
			if len(vote.CommitHash) != 0 {
				return V1DataUnavailableReporter{}, status.Error(codes.FailedPrecondition, "an accepted commit already proves the material usable")
			}
			if vote.CommitDeadlineHeight == 0 || height > vote.CommitDeadlineHeight {
				return V1DataUnavailableReporter{}, status.Error(codes.FailedPrecondition, "the seat's commit window is closed")
			}
			return V1DataUnavailableReporter{
				Operator: occupant, Stage: types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL,
				ReferenceSeat: seat < len(panel.SeatIsReference) && panel.SeatIsReference[seat], PanelExcused: excused,
			}, nil
		}
		return V1DataUnavailableReporter{}, status.Error(codes.PermissionDenied, "the signer is not the current service of a seat occupant")
	case types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE:
		if panel.ReferenceArbDeadlineHeight == 0 || height > panel.ReferenceArbDeadlineHeight {
			return V1DataUnavailableReporter{}, status.Error(codes.FailedPrecondition, "the reference window is closed")
		}
		reference := types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_REFERENCE
		// The reference Verifier's own operator address, as for
		// MsgSubmitReferenceVerdict.
		if raw, operator, err := k.canonicalAddress("submitter_address", submitter); err == nil {
			if ref, err := k.V1C3.Reference.Get(ctx, raw); err == nil && v1ReferenceCovers(ref, panel.ModelId, panel.RequiredEnvClassId) {
				return V1DataUnavailableReporter{Operator: operator, Stage: reference, PanelExcused: excused}, nil
			} else if err != nil && !errIsNotFound(err) {
				return V1DataUnavailableReporter{}, err
			}
		}
		// Or its current service address: at most V1MaxReferenceVerifiers.
		refs, err := k.v1CoveringReferences(ctx, panel.ModelId, panel.RequiredEnvClassId)
		if err != nil {
			return V1DataUnavailableReporter{}, err
		}
		for _, ref := range refs {
			if k.RequireCurrentServiceSubmitter(ctx, shared.ParticipantTypeCortexNode, ref.OperatorAddress, submitter) == nil {
				_, operator, err := k.canonicalAddress("reference operator", ref.OperatorAddress)
				if err != nil {
					return V1DataUnavailableReporter{}, err
				}
				return V1DataUnavailableReporter{Operator: operator, Stage: reference, PanelExcused: excused}, nil
			}
		}
		return V1DataUnavailableReporter{}, status.Error(codes.PermissionDenied, "the signer is not a reference Verifier covering the task")
	}
	return V1DataUnavailableReporter{}, status.Error(codes.FailedPrecondition, "the panel is not verifying a locked material")
}

// v1PanelOnWorkerEvidenceInvalid implements
// V1PanelHooks.OnWorkerEvidenceInvalid: the task goes to the reference group
// (C4 §3.1 分支 2). Unrevealed commits of the other seats are dropped without
// fault, as for any move to the reference group. The reporter keeps its
// in-flight slot until the task concludes (audit round 1, 问题 1): a Verifier
// sending task after task to the reference group is held to its own
// in-flight cap.
func (k Keeper) v1PanelOnWorkerEvidenceInvalid(ctx context.Context, taskKey types.TaskKey, reporter string) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if err != nil {
		return status.Error(codes.FailedPrecondition, "the task has no Verifier panel")
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING || panel.MaterialLockedHeight == 0 || panel.EarlyRevealOpen {
		return status.Error(codes.FailedPrecondition, "the panel is not in its commit windows on a locked material")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	oldDue := panel.NextDueHeight
	vote, found, err := k.v1GetVote(ctx, panel.TaskId, reporter)
	if err != nil {
		return err
	}
	hadSlot := found && vote.HoldsInflight
	if err := k.v1PanelToReference(ctx, &panel, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_WORKER_EVIDENCE_INVALID, params, height); err != nil {
		return err
	}
	if hadSlot {
		raw, err := k.v1C3AddrKey("verifier", reporter)
		if err != nil {
			return err
		}
		if err := k.v1AddInflight(ctx, raw, 1); err != nil {
			return err
		}
		vote.HoldsInflight = true
		if err := k.v1SetVote(ctx, vote); err != nil {
			return err
		}
	}
	return k.v1SavePanel(ctx, panel, oldDue)
}

// v1PanelOnMaterialRecalled implements V1PanelHooks.OnMaterialRecalled: a
// verifying panel waits in AWAITING_MATERIAL, its deadlines off the index,
// until the re-upload is locked; v1PanelOnMaterialLocked then opens a fresh
// commit window for every seat still open (v1PanelStartVerify), which is
// never shorter than what was left. Unrevealed commits are cleared then
// without fault: they were made on the recalled material.
func (k Keeper) v1PanelOnMaterialRecalled(ctx context.Context, taskKey types.TaskKey) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING {
		return nil
	}
	// Package B round 2 (N1): the open reports on the recalled material can
	// no longer be ruled on; they are void and go (a deferred miss with
	// them: the material was found corrupt). Ruled reports stay.
	if err := k.v1VoidOpenReports(ctx, taskKey); err != nil {
		return err
	}
	oldDue := panel.NextDueHeight
	panel.Stage, panel.NextDueHeight, panel.MaterialLockedHeight = types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, 0, 0
	panel.PrimaryCommitDeadlineHeight, panel.BackupCommitDeadlineHeight, panel.VerifyDeadlineHeight = 0, 0, 0
	panel.EarlyRevealOpen = false
	// The reopened commit window may wake substitutes again (CHAINFIX1).
	if err := k.v1SyncSubstituteIndex(ctx, panel); err != nil {
		return err
	}
	return k.v1SavePanel(ctx, panel, oldDue)
}

// v1VoidOpenReports deletes the open BUILDER_UNAVAILABLE reports of a task
// (at most V1MaxDataUnavailableReportsPerTask rows read).
func (k Keeper) v1VoidOpenReports(ctx context.Context, taskKey types.TaskKey) error {
	rows, keys, err := k.v1TaskReports(ctx, taskKey)
	if err != nil {
		return err
	}
	for index, report := range rows {
		if report.Reason == types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE && report.ResolvedHeight == 0 {
			if err := k.V1PB.DataUnavailable.Remove(ctx, keys[index]); err != nil {
				return err
			}
		}
	}
	return nil
}

// v1TaskReports lists the report rows of a task in store order, at most
// V1MaxDataUnavailableReportsPerTask.
func (k Keeper) v1TaskReports(ctx context.Context, taskKey types.TaskKey) ([]types.V1DataUnavailableReportState, []collections.Triple[types.Hash32Key, types.AddrKey, uint32], error) {
	iter, err := k.V1PB.DataUnavailable.Iterate(ctx, collections.NewPrefixedTripleRange[types.Hash32Key, types.AddrKey, uint32](types.Hash32Key(taskKey)))
	if err != nil {
		return nil, nil, err
	}
	defer iter.Close()
	var rows []types.V1DataUnavailableReportState
	var keys []collections.Triple[types.Hash32Key, types.AddrKey, uint32]
	for ; iter.Valid() && len(rows) < types.V1MaxDataUnavailableReportsPerTask; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return nil, nil, err
		}
		report, err := iter.Value()
		if err != nil {
			return nil, nil, err
		}
		rows, keys = append(rows, report), append(keys, key)
	}
	return rows, keys, nil
}

// v1WithdrawOpenReport removes the seat's own open BUILDER_UNAVAILABLE report
// once its commit is accepted (audit round 1, 问题 5).
func (k Keeper) v1WithdrawOpenReport(ctx context.Context, taskKey types.TaskKey, verifier string) error {
	report, found, err := k.v1DataUnavailableReport(ctx, taskKey, verifier, types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL)
	if err != nil || !found || report.Reason != types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE || report.ResolvedHeight != 0 {
		return err
	}
	raw, err := k.v1C3AddrKey("reporter", verifier)
	if err != nil {
		return err
	}
	return k.V1PB.DataUnavailable.Remove(ctx, v1DataUnavailableKey(taskKey, raw, report.Stage))
}

// v1DeferMissOnOpenReport reports whether the seat of verifier has an open
// BUILDER_UNAVAILABLE report on the current locked material. Such a seat
// reaching its commit deadline is vacated without a miss: whether it lied is
// for the holding Task Builder to rule (第 3 节第 9 条). The deferral is noted
// on the report; an OBJECT_VALID_FALSE_REPORT ruling charges the miss then.
func (k Keeper) v1DeferMissOnOpenReport(ctx context.Context, taskID []byte, verifier string) (bool, error) {
	taskKey := types.NewTaskKey(taskID)
	report, found, err := k.v1DataUnavailableReport(ctx, taskKey, verifier, types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL)
	if err != nil || !found {
		return false, err
	}
	if report.Reason != types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE || report.ResolvedHeight != 0 {
		return false, nil
	}
	lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if lock.Phase != types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED || lock.LockedHeight != report.MaterialLockedHeight {
		return false, nil
	}
	report.MissDeferred = true
	return true, k.v1SetDataUnavailableReport(ctx, report)
}

// v1ChargeDeferredMiss charges the miss deferred by v1DeferMissOnOpenReport
// once the ruling found the report false, in any stage before the conclusion
// (audit round 1, 问题 3). Called for a seat already vacated.
func (k Keeper) v1ChargeDeferredMiss(ctx context.Context, panel types.V1PanelAssignmentState, vote types.V1PanelVoteState) error {
	taskKey := types.NewTaskKey(panel.TaskId)
	report, found, err := k.v1DataUnavailableReport(ctx, taskKey, vote.Verifier, types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL)
	if err != nil || !found || !report.MissDeferred ||
		report.ResolvedOutcome != types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_VALID_FALSE_REPORT {
		return err
	}
	report.MissDeferred = false
	if err := k.v1SetDataUnavailableReport(ctx, report); err != nil {
		return err
	}
	// The seat was not excused when its deadline deferred the miss
	// (v1MissSeat checks first). Only an infrastructure ruling since then
	// spares it; a backlog pause that arose later does not (audit round 1,
	// 问题 1).
	if panel.InfraOutageExcused || vote.IsReference || report.ReporterIsReferenceSeat {
		return nil
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	_, err = k.v1FaultMiss(ctx, vote.Verifier, panel.TaskId, params, height, true)
	return err
}

// v1DataUnavailableOnClose deletes the report rows of a concluded audit (at
// most V1MaxDataUnavailableReportsPerTask), called before the panel is
// released.
//
//   - When the reference group concluded PASS, a non-reference seat that
//     reported WORKER_EVIDENCE_INVALID in the panel stage is charged one miss
//     (C4 §3.1 分支 2: the evidence was found valid), unless the holder ruled
//     an infrastructure fault, the outage clock was paused when it reported,
//     or the audit used outage extension. A backlog pause is no excuse: an
//     honest report of invalid evidence is upheld by the reference group and
//     never charged (audit round 1, 问题 1; round 2, N2).
//   - A BUILDER_UNAVAILABLE report still unruled is counted against its
//     holder only if it is about the material the panel last verified and
//     was made at least builder_silent_outage_threshold_blocks before the
//     conclusion, time enough for a live holder to rule (audit round 1, 问题
//     4; round 2, N1).
func (k Keeper) v1DataUnavailableOnClose(ctx context.Context, meta types.TaskAuditMetaState) error {
	taskKey := types.NewTaskKey(meta.TaskId)
	rows, keys, err := k.v1TaskReports(ctx, taskKey)
	if err != nil || len(rows) == 0 {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	infra, lastLock := false, uint64(0)
	if panel, err := k.V1C3.Panel.Get(ctx, taskKey); err == nil {
		infra, lastLock = panel.InfraOutageExcused, panel.MaterialLockedHeight
	} else if !errIsNotFound(err) {
		return err
	}
	var charge []string
	for index, report := range rows {
		if meta.Conclusion == types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS &&
			report.Reason == types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_WORKER_EVIDENCE_INVALID &&
			report.Stage == types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL && !report.ReporterIsReferenceSeat &&
			!infra && !report.OutagePausedAtReport && meta.OutageExtUsed == 0 {
			charge = append(charge, report.Reporter)
		}
		if report.Reason == types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE && report.ResolvedHeight == 0 &&
			lastLock != 0 && report.MaterialLockedHeight == lastLock {
			if due, overflow := checkedHeightAdd(report.ReportHeight, params.Verification.BuilderSilentOutageThresholdBlocks); !overflow && height >= due {
				if err := k.v1CountHolderDispute(ctx, report.HolderBuilder, meta.TaskId, report.Reporter, true); err != nil {
					return err
				}
			}
		}
		if err := k.V1PB.DataUnavailable.Remove(ctx, keys[index]); err != nil {
			return err
		}
	}
	for _, verifier := range charge {
		if _, err := k.v1FaultMiss(ctx, verifier, meta.TaskId, params, height, true); err != nil {
			return err
		}
	}
	return nil
}

// v1CountHolderDispute adds one OBJECT_VALID_FALSE_REPORT ruling (unruled
// false) or one report left unruled at the conclusion (unruled true) to the
// holder's counts (audit round 1, 问题 4). A lock without a holder counts
// nowhere.
func (k Keeper) v1CountHolderDispute(ctx context.Context, holder string, taskID []byte, reporter string, unruled bool) error {
	if holder == "" {
		return nil
	}
	key, err := k.v1C3AddrKey("holder_builder", holder)
	if err != nil {
		return err
	}
	stats, err := k.V1PB.HolderStats.Get(ctx, key)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	stats.HolderBuilder = holder
	if unruled {
		stats.UnruledReports++
	} else {
		stats.FalseReportRulings++
	}
	if err := k.V1PB.HolderStats.Set(ctx, key, stats); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1HolderDisputeCounted{
		HolderBuilder: holder, TaskId: v1CloneBytes(taskID), Reporter: reporter, Unruled: unruled,
		FalseReportRulings: stats.FalseReportRulings, UnruledReports: stats.UnruledReports,
	})
}
