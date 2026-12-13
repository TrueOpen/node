package keeper

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

const c2SynthPeriod = uint64(900)

// synth stores a concluded audit of the fixture Worker without running it:
// a task core (session, model) and its audit record. The C2 consequences only
// read those two rows.
func (f *v1Fixture) synth(t *testing.T, tag, session byte, recordHeight uint64, trigger types.AuditTriggerKindV1, escalationID uint64, conclusion types.AuditConclusionV1) types.TaskAuditMetaState {
	t.Helper()
	taskID := bytes32(tag)
	taskID[0] = 0xc2
	require.NoError(t, f.keeper.TaskCore.Set(f.ctx, types.NewTaskKey(taskID), types.TaskCoreState{
		TaskId: taskID, SessionId: bytes32(session), ModelId: append([]byte(nil), f.modelID...),
	}))
	meta := types.TaskAuditMetaState{
		TaskId: taskID, DispatchPeriod: c2SynthPeriod, DispatchSeq: uint64(tag), RecordHeight: recordHeight, Worker: f.worker,
		Sampled: true, DrawHeight: recordHeight + 3, TriggerKind: trigger, EscalationId: escalationID, Conclusion: conclusion,
		ReceiptGrossAmount: shared.NewAmount(0), FenwickRevenue: shared.NewAmount(0),
	}
	require.NoError(t, f.keeper.V1.AuditMeta.Set(f.ctx, types.NewTaskKey(taskID), meta))
	return meta
}

// concludeSynth applies the C2 consequences of a synthetic audit at height.
func (f *v1Fixture) concludeSynth(t *testing.T, height uint64, meta types.TaskAuditMetaState) {
	t.Helper()
	require.NoError(t, f.keeper.v1OnConclusion(f.at(int64(height)), meta))
}

func (f *v1Fixture) escalation(t *testing.T) (types.MinerEscalationState, bool) {
	t.Helper()
	escalation, active, err := f.keeper.v1Escalation(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	return escalation, active
}

func (f *v1Fixture) hits(t *testing.T) []types.SporadicHitEntryV1 {
	t.Helper()
	state, err := f.keeper.V1C2.SporadicHits.Get(f.ctx, f.workerKey(t))
	if errIsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return state.Hits
}

// closeFixtureAudit takes the fixture's own dispatched (never concluded)
// task off the open-audit list, for the tests about other obligations.
func (f *v1Fixture) closeFixtureAudit(t *testing.T) {
	t.Helper()
	require.NoError(t, f.keeper.V1C2.OpenAudit.Remove(f.ctx, collections.Join(f.workerKey(t), types.Hash32Key(f.taskKey))))
}

// c2Obligations is the C2 part of the Worker's open obligations (the fixture
// task itself is still an open member of its batch).
func (f *v1Fixture) c2Obligations(t *testing.T) bool {
	t.Helper()
	open, err := f.keeper.v1WorkerHasOpenObligations(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	return open
}

func (f *v1Fixture) authorityString(t *testing.T) string {
	t.Helper()
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	return authority
}

const (
	pass       = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS
	gray       = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY
	hardReject = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT
	unverified = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT
	expiredMat = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED
	randomTier = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER
	escalTier  = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION
	opsForce   = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_OPS_FORCE
)

// openEscalation concludes a hard reject from session 0x51 at height and
// returns the escalation it opens.
func (f *v1Fixture) openEscalation(t *testing.T, tag byte, height uint64) types.MinerEscalationState {
	t.Helper()
	f.concludeSynth(t, height, f.synth(t, tag, 0x51, height-10, randomTier, 0, hardReject))
	escalation, active := f.escalation(t)
	require.True(t, active)
	return escalation
}

// drawEscalated plays the C1 draw asking for an escalation slot.
func (f *v1Fixture) drawEscalated(t *testing.T, recordHeight uint64) (uint64, bool) {
	t.Helper()
	id, consumed, err := f.keeper.v1ConsumeEscalationSlot(f.ctx, types.TaskAuditMetaState{Worker: f.worker, RecordHeight: recordHeight})
	require.NoError(t, err)
	return id, consumed
}

func TestV1C2EscalationOfTwentyOrdersEndsWithASporadicHit(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.closeFixtureAudit(t)
	escalation := f.openEscalation(t, 1, 100)
	require.Equal(t, uint32(types.RecommendedEscalationOrders), escalation.TargetOrders)
	require.Equal(t, types.EscalationPhaseV1_ESCALATION_PHASE_V1_NATURAL, escalation.Phase)
	require.Equal(t, uint64(100)+types.RecommendedEscalationWindowBlocks, escalation.PhaseDeadlineHeight)
	require.True(t, f.c2Obligations(t), "an active escalation keeps the bond in")
	// An order recorded before the hard reject reached the chain is not drawn.
	_, consumed := f.drawEscalated(t, 99)
	require.False(t, consumed)
	for i := 0; i < 20; i++ {
		id, consumed := f.drawEscalated(t, 101)
		require.True(t, consumed)
		require.Equal(t, escalation.EscalationId, id)
	}
	_, consumed = f.drawEscalated(t, 101)
	require.False(t, consumed, "twenty orders and no more")
	// Nineteen pass, one is gray: the escalation closes safely with one hit.
	for i := byte(0); i < 20; i++ {
		conclusion := pass
		if i == 7 {
			conclusion = gray
		}
		f.concludeSynth(t, 200+uint64(i), f.synth(t, 10+i, 0x52, 101, escalTier, escalation.EscalationId, conclusion))
	}
	_, active := f.escalation(t)
	require.False(t, active)
	hits := f.hits(t)
	require.Len(t, hits, 1)
	require.Equal(t, escalation.IncidentId, hits[0].IncidentId)
	require.Empty(t, f.pendingEffects(t), "one hit is no cheat")
	require.False(t, f.c2Obligations(t), "nothing of C2 keeps the bond in any more")
}

func TestV1C2SecondSporadicHitInThirtyDaysConfirmsACheat(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	for round, start := range []uint64{100, 20_000} {
		escalation := f.openEscalation(t, byte(1+round), start)
		for i := 0; i < 20; i++ {
			_, consumed := f.drawEscalated(t, start+1)
			require.True(t, consumed)
		}
		for i := byte(0); i < 20; i++ {
			f.concludeSynth(t, start+100+uint64(i), f.synth(t, byte(40*(round+1))+i, 0x52, start+1, escalTier, escalation.EscalationId, pass))
		}
	}
	effects := f.pendingEffects(t)
	require.Len(t, effects, 1, "the second hit inside the window confirms a cheat")
	require.Equal(t, uint32(1), effects[0].Tier)
	require.Equal(t, types.RecommendedTransitionCheatSlashTier1Bps, effects[0].SlashBps)
	for _, hit := range f.hits(t) {
		require.True(t, hit.Consumed, "the hits that confirmed it are consumed, kept only for deduplication")
	}
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
}

func TestV1C2SecondHitOutsideTheWindowIsNoCheat(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.NoError(t, f.keeper.v1RecordSporadicHit(f.at(100), f.v1Params, f.worker, 1, bytes32(1), 1, f.modelID, 100))
	later := 100 + types.RecommendedCheatRollingWindowBlocks
	require.NoError(t, f.keeper.v1RecordSporadicHit(f.at(int64(later)), f.v1Params, f.worker, 2, bytes32(2), 1, f.modelID, later))
	require.Empty(t, f.pendingEffects(t))
	require.Len(t, f.hits(t), 1)
	// The same incident is never counted twice.
	require.NoError(t, f.keeper.v1RecordSporadicHit(f.at(int64(later+1)), f.v1Params, f.worker, 2, bytes32(2), 1, f.modelID, later+1))
	require.Len(t, f.hits(t), 1)
}

func TestV1C2HardRejectFromAnotherSessionConfirmsACheat(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	escalation := f.openEscalation(t, 1, 100)
	// Branch A: dispatched before the escalation started, merged with it.
	f.concludeSynth(t, 110, f.synth(t, 2, 0x99, 95, randomTier, 0, hardReject))
	require.Empty(t, f.pendingEffects(t))
	// Same session: no cheat; its escalation slot goes back.
	_, consumed := f.drawEscalated(t, 101)
	require.True(t, consumed)
	f.concludeSynth(t, 120, f.synth(t, 3, 0x51, 101, escalTier, escalation.EscalationId, hardReject))
	current, active := f.escalation(t)
	require.True(t, active)
	require.Zero(t, current.DrawnOrders, "the slot is returned")
	require.Empty(t, f.pendingEffects(t))
	// A random order of the same session does not return a slot.
	_, consumed = f.drawEscalated(t, 101)
	require.True(t, consumed)
	f.concludeSynth(t, 121, f.synth(t, 4, 0x51, 101, randomTier, 0, hardReject))
	current, _ = f.escalation(t)
	require.Equal(t, uint32(1), current.DrawnOrders)
	// Another session: cheat.
	f.concludeSynth(t, 130, f.synth(t, 5, 0x77, 101, randomTier, 0, hardReject))
	effects := f.pendingEffects(t)
	require.Len(t, effects, 1)
	require.Equal(t, types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT, effects[0].EffectKind)
	_, active = f.escalation(t)
	require.False(t, active, "the confirmation ends the escalation")
}

func TestV1C2UnverifiedTimeoutReturnsTheEscalationSlot(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	escalation := f.openEscalation(t, 1, 100)
	for i := 0; i < 8; i++ {
		_, consumed := f.drawEscalated(t, 101)
		require.True(t, consumed)
	}
	// NATURAL: the slot goes back to be drawn again.
	f.concludeSynth(t, 150, f.synth(t, 2, 0x52, 101, escalTier, escalation.EscalationId, unverified))
	current, _ := f.escalation(t)
	require.Equal(t, uint32(7), current.DrawnOrders)
	require.Zero(t, current.ResolvedOrders)
	// Material expired: the order resolves, the escalation does not wait.
	f.concludeSynth(t, 151, f.synth(t, 3, 0x52, 101, escalTier, escalation.EscalationId, expiredMat))
	current, _ = f.escalation(t)
	require.Equal(t, uint32(1), current.ResolvedOrders)
	// DRAIN: the order resolves.
	current.Phase, current.PhaseDeadlineHeight, current.TargetOrders = types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN, 0, 7
	require.NoError(t, f.keeper.V1C2.Escalation.Set(f.ctx, f.workerKey(t), current))
	f.concludeSynth(t, 152, f.synth(t, 4, 0x52, 101, escalTier, escalation.EscalationId, unverified))
	current, _ = f.escalation(t)
	require.Equal(t, uint32(2), current.ResolvedOrders)
	// The no-fault close never charges the Worker.
	for _, effect := range f.pendingEffects(t) {
		require.NotEqual(t, types.PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT, effect.EffectKind)
	}
}

func TestV1C2EscalationPhases(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	escalation := f.openEscalation(t, 1, 100)
	for i := 0; i < 3; i++ {
		f.drawEscalated(t, 101)
	}
	f.concludeSynth(t, 150, f.synth(t, 2, 0x52, 101, escalTier, escalation.EscalationId, pass))
	// NATURAL ends with orders missing: SUPPLEMENT, the Task Builder is asked
	// for probes.
	require.NoError(t, f.keeper.v1RunEscalationDue(f.at(int64(escalation.PhaseDeadlineHeight)), escalation.PhaseDeadlineHeight, 16))
	current, _ := f.escalation(t)
	require.Equal(t, types.EscalationPhaseV1_ESCALATION_PHASE_V1_SUPPLEMENT, current.Phase)
	require.Equal(t, escalation.PhaseDeadlineHeight+types.RecommendedEscalationSupplementBlocks, current.PhaseDeadlineHeight)
	// SUPPLEMENT ends: the target freezes at what was drawn (3) and the
	// escalation drains the two still open.
	require.NoError(t, f.keeper.v1RunEscalationDue(f.at(int64(current.PhaseDeadlineHeight)), current.PhaseDeadlineHeight, 16))
	current, active := f.escalation(t)
	require.True(t, active)
	require.Equal(t, types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN, current.Phase)
	require.Equal(t, uint32(3), current.TargetOrders)
	_, consumed := f.drawEscalated(t, 101)
	require.False(t, consumed, "DRAIN draws nothing")
	f.concludeSynth(t, current.PhaseDeadlineHeight+1, f.synth(t, 3, 0x52, 101, escalTier, escalation.EscalationId, pass))
	f.concludeSynth(t, current.PhaseDeadlineHeight+2, f.synth(t, 4, 0x52, 101, escalTier, escalation.EscalationId, gray))
	_, active = f.escalation(t)
	require.False(t, active)
	require.Len(t, f.hits(t), 1)
}

// ---- transition ladder and pending effects ---------------------------------

func TestV1C2TransitionLadderFivePercentTwentyPercentTombstone(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	// Keep the model's brake out of this test.
	params := f.v1Params
	params.Verification.AnchorBrakeMinCases = 100
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	type step struct {
		slash uint32
		jail  uint64
		tomb  bool
	}
	want := []step{
		{types.RecommendedTransitionCheatSlashTier1Bps, types.RecommendedTransitionCheatJailTier1, false},
		{types.RecommendedTransitionCheatSlashTier2Bps, types.RecommendedTransitionCheatJailTier2, false},
		{types.RecommendedTransitionCheatSlashTier3Bps, 0, true},
	}
	for i := range want {
		height := uint64(1000 + 100*i)
		require.NoError(t, f.keeper.v1ConfirmCheat(f.at(int64(height)), params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(byte(0x60+i))), height))
	}
	effects := f.pendingEffects(t)
	require.Len(t, effects, 3)
	for i, effect := range effects {
		require.Equal(t, uint32(i+1), effect.Tier)
		require.Equal(t, want[i].slash, effect.SlashBps)
		require.Equal(t, want[i].jail, effect.JailBlocks)
		require.Equal(t, want[i].tomb, effect.Tombstone)
		require.Equal(t, effect.ConfirmedHeight+c2PublishWindow, effect.ExecuteAtHeight)
	}
	// The ladder only counts the rolling window.
	history, err := f.keeper.V1C2.CheatHistory.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Len(t, history.Entries, 3)

	// Execute the first: 5% of the bond, the stop from the confirmation.
	first := effects[0]
	f.block(t, first.ExecuteAtHeight)
	tier1 := c2Bond * uint64(types.RecommendedTransitionCheatSlashTier1Bps) / 10_000
	require.Equal(t, c2Bond-tier1, f.st.c2.bonds[f.worker])
	require.Equal(t, tier1, f.st.c2.securityFund)
	until, err := f.keeper.V1C2.Jail.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Equal(t, first.ConfirmedHeight+types.RecommendedTransitionCheatJailTier1, until)
	// The second is computed on the bond as it stands then (D0 read first).
	f.block(t, effects[1].ExecuteAtHeight)
	tier2 := (c2Bond - tier1) * uint64(types.RecommendedTransitionCheatSlashTier2Bps) / 10_000
	require.Equal(t, c2Bond-tier1-tier2, f.st.c2.bonds[f.worker])
	f.block(t, effects[2].ExecuteAtHeight)
	require.Zero(t, f.st.c2.bonds[f.worker])
	require.True(t, f.st.c2.tombstoned[f.worker])
	require.Empty(t, f.pendingEffects(t))
	f.requireC2Conserved(t)
}

func TestV1C2PendingEffectCanBeWithdrawnInsideThePublicationWindow(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.closeFixtureAudit(t)
	review := v1TestAddress(0xab)
	params := f.v1Params
	params.Verification.CheatReviewAuthority = review
	require.NoError(t, params.Validate())
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	period := f.meta(t).DispatchPeriod
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(100), params, f.worker, f.modelID, period, types.NewTaskKey(bytes32(0x61)), 100))
	effect := f.pendingEffects(t)[0]
	require.True(t, effect.BatchHoldApplied)
	require.Equal(t, uint32(1), f.batchOf(t, period).PendingCheatHoldCount)
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
	resolve := func(signer string, action types.PendingCheatResolutionActionV1) error {
		_, err := f.server.ResolvePendingCheatEffect(f.at(150), &types.MsgResolvePendingCheatEffect{
			EffectIds: []uint64{effect.EffectId}, Action: action, Reason: "review", Authority: signer,
		})
		return err
	}
	require.Equal(t, codes.PermissionDenied, status.Code(resolve(review, types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY)),
		"the review authority can never apply a penalty")
	require.Equal(t, codes.PermissionDenied, status.Code(resolve(f.worker, types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_CANCEL)))
	require.NoError(t, resolve(review, types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_CANCEL))
	require.Empty(t, f.pendingEffects(t))
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
	require.Zero(t, f.batchOf(t, period).PendingCheatHoldCount)
	history, err := f.keeper.V1C2.CheatHistory.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Empty(t, history.Entries, "the ladder is rolled back")
	f.block(t, effect.ExecuteAtHeight)
	require.Equal(t, c2Bond, f.st.c2.bonds[f.worker])
	require.False(t, f.c2Obligations(t))
}

func TestV1C2HeldEffectWaitsForGovernance(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	review := v1TestAddress(0xab)
	params := f.v1Params
	params.Verification.CheatReviewAuthority = review
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(100), params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(0x61)), 100))
	effect := f.pendingEffects(t)[0]
	_, err := f.server.ResolvePendingCheatEffect(f.at(110), &types.MsgResolvePendingCheatEffect{
		EffectIds: []uint64{effect.EffectId}, Action: types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_HOLD, Authority: review,
	})
	require.NoError(t, err)
	f.block(t, effect.ExecuteAtHeight)
	require.Equal(t, c2Bond, f.st.c2.bonds[f.worker], "a held effect does not execute")
	require.Len(t, f.pendingEffects(t), 1)
	require.True(t, f.c2Obligations(t), "a held effect keeps the bond in, long after its window")
	_, err = f.server.ResolvePendingCheatEffect(f.at(int64(effect.ExecuteAtHeight+10_000)), &types.MsgResolvePendingCheatEffect{
		EffectIds: []uint64{effect.EffectId}, Action: types.PendingCheatResolutionActionV1_PENDING_CHEAT_RESOLUTION_ACTION_V1_APPLY, Authority: f.authorityString(t),
	})
	require.NoError(t, err)
	require.Less(t, f.st.c2.bonds[f.worker], c2Bond)
	require.Empty(t, f.pendingEffects(t))
	f.requireC2Conserved(t)
}

func TestV1C2BrakeWithholdsTheEffectsOfItsPeriodAndReleases(t *testing.T) {
	for _, apply := range []bool{false, true} {
		f, _ := newV1C2Fixture(t)
		params := f.v1Params
		for i := 0; i < int(params.Verification.AnchorBrakeMinCases); i++ {
			require.NoError(t, f.keeper.v1ConfirmCheat(f.at(int64(100+i)), params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(byte(0x70+i))), uint64(100+i)))
		}
		effects := f.pendingEffects(t)
		require.Len(t, effects, int(params.Verification.AnchorBrakeMinCases))
		period := effects[0].BrakePeriod
		row, found, err := f.keeper.readAnchorBrake(f.ctx, f.modelID, period)
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, row.Tripped, "the third confirmed cheat trips the brake")
		// Every effect of the period, the first two included, is frozen.
		f.block(t, effects[len(effects)-1].ExecuteAtHeight)
		require.Equal(t, c2Bond, f.st.c2.bonds[f.worker])
		require.Len(t, f.pendingEffects(t), len(effects))
		response, err := f.server.ReleaseAnchorBrake(f.at(int64(effects[len(effects)-1].ExecuteAtHeight+1)), &types.MsgReleaseAnchorBrake{
			Authority: f.authorityString(t), ModelId: f.modelID, Period: period, Apply: apply,
		})
		require.NoError(t, err)
		require.Equal(t, uint32(len(effects)), response.ResolvedEffects)
		require.Empty(t, f.pendingEffects(t))
		if apply {
			require.Less(t, f.st.c2.bonds[f.worker], c2Bond)
		} else {
			require.Equal(t, c2Bond, f.st.c2.bonds[f.worker])
			require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
		}
		f.requireC2Conserved(t)
	}
}

func TestV1C2PaidBatchIsTakenBackBeforeTheSlash(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	params := f.v1Params
	key := collections.Join(f.workerKey(t), c2SynthPeriod)
	paid := shared.NewAmount(1_000)
	require.NoError(t, f.keeper.WriteWorkerBatch(f.ctx, key, types.WorkerBatchState{
		OperatorAddress: f.worker, Period: c2SynthPeriod, Status: batchSettled, WorkerDue: paid, ForfeitedAmount: shared.NewAmount(0),
		PaidAmount: &paid, PublicationEndHeight: 50,
	}))
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(100), params, f.worker, f.modelID, c2SynthPeriod, types.NewTaskKey(bytes32(0x61)), 100))
	effect := f.pendingEffects(t)[0]
	require.False(t, effect.BatchHoldApplied, "a paid batch is not held")
	require.True(t, f.c2Obligations(t), "but the bond cannot leave")
	f.block(t, effect.ExecuteAtHeight)
	batch := f.batchOf(t, c2SynthPeriod)
	require.Equal(t, shared.NewAmount(1_000), *batch.ClawbackAmount)
	target := c2Bond * uint64(types.RecommendedTransitionCheatSlashTier1Bps) / 10_000
	require.Equal(t, c2Bond-1_000-target, f.st.c2.bonds[f.worker], "the slash base was read before the claw-back")
	require.Equal(t, 1_000+target, f.st.c2.securityFund)
	f.requireC2Conserved(t)
}

func TestV1C2UnpaidBatchIsForfeitedIntoTheSecurityFund(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	require.NoError(t, f.conclude(t, 40, V1AuditOutcome{Conclusion: pass}))
	period := f.meta(t).DispatchPeriod
	batch := f.batchOf(t, period)
	due, err := shared.ParseAmount(batch.WorkerDue)
	require.NoError(t, err)
	require.Equal(t, v1WorkerNet, due)
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(50), f.v1Params, f.worker, f.modelID, period, types.NewTaskKey(bytes32(0x61)), 50))
	_, err = f.keeper.processWorkerBatchCloses(f.at(1000), 1000, 16)
	require.NoError(t, err)
	batch = f.batchOf(t, period)
	require.Equal(t, batchPublishing, batch.Status)
	require.NoError(t, f.keeper.v1ProcessBatchPublications(f.at(int64(batch.PublicationEndHeight)), batch.PublicationEndHeight, 16))
	require.Equal(t, batchClosing, f.batchOf(t, period).Status, "a held batch is not queued at the end of its window")
	effect := f.pendingEffects(t)[0]
	f.block(t, effect.ExecuteAtHeight)
	batch = f.batchOf(t, period)
	require.Equal(t, batchForfeitedCheat, batch.Status)
	require.Equal(t, shared.NewAmount(v1WorkerNet), batch.ForfeitedAmount)
	target := c2Bond * uint64(types.RecommendedTransitionCheatSlashTier1Bps) / 10_000
	require.Equal(t, v1WorkerNet+target, f.st.c2.securityFund)
	require.Zero(t, f.bank.module(shared.TaskChallengeEffectModuleName))
	f.requireC2Conserved(t)
}

func TestV1C2BatchWithoutEffectsIsPaidAfterItsPublicationWindow(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	require.NoError(t, f.conclude(t, 40, V1AuditOutcome{Conclusion: pass}))
	period := f.meta(t).DispatchPeriod
	_, err := f.keeper.processWorkerBatchCloses(f.at(1000), 1000, 16)
	require.NoError(t, err)
	batch := f.batchOf(t, period)
	require.Equal(t, batchPublishing, batch.Status)
	require.Equal(t, uint64(1000)+c2PublishWindow, batch.PublicationEndHeight)
	_, err = f.keeper.processWorkerBatchQueue(f.at(1200), 1200, 16)
	require.NoError(t, err)
	require.Equal(t, batchPublishing, f.batchOf(t, period).Status, "nothing is paid inside the window")
	require.NoError(t, f.keeper.v1ProcessBatchPublications(f.at(int64(batch.PublicationEndHeight)), batch.PublicationEndHeight, 16))
	require.Equal(t, batchQueued, f.batchOf(t, period).Status)
	_, err = f.keeper.processWorkerBatchQueue(f.at(int64(batch.PublicationEndHeight)), batch.PublicationEndHeight, 16)
	require.NoError(t, err)
	batch = f.batchOf(t, period)
	require.Equal(t, batchSettled, batch.Status)
	require.Equal(t, shared.NewAmount(v1WorkerNet), *batch.PaidAmount)
	f.requireC2Conserved(t)
}

// C1 closes a billing-hold task at the end of its quarantine lifecycle with
// UNVERIFIED_TIMEOUT and calls the hook once (9ff2cae): no fault, and an
// escalation order it carried is resolved, not lost.
func TestV1C2QuarantineCloseIsANoFaultConclusion(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	escalation := f.openEscalation(t, 1, 100)
	escalation.Phase, escalation.PhaseDeadlineHeight, escalation.TargetOrders, escalation.DrawnOrders = types.EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN, 0, 2, 2
	require.NoError(t, f.keeper.V1C2.Escalation.Set(f.ctx, f.workerKey(t), escalation))
	billing := types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING
	f.concludeSynth(t, 200, f.synth(t, 2, 0x52, 101, billing, 0, unverified))
	f.concludeSynth(t, 201, f.synth(t, 3, 0x52, 101, escalTier, escalation.EscalationId, unverified))
	current, active := f.escalation(t)
	require.True(t, active)
	require.Equal(t, uint32(1), current.ResolvedOrders)
	require.Empty(t, f.pendingEffects(t))
	require.Empty(t, f.hits(t))
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
}
