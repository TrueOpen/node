package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 off-chain wiring, package B (第 9 项): MsgReportDataUnavailable on a V1
// task. The report is about the locked audit material (MaterialLockState),
// not about the fixed Task Builders of the pre-V1 verification round, so the
// legacy bitmap, round state and gas reimbursement do not apply.
//
//	BUILDER_UNAVAILABLE      recorded open; MaterialLockState.holder_builder
//	                         re-checks and rules (MsgResolveMaterialDispute).
//	                         Without a ruling the C2/C3 windows run on: the
//	                         seat is vacated at its commit deadline without a
//	                         miss, the panel goes on with its substitutes and
//	                         the reference group, the worst case is
//	                         UNVERIFIED_TIMEOUT (verifier-side outage
//	                         allowance, reference deadline, life cap).
//	WORKER_EVIDENCE_INVALID  recorded resolved; in the panel stage the task
//	                         goes to the reference group at once.

// v1TaskForDataUnavailable reports whether a report on taskKey takes the V1
// path: the task's frozen parameters enable the V1 protocol.
func (k Keeper) v1TaskForDataUnavailable(ctx context.Context, taskKey types.TaskKey) bool {
	params, err := k.ParamsForTask(ctx, taskKey)
	return err == nil && v1TaskEnabled(params)
}

func (m msgServer) reportV1DataUnavailable(ctx context.Context, req *types.MsgReportDataUnavailable, taskKey types.TaskKey) (*types.MsgReportDataUnavailableResponse, error) {
	switch req.Reason {
	case types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE,
		types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_WORKER_EVIDENCE_INVALID:
	default:
		return nil, status.Error(codes.InvalidArgument, "reason is required on a V1 task: BUILDER_UNAVAILABLE or WORKER_EVIDENCE_INVALID")
	}
	if req.VerifyRound != 1 {
		return nil, status.Error(codes.InvalidArgument, "verify_round of a V1 task is 1")
	}
	if len(req.UnavailableTaskBuilderBitmap) != 0 || req.EvidenceKind != shared.EvidenceKind_EVIDENCE_KIND_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "a V1 report carries no Task Builder bitmap and no evidence kind")
	}
	if _, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	height, err := currentBlockHeight(cache)
	if err != nil {
		return nil, err
	}
	meta, err := m.k.V1.AuditMeta.Get(cache, taskKey)
	if err != nil || !meta.Sampled || meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED || meta.ForceClosedHeight != 0 {
		return nil, status.Error(codes.FailedPrecondition, "task is not a sampled V1 audit without a conclusion")
	}
	lock, err := m.k.V1C2.MaterialLock.Get(cache, taskKey)
	if err != nil || lock.Phase != types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED || lock.LockedHeight == 0 {
		return nil, status.Error(codes.FailedPrecondition, "no locked material is under verification")
	}
	panel := m.k.v1PanelOf()
	reporter, err := panel.DataUnavailableReporter(cache, taskKey, req.SubmitterAddress, height)
	if err != nil {
		return nil, err
	}
	reporterKey, err := m.k.v1C3AddrKey("reporter", reporter.Operator)
	if err != nil {
		return nil, err
	}
	key := v1DataUnavailableKey(taskKey, reporterKey, reporter.Stage)
	existing, err := m.k.V1PB.DataUnavailable.Get(cache, key)
	switch {
	case err == nil && existing.MaterialLockedHeight == lock.LockedHeight:
		open := existing.ResolvedHeight == 0
		if existing.Reason == req.Reason && (open || req.Reason == types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_WORKER_EVIDENCE_INVALID) {
			return &types.MsgReportDataUnavailableResponse{Status: shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP}, nil
		}
		if open {
			return nil, status.Error(codes.FailedPrecondition, "an open report with another reason is recorded for this reporter, stage and material")
		}
		// The previous report was ruled on (an infrastructure ruling, say):
		// a new one replaces it and is ruled on afresh.
	case err == nil:
		// A report on an earlier locked material (before a re-upload): the
		// new material gets its own report in the same row.
	case errIsNotFound(err):
		count, err := m.k.v1CountDataUnavailableReports(cache, taskKey)
		if err != nil {
			return nil, err
		}
		if count >= types.V1MaxDataUnavailableReportsPerTask {
			return nil, status.Error(codes.ResourceExhausted, "the task holds the maximum number of material reports")
		}
	default:
		return nil, err
	}
	clock, found, err := m.k.v1Clock(cache)
	if err != nil {
		return nil, err
	}
	report := types.V1DataUnavailableReportState{
		TaskId: v1CloneBytes(taskKey), Reporter: reporter.Operator, Stage: reporter.Stage, Reason: req.Reason,
		MaterialLockedHeight: lock.LockedHeight, ReportHeight: height, ReporterIsReferenceSeat: reporter.ReferenceSeat,
		HolderBuilder: lock.HolderBuilder, PanelExcusedAtReport: reporter.PanelExcused,
		OutagePausedAtReport: found && v1ClockPaused(clock),
	}
	if req.Reason == types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_WORKER_EVIDENCE_INVALID {
		report.ResolvedHeight = height
	}
	if err := m.k.V1PB.DataUnavailable.Set(cache, key, report); err != nil {
		return nil, err
	}
	if req.Reason == types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_WORKER_EVIDENCE_INVALID &&
		reporter.Stage == types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL {
		if err := panel.OnWorkerEvidenceInvalid(cache, taskKey, reporter.Operator); err != nil {
			return nil, err
		}
	}
	if err := emitTypedEvent(cache, &types.EventV1DataUnavailableReported{
		TaskId: v1CloneBytes(taskKey), Reporter: reporter.Operator, Reason: req.Reason, Height: height,
		Stage: reporter.Stage, HolderBuilder: lock.HolderBuilder, MaterialLockedHeight: lock.LockedHeight,
	}); err != nil {
		return nil, err
	}
	write()
	return &types.MsgReportDataUnavailableResponse{Status: shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED}, nil
}

// v1CountDataUnavailableReports counts the report rows of a task, at most
// V1MaxDataUnavailableReportsPerTask.
func (k Keeper) v1CountDataUnavailableReports(ctx context.Context, taskKey types.TaskKey) (int, error) {
	iter, err := k.V1PB.DataUnavailable.Iterate(ctx, collections.NewPrefixedTripleRange[types.Hash32Key, types.AddrKey, uint32](types.Hash32Key(taskKey)))
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	count := 0
	for ; iter.Valid() && count < types.V1MaxDataUnavailableReportsPerTask; iter.Next() {
		count++
	}
	return count, nil
}

// v1TakeOpenBuilderReport finds the open BUILDER_UNAVAILABLE report a
// material ruling answers: reporter's report in the task's current stage on
// the current locked material, or, in the reference stage, a panel-stage
// report whose miss was deferred (audit round 1, 问题 3). It marks the report
// resolved with outcome and counts a false-report ruling against the holder;
// the caller applies the ruling after this, atomically (a ruling that
// concludes the audit deletes the row with the others).
func (k Keeper) v1TakeOpenBuilderReport(ctx context.Context, taskKey types.TaskKey, reporter string, inReference bool,
	lock types.MaterialLockState, outcome types.MaterialDisputeOutcomeV1, height uint64,
) error {
	stage := types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL
	if inReference {
		stage = types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_REFERENCE
	}
	open := func(report types.V1DataUnavailableReportState, found bool) bool {
		return found && report.Reason == types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE &&
			report.ResolvedHeight == 0 && report.MaterialLockedHeight == lock.LockedHeight
	}
	report, found, err := k.v1DataUnavailableReport(ctx, taskKey, reporter, stage)
	if err != nil {
		return err
	}
	if !open(report, found) && inReference {
		report, found, err = k.v1DataUnavailableReport(ctx, taskKey, reporter, types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL)
		if err != nil {
			return err
		}
		found = found && report.MissDeferred
	}
	if !open(report, found) {
		return errorsmod.Wrap(types.ErrInvalidMaterialDispute,
			"reporter_verifier has no open BUILDER_UNAVAILABLE report in the task's current stage on the locked material")
	}
	report.ResolvedHeight, report.ResolvedOutcome = height, outcome
	if err := k.v1SetDataUnavailableReport(ctx, report); err != nil {
		return err
	}
	if outcome == types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_VALID_FALSE_REPORT {
		return k.v1CountHolderDispute(ctx, lock.HolderBuilder, taskKey, reporter, false)
	}
	return nil
}
