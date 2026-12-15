package keeper

import (
	"context"
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- C2 fixture --------------------------------------------------------------

// v1TestPanel stands in for C3 in the C2 tests: short windows and a switch
// for the reference stage.
type v1TestPanel struct {
	windows     V1MaterialWindows
	reference   bool
	locked      int
	falseReport []string
	infra       int
	closed      int
	// Package B: every signer reports as itself in the current stage;
	// evidence counts the hand-overs to the reference group, recalled the
	// freezes for a re-upload.
	evidence int
	recalled int
}

func (p *v1TestPanel) DataUnavailableReporter(_ context.Context, _ types.TaskKey, submitter string, _ uint64) (V1DataUnavailableReporter, error) {
	stage := types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL
	if p.reference {
		stage = types.V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_REFERENCE
	}
	return V1DataUnavailableReporter{Operator: submitter, Stage: stage}, nil
}
func (p *v1TestPanel) OnWorkerEvidenceInvalid(context.Context, types.TaskKey, string) error {
	p.evidence++
	return nil
}
func (p *v1TestPanel) OnMaterialRecalled(context.Context, types.TaskKey) error {
	p.recalled++
	return nil
}

func (p *v1TestPanel) MaterialWindows(types.TaskParamsV1) V1MaterialWindows { return p.windows }
func (p *v1TestPanel) OnTaskSampled(context.Context, types.TaskAuditMetaState) error {
	return nil
}
func (p *v1TestPanel) OnMaterialLocked(context.Context, types.TaskAuditMetaState, types.MaterialLockState, uint64) error {
	p.locked++
	return nil
}
func (p *v1TestPanel) InReferenceStage(context.Context, types.TaskKey) (bool, error) {
	return p.reference, nil
}
func (p *v1TestPanel) OnFalseMaterialReport(_ context.Context, _ types.TaskKey, verifier string) error {
	p.falseReport = append(p.falseReport, verifier)
	return nil
}
func (p *v1TestPanel) OnMaterialInfraOutage(context.Context, types.TaskKey) error {
	p.infra++
	return nil
}
func (p *v1TestPanel) OnAuditClosed(context.Context, types.TaskAuditMetaState) error {
	p.closed++
	return nil
}

// v1C2CompleteHooks plays the complete hook set C3 will bind: C2's hooks
// plus the marker that every sampled task gets a conclusion.
type v1C2CompleteHooks struct {
	V1ConsequenceHooks
}

func (v1C2CompleteHooks) ConcludesEverySampledTask() {}

const (
	c2UploadWindow   = uint64(10)
	c2ReuploadWindow = uint64(5)
	c2VerifyWindow   = uint64(50)
	c2LateWindow     = uint64(300)
	c2PublishWindow  = uint64(500)
	c2Bond           = uint64(1_000_000)
)

// newV1C2Fixture is the C1 fixture with C2's consequences bound, a test
// panel, short late and publication windows and a bonded Worker.
func newV1C2Fixture(t *testing.T) (*v1Fixture, *v1TestPanel) {
	t.Helper()
	f := newV1FixtureUndispatched(t, false)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.Verification.AnchorLateWindowBlocks = c2LateWindow
	params.Verification.BatchPublicationWindowBlocks = c2PublishWindow
	require.NoError(t, params.Validate())
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	panel := &v1TestPanel{windows: V1MaterialWindows{Upload: c2UploadWindow, Reupload: c2ReuploadWindow, Verify: c2VerifyWindow, Reference: 20}}
	f.keeper = f.keeper.WithV1AuditHooks(v1C2CompleteHooks{NewV1ConsequenceHooks(f.keeper, panel)})
	require.NoError(t, f.keeper.MarkV1AuditWired())
	f.server = msgServer{k: f.keeper}
	f.bond(f.worker, c2Bond)
	f.dispatch(t, 5)
	return f, panel
}

// sample puts the fixture task's receipt on chain at 10 and draws it at 13.
func (f *v1Fixture) sample(t *testing.T) {
	t.Helper()
	f.verifiedReceipt(t, 10)
	f.drawWith(t, 10, types.BasisPointsMaximum, true)
	require.True(t, f.meta(t).Sampled)
}

func (f *v1Fixture) lock(t *testing.T) types.MaterialLockState {
	t.Helper()
	lock, err := f.keeper.V1C2.MaterialLock.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	return lock
}

func (f *v1Fixture) attest(t *testing.T, height uint64, bundle byte, reupload bool) shared.MutationStatusV1 {
	t.Helper()
	response, err := f.server.BatchAttestMaterialReceipts(f.at(int64(height)), &types.MsgBatchAttestMaterialReceipts{
		SubmitterAddress: f.builders[0],
		Items: []types.MaterialReceiptAttestationV1{{
			TaskId: f.taskID, MaterialBundleHash: bytes32(bundle), MaterialSizeBytes: 1024, LockedAtHeight: height,
			IsReupload: reupload, AuditKeyFingerprint: bytes32(0x4b),
		}},
	})
	require.NoError(t, err)
	return response.Results[0].Status
}

// reportUnavailable is a V1 BUILDER_UNAVAILABLE report of reporter at height
// (package B); a ruling answers one.
func (f *v1Fixture) reportUnavailable(height uint64, reporter string) (*types.MsgReportDataUnavailableResponse, error) {
	return f.server.ReportDataUnavailable(f.at(int64(height)), &types.MsgReportDataUnavailable{
		TaskId: f.taskID, VerifyRound: 1, SubmitterAddress: reporter,
		Reason: types.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE,
	})
}

// ensureReport files the BUILDER_UNAVAILABLE report of reporter a ruling
// answers. While a material is locked the report must be accepted (applied,
// or a NOOP repeat of the open one); without a locked material there is
// nothing to report and the ruling fails on its own grounds.
func (f *v1Fixture) ensureReport(height uint64, reporter string) error {
	lock, err := f.keeper.V1C2.MaterialLock.Get(f.at(int64(height)), f.taskKey)
	if err != nil || lock.Phase != types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED {
		return nil
	}
	if _, err := f.reportUnavailable(height, reporter); err != nil {
		return fmt.Errorf("report before the ruling: %w", err)
	}
	return nil
}

// requireRuleRefused asserts a ruling was refused by the rule under test, not
// for want of a report.
func requireRuleRefused(t *testing.T, err error, msgAndArgs ...any) {
	t.Helper()
	require.Error(t, err, msgAndArgs...)
	require.NotContains(t, err.Error(), "report before the ruling", msgAndArgs...)
	require.NotContains(t, err.Error(), "no open BUILDER_UNAVAILABLE report", msgAndArgs...)
}

// dispute rules on the material as f.builders[0], answering a report of
// f.verifiers[0] filed in the same block.
func (f *v1Fixture) dispute(height uint64, outcome types.MaterialDisputeOutcomeV1, observed []byte, item uint32, key []byte) error {
	if err := f.ensureReport(height, f.verifiers[0]); err != nil {
		return err
	}
	_, err := f.server.ResolveMaterialDispute(f.at(int64(height)), &types.MsgResolveMaterialDispute{
		TaskId: f.taskID, ReporterVerifier: f.verifiers[0], Outcome: outcome, SubmitterAddress: f.builders[0],
		ObservedBundleHash: observed, FailedCheckItem: item, UsedKeyFingerprint: key,
	})
	return err
}

func (f *v1Fixture) pausedFor(reason uint32) bool {
	return f.st.c2.pauses[f.worker]&reason != 0
}

func (f *v1Fixture) obligations(t *testing.T) bool {
	t.Helper()
	open, err := f.keeper.WorkerHasOpenObligations(f.ctx, f.worker)
	require.NoError(t, err)
	return open
}

func (f *v1Fixture) pendingEffects(t *testing.T) []types.PendingCheatEffectState {
	t.Helper()
	var out []types.PendingCheatEffectState
	require.NoError(t, f.keeper.V1C2.PendingEffect.Walk(f.ctx, nil, func(_ uint64, v types.PendingCheatEffectState) (bool, error) {
		out = append(out, v)
		return false, nil
	}))
	return out
}

func (f *v1Fixture) batchOf(t *testing.T, period uint64) types.WorkerBatchState {
	t.Helper()
	batch, err := f.keeper.WorkerBatch.Get(f.ctx, collections.Join(f.workerKey(t), period))
	require.NoError(t, err)
	return batch
}

// requireC2Conserved adds the security fund to the C1 conservation check.
func (f *v1Fixture) requireC2Conserved(t *testing.T) {
	t.Helper()
	f.requireConserved(t)
	require.Equal(t, int64(f.st.c2.securityFund), f.securityFundBalance(), "the security fund ledger equals its account")
	bonded := uint64(0)
	for _, amount := range f.st.c2.bonds {
		bonded += amount
	}
	require.Equal(t, int64(bonded), f.bank.module(hubtypes.ServiceBondModuleName), "the bonds equal the bond account")
}

// ---- material state machine ------------------------------------------------

func TestV1C2SampledTaskOpensTheUploadWindowAndLocksInTime(t *testing.T) {
	f, panel := newV1C2Fixture(t)
	f.sample(t)
	lock := f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, lock.Phase)
	require.Equal(t, uint64(13)+c2UploadWindow, lock.DueHeight)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	lock = f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
	require.Equal(t, bytes32(0xa1), lock.BundleHash)
	require.Equal(t, bytes32(0x4b), lock.KeyFingerprint)
	require.Equal(t, 1, panel.locked)
	// The same receipt again is a no-op; a different one conflicts; a
	// re-upload nobody asked for is refused.
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, f.attest(t, 16, 0xa1, false))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, f.attest(t, 16, 0xa2, false))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, f.attest(t, 16, 0xa2, true))
	// Locked in time: the window deadline does nothing.
	f.blocks(t, 14, 30)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, f.lock(t).Phase)
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	// A non-Builder cannot lock material.
	_, err := f.server.BatchAttestMaterialReceipts(f.at(31), &types.MsgBatchAttestMaterialReceipts{
		SubmitterAddress: f.worker, Items: []types.MaterialReceiptAttestationV1{{TaskId: f.taskID, MaterialBundleHash: bytes32(1), LockedAtHeight: 31, AuditKeyFingerprint: bytes32(2)}},
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestV1C2LateSubmissionPausesThenChargesFreePeriods(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	due := f.lock(t).DueHeight
	f.blocks(t, 14, due)
	lock := f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, lock.Phase)
	require.Equal(t, due+c2LateWindow, lock.DueHeight)
	require.True(t, lock.LateRecoveryUsed)
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission), "the late Worker takes no new order")
	require.True(t, f.c2Obligations(t), "a late submission keeps the bond in")
	// The late receipt locks the material, lifts the pause and books a free
	// late period; no slash.
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, due+40, 0xb1, false))
	lock = f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
	require.True(t, lock.ReuploadUsed, "after a late window only one verify window is left")
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	ledger, err := f.keeper.V1C2.LateLedger.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Len(t, ledger.LatePeriods, 1)
	require.False(t, ledger.LatePeriods[0].Charged)
	require.Empty(t, f.st.c2.penalties, "the first two late periods are free")
	f.requireC2Conserved(t)
}

func TestV1C2ThirdLatePeriodInSevenDaysIsCharged(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	// Two earlier late periods inside the window.
	require.NoError(t, f.keeper.V1C2.LateLedger.Set(f.ctx, f.workerKey(t), types.WorkerV1LateLedgerState{
		Worker: f.worker, LatePeriods: []types.V1LatePeriodEntryV1{{Period: 101, Height: 2}, {Period: 102, Height: 3}},
	}))
	due := f.lock(t).DueHeight
	f.blocks(t, 14, due)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, due+1, 0xb1, false))
	require.Len(t, f.st.c2.penalties, 1)
	penalty := f.st.c2.penalties[0]
	require.Equal(t, hubtypes.SlashDestination_SLASH_DESTINATION_SECURITY_FUND, penalty.Destination)
	require.Equal(t, c2Bond*uint64(types.RecommendedV1AnchorTimeoutSlashBps)/10_000, penalty.Requested)
	require.Equal(t, c2Bond-penalty.Requested, f.st.c2.bonds[f.worker])
	require.Equal(t, penalty.Requested, f.st.c2.securityFund)
	// The batch is not forfeited for a late submission.
	require.Equal(t, batchOpen, f.batchOf(t, f.meta(t).DispatchPeriod).Status)
	f.requireC2Conserved(t)
}

func TestV1C2UndeliveredMaterialExpiresIntoAPendingPenalty(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	due := f.lock(t).DueHeight
	f.blocks(t, 14, due)
	lateDue := f.lock(t).DueHeight
	escrowBefore := f.bank.module(types.EscrowModuleName)
	f.block(t, lateDue)
	meta := f.meta(t)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED, meta.Conclusion)
	balance, frozen := f.sessionBalance(t)
	require.Zero(t, frozen)
	require.Equal(t, uint64(escrowBefore), balance, "the user is refunded in full, in the block")
	has, err := f.keeper.V1C2.MaterialLock.Has(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.False(t, has, "the material record goes with the conclusion")
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat), "dispatch stops at once")
	effects := f.pendingEffects(t)
	require.Len(t, effects, 1)
	effect := effects[0]
	require.Equal(t, types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_MATERIAL_EXPIRED, effect.EffectKind)
	require.Equal(t, types.RecommendedLateUnsubmittedSlashTier1Bps, effect.SlashBps)
	require.False(t, effect.Tombstone)
	require.Equal(t, c2Bond, f.st.c2.bonds[f.worker], "nothing is slashed before the publication window ends")
	batch := f.batchOf(t, meta.DispatchPeriod)
	require.Equal(t, uint32(1), batch.PendingCheatHoldCount)
	require.True(t, f.c2Obligations(t))
	// The publication window: close of the period at 1000, then 500 blocks.
	require.Equal(t, max(uint64(1000)+c2PublishWindow, lateDue+c2PublishWindow), effect.ExecuteAtHeight)
	f.requireC2Conserved(t)

	// Period close: the batch publishes; the window ends; the effect executes.
	_, err = f.keeper.processWorkerBatchCloses(f.at(1000), 1000, 16)
	require.NoError(t, err)
	require.Equal(t, batchPublishing, f.batchOf(t, meta.DispatchPeriod).Status)
	f.block(t, effect.ExecuteAtHeight)
	require.Empty(t, f.pendingEffects(t))
	target := c2Bond * uint64(types.RecommendedLateUnsubmittedSlashTier1Bps) / 10_000
	require.Equal(t, c2Bond-target, f.st.c2.bonds[f.worker])
	routing := v1Gross * 100 / 10_000
	require.Equal(t, routing, f.st.earnings[v1TestAddress(0xd1)], "the routing fee the refund left unpaid comes first")
	require.Equal(t, target-routing, f.st.c2.securityFund)
	batch = f.batchOf(t, meta.DispatchPeriod)
	require.Equal(t, batchForfeitedTimeout, batch.Status)
	require.Zero(t, batch.PendingCheatHoldCount)
	// The 24-hour stop counts from the expiry and outlasts the execution.
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
	until, err := f.keeper.V1C2.Jail.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Equal(t, lateDue+types.RecommendedTransitionCheatJailTier1, until)
	f.block(t, until)
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
	require.False(t, f.obligations(t))
	f.requireC2Conserved(t)
}

func TestV1C2SecondUndeliveredMaterialInThirtyDaysTombstones(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.NoError(t, f.keeper.V1C2.LateLedger.Set(f.ctx, f.workerKey(t), types.WorkerV1LateLedgerState{
		Worker: f.worker, Unsubmitted: []types.V1UnsubmittedEntryV1{{EffectId: 99, Height: 1, TaskId: bytes32(0x77)}},
	}))
	f.sample(t)
	f.blocks(t, 14, f.lock(t).DueHeight)
	f.block(t, f.lock(t).DueHeight)
	effects := f.pendingEffects(t)
	require.Len(t, effects, 1)
	require.Equal(t, uint32(types.BasisPointsMaximum), effects[0].SlashBps)
	require.True(t, effects[0].Tombstone)
	require.Equal(t, uint32(2), effects[0].Tier)
	f.block(t, effects[0].ExecuteAtHeight)
	require.True(t, f.st.c2.tombstoned[f.worker])
	require.Zero(t, f.st.c2.bonds[f.worker])
	f.requireC2Conserved(t)
}

// ---- material disputes, by cause (§6.1, P-1) --------------------------------

func TestV1C2DisputeCauseARulesAreInfrastructureOnly(t *testing.T) {
	f, panel := newV1C2Fixture(t)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	wrong := bytes32(0xee)
	// Bytes that do not hash to the locked hash cannot be the Worker's fault.
	for _, outcome := range []types.MaterialDisputeOutcomeV1{
		types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD,
		types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_SECOND_CORRUPT_EXPIRED,
	} {
		requireRuleRefused(t, f.dispute(20, outcome, wrong, 1, bytes32(0x4b)))
		requireRuleRefused(t, f.dispute(20, outcome, nil, 1, bytes32(0x4b)))
	}
	requireRuleRefused(t, f.dispute(20, types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND, wrong, 2, nil), "an infrastructure ruling carries no failed check")
	require.NoError(t, f.dispute(20, types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND, wrong, 0, nil))
	require.Equal(t, 1, panel.infra)
	lock := f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
	require.False(t, lock.ReuploadUsed, "an infrastructure fault uses no re-upload")
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	require.Empty(t, f.st.c2.penalties)
}

func TestV1C2DisputeKeyFingerprintMustMatch(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	reupload := types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD
	// The Task Builder's own key is broken and the Worker's cannot be
	// fetched: only the infrastructure ruling is possible.
	requireRuleRefused(t, f.dispute(20, reupload, bytes32(0xa1), 1, bytes32(0x99)))
	requireRuleRefused(t, f.dispute(20, reupload, bytes32(0xa1), 1, nil))
	require.NoError(t, f.dispute(20, types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND, bytes32(0xa1), 0, nil))
	// A false report on intact material marks it fetched: from then on the
	// Worker can no longer be blamed for it.
	require.NoError(t, f.dispute(21, types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_VALID_FALSE_REPORT, bytes32(0xa1), 0, nil))
	require.True(t, f.lock(t).BundleVerifiedFetched)
	requireRuleRefused(t, f.dispute(22, reupload, bytes32(0xa1), 1, bytes32(0x4b)))
	requireRuleRefused(t, f.dispute(22, types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_SECOND_CORRUPT_EXPIRED, bytes32(0xa1), 1, bytes32(0x4b)))
}

func TestV1C2DisputeCauseBLadder(t *testing.T) {
	f, panel := newV1C2Fixture(t)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	reupload := types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD
	expired := types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_SECOND_CORRUPT_EXPIRED
	requireRuleRefused(t, f.dispute(20, reupload, bytes32(0xa1), 0, bytes32(0x4b)), "cause B needs a failed check")
	requireRuleRefused(t, f.dispute(20, expired, bytes32(0xa1), 1, bytes32(0x4b)), "no late window yet")
	panel.reference = true
	requireRuleRefused(t, f.dispute(20, reupload, bytes32(0xa1), 1, bytes32(0x4b)), "never once the reference group has the task")
	panel.reference = false

	// First: one re-upload window.
	require.NoError(t, f.dispute(20, reupload, bytes32(0xa1), 3, bytes32(0x4b)))
	lock := f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD, lock.Phase)
	require.Equal(t, uint64(20)+c2ReuploadWindow, lock.ReuploadDeadlineHeight)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, f.attest(t, 21, 0xa2, false), "a first-upload receipt replayed in the re-upload phase")
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 22, 0xa2, true))
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, f.lock(t).Phase)

	// Second: the late window, counted from the re-upload deadline.
	require.NoError(t, f.dispute(30, reupload, bytes32(0xa2), 2, bytes32(0x4b)))
	lock = f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, lock.Phase)
	require.Equal(t, uint64(25)+c2LateWindow, lock.DueHeight)
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 40, 0xa3, true))
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	requireRuleRefused(t, f.dispute(41, reupload, bytes32(0xa3), 1, bytes32(0x4b)), "no re-upload after a late window")

	// Third: material expired, penalty pending.
	require.NoError(t, f.dispute(41, expired, bytes32(0xa3), 5, bytes32(0x4b)))
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED, f.meta(t).Conclusion)
	require.Len(t, f.pendingEffects(t), 1)
	counts, err := f.keeper.V1C2.DisputeCounts.Get(f.ctx, collections.Join(f.workerKey(t), f.meta(t).DispatchPeriod))
	require.NoError(t, err)
	require.Equal(t, uint32(2), counts.ObjectCorrupt)
	require.Equal(t, uint32(1), counts.SecondCorrupt)
	f.requireC2Conserved(t)
}

func TestV1C2AuditLifeCapForcesAConclusion(t *testing.T) {
	for _, locked := range []bool{false, true} {
		f, _ := newV1C2Fixture(t)
		f.sample(t)
		if locked {
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
		} else {
			// Push the material window out of the way so only the cap acts.
			lock := f.lock(t)
			require.NoError(t, f.keeper.V1C2.MaterialDue.Remove(f.ctx, types.NewDeadlineIndexKey(lock.DueHeight, f.taskKey)))
		}
		capAt := f.meta(t).DrawHeight + f.v1Params.Verification.MaxAuditLifecycleBlocks
		f.block(t, capAt)
		want := types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED
		if locked {
			want = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT
		}
		require.Equal(t, want, f.meta(t).Conclusion)
		f.requireC2Conserved(t)
	}
}

var _ = sdk.Context{}

// A back-dated infrastructure outage that covers the expiry of an upload
// window gives the window back: the late window it opened is rolled back.
func TestV1C2BackDatedOutageRollsBackTheLateWindow(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	due := f.lock(t).DueHeight
	f.blocks(t, 14, due)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, f.lock(t).Phase)
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	at := due + 7
	response, err := f.setOutage(at, types.MsgSetInfraOutage{
		Active: true, RetroactiveFromHeight: due - 3, MaxDurationBlocks: 100, SubmitterAddress: f.builders[0], Reason: "store down",
	})
	require.NoError(t, err)
	require.NotZero(t, response.RetroactiveBlocksAdded)
	lock := f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, lock.Phase)
	require.False(t, lock.LateRecoveryUsed)
	require.Equal(t, at+response.RetroactiveBlocksAdded, lock.DueHeight)
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonLateSubmission), "the outage was not the Worker's fault")
	require.Equal(t, response.RetroactiveBlocksAdded, f.meta(t).OutageExtUsed, "the allowance pays for it")
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, at+1, 0xa1, false))
	ledger, err := f.keeper.V1C2.LateLedger.Get(f.ctx, f.workerKey(t))
	if err == nil {
		require.Empty(t, ledger.LatePeriods, "no late period is booked")
	}
}
