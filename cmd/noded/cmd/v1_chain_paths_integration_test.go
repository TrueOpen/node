package cmd

// V1 chain integration test, second part: the audit material paths of C2/C4
// (self-rescue receipt, the holding Task Builder's dispute rulings, re-upload,
// late submission, expiry), the Verifier faults of C3 (a missed primary
// replaced by a backup, an unrevealed commitment), the billing and slow
// receipt channels of C1/C2 and the dispatch pause of an uncovered (model,
// environment class). Same chain, same message entry as TestV1ChainIntegration.

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/wire/dispatch"

	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func (c *v1Chain) materialLock(task *v1Task) tasktypes.MaterialLockState {
	c.t.Helper()
	lock, err := c.app.TaskKeeper.V1C2.MaterialLock.Get(c.ctx(), task.key)
	require.NoError(c.t, err)
	return lock
}

func (c *v1Chain) standing(operator string) tasktypes.V1VerifierStandingState {
	c.t.Helper()
	state, err := c.app.TaskKeeper.V1C3.Standing.Get(c.ctx(), tasktypes.AddrKey(sdk.MustAccAddressFromBech32(operator)))
	if err != nil {
		return tasktypes.V1VerifierStandingState{}
	}
	return state
}

// sampledWithPanel dispatches the session's next order to worker, sends the
// receipt (forced if opsForce) and runs to the task's panel.
func (c *v1Chain) sampledWithPanel(session []byte, worker realOperator, opsForce bool) *v1Task {
	c.t.Helper()
	task := c.dispatchTask(c.users[0], session, worker)
	c.run(1)
	c.receiptWith(task, opsForce)
	require.True(c.t, c.drawn(task).Sampled)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(task) })
	return task
}

// selfRescue is the Worker's MsgSubmitSignedMaterialReceipt with a receipt
// that builder signed.
func (c *v1Chain) selfRescue(task *v1Task, builder string, bundle []byte, reupload bool) (*tasktypes.MsgSubmitSignedMaterialReceiptResponse, error) {
	c.t.Helper()
	ctx := c.ctx()
	binding, err := c.app.HubKeeper.GetCurrentServiceKey(ctx, shared.ParticipantTypeBuilder, builder)
	require.NoError(c.t, err)
	receipt := tasktypes.SignedMaterialReceiptV1{
		SchemaVersion: tasktypes.SignedMaterialReceiptSchemaVersion, ChainId: realPanelChainID, TaskId: task.id,
		MaterialBundleHash: bundle, MaterialSizeBytes: 4096, DcId: "dc-1", ReceivedHeightHint: uint64(c.height),
		BuilderUnixMs: 1_700_000_000_000, IsReupload: reupload, BuilderOperatorAddress: builder,
		ServiceAuthorizationNonce: binding.AuthorizationNonce, LockedVersionId: "v1", AuditKeyFingerprint: realHash("audit-key", task.id),
	}
	digest, err := tasktypes.SignedMaterialReceiptSigningDigest(receipt)
	require.NoError(c.t, err)
	receipt.BuilderServiceSignature = dispatch.SignDigest(v1cOperatorSecp(c.builderKeys[builder]), digest)
	result, err := c.exec(&tasktypes.MsgSubmitSignedMaterialReceipt{Receipt: receipt, SubmitterAddress: task.worker.address})
	if err != nil {
		return nil, err
	}
	var response tasktypes.MsgSubmitSignedMaterialReceiptResponse
	require.NoError(c.t, response.Unmarshal(result.MsgResponses[0].Value))
	return &response, nil
}

// attestBy locks material through builder's batch.
func (c *v1Chain) attestBy(task *v1Task, builder string, bundle []byte, reupload bool) shared.MutationStatusV1 {
	c.t.Helper()
	var response tasktypes.MsgBatchAttestMaterialReceiptsResponse
	c.mustExec(&tasktypes.MsgBatchAttestMaterialReceipts{SubmitterAddress: builder, Items: []tasktypes.MaterialReceiptAttestationV1{{
		TaskId: task.id, MaterialBundleHash: bundle, MaterialSizeBytes: 4096, LockedAtHeight: uint64(c.height),
		AuditKeyFingerprint: realHash("audit-key", task.id), IsReupload: reupload,
	}}}, &response)
	require.Len(c.t, response.Results, 1)
	return response.Results[0].Status
}

// reportUnavailable is a seat's MsgReportDataUnavailable on the V1 task.
func (c *v1Chain) reportUnavailable(task *v1Task, reporter string, reason tasktypes.DataUnavailableReasonV1) error {
	_, err := c.exec(&tasktypes.MsgReportDataUnavailable{TaskId: task.id, VerifyRound: 1, SubmitterAddress: reporter, Reason: reason})
	return err
}

func (c *v1Chain) rule(task *v1Task, builder, reporter string, outcome tasktypes.MaterialDisputeOutcomeV1, observed []byte, failed uint32) error {
	_, err := c.exec(&tasktypes.MsgResolveMaterialDispute{TaskId: task.id, ReporterVerifier: reporter, Outcome: outcome,
		SubmitterAddress: builder, ObservedBundleHash: observed, FailedCheckItem: failed, UsedKeyFingerprint: realHash("audit-key", task.id)})
	return err
}

// passAll has every current seat commit and reveal a pass.
func (c *v1Chain) passAll(task *v1Task) {
	c.t.Helper()
	c.votePanel(task, c.allVotes(task, v1PassVote()))
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(task) })
}

func TestV1ChainMaterialAndPanelPaths(t *testing.T) {
	c := bootV1Chain(t)
	c.run(1)
	c.register()
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	session := c.openSessionFor(c.users[0])
	c.run(1)
	conserved := func() { c.t.Helper(); c.requireConserved(session) }

	// The expiry branch runs in the background of the others: the Worker
	// never delivers, the upload window and then the late window lapse.
	expiring := c.sampledWithPanel(session, c.workers[3], false)
	expiringBond := c.bond(c.workers[3].address)

	// ---- M1. self-rescue: the Worker locks a receipt the Builder signed ----
	rescued := c.sampledWithPanel(session, c.workers[0], false)
	response, err := c.selfRescue(rescued, c.builders[1], realHash("material", rescued.id), false)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
	lock := c.materialLock(rescued)
	require.Equal(t, tasktypes.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
	require.Equal(t, c.builders[1], lock.HolderBuilder, "the receipt's signer holds the material")
	again, err := c.selfRescue(rescued, c.builders[1], realHash("material", rescued.id), false)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, again.Status, "the same receipt again changes nothing")
	_, err = c.selfRescue(rescued, c.builders[1], realHash("other-material", rescued.id), false)
	require.Error(t, err, "a different material cannot replace the locked one")

	// ---- M2. disputes: only the holder rules; a hash mismatch is an infrastructure ruling ----
	reporter := c.panel(rescued).PrimaryVerifiers[2]
	err = c.rule(rescued, c.builders[1], reporter, tasktypes.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND, realHash("seen", rescued.id), 0)
	require.Error(t, err, "a ruling needs an open report of the named Verifier (package B)")
	require.NoError(t, c.reportUnavailable(rescued, reporter, tasktypes.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE))
	err = c.rule(rescued, c.builders[0], reporter, tasktypes.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND, realHash("seen", rescued.id), 0)
	require.ErrorContains(t, err, "holding the locked material", "a Task Builder that does not hold the object cannot rule")
	err = c.rule(rescued, c.builders[1], reporter, tasktypes.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD, realHash("seen", rescued.id), 3)
	require.Error(t, err, "a re-upload needs the locked hash: a mismatch is never the Worker's corrupt object")
	require.NoError(t, c.rule(rescued, c.builders[1], reporter, tasktypes.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND, realHash("seen", rescued.id), 0))
	require.True(t, c.panel(rescued).InfraOutageExcused, "an infrastructure ruling excuses the panel")
	c.passAll(rescued)
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(rescued).Conclusion)
	conserved()

	// ---- M3. re-upload: the holder finds the locked object corrupt (cause B) ----
	reuploaded := c.sampledWithPanel(session, c.workers[1], false)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, c.attestBy(reuploaded, c.builders[0], realHash("material", reuploaded.id), false))
	reporter = c.panel(reuploaded).PrimaryVerifiers[2]
	require.NoError(t, c.reportUnavailable(reuploaded, reporter, tasktypes.DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE))
	require.NoError(t, c.rule(reuploaded, c.builders[0], reporter, tasktypes.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD, realHash("material", reuploaded.id), 3))
	lock = c.materialLock(reuploaded)
	require.Equal(t, tasktypes.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD, lock.Phase)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, c.attestBy(reuploaded, c.builders[0], realHash("material-2", reuploaded.id), false),
		"a first-upload receipt is refused while a re-upload is awaited")
	c.run(2)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, c.attestBy(reuploaded, c.builders[0], realHash("material-2", reuploaded.id), true))
	require.Equal(t, tasktypes.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, c.materialLock(reuploaded).Phase)
	c.passAll(reuploaded)
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(reuploaded).Conclusion)
	conserved()

	// ---- M4. late submission: the upload window lapses, the late receipt still locks ----
	late := c.sampledWithPanel(session, c.workers[2], false)
	lateBond := c.bond(c.workers[2].address)
	c.runUntil(int(v1cUpload)+20, "the late window", func() bool {
		return c.materialLock(late).Phase == tasktypes.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE
	})
	require.NotZero(t, c.bond(c.workers[2].address).PauseReasons, "a Worker in its late window is paused")
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, c.attestBy(late, c.builders[0], realHash("material", late.id), false))
	c.run(1)
	require.Equal(t, tasktypes.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, c.materialLock(late).Phase)
	require.Zero(t, c.bond(c.workers[2].address).PauseReasons, "the late receipt lifts the pause")
	require.Equal(t, lateBond.ActiveBond, c.bond(c.workers[2].address).ActiveBond, "the first late period in the window is free")
	c.passAll(late)
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(late).Conclusion)
	conserved()

	// ---- M5. expiry: no material after the late window, a 50% slash after publication ----
	c.runUntil(int(v1cUpload+v1cLateWindow)+40, "the material expiry", func() bool { return c.concluded(expiring) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED, c.meta(expiring).Conclusion)
	effects := c.pendingCheatEffects(c.workers[3].address)
	require.Len(t, effects, 1)
	require.Equal(t, tasktypes.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_MATERIAL_EXPIRED, effects[0].EffectKind)
	require.Equal(t, uint32(5_000), effects[0].SlashBps)
	t.Logf("material expiry effect: execute at %d, slash %d bps", effects[0].ExecuteAtHeight, effects[0].SlashBps)
	require.Equal(t, expiringBond.ActiveBond, c.bond(c.workers[3].address).ActiveBond, "the slash waits for the publication window")
	conserved()

	// ---- P1. a primary that does not commit is replaced by a backup ----
	missed := c.sampledWithPanel(session, c.workers[4], false)
	c.attest(missed)
	panel := c.panel(missed)
	absent := ""
	for i, member := range panel.PrimaryVerifiers {
		if panel.PrimaryIsReference[i] {
			require.NoError(t, c.commitVote(missed, c.operatorByAddress(member), v1PassVote()))
		} else {
			absent = member
		}
	}
	require.NotEmpty(t, absent)
	c.runUntil(int(v1cPrimaryCommit)+10, "the backup", func() bool {
		p := c.panel(missed)
		for _, on := range p.BackupIndActivated {
			if on {
				return true
			}
		}
		return p.BackupRefActivated
	})
	panel = c.panel(missed)
	t.Logf("after the primary commit deadline: seats %v, backups %v / %v", panel.SeatOccupants, panel.BackupIndActivated, panel.BackupRefActivated)
	require.NotContains(t, panel.SeatOccupants, absent, "the absent primary loses its seat")
	for _, member := range panel.SeatOccupants {
		if member != panel.PrimaryVerifiers[0] && member != panel.PrimaryVerifiers[1] {
			require.NoError(t, c.commitVote(missed, c.operatorByAddress(member), v1PassVote()))
		}
	}
	c.run(1)
	for _, member := range panel.SeatOccupants {
		if c.concluded(missed) {
			break
		}
		require.NoError(t, c.revealVote(missed, c.operatorByAddress(member), v1PassVote()))
	}
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(missed) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(missed).Conclusion)
	standing := c.standing(absent)
	t.Logf("absent primary standing %+v", standing)
	require.NotEmpty(t, standing.MissedPeriods_30D, "the absent primary is booked a missed period")
	conserved()

	// ---- P2. a seat that commits and never reveals ----
	unrevealed := c.sampledWithPanel(session, c.workers[4], true)
	c.attest(unrevealed)
	panel = c.panel(unrevealed)
	silent := ""
	for i, member := range panel.PrimaryVerifiers {
		require.NoError(t, c.commitVote(unrevealed, c.operatorByAddress(member), v1PassVote()))
		if !panel.PrimaryIsReference[i] {
			silent = member
		}
	}
	c.run(1)
	for i, member := range panel.PrimaryVerifiers {
		if panel.PrimaryIsReference[i] && !c.concluded(unrevealed) {
			require.NoError(t, c.revealVote(unrevealed, c.operatorByAddress(member), v1PassVote()))
		}
	}
	c.runUntil(int(v1cVerify)+20, "the conclusion", func() bool { return c.concluded(unrevealed) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(unrevealed).Conclusion)
	c.run(2)
	standing = c.standing(silent)
	t.Logf("silent seat standing %+v", standing)
	require.True(t, len(standing.MissedPeriods_30D) > 0 || len(standing.UnrevealedCommitPeriods_90D) > 0,
		"an unrevealed commitment is booked")
	conserved()

	// ---- B1. billing pending: always audited, settled at the verified quantity ----
	pending := c.dispatchTask(c.users[0], session, c.workers[5])
	c.run(1)
	// C6: a pending billing check names its anomaly class; a rule the
	// Builder cannot check carries the receipt's quantity and no digest.
	var pendingResponse tasktypes.MsgBatchSubmitInferReceiptsResponse
	c.mustExec(&tasktypes.MsgBatchSubmitInferReceipts{SubmitterAddress: c.builders[0], Entries: []tasktypes.BatchReceiptEntryV1{{
		Receipt: c.signedReceipt(pending), BillingStatus: tasktypes.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
		AttestedBillingUnits: v1cGenerated, BillingAnomalyClass: tasktypes.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED,
	}}}, &pendingResponse)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, pendingResponse.Results[0].Status)
	pendingMeta := c.drawn(pending)
	require.True(t, pendingMeta.Sampled)
	require.Equal(t, tasktypes.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING, pendingMeta.TriggerKind)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(pending) })
	c.attest(pending)
	before := c.sessionBalance(session)
	verified := v1PassVote()
	verified.units = v1cGenerated - 5
	c.votePanel(pending, c.allVotes(pending, verified))
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(pending) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(pending).Conclusion)
	t.Logf("billing-pending task charged the session %d (receipt %d units, verified %d)", before-c.sessionBalance(session), v1cGenerated, verified.units)
	conserved()

	// ---- B2. slow channel: the Worker's own receipt, checked by a Builder ----
	slow := c.dispatchTask(c.users[0], session, c.workers[5])
	c.run(1)
	c.mustExec(&tasktypes.MsgSubmitInferReceipt{Receipt: c.signedReceipt(slow), SubmitterAddress: slow.worker.address}, nil)
	c.run(1)
	var attest tasktypes.MsgAttestSlowReceiptsResponse
	c.mustExec(&tasktypes.MsgAttestSlowReceipts{SubmitterAddress: c.builders[0], Items: []tasktypes.SlowReceiptAttestationV1{{
		TaskId: slow.id, BillingStatus: tasktypes.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: v1cGenerated,
	}}}, &attest)
	require.Len(t, attest.Results, 1)
	require.Equalf(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, attest.Results[0].Status, "slow attestation %+v", attest.Results[0])
	slowMeta := c.drawn(slow)
	require.False(t, slowMeta.Sampled, "a checked slow receipt is drawn at the tier rate")
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS, slowMeta.Conclusion)

	// ---- B3. slow channel left unchecked: billing pending at the end of the window, audited ----
	unchecked := c.dispatchTask(c.users[0], session, c.workers[5])
	c.run(1)
	c.mustExec(&tasktypes.MsgSubmitInferReceipt{Receipt: c.signedReceipt(unchecked), SubmitterAddress: unchecked.worker.address}, nil)
	uncheckedMeta := c.drawn(unchecked)
	require.True(t, uncheckedMeta.Sampled, "an unchecked slow receipt becomes billing pending and is audited")
	require.Equal(t, tasktypes.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING, uncheckedMeta.TriggerKind)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(unchecked) })
	c.attest(unchecked)
	c.passAll(unchecked)
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(unchecked).Conclusion)
	conserved()

	// ---- Q1. an uncovered (model, class) pauses its dispatch; coverage resumes it ----
	var off []tasktypes.ReferenceVerifierEntry
	for _, reference := range c.references {
		off = append(off, tasktypes.ReferenceVerifierEntry{OperatorAddress: reference.address, Active: false,
			ModelIds: [][]byte{c.modelID}, EnvClassIds: []string{v1cEnv}})
	}
	c.mustExec(&tasktypes.MsgSetReferenceVerifiers{Authority: c.authority, Entries: off}, nil)
	t.Logf("backlog without reference coverage %+v", c.backlog())
	c.run(int(v1cRecordGraceProbe))
	_, refused := c.dispatchTaskResult(c.users[0], session, c.workers[0])
	t.Logf("dispatch while uncovered: %+v", refused)
	require.NotEqual(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, refused.Status, "an uncovered class takes no new order")
	var on []tasktypes.ReferenceVerifierEntry
	for _, entry := range off {
		entry.Active = true
		on = append(on, entry)
	}
	c.mustExec(&tasktypes.MsgSetReferenceVerifiers{Authority: c.authority, Entries: on}, nil)
	c.run(1)
	resumed := c.dispatchTask(c.users[0], session, c.workers[0])
	c.run(1)
	c.receipt(resumed)
	c.drawn(resumed)
	t.Logf("backlog after coverage returned %+v", c.backlog())
	conserved()

	// ---- M5 (end). the expiry slash runs after the publication window ----
	effect := c.pendingCheatEffects(c.workers[3].address)[0]
	c.runUntil(int(effect.ExecuteAtHeight-uint64(c.height))+20, "the expiry slash", func() bool {
		return len(c.pendingCheatEffects(c.workers[3].address)) == 0
	})
	t.Logf("expired Worker bond %d -> %d", expiringBond.ActiveBond, c.bond(c.workers[3].address).ActiveBond)
	require.Equal(t, expiringBond.ActiveBond/2, c.bond(c.workers[3].address).ActiveBond, "an expired material costs half the bond")
	conserved()
}

// v1cRecordGraceProbe is how long the dispatch pause is given to reach the
// admission rule (pause_propagation_grace_blocks is 2 at its Recommended
// value).
const v1cRecordGraceProbe = 4
