package cmd

// V1 chain integration test, fifth part, on a chain that audits every order
// (tier 2 and 3 at 10,000 bps): the reference-backlog dispatch pause and its
// release (C3), and the gray window, gray review and its probe batch
// declaration (C2). Same message entry as TestV1ChainIntegration.

import (
	"testing"

	"cosmossdk.io/collections"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

func (c *v1Chain) grayReview(worker string) (tasktypes.MinerGrayReviewState, bool) {
	c.t.Helper()
	key := collections.Join(tasktypes.AddrKey(sdk.MustAccAddressFromBech32(worker)), tasktypes.Hash32Key(c.modelID))
	review, err := c.app.TaskKeeper.V1C2.GrayReview.Get(c.ctx(), key)
	return review, err == nil
}

func TestV1ChainHighRateBacklogAndGrayReview(t *testing.T) {
	c, err := bootV1ChainWith(t, func(task *tasktypes.GenesisState, _ *hubtypes.GenesisState) {
		v := &task.Params.Verification
		v.Tier2AuditRateBps, v.Tier3AuditRateBps = 10_000, 10_000
		// Two active references with one seat each: two arbitrations in
		// flight pause the pair.
		v.DefaultVerifierMaxConcurrent, v.MinRefBacklogPauseFloor = 1, 2
		v.GrayProbeOrders = 8 // above the default gray watch trigger (7)
	})
	require.NoError(t, err)
	c.run(1)
	c.register()
	// The model's honest gray rate is tiny, so two gray random audits open a
	// gray review.
	c.mustExec(&hubtypes.MsgSetModelAuditConfig{Authority: c.authority, Config: hubtypes.ModelAuditConfigState{
		ModelId: c.modelID, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(0), PanelVerifyRatioBps: v1cPanelRatio,
		V1AuditMaterialSupported: true, AllowedEnvClassIds: []string{v1cEnv},
		DeviationConfig: &hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: v1cDeviationTolLog, TolRankDeltaRateFp_1E6: 50_000,
			TolTopkJaccardMeanFp_1E6: 50_000},
		GrayRateHonestBps: 1, GrayWindowTriggerCount: 2, GrayProbeTriggerCount: 2, GrayWatchTriggerCount: 3,
	}}, nil)
	var off []tasktypes.ReferenceVerifierEntry
	for _, reference := range c.references[2:] {
		off = append(off, tasktypes.ReferenceVerifierEntry{OperatorAddress: reference.address, Active: false,
			ModelIds: [][]byte{c.modelID}, EnvClassIds: []string{v1cEnv}})
	}
	c.mustExec(&tasktypes.MsgSetReferenceVerifiers{Authority: c.authority, Entries: off}, nil)
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	session := c.openSessionFor(c.users[0])
	c.run(1)
	conserved := func() { c.t.Helper(); c.requireConserved(session) }

	// ---- K. two arbitrations in flight pause the pair; a ruling releases it ----
	var arbitrated []*v1Task
	for i := 0; i < 2; i++ {
		task := c.sampledWithPanel(session, c.workers[i], false)
		c.attest(task)
		panel := c.panel(task)
		if !panel.AwaitingReferenceArb {
			votes := c.allVotes(task, v1PassVote())
			for j, seat := range panel.PrimaryVerifiers {
				if panel.PrimaryIsReference[j] {
					votes[seat] = v1Vote{mean: 200_000, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated}
					break
				}
			}
			c.voteSeats(task, votes)
			c.run(1)
		}
		require.True(t, c.panel(task).AwaitingReferenceArb, "task %d is with the reference group", i)
		arbitrated = append(arbitrated, task)
	}
	backlog := c.backlog()
	t.Logf("backlog with two arbitrations %+v", backlog)
	require.Equal(t, uint64(2), backlog.RefArbInflight)
	require.True(t, backlog.PausedNewDispatch, "the reference backlog pauses new dispatch")
	c.run(int(v1cRecordGraceProbe))
	_, refused := c.dispatchTaskResult(c.users[0], session, c.workers[2])
	t.Logf("dispatch while the backlog pause holds: %+v", refused)
	require.NotEqual(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, refused.Status)
	for _, task := range arbitrated {
		require.NoError(t, c.referenceVerdict(task, c.references[0], v1PassVote()))
		require.True(t, c.concluded(task))
	}
	backlog = c.backlog()
	t.Logf("backlog after the rulings %+v", backlog)
	require.Zero(t, backlog.RefArbInflight)
	require.False(t, backlog.PausedNewDispatch, "the pause lifts once the backlog drains")
	conserved()

	// ---- G. a full gray window with three gray random audits opens a gray review; its passed forced audits complete the declared batch ----
	// The window is judged when gray_window_size random audits have
	// concluded; with an honest rate of 1 bps more than two gray results in
	// it are beyond honest.
	gray := c.workers[3]
	params, err := c.app.TaskKeeper.Params.Get(c.ctx())
	require.NoError(t, err)
	size := int(params.Verification.GrayWindowSize)
	grayVote := v1Vote{mean: 150_000, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated}
	for i := 0; i < size; i++ {
		task := c.sampledWithPanel(session, gray, false)
		require.Equal(t, tasktypes.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER, c.meta(task).TriggerKind)
		c.attest(task)
		vote, want := v1PassVote(), tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS
		if i >= size-3 {
			vote, want = grayVote, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY
		}
		c.votePanel(task, c.allVotes(task, vote))
		c.runUntil(20, "the conclusion", func() bool { return c.concluded(task) })
		require.Equal(t, want, c.meta(task).Conclusion)
		if _, open := c.grayReview(gray.address); i < size-1 {
			require.False(t, open, "no review before the window is full (audit %d)", i)
		}
	}
	t.Logf("gray window of %d audits judged at height %d", size, c.height)
	review, open := c.grayReview(gray.address)
	require.True(t, open, "three gray results in a full window open a gray review")
	t.Logf("gray review %+v", review)
	for i := uint32(0); i < review.TargetProbes; i++ {
		probe := c.sampledWithPanel(session, gray, true)
		c.attest(probe)
		c.passAll(probe)
		require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(probe).Conclusion)
	}
	review, _ = c.grayReview(gray.address)
	require.Equal(t, review.TargetProbes, review.ForcedPassUnclaimed, "every passed forced audit is credited to the review")
	_, err = c.exec(&tasktypes.MsgDeclareProbeBatch{Worker: gray.address, ModelId: c.modelID, ProbeKind: tasktypes.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW,
		BatchRef: review.ReviewId + 1, DeclaredTotal: review.TargetProbes, LeafSetRoot: realHash("leaf-set", c.modelID), SubmitterAddress: c.builders[0]})
	require.Error(t, err, "a declaration names the open review")
	c.mustExec(&tasktypes.MsgDeclareProbeBatch{Worker: gray.address, ModelId: c.modelID, ProbeKind: tasktypes.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW,
		BatchRef: review.ReviewId, DeclaredTotal: review.TargetProbes, LeafSetRoot: realHash("leaf-set", c.modelID), SubmitterAddress: c.builders[0]}, nil)
	after, stillOpen := c.grayReview(gray.address)
	t.Logf("after the declaration: open %v %+v", stillOpen, after)
	require.False(t, stillOpen, "a complete clean batch closes the review")
	conserved()
}
