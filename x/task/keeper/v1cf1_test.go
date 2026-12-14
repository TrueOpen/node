package keeper

import (
	"crypto/sha256"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// CHAINFIX1: the chain defects package A found on a real chain, and the
// package C audit items assigned to the chain.

// ---- 1. a V1 receipt batch keys each entry's reimbursement intent by its index

// The batch path hands the entry index to the receipt's gas reimbursement
// intent; the single-receipt path keeps index 0. The intent is recorded only
// when the context carries transaction bytes, as BaseApp's does.
func TestCF1BatchReceiptIntentIsKeyedByTheEntryIndex(t *testing.T) {
	f := newV1Fixture(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	txBytes := []byte("cf1-batch-receipt-transaction")
	ctx := sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.at(10)).WithTxBytes(txBytes))
	receipt := f.receiptMsg(t).Receipt
	// Entry 0 is refused (another task's receipt with this task's id
	// cleared), entry 1 is the fixture's receipt.
	refused := receipt
	refused.TaskId = bytes32(0x77)
	response, err := f.server.BatchSubmitInferReceipts(ctx, &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries: []types.BatchReceiptEntryV1{
			{Receipt: refused, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated},
			{Receipt: receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated},
		},
	})
	require.NoError(t, err)
	require.Len(t, response.Results, 2)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[1].Status)
	intents, err := f.keeper.loadTaskGasReimbursementIntents(ctx, cf1TxHash(txBytes))
	require.NoError(t, err)
	require.Len(t, intents, 1, "only the applied entry leaves an intent")
	require.Equal(t, uint32(1), intents[0].itemIndex, "the intent carries the entry's index")
	require.Equal(t, types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_INFER_RECEIPT, intents[0].kind)
	require.Equal(t, f.taskID, intents[0].taskID)
}

// ---- 2. Query/Task of a concluded V1 task ------------------------------------------

type cf1TaskKind struct {
	name  string
	build func(t *testing.T) *v1Fixture
	// receipt submits the task's receipt through the Task Builder batch at 10.
	receipt func(t *testing.T, f *v1Fixture)
}

func cf1TaskKinds() []cf1TaskKind {
	verified := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED
	media := func(taskType shared.TaskType, units uint64) cf1TaskKind {
		return cf1TaskKind{
			name:  taskType.String(),
			build: func(t *testing.T) *v1Fixture { return newV1SpeechFixture(t, taskType) },
			receipt: func(t *testing.T, f *v1Fixture) {
				require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.speechBatch(t, 10, units, verified, units).Status)
			},
		}
	}
	return []cf1TaskKind{
		{
			name:    "TEXT",
			build:   func(t *testing.T) *v1Fixture { return newV1FixtureUndispatched(t, false) },
			receipt: func(t *testing.T, f *v1Fixture) { f.verifiedReceipt(t, 10) },
		},
		media(shared.TaskType_TASK_TYPE_IMAGE_GENERATION, c6SpeechWorkUnits),
		media(shared.TaskType_TASK_TYPE_VIDEO_GENERATION, c6SpeechWorkUnits),
		media(shared.TaskType_TASK_TYPE_SPEECH_GENERATION, c6SpeechMs),
		media(shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION, c6SpeechMs),
	}
}

// cf1RequireTaskQueries runs the task queries a dispatcher and a Worker poll
// and requires the V1 round-1 assignment in the answer.
func cf1RequireTaskQueries(t *testing.T, f *v1Fixture, height uint64) types.VerifierAssignmentState {
	t.Helper()
	q := &queryServer{k: f.keeper}
	ctx := f.at(int64(height))
	response, err := q.Task(ctx, &types.QueryTaskRequest{TaskId: f.taskID})
	require.NoError(t, err, "Query/Task of a concluded V1 task")
	active := response.Task.GetActive()
	require.NotNil(t, active)
	require.NotNil(t, active.Round1VerifierAssignment)
	assignment := *active.Round1VerifierAssignment
	require.Equal(t, types.V1DrawRoundMarker, assignment.VerifierLegalSetHash)
	got, err := q.VerifierAssignment(ctx, &types.QueryVerifierAssignmentRequest{TaskId: f.taskID, VerifyRound: types.VerifyRoundV1})
	require.NoError(t, err)
	require.Equal(t, assignment, got.Assignment)
	_, err = q.TaskStage(ctx, &types.QueryTaskStageRequest{TaskId: f.taskID})
	require.NoError(t, err)
	return assignment
}

// Package A found Query/Task answering Internal for every concluded V1 image
// task: the V1 round-1 assignment carries V1DrawRoundMarker and opens at the
// conclusion, and the query read it as an anchor-only assignment. Every V1
// task type is covered, unselected and selected, the latter concluded long
// after the receipt window's assignment deadline.
func TestCF1TaskQueryServesConcludedV1Tasks(t *testing.T) {
	for _, kind := range cf1TaskKinds() {
		t.Run(kind.name+"/unselected", func(t *testing.T) {
			f := kind.build(t)
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			f.dispatch(t, 5)
			kind.receipt(t, f)
			f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
			meta := f.meta(t)
			require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS, meta.Conclusion)
			assignment := cf1RequireTaskQueries(t, f, meta.ConclusionHeight+1)
			window, err := f.keeper.VerifierCandidateWindow.Get(f.ctx, types.NewVerifyRoundKey(f.taskKey, types.VerifyRoundV1))
			require.NoError(t, err)
			require.Equal(t, min(window.SelectionRandomnessHeight, meta.ConclusionHeight), assignment.SelectionRandomnessHeight)
		})
		t.Run(kind.name+"/selected", func(t *testing.T) {
			f := kind.build(t)
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			f.dispatch(t, 5)
			kind.receipt(t, f)
			f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, true)
			meta := f.meta(t)
			require.True(t, meta.Sampled)
			window, err := f.keeper.VerifierCandidateWindow.Get(f.ctx, types.NewVerifyRoundKey(f.taskKey, types.VerifyRoundV1))
			require.NoError(t, err)
			conclusion := window.AssignmentDeadlineHeight + 50
			require.NoError(t, f.conclude(t, conclusion, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT}))
			require.Equal(t, conclusion, f.meta(t).ConclusionHeight)
			assignment := cf1RequireTaskQueries(t, f, conclusion+1)
			require.Equal(t, conclusion, assignment.OpenVerifyHeight)
			require.Greater(t, assignment.OpenVerifyHeight, window.AssignmentDeadlineHeight)
		})
	}
}

// The marker is honoured only on a task frozen under the V1 protocol: on any
// other task an assignment carrying it is still an invariant break.
func TestCF1V1DrawMarkerOutsideV1StaysInternal(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
	cf1RequireTaskQueries(t, f, 14)
	// Make the task's frozen parameters pre-V1 ones: the fixture task reads
	// the parameters in force.
	frozen, err := f.keeper.ParamsForTask(f.ctx, f.taskKey)
	require.NoError(t, err)
	current, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, current, frozen, "the fixture task reads the parameters in force")
	current.Verification.V1ProtocolEnabled = false
	require.NoError(t, f.keeper.Params.Set(f.ctx, current))
	_, err = (&queryServer{k: f.keeper}).Task(f.at(14), &types.QueryTaskRequest{TaskId: f.taskID})
	requireCode(t, err, codes.Internal, "a V1 marker on a pre-V1 task")
}

// ---- 3. read-only queries -------------------------------------------------------

func TestCF1OperatorEnvClassQuery(t *testing.T) {
	f := newV1C3Fixture(t)
	q := &queryServer{k: f.keeper}
	_, err := q.OperatorEnvClass(f.ctx, nil)
	requireCode(t, err, codes.InvalidArgument, "nil request")
	_, err = q.OperatorEnvClass(f.ctx, &types.QueryOperatorEnvClassRequest{OperatorAddress: "bad"})
	requireCode(t, err, codes.InvalidArgument, "bad address")
	_, err = q.OperatorEnvClass(f.ctx, &types.QueryOperatorEnvClassRequest{OperatorAddress: f.worker, ModelId: []byte{1}})
	requireCode(t, err, codes.InvalidArgument, "short model id")

	got, err := q.OperatorEnvClass(f.at(9), &types.QueryOperatorEnvClassRequest{OperatorAddress: f.worker, ModelId: f.modelID})
	require.NoError(t, err)
	require.True(t, got.Declared)
	require.Equal(t, c3Env, got.State.EnvClassId)
	require.Equal(t, f.worker, got.State.OperatorAddress)
	require.True(t, got.AllowedForModel)
	require.Equal(t, uint64(9), got.Height)

	// Another model does not list the class.
	got, err = q.OperatorEnvClass(f.ctx, &types.QueryOperatorEnvClassRequest{OperatorAddress: f.worker, ModelId: bytes32(0x99)})
	require.NoError(t, err)
	require.True(t, got.Declared)
	require.False(t, got.AllowedForModel)
	// Without a model the class alone is answered.
	got, err = q.OperatorEnvClass(f.ctx, &types.QueryOperatorEnvClassRequest{OperatorAddress: f.worker})
	require.NoError(t, err)
	require.True(t, got.Declared)
	require.False(t, got.AllowedForModel)

	got, err = q.OperatorEnvClass(f.ctx, &types.QueryOperatorEnvClassRequest{OperatorAddress: c3Addr(0xc9), ModelId: f.modelID})
	require.NoError(t, err)
	require.False(t, got.Declared)
	require.False(t, got.AllowedForModel)
	require.Empty(t, got.State.EnvClassId)
}

func TestCF1V1DispatchPausesQuery(t *testing.T) {
	f := newV1C3Fixture(t)
	q := &queryServer{k: f.keeper}
	_, err := q.V1DispatchPauses(f.ctx, nil)
	requireCode(t, err, codes.InvalidArgument, "nil request")
	_, err = q.V1DispatchPauses(f.ctx, &types.QueryV1DispatchPausesRequest{ModelId: []byte{1}})
	requireCode(t, err, codes.InvalidArgument, "short model id")

	got, err := q.V1DispatchPauses(f.ctx, &types.QueryV1DispatchPausesRequest{})
	require.NoError(t, err)
	require.Empty(t, got.Pauses)

	other := bytes32(0x99)
	require.NoError(t, f.keeper.v1SetBacklog(f.ctx, types.ModelEnvVerifyBacklogState{
		ModelId: f.modelID, EnvClassId: c3Env, EverCovered: true, PausedNewDispatch: true, PausedAtHeight: 40,
		PauseReason: types.V1BacklogPauseReasonReference, UncoveredSinceHeight: 55, PauseSeq: 2,
	}))
	require.NoError(t, f.keeper.v1SetBacklog(f.ctx, types.ModelEnvVerifyBacklogState{
		ModelId: other, EnvClassId: "cpu.test", EverCovered: true, UncoveredSinceHeight: 70, PauseSeq: 1,
	}))
	require.NoError(t, f.keeper.v1SetBacklog(f.ctx, types.ModelEnvVerifyBacklogState{
		ModelId: other, EnvClassId: "cpu.idle", EverCovered: true, RefArbInflight: 3,
	}))

	got, err = q.V1DispatchPauses(f.at(80), &types.QueryV1DispatchPausesRequest{})
	require.NoError(t, err)
	require.False(t, got.Truncated)
	require.Equal(t, uint64(80), got.Height)
	require.Len(t, got.Pauses, 3, "a pair paused for both reasons appears twice; an unpaused pair not at all")
	byModel, err := q.V1DispatchPauses(f.ctx, &types.QueryV1DispatchPausesRequest{ModelId: f.modelID})
	require.NoError(t, err)
	require.Equal(t, []types.V1DispatchPauseEntryV1{
		{ModelId: f.modelID, EnvClassId: c3Env, Reason: types.V1BacklogPauseReasonReference, SinceHeight: 40, PauseSeq: 2},
		{ModelId: f.modelID, EnvClassId: c3Env, Reason: types.V1BacklogPauseReasonUncovered, SinceHeight: 55, PauseSeq: 2},
	}, byModel.Pauses)
	byModel, err = q.V1DispatchPauses(f.ctx, &types.QueryV1DispatchPausesRequest{ModelId: other})
	require.NoError(t, err)
	require.Equal(t, []types.V1DispatchPauseEntryV1{
		{ModelId: other, EnvClassId: "cpu.test", Reason: types.V1BacklogPauseReasonUncovered, SinceHeight: 70, PauseSeq: 1},
	}, byModel.Pauses)
}

// ---- A / N1. the panel step seed --------------------------------------------------

// cf1StepSampled makes the fixture model step-sampled (one step slot); the
// task's judge is frozen from it when the task is sampled.
func cf1StepSampled(f *v1C3Fixture) {
	config := f.st.configs[string(f.modelID)]
	config.StepSlotThresholds = []hubtypes.StepSlotThresholdV1{{SlotIndex: 0, MetricName: "step_l2", PassMaxFp_1E6: 100_000,
		HardRejectMinFp_1E6: hubtypes.V1StepRejectMetricFp1e6}}
	config.DeviationConfig = &hubtypes.VerifierDeviationConfigV1{StepPrimaryTolerancesFp_1E6: []uint32{50_000}}
	f.st.configs[string(f.modelID)] = config
}

// cf1StepPanel stages a sampled step-sampled task with a purely random panel
// (eight independent Verifiers and one reference) and locks its material at
// 15; it returns the panel.
func cf1StepPanel(t *testing.T, f *v1C3Fixture) types.V1PanelAssignmentState {
	t.Helper()
	cf1StepSampled(f)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.addReference(t, c3Addr(0xe1))
	f.dispatch(t, 5)
	f.sample(t)
	require.True(t, v1StepSampled(f.panel(t)), "the frozen judge is step-sampled")
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	return f.panel(t)
}

// Round 2 N1: the step seed of a step-sampled panel comes from the first two
// verified beacons of distinct proposers after the first material lock
// (anchor + 2 on), as the audit draw's seed does. Until then the panel waits,
// its material locked: no commit is taken. The verify window runs from the
// block that draws the seed. A re-upload's lock keeps the seed.
func TestCF1StepSeedIsDrawnAfterTheLockFromTwoDistinctProposers(t *testing.T) {
	f := newV1C3Fixture(t)
	panel := cf1StepPanel(t, f)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, panel.Stage, "the panel waits for its seed")
	require.Equal(t, uint64(15), panel.MaterialLockedHeight)
	require.Equal(t, uint64(15), panel.StepSeedHeight, "anchored at the first lock")
	require.Empty(t, panel.StepSeed)
	require.Zero(t, panel.PrimaryCommitDeadlineHeight)
	require.Equal(t, uint64(17), panel.NextDueHeight, "the first beacon that counts is anchor + 2")
	require.Error(t, f.commit(t, panel.PrimaryVerifiers[0], c3Pass(), 16), "no commit before the seed")
	view, err := (&queryServer{k: f.keeper}).V1AuditMaterial(f.ctx, &types.QueryV1AuditMaterialRequest{TaskId: f.taskID})
	require.NoError(t, err)
	require.Empty(t, view.View.Panel.StepSeed, "the material view shows the wait")

	// The block of the lock and the next one never count.
	f.setBeacon(15, "valcons-a", bytes32(0x15))
	f.setBeacon(16, "valcons-b", bytes32(0x16))
	f.quietBlocks(t, 16, 16)
	// 17 and 18 come from one proposer: still waiting.
	r17, r18, r19 := bytes32(0x17), bytes32(0x18), bytes32(0x19)
	f.setBeacon(17, "valcons-a", r17)
	f.setBeacon(18, "valcons-a", r18)
	f.quietBlocks(t, 17, 18)
	panel = f.panel(t)
	require.Empty(t, panel.StepSeed, "two beacons of one proposer are not enough")
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, panel.Stage)
	require.Error(t, f.commit(t, panel.PrimaryVerifiers[0], c3Pass(), 18))
	// 19 from another proposer: the seed is drawn in block 19.
	f.setBeacon(19, "valcons-b", r19)
	f.quietBlocks(t, 19, 19)
	panel = f.panel(t)
	heightSeed := v1DualSeed(f.chainID(), 15, 17, "valcons-a", r17, 19, "valcons-b", r19)
	want := types.V1StepSeed(f.chainID(), f.taskID, 15, heightSeed, false)
	require.Equal(t, want, panel.StepSeed)
	require.False(t, panel.StepSeedDegraded)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.Equal(t, uint64(19+types.RecommendedPrimaryCommitWindowBlocks), panel.PrimaryCommitDeadlineHeight, "the window runs from the seed")
	require.Equal(t, uint64(19+types.RecommendedVerifyWindowBlocks), panel.VerifyDeadlineHeight)
	require.NoError(t, f.commit(t, panel.PrimaryVerifiers[0], c3Pass(), 20))
	view, err = (&queryServer{k: f.keeper}).V1AuditMaterial(f.ctx, &types.QueryV1AuditMaterialRequest{TaskId: f.taskID})
	require.NoError(t, err)
	require.Equal(t, want, view.View.Panel.StepSeed)

	// A re-uploaded material is locked at 25: the window reopens at once,
	// with the same seed.
	_, _, err = f.pbReport(21, panel.PrimaryVerifiers[1], pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.pbRule(22, f.builders[0], panel.PrimaryVerifiers[1], pbReupload))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 25, 0xa2, true))
	panel = f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.Equal(t, uint64(25), panel.MaterialLockedHeight)
	require.Equal(t, want, panel.StepSeed, "a re-lock keeps the seed")
	require.Equal(t, uint64(15), panel.StepSeedHeight)

	// Genesis: a waiting panel and a drawn one both validate; a short seed
	// does not.
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1C3Genesis(f.ctx, &exported))
	require.NoError(t, types.ValidateV1C3Genesis(*exported.V1Consequences.V1Panel))
	bad := *exported.V1Consequences.V1Panel
	bad.Panels = append([]types.V1PanelAssignmentState(nil), bad.Panels...)
	bad.Panels[0].StepSeed = bad.Panels[0].StepSeed[:8]
	require.ErrorContains(t, types.ValidateV1C3Genesis(bad), "step seed")
}

// Round 2 N1: past max_vrf_wait_blocks the seed follows the draw's rule: one
// beacon gives the degraded seed, none the forced one, both marked degraded.
func TestCF1StepSeedPastTheWaitFollowsTheDrawRule(t *testing.T) {
	wait := types.RecommendedMaxVRFWaitBlocks
	last := 15 + 2 + wait
	t.Run("one proposer", func(t *testing.T) {
		f := newV1C3Fixture(t)
		cf1StepPanel(t, f)
		r := bytes32(0x21)
		f.setBeacon(20, "valcons-a", r)
		f.setBeacon(30, "valcons-a", bytes32(0x22))
		f.quietBlocks(t, 16, last-1)
		require.Empty(t, f.panel(t).StepSeed, "still waiting before the wait is over")
		f.quietBlocks(t, last, last)
		panel := f.panel(t)
		heightSeed := v1SeedHash(types.V1HeightSeedDegradedDomain, []byte(f.chainID()), shared.Uint64BE(15), shared.Uint64BE(20), []byte("valcons-a"), r)
		require.Equal(t, types.V1StepSeed(f.chainID(), f.taskID, 15, heightSeed, true), panel.StepSeed)
		require.True(t, panel.StepSeedDegraded)
		require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
		require.Equal(t, last+types.RecommendedVerifyWindowBlocks, panel.VerifyDeadlineHeight)
	})
	t.Run("no beacon", func(t *testing.T) {
		f := newV1C3Fixture(t)
		cf1StepPanel(t, f)
		f.quietBlocks(t, 16, last)
		panel := f.panel(t)
		heightSeed := v1SeedHash(types.V1HeightSeedForcedDomain, []byte(f.chainID()), shared.Uint64BE(15))
		require.Equal(t, types.V1StepSeed(f.chainID(), f.taskID, 15, heightSeed, true), panel.StepSeed)
		require.True(t, panel.StepSeedDegraded)
	})
}

// A logprob panel has no step seed and opens its window at the lock.
func TestCF1ALogprobPanelHasNoStepSeed(t *testing.T) {
	f := newV1C3Fixture(t)
	pbPurePanel(t, f)
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.Empty(t, panel.StepSeed)
	require.Zero(t, panel.StepSeedHeight)
}

// ---- B. substitutes are obligations and are re-checked when woken -------------------

func cf1Open(t *testing.T, f *v1C3Fixture, operator string) bool {
	t.Helper()
	open, err := f.keeper.WorkerHasOpenObligations(f.ctx, operator)
	require.NoError(t, err)
	return open
}

// A substitute not yet woken holds the task as an open obligation, so it
// cannot switch its role lock (or leave) while it may still be seated; the
// obligation survives an export and an import and ends with the panel.
func TestCF1StandingSubstitutesAreOpenObligations(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	panel := f.panel(t)
	require.NotEmpty(t, panel.BackupIndependentVerifiers)
	for _, substitute := range panel.BackupIndependentVerifiers {
		require.True(t, cf1Open(t, f, substitute), "a standing substitute %s is bound to the panel", substitute)
		require.Zero(t, f.inflight(t, substitute), "a standing substitute holds no in-flight slot")
	}
	idle := c3Addr(0xc1)
	f.addVerifier(t, idle)
	require.False(t, cf1Open(t, f, idle))

	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1C3Genesis(f.ctx, &exported))
	g := newV1C3Fixture(t)
	require.NoError(t, g.keeper.V1C3.EnvClass.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.V1C3.EnvPool.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.V1C3.TaskEnv.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.V1C3.PoolSnapshot.Clear(g.ctx, nil))
	require.NoError(t, g.keeper.initV1C3Genesis(g.ctx, exported))
	for _, substitute := range panel.BackupIndependentVerifiers {
		open, err := g.keeper.WorkerHasOpenObligations(g.ctx, substitute)
		require.NoError(t, err)
		require.True(t, open, "the import rebuilds the substitutes' obligations")
	}

	// The panel concludes: every member, seated or standing, is released.
	for i, verifier := range primaries {
		require.NoError(t, f.commit(t, verifier, c3Pass(), 20+uint64(i)))
	}
	// Round 1 L2: once the reveals are open no substitute can be woken, so
	// the standing substitutes are released at once, before the conclusion.
	require.True(t, f.panel(t).EarlyRevealOpen)
	for _, substitute := range panel.BackupIndependentVerifiers {
		require.False(t, cf1Open(t, f, substitute), "%s is released when the reveals open", substitute)
	}
	for _, verifier := range primaries {
		require.True(t, cf1Open(t, f, verifier), "a seat stays an obligation until the conclusion")
	}
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, c3Pass(), 23+uint64(i)))
	}
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	require.False(t, f.hasPanel(t))
	for _, operator := range append(append([]string(nil), primaries...), panel.BackupIndependentVerifiers...) {
		require.False(t, cf1Open(t, f, operator), "%s is released with the panel", operator)
	}
}

// A substitute that is no longer eligible when its turn comes is passed over
// for good and released; the next one takes the seat.
func TestCF1AnIneligibleSubstituteIsPassedOver(t *testing.T) {
	bondChange := func(change func(row *hubtypes.ServiceBondState)) func(f *v1C3Fixture, operator string) {
		return func(f *v1C3Fixture, operator string) {
			row := f.c3.rows[operator]
			change(&row)
			f.c3.rows[operator] = row
		}
	}
	for name, disqualify := range map[string]func(f *v1C3Fixture, operator string){
		"switched to the Worker role": bondChange(func(row *hubtypes.ServiceBondState) {
			row.RoleLock = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER
		}),
		"paused":    bondChange(func(row *hubtypes.ServiceBondState) { row.VerifierPaused = true }),
		"suspended": bondChange(func(row *hubtypes.ServiceBondState) { row.VerifierAutoSuspended = true }),
		// Round 1 M2: a node that withdrew its model support (it cannot judge
		// the model) is not woken.
		"withdrew its model support": func(f *v1C3Fixture, operator string) { f.c3.capable[operator] = false },
	} {
		t.Run(name, func(t *testing.T) {
			f := newV1C3Fixture(t)
			primaries := pbPurePanel(t, f)
			panel := f.panel(t)
			require.GreaterOrEqual(t, len(panel.BackupIndependentVerifiers), 2)
			skipped, next := panel.BackupIndependentVerifiers[0], panel.BackupIndependentVerifiers[1]
			disqualify(f, skipped)

			require.NoError(t, f.commit(t, primaries[0], c3Pass(), 20))
			require.NoError(t, f.commit(t, primaries[1], c3Pass(), 21))
			f.quietBlocks(t, 22, panel.PrimaryCommitDeadlineHeight)
			panel = f.panel(t)
			require.Equal(t, next, panel.SeatOccupants[2], "the next substitute takes the seat")
			require.True(t, panel.BackupIndActivated[0], "the passed-over substitute is spent")
			require.True(t, panel.BackupIndActivated[1])
			_, seated, err := f.keeper.v1GetVote(f.ctx, f.taskID, skipped)
			require.NoError(t, err)
			require.False(t, seated, "the passed-over substitute gets no seat")
			require.False(t, cf1Open(t, f, skipped), "the passed-over substitute is released")
			require.True(t, cf1Open(t, f, next))
			require.Equal(t, uint64(1), f.inflight(t, next))
		})
	}
}

// With every independent substitute ineligible the seat stays empty (an
// independent seat falls back to the reference substitute only when there is
// one); nothing is seated that should not be.
func TestCF1NoEligibleSubstituteLeavesTheSeatEmpty(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	panel := f.panel(t)
	for _, substitute := range panel.BackupIndependentVerifiers {
		row := f.c3.rows[substitute]
		row.RoleLock = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER
		f.c3.rows[substitute] = row
	}
	require.NoError(t, f.commit(t, primaries[0], c3Pass(), 20))
	require.NoError(t, f.commit(t, primaries[1], c3Pass(), 21))
	f.quietBlocks(t, 22, panel.PrimaryCommitDeadlineHeight)
	panel = f.panel(t)
	if panel.BackupReferenceVerifier == "" {
		require.Empty(t, panel.SeatOccupants[2])
	} else {
		require.Equal(t, panel.BackupReferenceVerifier, panel.SeatOccupants[2])
	}
	for _, substitute := range panel.BackupIndependentVerifiers {
		require.False(t, cf1Open(t, f, substitute))
	}
}

func cf1TxHash(txBytes []byte) []byte {
	sum := sha256.Sum256(txBytes)
	return sum[:]
}

// ---- D. a batch entry with a non-conforming billing check is refused alone -----

// A PENDING entry without its anomaly class (the C1-era shape) used to fail
// the whole batch; it is now refused alone and the other entries apply.
func TestCF1NonConformingBillingEntryIsRefusedAlone(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	receipt := f.receiptMsg(t).Receipt
	response, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries: []types.BatchReceiptEntryV1{
			// PENDING without an anomaly class or digest.
			{Receipt: receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, AttestedBillingUnits: 8},
			{Receipt: receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated},
		},
	})
	require.NoError(t, err, "one non-conforming entry does not fail the batch")
	require.Len(t, response.Results, 2)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
	require.Equal(t, uint32(0), response.Results[0].ItemIndex)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[1].Status)
	meta := f.meta(t)
	require.True(t, meta.HasBuilderAttestation)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, meta.BillingStatus, "the refused entry wrote nothing")
}

// ---- F. the digest clue (C6 verdict 3) -------------------------------------------

func cf1Clue() c3Result {
	r := c3Pass()
	r.billing = types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB
	return r
}

// cf1CluePanel is threePanel on a task whose Task Builder suspected a billing
// mismatch (suspected) or verified it.
func cf1CluePanel(t *testing.T, f *v1C3Fixture, results [3]c3Result, suspected bool) []string {
	t.Helper()
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	f.addReference(t, c3Addr(0xe1))
	f.dispatch(t, 5)
	if suspected {
		result := f.fastReceipt(t, 10, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, false, anchorOnlyGenerated)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
		require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, f.meta(t).BillingAnomalyClass)
	} else {
		f.verifiedReceipt(t, 10)
	}
	f.drawWith(t, 10, types.BasisPointsMaximum, true)
	require.True(t, f.meta(t).Sampled)
	f.compareLogprob()
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	primaries := f.panel(t).PrimaryVerifiers
	for i, verifier := range primaries {
		require.NoError(t, f.commit(t, verifier, results[i], uint64(20+i)))
	}
	return primaries
}

// Audit item 1: a clue is revealable only on a SUSPECTED_MISMATCH task with
// an attested digest; there it goes to the reference group.
func TestCF1DigestClueIsRevealableOnlyOnASuspectedMismatch(t *testing.T) {
	results := [3]c3Result{c3Pass(), c3Pass(), cf1Clue()}

	f := newV1C3Fixture(t)
	primaries := cf1CluePanel(t, f, results, false)
	require.NoError(t, f.reveal(t, primaries[0], results[0], 30))
	require.NoError(t, f.reveal(t, primaries[1], results[1], 31))
	err := f.reveal(t, primaries[2], results[2], 32)
	require.ErrorIs(t, err, types.ErrInvalidV1PanelVote)
	require.ErrorContains(t, err, "a digest clue needs a SUSPECTED_MISMATCH task")
	vote, _, err := f.keeper.v1GetVote(f.ctx, f.taskID, primaries[2])
	require.NoError(t, err)
	require.False(t, vote.Revealed, "the refused clue leaves the seat unrevealed")

	g := newV1C3Fixture(t)
	primaries = cf1CluePanel(t, g, results, true)
	for i, verifier := range primaries {
		require.NoError(t, g.reveal(t, verifier, results[i], uint64(30+i)))
	}
	panel := g.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, panel.Stage)
	require.Equal(t, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS, panel.ReferenceArbReason)
	vote, _, err = g.keeper.v1GetVote(g.ctx, g.taskID, primaries[2])
	require.NoError(t, err)
	require.True(t, vote.Revealed)
	require.Equal(t, types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB, vote.BillingCheckVerdict)
	require.False(t, vote.OutagePausedAtReveal)

	// A digest whose bytes are all zero is no attested digest.
	meta := g.meta(t)
	meta.AttestedBillingDigest = make([]byte, types.Hash32Len)
	require.False(t, v1DigestClueAdmissible(meta))
	meta.AttestedBillingDigest = nil
	require.False(t, v1DigestClueAdmissible(meta))
}

// Audit items 2 and 4, round 1 M1: the reference group never rules with a
// clue; only an explicit NOT_CONFIRMED finding costs a clue's member one miss
// and the pay; CONFIRMED and a verdict without a finding (UNSPECIFIED, e.g.
// a reference Verifier that did not recompute the digest) pay it. A clue is
// never a wrong vote.
func TestCF1ReferenceVerdictOnADigestClue(t *testing.T) {
	results := [3]c3Result{c3Pass(), c3Pass(), cf1Clue()}
	verdict := func(f *v1C3Fixture, billing types.BillingCheckVerdictV1, finding types.DigestMismatchFindingV1) error {
		_, err := f.server.SubmitReferenceVerdict(f.at(40), &types.MsgSubmitReferenceVerdict{
			TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: c3Pass().summary(),
			BillingCheckVerdict: billing, VerifiedBillingUnits: anchorOnlyGenerated, DigestMismatchFinding: finding,
		})
		return err
	}
	passed := types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED
	unspecified := types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_UNSPECIFIED
	confirmed := types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_CONFIRMED
	notConfirmed := types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_NOT_CONFIRMED
	for _, finding := range []types.DigestMismatchFindingV1{notConfirmed, confirmed, unspecified} {
		t.Run(finding.String(), func(t *testing.T) {
			f := newV1C3Fixture(t)
			primaries := cf1CluePanel(t, f, results, true)
			for i, verifier := range primaries {
				require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
			}
			require.ErrorContains(t, verdict(f, types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB, finding),
				"never a digest clue")
			require.ErrorContains(t, verdict(f, passed, types.DigestMismatchFindingV1(7)), "not a known finding")
			slot, _, err := f.keeper.v1PanelFees(f.ctx, f.panel(t))
			require.NoError(t, err)
			require.NotZero(t, slot, "a seat is worth a fee, so payment is observable")
			before := map[string]uint64{}
			for _, verifier := range primaries {
				before[verifier] = cf1Owed(t, f, verifier)
			}
			require.NoError(t, verdict(f, passed, finding))
			require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
			require.Empty(t, f.penalties(t), "a clue is never a wrong vote")
			clue := f.standing(t, primaries[2])
			require.Empty(t, clue.WrongVotes_90D)
			for _, verifier := range primaries[:2] {
				require.Greater(t, cf1Owed(t, f, verifier), before[verifier], "an agreeing member is paid")
				require.Empty(t, f.standing(t, verifier).MissedPeriods_30D)
			}
			if finding == notConfirmed {
				require.Equal(t, before[primaries[2]], cf1Owed(t, f, primaries[2]), "a clue found false is not paid")
				require.Len(t, clue.MissedPeriods_30D, 1, "a clue found false is one miss")
				require.True(t, clue.MissedPeriods_30D[0].TrueMiss)
			} else {
				require.Greater(t, cf1Owed(t, f, primaries[2]), before[primaries[2]], "the clue is paid")
				require.Empty(t, clue.MissedPeriods_30D)
			}
			f.requireC2Conserved(t)
		})
	}

	// A finding (either way) only on a SUSPECTED_MISMATCH task.
	g := newV1C3Fixture(t)
	outlier := c3Pass()
	outlier.mean = 400_000
	others := [3]c3Result{c3Pass(), c3Pass(), outlier}
	primaries := cf1CluePanel(t, g, others, false)
	for i, verifier := range primaries {
		require.NoError(t, g.reveal(t, verifier, others[i], uint64(30+i)))
	}
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, g.panel(t).Stage)
	require.ErrorContains(t, verdict(g, passed, confirmed), "digest_mismatch_finding applies only")
	require.ErrorContains(t, verdict(g, passed, notConfirmed), "digest_mismatch_finding applies only")
	require.NoError(t, verdict(g, passed, unspecified))
}

// The outage clock paused when the clue was revealed excuses an unconfirmed
// clue, as it excuses a false WORKER_EVIDENCE_INVALID report.
func TestCF1APausedOutageClockExcusesAnUnconfirmedClue(t *testing.T) {
	results := [3]c3Result{c3Pass(), c3Pass(), cf1Clue()}
	f := newV1C3Fixture(t)
	primaries := cf1CluePanel(t, f, results, true)
	require.NoError(t, f.reveal(t, primaries[0], results[0], 30))
	require.NoError(t, f.reveal(t, primaries[1], results[1], 31))
	clock, _, err := f.keeper.v1Clock(f.ctx)
	require.NoError(t, err)
	clock.ManualOutageActive = true
	require.NoError(t, f.keeper.V1.OutageClock.Set(f.ctx, clock))
	require.NoError(t, f.reveal(t, primaries[2], results[2], 32))
	vote, _, err := f.keeper.v1GetVote(f.ctx, f.taskID, primaries[2])
	require.NoError(t, err)
	require.True(t, vote.OutagePausedAtReveal)
	clock.ManualOutageActive = false
	require.NoError(t, f.keeper.V1.OutageClock.Set(f.ctx, clock))
	_, err = f.server.SubmitReferenceVerdict(f.at(40), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: c3Pass().summary(),
		BillingCheckVerdict: types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, VerifiedBillingUnits: anchorOnlyGenerated,
		DigestMismatchFinding: types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_NOT_CONFIRMED,
	})
	require.NoError(t, err)
	require.Empty(t, f.standing(t, primaries[2]).MissedPeriods_30D, "the paused clock excuses a clue found false")
}

// Audit items 3 and 4: one clue beside a PASSED reveal is no disagreement,
// so the member that left its commit unrevealed is charged a miss, not a
// wrong vote.
func TestCF1AClueDoesNotEscalateAnUnrevealedCommit(t *testing.T) {
	results := [3]c3Result{c3Pass(), cf1Clue(), c3Pass()}
	f := newV1C3Fixture(t)
	primaries := cf1CluePanel(t, f, results, true)
	require.NoError(t, f.reveal(t, primaries[0], results[0], 30))
	require.NoError(t, f.reveal(t, primaries[1], results[1], 31))
	f.quietBlocks(t, 32, f.panel(t).VerifyDeadlineHeight)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)
	standing := f.standing(t, primaries[2])
	require.Len(t, standing.UnrevealedCommitPeriods_90D, 1)
	require.Equal(t, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_MISS, standing.UnrevealedCommitPeriods_90D[0].Level)
	for _, penalty := range f.penalties(t) {
		require.NotEqual(t, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_WRONG, penalty.Kind)
	}
}

// cf1Owed is what a Verifier has been paid or is owed: its earnings plus the
// net of its arrears (fees deferred while the audit pool is short).
func cf1Owed(t *testing.T, f *v1C3Fixture, verifier string) uint64 {
	t.Helper()
	owed := f.st.earnings[verifier]
	iter, err := f.keeper.V1.Arrears.Iterate(f.ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		row, err := iter.Value()
		require.NoError(t, err)
		if row.Verifier == verifier {
			net, err := shared.ParseAmount(row.NetDue)
			require.NoError(t, err)
			owed += net
		}
	}
	return owed
}

// ---- G. read-only queries for the Verifier (package C) ----------------------------

// G2 and G3: a Verifier lists its seats and standing substitutions, a
// reference Verifier the covered tasks with the reference group; a seat row
// is readable by (task, Verifier).
func TestCF1VerifierTasksAndPanelVoteQueries(t *testing.T) {
	f := newV1C3Fixture(t)
	outlier := c3Pass()
	outlier.mean = 400_000
	results := [3]c3Result{c3Pass(), c3Pass(), outlier}
	primaries := threePanel(t, f, results)
	panel := f.panel(t)
	q := &queryServer{k: f.keeper}
	_, err := q.V1VerifierTasks(f.ctx, nil)
	requireCode(t, err, codes.InvalidArgument, "nil request")
	_, err = q.V1VerifierTasks(f.ctx, &types.QueryV1VerifierTasksRequest{Verifier: primaries[0], ReferenceScanAfter: []byte{1}})
	requireCode(t, err, codes.InvalidArgument, "short cursor")

	got, err := q.V1VerifierTasks(f.at(25), &types.QueryV1VerifierTasksRequest{Verifier: primaries[0]})
	require.NoError(t, err)
	require.Equal(t, uint64(25), got.Height)
	require.Equal(t, []types.V1VerifierTaskEntryV1{{TaskId: f.taskID, Seated: true}}, got.Tasks)
	require.Empty(t, got.ReferenceScanNext)
	backup := panel.BackupIndependentVerifiers[0]
	// The three commits opened the reveals: no substitute can be woken any
	// more, so none is listed (round 1 L2).
	got, err = q.V1VerifierTasks(f.ctx, &types.QueryV1VerifierTasksRequest{Verifier: backup})
	require.NoError(t, err)
	require.Empty(t, got.Tasks, "substitutes are released once the reveals open")
	got, err = q.V1VerifierTasks(f.ctx, &types.QueryV1VerifierTasksRequest{Verifier: c3Addr(0xe1)})
	require.NoError(t, err)
	require.Empty(t, got.Tasks, "the panel is not with the reference group yet")
	require.False(t, got.SeatsTruncated)

	// A standing substitute of a panel that may still wake it is listed,
	// bound but not seated.
	g := newV1C3Fixture(t)
	pbPurePanel(t, g)
	gBackup := g.panel(t).BackupIndependentVerifiers[0]
	standing, err := (&queryServer{k: g.keeper}).V1VerifierTasks(g.ctx, &types.QueryV1VerifierTasksRequest{Verifier: gBackup})
	require.NoError(t, err)
	require.Equal(t, []types.V1VerifierTaskEntryV1{{TaskId: g.taskID}}, standing.Tasks, "a standing substitute is bound, not seated")

	_, err = q.V1PanelVote(f.ctx, &types.QueryV1PanelVoteRequest{TaskId: []byte{1}, Verifier: primaries[0]})
	requireCode(t, err, codes.InvalidArgument, "short task id")
	seat, err := q.V1PanelVote(f.ctx, &types.QueryV1PanelVoteRequest{TaskId: f.taskID, Verifier: primaries[0]})
	require.NoError(t, err)
	require.True(t, seat.Found)
	require.Len(t, seat.Vote.CommitHash, types.Hash32Len)
	require.Equal(t, uint64(20), seat.Vote.CommitHeight)
	require.False(t, seat.Vote.Revealed)
	require.False(t, seat.Vote.Missed)
	none, err := q.V1PanelVote(f.ctx, &types.QueryV1PanelVoteRequest{TaskId: f.taskID, Verifier: backup})
	require.NoError(t, err)
	require.False(t, none.Found)

	// The outlier sends the task to the reference group: the covering
	// reference Verifier now lists it.
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)
	got, err = q.V1VerifierTasks(f.ctx, &types.QueryV1VerifierTasksRequest{Verifier: c3Addr(0xe1)})
	require.NoError(t, err)
	require.Equal(t, []types.V1VerifierTaskEntryV1{{TaskId: f.taskID, IsReference: true, ReferenceStage: true}}, got.Tasks)
	// Continuing after the task finds nothing more.
	got, err = q.V1VerifierTasks(f.ctx, &types.QueryV1VerifierTasksRequest{Verifier: c3Addr(0xe1), ReferenceScanAfter: f.taskID})
	require.NoError(t, err)
	require.Empty(t, got.Tasks)
	seat, err = q.V1PanelVote(f.ctx, &types.QueryV1PanelVoteRequest{TaskId: f.taskID, Verifier: primaries[2]})
	require.NoError(t, err)
	require.True(t, seat.Vote.Revealed)
}

// G5 and G6: the order's attested input token count and work units.
func TestCF1TaskBillingInputsQuery(t *testing.T) {
	f := newV1Fixture(t, false)
	q := &queryServer{k: f.keeper}
	_, err := q.V1TaskBillingInputs(f.ctx, &types.QueryV1TaskBillingInputsRequest{TaskId: bytes32(0x77)})
	requireCode(t, err, codes.NotFound, "unknown task")
	budget, err := f.keeper.TaskBudget.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	got, err := q.V1TaskBillingInputs(f.ctx, &types.QueryV1TaskBillingInputsRequest{TaskId: f.taskID})
	require.NoError(t, err)
	require.False(t, got.InputTokenCountKnown)
	require.Equal(t, budget.MaxOutputTokens, got.WorkUnits)
	core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, core.TaskType, got.TaskType)
	require.NoError(t, f.keeper.TaskInputTokenStatement.Set(f.ctx, f.taskKey, 321))
	got, err = q.V1TaskBillingInputs(f.ctx, &types.QueryV1TaskBillingInputsRequest{TaskId: f.taskID})
	require.NoError(t, err)
	require.True(t, got.InputTokenCountKnown)
	require.Equal(t, uint64(321), got.InputTokenCount)

	s := newV1SpeechFixture(t, shared.TaskType_TASK_TYPE_SPEECH_GENERATION)
	got, err = (&queryServer{k: s.keeper}).V1TaskBillingInputs(s.ctx, &types.QueryV1TaskBillingInputsRequest{TaskId: s.taskID})
	require.NoError(t, err)
	require.Equal(t, c6SpeechWorkUnits, got.WorkUnits, "a speech order's W is its max_output_tokens")
	require.Equal(t, shared.TaskType_TASK_TYPE_SPEECH_GENERATION, got.TaskType)
}

// ---- I. media-input task types are not admitted under V1 ----------------------

// Package C round 2 N3: a V1 Verifier recomputes from token ids alone, so a
// task that feeds the model audio or images is refused at the V1 dispatch,
// whatever the model's material flag says.
func TestCF1MediaInputTasksAreNotAdmittedUnderV1(t *testing.T) {
	c := newC4Fixture(t)
	c.st.configs[string(c.modelID)] = hubtypes.ModelAuditConfigState{ModelId: c.modelID, V1AuditMaterialSupported: true}
	for _, taskType := range []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION, shared.TaskType_TASK_TYPE_MULTIMODAL} {
		code, ok := dispatchRejectionCode(c.keeper.v1AdmitModelAudit(c.ctx, c.modelID, taskType))
		require.True(t, ok, taskType.String())
		require.Equal(t, types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_V1_AUDIT_UNSUPPORTED, code, taskType.String())
	}
	for _, taskType := range []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_TEXT_GENERATION,
		shared.TaskType_TASK_TYPE_IMAGE_GENERATION, shared.TaskType_TASK_TYPE_VIDEO_GENERATION, shared.TaskType_TASK_TYPE_SPEECH_GENERATION} {
		require.NoError(t, c.keeper.v1AdmitModelAudit(c.ctx, c.modelID, taskType), taskType.String())
	}
}

// Round 1 L2: a panel sent to the reference group releases its standing
// substitutes; a recalled material that reopens the commit window binds them
// again.
func TestCF1SubstitutesFollowThePanelStage(t *testing.T) {
	f := newV1C3Fixture(t)
	outlier := c3Pass()
	outlier.mean = 400_000
	results := [3]c3Result{c3Pass(), c3Pass(), outlier}
	primaries := threePanel(t, f, results)
	panel := f.panel(t)
	require.NotEmpty(t, panel.BackupIndependentVerifiers)
	substitute := panel.BackupIndependentVerifiers[0]
	// The three commits opened the reveals: released.
	require.False(t, cf1Open(t, f, substitute))

	g := newV1C3Fixture(t)
	gp := pbPurePanel(t, g)
	gPanel := g.panel(t)
	gSub := gPanel.BackupIndependentVerifiers[0]
	require.True(t, cf1Open(t, g, gSub))
	// The holding Task Builder finds the material corrupt: the panel waits
	// for the re-upload with its commit window reopened later: still bound.
	_, _, err := g.pbReport(20, gp[0], pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, g.pbRule(21, g.builders[0], gp[0], pbReupload))
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, g.panel(t).Stage)
	require.True(t, cf1Open(t, g, gSub), "a panel waiting for the re-upload may still wake its substitutes")

	// The reveals of f's panel send it to the reference group; nothing is
	// re-bound there.
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)
	require.False(t, cf1Open(t, f, substitute))

	// The genesis import binds exactly the substitutes a panel may still wake.
	var exported types.GenesisState
	require.NoError(t, g.keeper.exportV1C3Genesis(g.ctx, &exported))
	h := newV1C3Fixture(t)
	require.NoError(t, h.keeper.V1C3.EnvClass.Clear(h.ctx, nil))
	require.NoError(t, h.keeper.V1C3.EnvPool.Clear(h.ctx, nil))
	require.NoError(t, h.keeper.V1C3.TaskEnv.Clear(h.ctx, nil))
	require.NoError(t, h.keeper.V1C3.PoolSnapshot.Clear(h.ctx, nil))
	require.NoError(t, h.keeper.initV1C3Genesis(h.ctx, exported))
	open, err := h.keeper.WorkerHasOpenObligations(h.ctx, gSub)
	require.NoError(t, err)
	require.True(t, open)
	var exportedRef types.GenesisState
	require.NoError(t, f.keeper.exportV1C3Genesis(f.ctx, &exportedRef))
	r := newV1C3Fixture(t)
	require.NoError(t, r.keeper.V1C3.EnvClass.Clear(r.ctx, nil))
	require.NoError(t, r.keeper.V1C3.EnvPool.Clear(r.ctx, nil))
	require.NoError(t, r.keeper.V1C3.TaskEnv.Clear(r.ctx, nil))
	require.NoError(t, r.keeper.V1C3.PoolSnapshot.Clear(r.ctx, nil))
	require.NoError(t, r.keeper.initV1C3Genesis(r.ctx, exportedRef))
	open, err = r.keeper.WorkerHasOpenObligations(r.ctx, substitute)
	require.NoError(t, err)
	require.False(t, open, "a substitute of a panel with the reference group is not re-bound by the import")
}

// Round 1 H2 with round 2 N1: a material locked while the task waits for its
// panel draw (the per-block draw cap is full), on a step-sampled task that
// gets no panel, is noted as locked when the task goes to the reference
// group; the reference group waits for the step seed, and its window runs
// from the block that draws it.
func TestCF1ALockBeforeThePanelDrawStillReachesTheReferenceGroup(t *testing.T) {
	f := newV1C3Fixture(t)
	cf1StepSampled(f)
	f.addReference(t, c3Addr(0xe1)) // no independent Verifier: no panel
	// A full draw queue ahead of the task: V1PanelAssignPerBlock earlier
	// entries, none of which can be drawn, take every slot of each block.
	for i := 0; i < types.V1PanelAssignPerBlock; i++ {
		require.NoError(t, f.keeper.V1C3.AssignQueue.Set(f.ctx, types.NewDeadlineIndexKey(1, bytes32(byte(i)))))
	}
	f.dispatch(t, 5)
	f.sample(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_ASSIGNMENT, f.panel(t).Stage, "the draw queue held the task back")
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, panel.Stage)
	require.Equal(t, uint64(15), panel.MaterialLockedHeight)
	require.Equal(t, uint64(15), panel.StepSeedHeight)
	require.Empty(t, panel.StepSeed)
	require.Zero(t, panel.ReferenceArbDeadlineHeight, "no reference window before the seed")
	verdict := func(height uint64) error {
		_, err := f.server.SubmitReferenceVerdict(f.at(int64(height)), &types.MsgSubmitReferenceVerdict{
			TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), StepPrimaryMetricsFp_1E6: []uint32{1_000},
			BillingCheckVerdict: types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, VerifiedBillingUnits: anchorOnlyGenerated,
		})
		return err
	}
	require.ErrorContains(t, verdict(16), "step seed is not drawn yet")
	r17, r18 := bytes32(0x37), bytes32(0x38)
	f.setBeacon(17, "valcons-a", r17)
	f.setBeacon(18, "valcons-b", r18)
	f.quietBlocks(t, 16, 18)
	panel = f.panel(t)
	require.Equal(t, types.V1StepSeed(f.chainID(), f.taskID, 15, v1DualSeed(f.chainID(), 15, 17, "valcons-a", r17, 18, "valcons-b", r18), false), panel.StepSeed)
	require.Equal(t, uint64(18+types.RecommendedReferenceWindowBlocks), panel.ReferenceArbDeadlineHeight, "the reference window runs from the seed")
	require.NoError(t, verdict(20), "the reference group rules on the locked material")
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
}

// Round 1 H1: the model audit rules of the V1 switch are checked when the
// protocol is switched on (not on start-up): a step slot whose
// hard_reject_min is above 1e6 is refused there; with V1 already on, a
// parameter update does not re-read them.
func TestCF1ModelAuditRulesAreCheckedWhenV1IsSwitchedOn(t *testing.T) {
	f := newV1Fixture(t, false)
	require.NoError(t, f.keeper.v1ValidateModelAuditConfigsForV1(f.ctx))
	bad := hubtypes.ModelAuditConfigState{ModelId: f.modelID, FloorTierAmount: shared.NewAmount(0),
		StepSlotThresholds: []hubtypes.StepSlotThresholdV1{{SlotIndex: 0, PassMaxFp_1E6: 100_000, HardRejectMinFp_1E6: hubtypes.V1StepRejectMetricFp1e6 + 1}},
		DeviationConfig:    &hubtypes.VerifierDeviationConfigV1{StepPrimaryTolerancesFp_1E6: []uint32{50_000}}}
	f.st.configs[string(f.modelID)] = bad
	require.ErrorContains(t, f.keeper.v1ValidateModelAuditConfigsForV1(f.ctx), "hard_reject_min_fp_1e6 must be at most")
	// V1 already on: a parameter update leaves the configurations alone.
	require.NoError(t, f.updateParams(func() types.TaskParamsV1 { p := f.v1Params; p.Verification.MaxDrawsPerBlock = 64; return p }()))
	require.NoError(t, f.keeper.EnsureV1SwitchConsistent(f.ctx), "the start-up check does not read model audit rules")
}
