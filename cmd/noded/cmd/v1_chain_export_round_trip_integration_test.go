package cmd

// Genesis round trip over the whole life of a set of tasks: from their open
// panels, through settlement and compaction, until every record of them has
// been pruned. The retention periods are short and deliberately unequal, so
// that each kind of row outlives the ones pruned before it. At every stop the
// state is exported, a second chain starts from the export, both run the same
// next block, and their states must then be equal.

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

const (
	roundTripSummaryRetention = uint64(1_200)
	// The summary of an epoch is due 28,800 blocks after its end, and a
	// terminal summary waits for it. Failure classes must outlive both, or
	// the order in which the two are pruned is not put to the test.
	roundTripFailureRetention = uint64(34_000)
	roundTripEpochs           = uint32(2)
)

func shortRetention(task *tasktypes.GenesisState, hub *hubtypes.GenesisState) {
	task.Params.Cleanup.TaskTerminalSummaryRetentionBlocks = roundTripSummaryRetention
	v := &task.Params.Verification
	v.AnchorListWindowBlocks, v.AnchorPositionBeaconBlocks, v.AnchorOpenWindowBlocks = 20, 4, 20
	v.AnchorProofWindowBlocks, v.AnchorVerdictWindowBlocks = 30, 30
	v.AnchorPanelVoteWindowBlocks, v.AnchorPublicationWindowBlocks = realVoteWindow, realPublication
	task.Params.Evidence.MaxEvidenceRetentionBlocks = 1_300
	d := &task.Params.Dispatch
	d.DispatchCompensationClaimWindowBlocks, d.DispatchCompensationRebuttalBlocks = 200, 200
	d.DispatchChallengeWindowBlocks, d.DispatchChallengeResponseBlocks = 200, 200
	task.Params.Session.SessionOrderRetentionBlocks = 2_000
	task.Params.Session.SessionTerminalSummaryRetentionBlocks = 2_300
	p := &hub.Params
	p.Service.RecordRetentionBlocks = max(p.Service.ServiceUnbondingPeriodBlocks, 2_000)
	p.Freeze.FreezeFailureIndexRetentionBlocks = roundTripFailureRetention
	p.CandidatePool.CandidatePoolHeaderRetentionEpochs = roundTripEpochs
	p.CandidatePool.CandidateSlotBindingRetentionEpochs = roundTripEpochs
	p.Builder.BuilderSetRetentionEpochs = roundTripEpochs
	p.Builder.BuilderSetHeaderRetentionEpochs = roundTripEpochs
}

// exportedState is the exported application state, decoded.
func (c *v1Chain) exportedState() map[string]any {
	c.t.Helper()
	exported, err := c.app.ExportAppStateAndValidators(false, nil, nil)
	require.NoErrorf(c.t, err, "export at height %d", c.height)
	var state map[string]any
	require.NoError(c.t, json.Unmarshal(exported.AppState, &state))
	return state
}

// stateDifferences lists the paths at which two decoded states differ.
func stateDifferences(path string, a, b any, out *[]string) {
	if len(*out) >= 40 || reflect.DeepEqual(a, b) {
		return
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		names := map[string]bool{}
		for name := range am {
			names[name] = true
		}
		for name := range bm {
			names[name] = true
		}
		sorted := make([]string, 0, len(names))
		for name := range names {
			sorted = append(sorted, name)
		}
		sort.Strings(sorted)
		for _, name := range sorted {
			stateDifferences(path+"/"+name, am[name], bm[name], out)
		}
		return
	}
	al, aok := a.([]any)
	bl, bok := b.([]any)
	if aok && bok && len(al) == len(bl) {
		for i := range al {
			stateDifferences(fmt.Sprintf("%s[%d]", path, i), al[i], bl[i], out)
		}
		return
	}
	*out = append(*out, fmt.Sprintf("%s: %.300v | %.300v", path, a, b))
}

// roundTrip starts a second chain from this one's export and requires equal
// states after the next block. It returns the second chain.
func (c *v1Chain) roundTrip() *v1Chain {
	c.t.Helper()
	c.heartbeat()
	c.advance(1)
	second := *c
	second.realPanelChain = c.realPanelChain.restart() // runs the next block
	c.advance(1)
	require.Equal(c.t, c.height, second.height)
	var differences []string
	stateDifferences("", c.exportedState(), second.exportedState(), &differences)
	require.Emptyf(c.t, differences, "state after export, import and one block at height %d", c.height)
	return &second
}

// taskRows counts what the task module still holds of the test's tasks.
func (c *v1Chain) taskRows() (cores, summaries, failures int) {
	c.t.Helper()
	genesis, err := c.app.TaskKeeper.ExportGenesis(c.ctx())
	require.NoError(c.t, err)
	return len(genesis.TaskCores), len(genesis.TaskTerminalSummaries), len(genesis.TaskFailureClasses)
}

func TestV1ChainGenesisRoundTripOverTheLifeOfATask(t *testing.T) {
	if testing.Short() {
		t.Skip("runs about 37,000 blocks")
	}
	c, err := bootV1ChainWith(t, shortRetention)
	require.NoError(t, err)
	c.run(1)
	c.register()
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	c.roundTrip()
	session := c.openSessionFor(c.users[0])
	c.run(1)

	conclude := func(worker realOperator, vote v1Vote) {
		task := c.sampledWithPanel(session, worker, true)
		c.roundTrip()
		c.attest(task)
		c.votePanel(task, c.allVotes(task, vote))
		c.runUntil(20, "the conclusion", func() bool { return c.concluded(task) })
		c.roundTrip()
	}
	expiring := c.sampledWithPanel(session, c.workers[3], true)
	conclude(c.workers[0], v1PassVote())
	conclude(c.workers[1], v1Vote{mean: 150_000, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated})
	conclude(c.workers[2], v1HardRejectVote())
	c.runUntil(int(v1cUpload+v1cLateWindow)+40, "the material expiry", func() bool { return c.concluded(expiring) })

	// The rows go in stages. Each stage must have been seen by a round trip.
	seen := map[string]bool{}
	for step := 0; ; step++ {
		cores, summaries, failures := c.taskRows()
		t.Logf("height %d: %d cores, %d terminal summaries, %d failure classes", c.height, cores, summaries, failures)
		switch {
		case cores > 0 && failures > 0:
			seen["settled"] = true
		case summaries > 0 && failures > 0:
			seen["compacted"] = true
		}
		c.roundTrip()
		if cores+summaries+failures == 0 {
			break
		}
		require.Lessf(t, step, 40, "the tasks are pruned (height %d)", c.height)
		if cores > 0 {
			c.run(298)
		} else {
			c.run(1_498)
		}
	}
	require.True(t, seen["settled"], "a round trip with settled tasks")
	require.True(t, seen["compacted"], "a round trip with compacted tasks and their failure classes")
}
