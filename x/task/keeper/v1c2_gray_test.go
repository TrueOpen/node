package keeper

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

func (f *v1Fixture) grayReview(t *testing.T) (types.MinerGrayReviewState, bool) {
	t.Helper()
	review, err := f.keeper.V1C2.GrayReview.Get(f.ctx, v1ModelPair(f.workerKey(t), f.modelID))
	if errIsNotFound(err) {
		return review, false
	}
	require.NoError(t, err)
	return review, true
}

func (f *v1Fixture) grayWatch(t *testing.T) (types.MinerGrayWatchState, bool) {
	t.Helper()
	watch, err := f.keeper.V1C2.GrayWatch.Get(f.ctx, v1ModelPair(f.workerKey(t), f.modelID))
	if errIsNotFound(err) {
		return watch, false
	}
	require.NoError(t, err)
	return watch, true
}

// randomResults concludes n random draws of the model, gray of them GRAY.
func (f *v1Fixture) randomResults(t *testing.T, startTag byte, n, gray int, height uint64) {
	t.Helper()
	for i := 0; i < n; i++ {
		conclusion := pass
		if i < gray {
			conclusion = types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY
		}
		meta := f.synth(t, startTag, 0x31, height, randomTier, 0, conclusion)
		meta.DispatchSeq = uint64(i + 1)
		f.concludeSynth(t, height+uint64(i), meta)
	}
}

func TestV1C2GrayWindowOpensAReviewOnlyBeyondTheHonestRate(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	// 100 random results with 9 GRAY: within what 2% explains.
	f.randomResults(t, 1, 100, 9, 100)
	_, open := f.grayReview(t)
	require.False(t, open)
	has, err := f.keeper.V1C2.GrayWindow.Has(f.ctx, v1ModelPair(f.workerKey(t), f.modelID))
	require.NoError(t, err)
	require.False(t, has, "the window starts over after its test, and an empty window keeps no row")
	// Forced audits never enter the window.
	for i := 0; i < 50; i++ {
		f.concludeSynth(t, 300, f.synth(t, 2, 0x31, 300, opsForce, 0, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY))
	}
	has, err = f.keeper.V1C2.GrayWindow.Has(f.ctx, v1ModelPair(f.workerKey(t), f.modelID))
	require.NoError(t, err)
	require.False(t, has, "forced audits never enter the window")
	// 10 GRAY of 100: the review opens.
	f.randomResults(t, 3, 100, 10, 400)
	review, open := f.grayReview(t)
	require.True(t, open)
	require.Equal(t, uint32(types.RecommendedGrayProbeOrders), review.TargetProbes)
	require.True(t, f.c2Obligations(t), "a review keeps the bond in until its deadline")
	// GRAY results of user orders never count as faults.
	require.Empty(t, f.pendingEffects(t))
	require.Empty(t, f.hits(t))
}

func TestV1C2GrayReviewDeadlineOnlyReleasesTheGate(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.closeFixtureAudit(t)
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(100), f.v1Params, f.workerKey(t), f.worker, f.modelID, 100))
	// The Worker still takes the model's orders late in the review.
	require.NoError(t, f.keeper.v1OnDispatchForGrayReview(f.at(200_000), f.v1Params, f.workerKey(t), f.modelID, 200_000))
	review, _ := f.grayReview(t)
	require.Equal(t, uint64(200_000), review.LastDispatchHeight)
	require.NoError(t, f.keeper.v1RunModelDue(f.at(int64(review.DeadlineHeight)), v1DeadlineGrayReview, f.keeper.V1C2.GrayReviewDue, review.DeadlineHeight, 16,
		func(ctx2 context.Context, worker types.AddrKey, model []byte, due uint64) error {
			return f.keeper.v1GrayReviewDeadline(ctx2, worker, model, due, review.DeadlineHeight)
		}))
	review, open := f.grayReview(t)
	require.True(t, open, "the review is never deleted at its deadline")
	require.True(t, review.UnbondGateReleased)
	require.True(t, f.c2Obligations(t), "the released review holds the bond until the Worker's gate is judged")
	// Back within gray_review_max_blocks: the review resumes.
	back := review.DeadlineHeight + 10
	require.NoError(t, f.keeper.v1OnDispatchForGrayReview(f.at(int64(back)), f.v1Params, f.workerKey(t), f.modelID, back))
	review, _ = f.grayReview(t)
	require.False(t, review.UnbondGateReleased)
	require.Equal(t, back+types.RecommendedGrayReviewMaxBlocks, review.DeadlineHeight)
	// Released again, then back after a whole gray_review_max_blocks away:
	// straight into the gray watch.
	review.UnbondGateReleased = true
	require.NoError(t, f.keeper.V1C2.GrayReview.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), review))
	later := back + types.RecommendedGrayReviewMaxBlocks
	require.NoError(t, f.keeper.v1OnDispatchForGrayReview(f.at(int64(later)), f.v1Params, f.workerKey(t), f.modelID, later))
	_, open = f.grayReview(t)
	require.False(t, open)
	watch, watching := f.grayWatch(t)
	require.True(t, watching)
	require.Equal(t, later+types.RecommendedGrayWatchBlocks, watch.WatchUntilHeight)
}

// probeTree commits a two-leaf probe root containing the fixture task's leaf
// of the given kind and returns its id and the Merkle path.
func (f *v1Fixture) probeTree(t *testing.T, height uint64, kind types.ProbeKindV1, salt []byte) (uint64, [][]byte) {
	t.Helper()
	core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	leaf := v1ProbeLeaf(sdkChainID(f.ctx), salt, core.AcceptedInputHash, f.worker, core.ModelId, kind)
	other := bytes32(0x0f)
	root := v1ProbeNode(leaf, other)
	response, err := f.server.CommitProbeBatchRoot(f.at(int64(height)), &types.MsgCommitProbeBatchRoot{
		SlotHeight: height, CommitmentRoot: root, SubmitterAddress: f.builders[0],
	})
	require.NoError(t, err)
	return response.RootId, [][]byte{other}
}

func (f *v1Fixture) reveal(height uint64, kind types.ProbeKindV1, rootID uint64, salt []byte, path [][]byte) error {
	_, err := f.server.RevealProbeTask(f.at(int64(height)), &types.MsgRevealProbeTask{
		TaskId: f.taskID, ProbeKind: kind, RootId: rootID, Salt: salt, MerkleProof: path, SubmitterAddress: f.builders[0],
	})
	return err
}

func (f *v1Fixture) declare(height uint64, kind types.ProbeKindV1, ref uint64, total uint32) error {
	_, err := f.server.DeclareProbeBatch(f.at(int64(height)), &types.MsgDeclareProbeBatch{
		Worker: f.worker, ModelId: f.modelID, ProbeKind: kind, BatchRef: ref, DeclaredTotal: total,
		LeafSetRoot: bytes32(0x5e), SubmitterAddress: f.builders[0],
	})
	return err
}

// gradeFixtureTaskAsProbe runs the fixture task as a probe issued under a
// root committed at 4 (its order is recorded at 5) and concludes it.
func (f *v1Fixture) gradeFixtureTaskAsProbe(t *testing.T, kind types.ProbeKindV1, conclusion types.AuditConclusionV1) (uint64, [][]byte, []byte) {
	t.Helper()
	// The fixture dispatches without a dispatch record row; the reveal reads
	// only the order's issue height from it.
	require.NoError(t, f.keeper.DispatchRecord.Set(f.ctx, f.taskKey, internaltypes.DispatchRecordStoreState{TaskId: append([]byte(nil), f.taskID...), EarliestSubmitHeight: 4}))
	salt := bytes32(0x5a)
	rootID, path := f.probeTree(t, 4, kind, salt)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	require.NoError(t, f.conclude(t, 40, V1AuditOutcome{Conclusion: conclusion}))
	return rootID, path, salt
}

func TestV1C2PassedProbeIsNeverRevealed(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	rootID, path, salt := f.gradeFixtureTaskAsProbe(t, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, pass)
	err := f.reveal(50, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, path)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.False(t, f.meta(t).IsProbeRevealed)
}

func TestV1C2GrayProbeRevealCountsABadProbeOnce(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(3), f.v1Params, f.workerKey(t), f.worker, f.modelID, 3))
	rootID, path, salt := f.gradeFixtureTaskAsProbe(t, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, gray)
	// A wrong kind, salt or path does not reach the root.
	require.Error(t, f.reveal(50, types.ProbeKindV1_PROBE_KIND_V1_GRAY_WATCH, rootID, salt, path))
	require.Error(t, f.reveal(50, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, bytes32(0x5b), path))
	require.Error(t, f.reveal(50, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, [][]byte{bytes32(0x10)}))
	// Only a Task Builder reveals.
	_, err := f.server.RevealProbeTask(f.at(50), &types.MsgRevealProbeTask{
		TaskId: f.taskID, ProbeKind: types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, RootId: rootID, Salt: salt, MerkleProof: path, SubmitterAddress: f.worker,
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.NoError(t, f.reveal(50, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, path))
	review, _ := f.grayReview(t)
	require.Equal(t, uint32(1), review.BadProbes)
	require.Zero(t, review.CompletedProbes, "a reveal counts a bad probe, never the total")
	require.True(t, f.meta(t).IsProbeRevealed)
	require.Equal(t, codes.AlreadyExists, status.Code(f.reveal(51, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, path)))
}

func TestV1C2ProbeBatchDeclaration(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(100), f.v1Params, f.workerKey(t), f.worker, f.modelID, 100))
	review, _ := f.grayReview(t)
	review.BadProbes = 4
	review.ForcedPassUnclaimed = 10
	require.NoError(t, f.keeper.V1C2.GrayReview.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), review))
	kind := types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW
	require.Error(t, f.declare(200, kind, review.ReviewId, 20), "16 declared passes, only 10 forced audits passed")
	require.Error(t, f.declare(200, kind, review.ReviewId, 12), "a partial batch before a whole settlement period")
	require.Error(t, f.declare(200, kind, review.ReviewId+1, 20), "the wrong batch")
	require.Error(t, f.declare(200, types.ProbeKindV1_PROBE_KIND_V1_ESCALATION, review.ReviewId, 20))
	// Forced passes credited by concluded forced audits of the model.
	for i := byte(0); i < 6; i++ {
		f.concludeSynth(t, 150, f.synth(t, 0x40+i, 0x31, 150, opsForce, 0, pass))
	}
	review, _ = f.grayReview(t)
	require.Equal(t, uint32(16), review.ForcedPassUnclaimed)
	require.NoError(t, f.declare(200, kind, review.ReviewId, 20))
	_, open := f.grayReview(t)
	require.False(t, open, "the review is complete")
	hits := f.hits(t)
	require.Len(t, hits, 1, "4 bad probes of 20 is over the line of 3")
	require.Equal(t, review.IncidentId, hits[0].IncidentId)
	watch, watching := f.grayWatch(t)
	require.True(t, watching, "every review ends in the gray watch")

	// Watch batch: partial after a whole settlement period, 1 bad of 12.
	watch.WatchBadCount, watch.ForcedPassUnclaimed = 1, 20
	require.NoError(t, f.keeper.V1C2.GrayWatch.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), watch))
	wkind := types.ProbeKindV1_PROBE_KIND_V1_GRAY_WATCH
	require.Error(t, f.declare(300, wkind, watch.BatchIncidentId, 12))
	after := watch.BatchStartHeight + f.v1Params.Verification.BatchSettlementPeriodBlocks
	require.NoError(t, f.declare(after, wkind, watch.BatchIncidentId, 12))
	next, _ := f.grayWatch(t)
	require.Equal(t, uint32(12), next.WatchSampleCount)
	require.Equal(t, uint32(1), next.BatchCount)
	require.Equal(t, uint32(9), next.ForcedPassUnclaimed, "11 passes claimed")
	require.NotEqual(t, watch.BatchIncidentId, next.BatchIncidentId)
	require.Error(t, f.declare(after+1, wkind, watch.BatchIncidentId, 20), "a watch batch is declared once")
	require.Len(t, f.hits(t), 1, "1 bad of 12 is within the watch line")

	// A full watch batch with 8 bad: one hit and the watch restarts.
	next.WatchBadCount, next.ForcedPassUnclaimed = 8, 12
	require.NoError(t, f.keeper.V1C2.GrayWatch.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), next))
	require.NoError(t, f.declare(after+2, wkind, next.BatchIncidentId, 20))
	restarted, _ := f.grayWatch(t)
	require.Equal(t, after+2+types.RecommendedGrayWatchBlocks, restarted.WatchUntilHeight)
	require.Zero(t, restarted.BatchCount)
	// Two hits inside the window: a cheat.
	require.Len(t, f.pendingEffects(t), 1)
}

func TestV1C2GenesisRoundTrip(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	f.sample(t)
	due := f.lock(t).DueHeight
	f.blocks(t, 14, due)
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(int64(due)), f.v1Params, f.workerKey(t), f.worker, f.modelID, due))
	require.NoError(t, f.keeper.v1ConfirmCheat(f.at(int64(due+1)), f.v1Params, f.worker, f.modelID, f.meta(t).DispatchPeriod, types.NewTaskKey(bytes32(0x61)), due+1))
	// The order that opens the escalation is dispatched after the confirmation (I3: one dispatched
	// before it belongs to the confirmed cheat and opens nothing).
	f.concludeSynth(t, due+2, f.synth(t, 1, 0x51, due+2, randomTier, 0, hardReject))
	_, active := f.escalation(t)
	require.True(t, active)
	incident, err := f.keeper.v1NextSeq(f.ctx, func(s *types.V1ConsequenceSeqState) *uint64 { return &s.NextIncidentSeq })
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1RecordSporadicHit(f.at(int64(due+3)), f.v1Params, f.worker, incident, bytes32(9), 1, f.modelID, due+3))
	f.probeTree(t, due+3, types.ProbeKindV1_PROBE_KIND_V1_ROUTINE, bytes32(1))

	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NotNil(t, exported.V1Consequences)
	require.NoError(t, types.ValidateV1C2Genesis(*exported.V1Consequences))
	c2 := exported.V1Consequences
	require.Len(t, c2.MaterialLocks, 1)
	require.Len(t, c2.PendingCheatEffects, 1)
	require.Len(t, c2.MinerEscalations, 1)
	require.Len(t, c2.MinerGrayReviews, 1)
	require.Len(t, c2.ProbeBatchRoots, 1)
	exported.WorkerBatches = nil
	require.NoError(t, f.keeper.WorkerBatch.Walk(f.ctx, nil, func(_ collections.Pair[types.AddrKey, uint64], batch types.WorkerBatchState) (bool, error) {
		exported.WorkerBatches = append(exported.WorkerBatches, batch)
		return false, nil
	}))

	// A second chain with the same task imports it.
	g, _ := newV1C2Fixture(t)
	require.NoError(t, g.keeper.initV1C2Genesis(g.ctx, exported))
	// C5: the probe root commits the C5 retention floor, nested in the same
	// container.
	require.NoError(t, g.keeper.initV1C5Genesis(g.ctx, exported))
	var again types.GenesisState
	require.NoError(t, g.keeper.exportV1C2Genesis(g.ctx, &again))
	require.NoError(t, g.keeper.exportV1C5Genesis(g.ctx, &again))
	require.True(t, proto.Equal(exported.V1Consequences, again.V1Consequences), "export, import, export is a fixed point")
	// The rebuilt indexes serve the running rules.
	open, err := g.keeper.v1WorkerHasOpenObligations(g.ctx, g.workerKey(t))
	require.NoError(t, err)
	require.True(t, open)
	has, err := g.keeper.V1C2.PendingByTrigger.Has(g.ctx, types.NewTaskKey(bytes32(0x61)))
	require.NoError(t, err)
	require.True(t, has)

	// An effect whose batch hold count disagrees is refused.
	broken := exported
	broken.WorkerBatches = nil
	for _, batch := range exported.WorkerBatches {
		batch.PendingCheatHoldCount += 5
		broken.WorkerBatches = append(broken.WorkerBatches, batch)
	}
	h, _ := newV1C2Fixture(t)
	require.ErrorContains(t, h.keeper.initV1C2Genesis(h.ctx, broken), "pending_cheat_hold_count")
	// Sequences must lie above every id.
	bad := *exported.V1Consequences
	bad.Seq.NextPendingCheatSeq = 1
	require.Error(t, types.ValidateV1C2Genesis(bad))
}

func TestV1C2OffWritesNothing(t *testing.T) {
	// The C1 fixture runs a V1 task end to end without C2 bound; the
	// pre-V1 fixture runs with V1 off. Neither writes any C2 row.
	f := newAnchorOnlyFixture(t, 1_000_000, false)
	var genesis types.GenesisState
	require.NoError(t, f.keeper.exportV1C2Genesis(f.ctx, &genesis))
	require.Nil(t, genesis.V1Consequences)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Zero(t, params.Verification.GrayWindowSize)
	require.Zero(t, params.Verification.MaxAuditLifecycleBlocks)
	require.Empty(t, params.Verification.CheatReviewAuthority)
}
