package keeper

import (
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Tests of the V1 off-chain wiring, package B (chain part): 第 9 项, the
// material-unavailable report of a V1 task, and 第 10 项, the per-declarer
// manual outage rows.

const (
	pbUnavailable = types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE
	pbEvidence    = types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_WORKER_EVIDENCE_INVALID
	pbPanel       = types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL
	pbReference   = types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_REFERENCE
	pbInfra       = types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND
	pbFalse       = types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_VALID_FALSE_REPORT
	pbReupload    = types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD
)

func (f *v1Fixture) pbReport(height uint64, submitter string, reason types.DataUnavailableReasonV1) (*types.MsgReportDataUnavailableResponse, sdk.Events, error) {
	sdkCtx := sdk.UnwrapSDKContext(f.at(int64(height))).WithEventManager(sdk.NewEventManager())
	response, err := f.server.ReportDataUnavailable(sdk.WrapSDKContext(sdkCtx), &types.MsgReportDataUnavailable{
		TaskId: f.taskID, VerifyRound: 1, SubmitterAddress: submitter, Reason: reason,
	})
	return response, sdkCtx.EventManager().Events(), err
}

func (f *v1Fixture) pbRule(height uint64, submitter, reporter string, outcome types.MaterialDisputeOutcomeV1) error {
	lock := f.lockAt(height)
	request := &types.MsgResolveMaterialDispute{TaskId: f.taskID, ReporterVerifier: reporter, Outcome: outcome, SubmitterAddress: submitter}
	switch outcome {
	case pbFalse:
		request.ObservedBundleHash = lock.BundleHash
	case pbReupload:
		request.ObservedBundleHash, request.FailedCheckItem, request.UsedKeyFingerprint = lock.BundleHash, 2, lock.KeyFingerprint
	}
	_, err := f.server.ResolveMaterialDispute(f.at(int64(height)), request)
	return err
}

func (f *v1Fixture) lockAt(height uint64) types.MaterialLockState {
	lock, _ := f.keeper.V1C2.MaterialLock.Get(f.at(int64(height)), f.taskKey)
	return lock
}

func (f *v1Fixture) pbAttestAs(t *testing.T, submitter string, height uint64, bundle byte) {
	t.Helper()
	response, err := f.server.BatchAttestMaterialReceipts(f.at(int64(height)), &types.MsgBatchAttestMaterialReceipts{
		SubmitterAddress: submitter,
		Items: []types.MaterialReceiptAttestationV1{{
			TaskId: f.taskID, MaterialBundleHash: bytes32(bundle), MaterialSizeBytes: 1024, LockedAtHeight: height,
			AuditKeyFingerprint: bytes32(0x4b),
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
}

func (f *v1Fixture) pbStored(t *testing.T, reporter string, stage types.V1DataUnavailableStageV1) (types.V1DataUnavailableReportState, bool) {
	t.Helper()
	report, found, err := f.keeper.v1DataUnavailableReport(f.ctx, f.taskKey, reporter, stage)
	require.NoError(t, err)
	return report, found
}

func (f *v1Fixture) pbRows(t *testing.T) int {
	t.Helper()
	count, err := f.keeper.v1CountDataUnavailableReports(f.ctx, f.taskKey)
	require.NoError(t, err)
	return count
}

func pbCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, code, status.Code(err), err.Error())
}

// pbPurePanel stages a purely random panel of independent Verifiers (and one
// reference for the reference stage), sampled and locked at 15 by
// f.builders[0]; it returns the primaries.
func pbPurePanel(t *testing.T, f *v1C3Fixture) []string {
	t.Helper()
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.addReference(t, c3Addr(0xe1))
	f.sampleAndLock(t)
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.False(t, panel.IsReferenceMajority)
	return panel.PrimaryVerifiers
}

// ---- 第 9 项: who may report, idempotence, the event ------------------------------

func TestV1PBOnlyASeatOccupantMayReportAndARepeatIsANoop(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	seat := primaries[0]

	// Malformed V1 reports.
	_, _, err := f.pbReport(20, seat, types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_UNSPECIFIED)
	pbCode(t, err, codes.InvalidArgument)
	_, err = f.server.ReportDataUnavailable(f.at(20), &types.MsgReportDataUnavailable{
		TaskId: f.taskID, VerifyRound: 1, SubmitterAddress: seat, Reason: pbUnavailable, UnavailableTaskBuilderBitmap: []byte{1},
	})
	pbCode(t, err, codes.InvalidArgument)
	_, err = f.server.ReportDataUnavailable(f.at(20), &types.MsgReportDataUnavailable{
		TaskId: f.taskID, VerifyRound: 2, SubmitterAddress: seat, Reason: pbUnavailable,
	})
	pbCode(t, err, codes.InvalidArgument)

	// Not a seat occupant: a Verifier of the pool, the reference, the Worker.
	for _, outsider := range []string{c3Addr(0xc9), c3Addr(0xe1), f.worker} {
		_, _, err = f.pbReport(20, outsider, pbUnavailable)
		pbCode(t, err, codes.PermissionDenied)
	}
	require.Zero(t, f.pbRows(t))

	response, events, err := f.pbReport(20, seat, pbUnavailable)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
	require.True(t, hasEvent(events, "task.v1.EventV1DataUnavailableReported"))
	report, found := f.pbStored(t, seat, pbPanel)
	require.True(t, found)
	require.Equal(t, pbUnavailable, report.Reason)
	require.Equal(t, uint64(15), report.MaterialLockedHeight)
	require.Equal(t, f.builders[0], report.HolderBuilder)
	require.Zero(t, report.ResolvedHeight)

	// The same report again is a NOOP and emits nothing; another reason while
	// it is open is refused.
	response, events, err = f.pbReport(25, seat, pbUnavailable)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, response.Status)
	require.False(t, hasEvent(events, "task.v1.EventV1DataUnavailableReported"))
	_, _, err = f.pbReport(25, seat, pbEvidence)
	pbCode(t, err, codes.FailedPrecondition)
	require.Equal(t, 1, f.pbRows(t))
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, f.panel(t).Stage)

	// A seat that committed has proved the material usable.
	require.NoError(t, f.commit(t, primaries[1], c3Pass(), 26))
	_, _, err = f.pbReport(27, primaries[1], pbUnavailable)
	pbCode(t, err, codes.FailedPrecondition)
	// Past its commit deadline a seat no longer reports.
	_, _, err = f.pbReport(f.panel(t).PrimaryCommitDeadlineHeight+1, primaries[2], pbUnavailable)
	pbCode(t, err, codes.FailedPrecondition)
}

func TestV1PBNoReportBeforeTheMaterialIsLocked(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.dispatch(t, 5)
	f.sample(t)
	_, _, err := f.pbReport(14, c3Addr(0xb1), pbUnavailable)
	pbCode(t, err, codes.FailedPrecondition)
	require.Zero(t, f.pbRows(t))
}

// ---- 第 9 项: only the holder rules, and only on an open report --------------------

func TestV1PBOnlyTheHolderRulesAndOnlyOnAnOpenReportOfTheReporter(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.dispatch(t, 5)
	f.sample(t)
	f.compareLogprob()
	require.Len(t, f.builders, 2)
	holder, other := f.builders[1], f.builders[0]
	f.pbAttestAs(t, holder, 15, 0xa1)
	require.Equal(t, holder, f.lock(t).HolderBuilder)
	primaries := f.panel(t).PrimaryVerifiers
	reporter, silent := primaries[0], primaries[1]

	// No report: even the holder cannot rule.
	require.ErrorContains(t, f.pbRule(20, holder, reporter, pbInfra), "no open BUILDER_UNAVAILABLE report")
	_, _, err := f.pbReport(21, reporter, pbUnavailable)
	require.NoError(t, err)
	// The other selected Task Builder never saw the object: it cannot rule.
	pbCode(t, f.pbRule(22, other, reporter, pbFalse), codes.PermissionDenied)
	// The holder cannot rule on a Verifier that did not report.
	require.ErrorContains(t, f.pbRule(22, holder, silent, pbFalse), "no open BUILDER_UNAVAILABLE report")

	// The holder finds the object valid: the report was false.
	require.NoError(t, f.pbRule(23, holder, reporter, pbFalse))
	report, _ := f.pbStored(t, reporter, pbPanel)
	require.Equal(t, uint64(23), report.ResolvedHeight)
	require.Equal(t, pbFalse, report.ResolvedOutcome)
	require.True(t, f.lock(t).BundleVerifiedFetched)
	// The ruling answered the report: a second ruling has nothing to answer.
	require.ErrorContains(t, f.pbRule(24, holder, reporter, pbInfra), "no open BUILDER_UNAVAILABLE report")
	// An evidence report is not for the Task Builder to rule on.
	_, _, err = f.pbReport(25, silent, pbEvidence)
	require.NoError(t, err)
	require.ErrorContains(t, f.pbRule(26, holder, silent, pbFalse), "no open BUILDER_UNAVAILABLE report")
}

// A false report costs the seat and a miss at once; the evidence report
// above moved the task to the reference group, which is covered below.
func TestV1PBAFalseReportRulingChargesAMissAndWakesASubstitute(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	reporter := primaries[0]
	_, _, err := f.pbReport(20, reporter, pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.pbRule(21, f.builders[0], reporter, pbFalse))
	panel := f.panel(t)
	require.NotEqual(t, reporter, panel.SeatOccupants[0], "the seat went to a substitute")
	require.Len(t, f.standing(t, reporter).MissedPeriods_30D, 1)
	// The vacated reporter can no longer report.
	_, _, err = f.pbReport(22, reporter, pbUnavailable)
	pbCode(t, err, codes.PermissionDenied)
}

// 第 3 节第 9 条: a seat waiting for the ruling is vacated at its commit
// deadline without a miss; a later false-report ruling charges it, an
// infrastructure ruling does not.
func TestV1PBAnUnruledReportDefersTheMissUntilTheRuling(t *testing.T) {
	for _, outcome := range []types.MaterialDisputeOutcomeV1{pbFalse, pbInfra} {
		f := newV1C3Fixture(t)
		primaries := pbPurePanel(t, f)
		reporter := primaries[0]
		_, _, err := f.pbReport(20, reporter, pbUnavailable)
		require.NoError(t, err)
		require.NoError(t, f.commit(t, primaries[1], c3Pass(), 21))
		require.NoError(t, f.commit(t, primaries[2], c3Pass(), 22))
		deadline := f.panel(t).PrimaryCommitDeadlineHeight
		f.quietBlocks(t, 23, deadline)
		panel := f.panel(t)
		require.NotEqual(t, reporter, panel.SeatOccupants[0], "the seat was vacated at its commit deadline")
		require.Empty(t, f.standing(t, reporter).MissedPeriods_30D, "no miss while the report waits for the ruling")
		report, _ := f.pbStored(t, reporter, pbPanel)
		require.True(t, report.MissDeferred)

		require.NoError(t, f.pbRule(deadline+1, f.builders[0], reporter, outcome))
		if outcome == pbFalse {
			require.Len(t, f.standing(t, reporter).MissedPeriods_30D, 1, "the false report is charged on the ruling")
		} else {
			require.Empty(t, f.standing(t, reporter).MissedPeriods_30D, "an infrastructure fault excuses the seat")
			require.True(t, f.panel(t).InfraOutageExcused)
		}
		report, _ = f.pbStored(t, reporter, pbPanel)
		require.Equal(t, outcome == pbInfra, report.MissDeferred, "a charged deferral is cleared")
		// A second false ruling cannot charge it twice: nothing is open.
		require.Error(t, f.pbRule(deadline+2, f.builders[0], reporter, pbFalse))
	}
}

// Without any ruling the C2/C3 windows run on: substitutes, the reference
// group and, at its deadline, UNVERIFIED_TIMEOUT. The reporting seats are
// never charged; the Worker is settled.
func TestV1PBWithoutARulingTheAuditEndsUnverified(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := refPanel(t, f)
	for _, seat := range primaries {
		_, _, err := f.pbReport(20, seat, pbUnavailable)
		require.NoError(t, err)
	}
	panel := f.panel(t)
	// The reference substitute and the reference group get nothing either.
	f.quietBlocks(t, 21, panel.VerifyDeadlineHeight+types.RecommendedReferenceWindowBlocks+10)
	meta := f.meta(t)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, meta.Conclusion)
	for _, seat := range primaries {
		require.Empty(t, f.standing(t, seat).MissedPeriods_30D, "%s reported and was never ruled on", seat)
	}
	require.Zero(t, f.pbRows(t), "the rows go with the audit")
	f.requireC2Conserved(t)
}

// ---- 第 9 项: WORKER_EVIDENCE_INVALID goes to the reference group --------------------

func TestV1PBEvidenceReportGoesToTheReferenceGroup(t *testing.T) {
	for _, verdict := range []string{"pass", "reject"} {
		f := newV1C3Fixture(t)
		primaries := pbPurePanel(t, f)
		reporter := primaries[0]
		require.NoError(t, f.commit(t, primaries[1], c3Pass(), 19))
		_, events, err := f.pbReport(20, reporter, pbEvidence)
		require.NoError(t, err)
		require.True(t, hasEvent(events, "task.v1.EventV1DataUnavailableReported"))
		require.True(t, hasEvent(events, "task.v1.EventV1ReferenceArbRequested"))
		panel := f.panel(t)
		require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, panel.Stage)
		require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_WORKER_EVIDENCE_INVALID, panel.ReferenceArbReason)
		report, _ := f.pbStored(t, reporter, pbPanel)
		require.Equal(t, uint64(20), report.ResolvedHeight, "an evidence report is resolved when recorded")
		require.Equal(t, uint64(1), f.inflight(t, reporter), "the reporter keeps its slot until the conclusion")
		for _, seat := range primaries[1:] {
			require.Zero(t, f.inflight(t, seat), "the other seats' slots are released")
		}
		// The holder has nothing to rule; no re-upload in the reference stage.
		require.Error(t, f.pbRule(21, f.builders[0], reporter, pbReupload))

		// The reference stage: a covering reference reports with its operator
		// address; a panel seat no longer may.
		_, _, err = f.pbReport(22, primaries[2], pbUnavailable)
		pbCode(t, err, codes.PermissionDenied)
		_, _, err = f.pbReport(22, c3Addr(0xe1), pbUnavailable)
		require.NoError(t, err)
		ref, found := f.pbStored(t, c3Addr(0xe1), pbReference)
		require.True(t, found)
		require.Equal(t, pbReference, ref.Stage)
		pbCode(t, f.pbRule(23, f.builders[0], c3Addr(0xe1), pbReupload), codes.FailedPrecondition)
		require.NoError(t, f.pbRule(23, f.builders[0], c3Addr(0xe1), pbFalse), "a reference is never charged; the ruling is accepted")
		require.Empty(t, f.standing(t, c3Addr(0xe1)).MissedPeriods_30D)

		result := c3Pass()
		if verdict == "reject" {
			// I7: 10 positions have an anomaly budget of 8; every position at
			// the 1-nat cap leaves (10 - 8) / 10 = 0.2 past the 0.1 reject line.
			result.mean = 1_000_000
		}
		_, err = f.server.SubmitReferenceVerdict(f.at(30), &types.MsgSubmitReferenceVerdict{
			TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: result.summary(),
			BillingCheckVerdict: result.billing, VerifiedBillingUnits: result.units,
		})
		require.NoError(t, err)
		require.Zero(t, f.pbRows(t), "the rows go with the audit")
		require.Empty(t, f.standing(t, primaries[1]).MissedPeriods_30D, "an unrevealed commit dropped by the hand-over is no fault")
		if verdict == "pass" {
			require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
			require.Len(t, f.standing(t, reporter).MissedPeriods_30D, 1, "the evidence was valid: the report is charged a miss")
		} else {
			require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, f.meta(t).Conclusion)
			require.Empty(t, f.standing(t, reporter).MissedPeriods_30D)
		}
		f.requireC2Conserved(t)
	}
}

// LEAD_DECISIONS 第 3 条 (revised after audit round 1): a false evidence
// report is not charged when the holder ruled an infrastructure fault, or the
// outage clock was paused when it was made; an outage declared after it does
// not spare it.
func TestV1PBNoEvidenceChargeWhenExcusedOrPaused(t *testing.T) {
	for _, excuse := range []string{"infra", "outage before", "outage after"} {
		f := newV1C3Fixture(t)
		primaries := pbPurePanel(t, f)
		reporter := primaries[0]
		if excuse == "outage before" {
			_, err := f.setOutage(19, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 100, SubmitterAddress: f.builders[0]})
			require.NoError(t, err)
		}
		_, _, err := f.pbReport(20, reporter, pbEvidence)
		require.NoError(t, err)
		require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)
		report, _ := f.pbStored(t, reporter, pbPanel)
		require.Equal(t, excuse == "outage before", report.OutagePausedAtReport)
		switch excuse {
		case "infra":
			_, _, err = f.pbReport(21, c3Addr(0xe1), pbUnavailable)
			require.NoError(t, err)
			require.NoError(t, f.pbRule(22, f.builders[0], c3Addr(0xe1), pbInfra))
			require.True(t, f.panel(t).InfraOutageExcused)
		case "outage after":
			_, err = f.setOutage(22, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 100, SubmitterAddress: f.builders[0]})
			require.NoError(t, err)
			require.True(t, f.clock(t).ManualOutageActive)
		}
		ref := c3Pass()
		_, err = f.server.SubmitReferenceVerdict(f.at(30), &types.MsgSubmitReferenceVerdict{
			TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: ref.summary(),
			BillingCheckVerdict: ref.billing, VerifiedBillingUnits: ref.units,
		})
		require.NoError(t, err)
		require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
		if excuse == "outage after" {
			require.Len(t, f.standing(t, reporter).MissedPeriods_30D, 1, "an outage after the report is no excuse")
		} else {
			require.Empty(t, f.standing(t, reporter).MissedPeriods_30D, "%s: rather miss a charge than charge an honest Verifier", excuse)
		}
		require.Zero(t, f.pbRows(t))
		require.Zero(t, f.inflight(t, reporter), "the held slot is released at the conclusion")
	}
}

// A reference seat of the panel that reports evidence invalid is never
// charged, whatever the reference group finds.
func TestV1PBAReferenceSeatIsNeverChargedForAnEvidenceReport(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := refPanel(t, f)
	_, _, err := f.pbReport(20, primaries[0], pbEvidence)
	require.NoError(t, err)
	report, _ := f.pbStored(t, primaries[0], pbPanel)
	require.True(t, report.ReporterIsReferenceSeat)
	ref := c3Pass()
	_, err = f.server.SubmitReferenceVerdict(f.at(30), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: primaries[1], MetricSummary: ref.summary(),
		BillingCheckVerdict: ref.billing, VerifiedBillingUnits: ref.units,
	})
	require.NoError(t, err)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	require.Empty(t, f.standing(t, primaries[0]).MissedPeriods_30D)
}

// After a re-upload the new material gets its own report, and an earlier
// ruling never blocks a new report on the same material.
func TestV1PBANewMaterialOrARulingOpensANewReport(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	reporter := primaries[0]
	_, _, err := f.pbReport(20, reporter, pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.pbRule(21, f.builders[0], reporter, pbInfra))
	response, _, err := f.pbReport(22, reporter, pbUnavailable)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status, "ruled on: a new report replaces it")
	require.NoError(t, f.pbRule(23, f.builders[0], reporter, pbReupload))
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD, f.lock(t).Phase)
	_, _, err = f.pbReport(24, reporter, pbUnavailable)
	pbCode(t, err, codes.FailedPrecondition)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 25, 0xa2, true))
	response, _, err = f.pbReport(26, f.panel(t).SeatOccupants[0], pbUnavailable)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
	report, _ := f.pbStored(t, f.panel(t).SeatOccupants[0], pbPanel)
	require.Equal(t, uint64(25), report.MaterialLockedHeight)
	require.Equal(t, 1, f.pbRows(t), "the row of the earlier material was replaced")
}

// ---- 第 9 项: genesis, bound, V1 off -------------------------------------------------

func TestV1PBReportGenesisRoundTrip(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	_, _, err := f.pbReport(20, primaries[0], pbUnavailable)
	require.NoError(t, err)
	_, _, err = f.pbReport(20, primaries[1], pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.pbRule(21, f.builders[0], primaries[1], pbInfra))

	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NotNil(t, exported.V1Wiring)
	require.Len(t, exported.V1Wiring.DataUnavailableReports, 2)
	require.NoError(t, types.ValidateV1WiringGenesis(*exported.V1Wiring))
	require.NoError(t, types.ValidateV1Genesis(exported))

	// Clear the rows and import them again.
	require.NoError(t, f.keeper.V1PB.DataUnavailable.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.initV1PBGenesis(f.ctx, exported))
	var again types.GenesisState
	require.NoError(t, f.keeper.exportV1PBGenesis(f.ctx, &again))
	require.Equal(t, exported.V1Wiring, again.V1Wiring)

	// Malformed rows are refused.
	bad := *exported.V1Wiring
	bad.DataUnavailableReports = append([]types.V1DataUnavailableReportState(nil), bad.DataUnavailableReports...)
	bad.DataUnavailableReports = append(bad.DataUnavailableReports, bad.DataUnavailableReports[0])
	require.ErrorContains(t, types.ValidateV1WiringGenesis(bad), "repeats")
	bad = types.V1WiringGenesisState{DataUnavailableReports: []types.V1DataUnavailableReportState{exported.V1Wiring.DataUnavailableReports[0]}}
	bad.DataUnavailableReports[0].ResolvedHeight = 30
	bad.DataUnavailableReports[0].ResolvedOutcome = types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_UNSPECIFIED
	require.ErrorContains(t, types.ValidateV1WiringGenesis(bad), "outcome")
	// A report of a concluded audit is refused at import.
	stale := exported
	meta := f.meta(t)
	meta.Conclusion = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS
	require.NoError(t, f.keeper.V1.AuditMeta.Set(f.ctx, f.taskKey, meta))
	require.NoError(t, f.keeper.V1PB.DataUnavailable.Clear(f.ctx, nil))
	require.ErrorContains(t, f.keeper.initV1PBGenesis(f.ctx, stale), "no open V1 audit")
}

// The rows of one task are bounded by the seats and the reference registry.
func TestV1PBReportRowsPerTaskAreBounded(t *testing.T) {
	require.Equal(t, 2*types.V1PanelPrimarySeats+types.V1MaxReferenceVerifiers, types.V1MaxDataUnavailableReportsPerTask)
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	raw := make([]byte, 20)
	for i := 0; i < types.V1MaxDataUnavailableReportsPerTask; i++ {
		raw[0], raw[1] = 0x50, byte(i)
		require.NoError(t, f.keeper.V1PB.DataUnavailable.Set(f.ctx,
			v1DataUnavailableKey(f.taskKey, types.AddrKey(append([]byte(nil), raw...)), pbReference), types.V1DataUnavailableReportState{}))
	}
	_, _, err := f.pbReport(20, primaries[0], pbUnavailable)
	pbCode(t, err, codes.ResourceExhausted)
	require.Equal(t, types.V1MaxDataUnavailableReportsPerTask, f.pbRows(t))
}

// With the V1 protocol off for the task the report keeps its pre-V1 rules
// and writes nothing of package B.
func TestV1PBOffKeepsThePreV1Report(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000, false)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.False(t, params.Verification.V1ProtocolEnabled)
	_, err = f.server.ReportDataUnavailable(f.ctx, &types.MsgReportDataUnavailable{
		TaskId: f.taskID, VerifyRound: 1, SubmitterAddress: v1TestAddress(0xe1), Reason: pbUnavailable,
	})
	require.ErrorContains(t, err, "unavailable_task_builder_bitmap must be non-empty", "the pre-V1 rules apply")
	count := 0
	require.NoError(t, f.keeper.V1PB.DataUnavailable.Walk(f.ctx, nil, func(collections.Triple[types.Hash32Key, types.AddrKey, uint32], types.V1DataUnavailableReportState) (bool, error) {
		count++
		return false, nil
	}))
	require.Zero(t, count)
	require.NoError(t, f.keeper.v1BeginBlock(f.ctx))
	has, err := f.keeper.V1.OutageClock.Has(f.ctx)
	require.NoError(t, err)
	require.False(t, has, "no V1 activity, no clock, no declaration rows")
}

// ---- 第 10 项: per-declarer manual outage rows -----------------------------------------

func (f *v1Fixture) pbDeclarations(t *testing.T) map[string]types.V1ManualOutageDeclarationState {
	t.Helper()
	rows, _, err := f.keeper.v1Declarations(f.ctx)
	require.NoError(t, err)
	out := make(map[string]types.V1ManualOutageDeclarationState, len(rows))
	for _, row := range rows {
		out[row.Declarer] = row
	}
	return out
}

// N2: Task Builders A and B both declare; B lifting its own declaration
// leaves A's in force and the clock paused; B cannot lift A's; A's own lift
// ends it.
func TestV1PBALiftLeavesTheOtherDeclarationsInForce(t *testing.T) {
	f := newV1Fixture(t, false)
	a, b := f.builders[0], f.builders[1]
	f.quietBlocks(t, 6, 99)
	response, err := f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 300, SubmitterAddress: a})
	require.NoError(t, err)
	require.Equal(t, uint64(400), response.DeclarerExpiresHeight)
	response, err = f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, SubmitterAddress: b})
	require.NoError(t, err)
	require.Equal(t, uint64(150), response.DeclarerExpiresHeight)
	require.Equal(t, uint64(400), response.ManualOutageExpiresHeight, "the clock keeps the latest expiry")
	require.Len(t, f.pbDeclarations(t), 2)
	f.quietBlocks(t, 101, 120)
	paused := f.clock(t).CumulativePausedBlocks
	require.Equal(t, uint64(20), paused)

	// B recovers and lifts: only its own row goes.
	sdkCtx := sdk.UnwrapSDKContext(f.at(121)).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.v1BeginBlock(sdk.WrapSDKContext(sdkCtx)))
	lifted, err := f.server.SetInfraOutage(sdk.WrapSDKContext(sdkCtx), &types.MsgSetInfraOutage{Active: false, SubmitterAddress: b})
	require.NoError(t, err)
	require.Zero(t, lifted.DeclarerExpiresHeight)
	require.NoError(t, f.keeper.v1EndBlock(sdk.WrapSDKContext(sdkCtx)))
	rows := f.pbDeclarations(t)
	require.Len(t, rows, 1)
	require.Contains(t, rows, a)
	clock := f.clock(t)
	require.True(t, clock.ManualOutageActive, "A's declaration is still in force")
	require.Equal(t, uint64(400), clock.ManualOutageExpiresHeight)
	f.quietBlocks(t, 122, 200)
	require.Equal(t, paused+80, f.clock(t).CumulativePausedBlocks, "blocks 121..200 are still paused for A's Workers")

	// B lifting again touches nothing of A.
	_, err = f.setOutage(200, types.MsgSetInfraOutage{Active: false, SubmitterAddress: b})
	require.NoError(t, err)
	require.True(t, f.clock(t).ManualOutageActive)
	// A lifts its own.
	_, err = f.setOutage(201, types.MsgSetInfraOutage{Active: false, SubmitterAddress: a})
	require.NoError(t, err)
	require.False(t, f.clock(t).ManualOutageActive)
	require.Zero(t, f.clock(t).ManualOutageExpiresHeight)
	require.Empty(t, f.pbDeclarations(t))
}

// x/gov lifts every row; each row expires on its own.
func TestV1PBGovernanceLiftsAllAndRowsExpireOneByOne(t *testing.T) {
	f := newV1Fixture(t, false)
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	a, b := f.builders[0], f.builders[1]
	f.quietBlocks(t, 6, 99)
	for _, declarer := range []string{a, b, authority} {
		_, err := f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 300, SubmitterAddress: declarer})
		require.NoError(t, err)
	}
	require.Len(t, f.pbDeclarations(t), 3)
	_, err = f.setOutage(101, types.MsgSetInfraOutage{Active: false, SubmitterAddress: authority})
	require.NoError(t, err)
	require.Empty(t, f.pbDeclarations(t))
	require.False(t, f.clock(t).ManualOutageActive)

	// A for 10 blocks, B for 20: A's row expires at 112, B's at 122.
	_, err = f.setOutage(102, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 10, SubmitterAddress: a})
	require.NoError(t, err)
	_, err = f.setOutage(102, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 20, SubmitterAddress: b})
	require.NoError(t, err)
	f.quietBlocks(t, 103, 111)
	require.Len(t, f.pbDeclarations(t), 2)
	events := f.block(t, 112)
	require.True(t, hasEvent(events, "task.v1.EventManualInfraOutageExpired"))
	rows := f.pbDeclarations(t)
	require.Len(t, rows, 1, "only the due row went")
	require.Contains(t, rows, b)
	require.True(t, f.clock(t).ManualOutageActive)
	f.quietBlocks(t, 113, 121)
	require.True(t, f.clock(t).ManualOutageActive)
	f.block(t, 122)
	require.False(t, f.clock(t).ManualOutageActive)
	require.Empty(t, f.pbDeclarations(t))
}

// 每块上界: the rows never outnumber the active BuilderSet plus x/gov; a new
// declarer evicts the rows of declarers that left the set, and the block hook
// reads only the rows that fall due.
func TestV1PBDeclarationRowsAreBoundedByTheActiveBuilderSet(t *testing.T) {
	f := newV1Fixture(t, false)
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	a, b := f.builders[0], f.builders[1]
	c := v1TestAddress(0x5c)
	f.quietBlocks(t, 6, 99)
	for _, declarer := range []string{a, b, authority} {
		_, err := f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 300, SubmitterAddress: declarer})
		require.NoError(t, err)
	}
	// B leaves the BuilderSet and C joins: C's declaration evicts B's row.
	f.st.builders = []string{a, c}
	sdkCtx := sdk.UnwrapSDKContext(f.at(101)).WithEventManager(sdk.NewEventManager())
	_, err = f.server.SetInfraOutage(sdk.WrapSDKContext(sdkCtx), &types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 300, SubmitterAddress: c})
	require.NoError(t, err)
	require.True(t, hasEvent(sdkCtx.EventManager().Events(), "task.v1.EventManualInfraOutageExpired"))
	rows := f.pbDeclarations(t)
	require.Len(t, rows, len(f.st.builders)+1)
	require.NotContains(t, rows, b)
	for _, declarer := range []string{a, c, authority} {
		require.Contains(t, rows, declarer)
	}
	// Renewing an existing row never evicts.
	_, err = f.setOutage(102, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 300, SubmitterAddress: a})
	require.NoError(t, err)
	require.Len(t, f.pbDeclarations(t), 3)

	// The block hook reads the due index only up to the height.
	due := 0
	require.NoError(t, f.keeper.V1PB.OutageDeclDue.Walk(f.ctx, nil, func(collections.Pair[uint64, types.AddrKey]) (bool, error) {
		due++
		return false, nil
	}))
	require.Equal(t, 3, due, "one due entry per row, none stale")
	f.quietBlocks(t, 103, 120)
	require.Len(t, f.pbDeclarations(t), 3)
}

// Each row records its own back-dated start; a block is never counted twice.
func TestV1PBEachDeclarationKeepsItsRetroactiveStart(t *testing.T) {
	f := newV1Fixture(t, false)
	a, b := f.builders[0], f.builders[1]
	f.quietBlocks(t, 6, 500)
	response, err := f.setOutage(500, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, RetroactiveFromHeight: 400, SubmitterAddress: a})
	require.NoError(t, err)
	require.Equal(t, uint64(100), response.RetroactiveBlocksAdded)
	response, err = f.setOutage(500, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, RetroactiveFromHeight: 350, SubmitterAddress: b})
	require.NoError(t, err)
	require.Equal(t, uint64(50), response.RetroactiveBlocksAdded, "400..499 were counted already")
	rows := f.pbDeclarations(t)
	require.Equal(t, uint64(400), rows[a].RetroactiveFromHeight)
	require.Equal(t, uint64(350), rows[b].RetroactiveFromHeight)
	require.Equal(t, uint64(150), f.clock(t).CumulativePausedBlocks)
}

// The query lists the rows; the genesis carries them, and a clock with a
// manual outage but no rows (exported before the rows existed) gets an x/gov
// row with the same expiry.
func TestV1PBDeclarationQueryAndGenesisRoundTrip(t *testing.T) {
	f := newV1Fixture(t, false)
	a, b := f.builders[0], f.builders[1]
	f.quietBlocks(t, 6, 99)
	for _, declarer := range []string{a, b} {
		_, err := f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 300, SubmitterAddress: declarer})
		require.NoError(t, err)
	}
	got, err := (&queryServer{k: f.keeper}).V1OutageClock(f.at(101), &types.QueryV1OutageClockRequest{})
	require.NoError(t, err)
	require.True(t, got.ManualOutageInForce)
	require.Len(t, got.Declarations, 2)

	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NotNil(t, exported.V1Wiring)
	require.Len(t, exported.V1Wiring.ManualOutageDeclarations, 2)
	require.NoError(t, types.ValidateV1WiringGenesis(*exported.V1Wiring))
	require.NoError(t, f.keeper.V1PB.OutageDecl.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.V1PB.OutageDeclDue.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.initV1PBGenesis(f.ctx, exported))
	var again types.GenesisState
	require.NoError(t, f.keeper.exportV1PBGenesis(f.ctx, &again))
	require.Equal(t, exported.V1Wiring, again.V1Wiring)

	// The clock must be the aggregate of the rows.
	clock := f.clock(t)
	clock.ManualOutageExpiresHeight++
	require.NoError(t, f.keeper.V1.OutageClock.Set(f.ctx, clock))
	require.NoError(t, f.keeper.V1PB.OutageDecl.Clear(f.ctx, nil))
	require.ErrorContains(t, f.keeper.initV1PBGenesis(f.ctx, exported), "disagrees")

	// A manual outage without rows is adopted as an x/gov row.
	require.NoError(t, f.keeper.V1PB.OutageDecl.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.V1PB.OutageDeclDue.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.initV1PBGenesis(f.ctx, types.GenesisState{}))
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	rows := f.pbDeclarations(t)
	require.Len(t, rows, 1)
	require.Equal(t, clock.ManualOutageExpiresHeight, rows[authority].ExpiresHeight)

	// Malformed declaration rows are refused.
	bad := types.V1WiringGenesisState{ManualOutageDeclarations: []types.V1ManualOutageDeclarationState{{Declarer: a, DeclaredHeight: 10, ExpiresHeight: 10}}}
	require.ErrorContains(t, types.ValidateV1WiringGenesis(bad), "malformed")
	bad.ManualOutageDeclarations = []types.V1ManualOutageDeclarationState{{Declarer: a, DeclaredHeight: 10, ExpiresHeight: 20}, {Declarer: a, DeclaredHeight: 11, ExpiresHeight: 21}}
	require.ErrorContains(t, types.ValidateV1WiringGenesis(bad), "repeats")
}
