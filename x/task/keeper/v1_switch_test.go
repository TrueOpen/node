package keeper

import (
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- the switch ---------------------------------------------------------------------

func (f *v1Fixture) updateParams(next types.TaskParamsV1) error {
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	if err != nil {
		return err
	}
	meta, err := f.keeper.GetTaskParamsMeta(f.ctx)
	if err != nil {
		return err
	}
	_, err = f.server.UpdateTaskParams(f.at(50), &types.MsgUpdateTaskParams{ExpectedVersion: meta.ParamsVersion, Params: next, Authority: authority})
	return err
}

// A parameter update that has the V1 protocol on is checked against the Hub:
// no admission without a bond, beacons kept longer than the draw waits, the
// proposer VRF in force, two proposers unless one validator is bonded.
func TestV1SwitchIsCheckedAgainstTheHub(t *testing.T) {
	f := newV1Fixture(t, false)
	next := f.v1Params
	next.Verification.MaxDrawsPerBlock = 1_024
	require.NoError(t, f.updateParams(next))

	next.Verification.MaxDrawsPerBlock = 512
	f.st.stakeless = true
	require.ErrorContains(t, f.updateParams(next), "stakeless_admission", "V1 and admission without a bond exclude each other")
	f.st.stakeless = false

	f.st.retention = 302
	require.ErrorContains(t, f.updateParams(next), "beacon_retention_blocks")
	f.st.retention = 100_000

	f.st.vrfFrom = 0
	require.ErrorContains(t, f.updateParams(next), "vrf_required_from_height")
	f.st.vrfFrom = 1

	f.keeper.stakingKeeper = v1CountingStaking{anchorStakingStub: f.staking, bonded: 2}
	f.server = msgServer{k: f.keeper}
	single := next
	single.Verification.MinDistinctVrfProposers = 1
	require.ErrorContains(t, f.updateParams(single), "min_distinct_vrf_proposers")
	f.keeper.stakingKeeper = v1CountingStaking{anchorStakingStub: f.staking, bonded: 1}
	f.server = msgServer{k: f.keeper}
	require.NoError(t, f.updateParams(single))

	// A check registered by a later V1 task runs with the others.
	f.keeper.AddV1ParamsCheck(func(params types.TaskParamsV1) error {
		if params.Verification.BuilderSilentOutageThresholdBlocks >= 225 {
			return fmt.Errorf("silence threshold must be below the upload window")
		}
		return nil
	})
	long := single
	long.Verification.BuilderSilentOutageThresholdBlocks = 225
	require.ErrorContains(t, f.updateParams(long), "upload window")

	// Switching V1 off is not checked against the Hub. (C2: it is refused
	// while a V1 audit is open; the fixture's dispatched task is one, so its
	// entry is closed first.)
	f.st.stakeless = true
	off := single
	off.Verification.V1ProtocolEnabled = false
	require.NoError(t, f.keeper.V1C2.OpenAudit.Clear(f.ctx, nil))
	require.NoError(t, f.updateParams(off))
}

// A Hub keeper without the V1 capabilities cannot switch the protocol on.
func TestV1SwitchNeedsAHubThatSupportsTheDraw(t *testing.T) {
	f := initInternalFixture(t)
	requireV1Wired(t, f.keeper)
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	next := types.DefaultTaskParams().WithV1Recommended(2)
	_, err = NewMsgServerImpl(f.keeper).UpdateTaskParams(f.ctx, &types.MsgUpdateTaskParams{Params: next, Authority: authority})
	require.ErrorContains(t, err, "does not support the V1 audit draw")
	stored, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, types.DefaultGenesis().Params, stored)
}

// A candidate pool frozen under admission without a bond takes no V1 task.
func TestV1TaskEnabledFollowsTheFrozenParameters(t *testing.T) {
	require.False(t, v1TaskEnabled(types.DefaultTaskParams()))
	require.False(t, v1TaskEnabled(types.DefaultTaskParamsV2()))
	on := types.DefaultTaskParams().WithV1Recommended(2)
	require.True(t, v1TaskEnabled(on))
	on.Verification.V1ProtocolEnabled = false
	require.False(t, v1TaskEnabled(on))
}

// ---- V1 off -------------------------------------------------------------------------

// With the switch off the pre-V1 receipt, sampling and settlement run as
// before and not one V1 row is written: the block hooks, a dispatch, a
// receipt, the sampling and the settlement leave the V1 stores empty, and the
// V1 messages are refused.
func TestV1OffWritesNothingAndKeepsThePreV1Path(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000, true)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.False(t, v1TaskEnabled(params))
	require.NoError(t, f.keeper.BeginBlocker(f.at(9)))
	require.NoError(t, f.keeper.v1EndBlock(f.at(9)))
	require.NoError(t, f.keeper.v1OnDispatchRecorded(f.at(9), f.taskKey, f.worker, bytes32(0x6d), 9, params))
	require.Zero(t, v1CountRows(t, f.ctx, f.keeper))

	window := f.submitReceipt(t)
	scheduled, err := f.keeper.VerifierSelectionRandomnessIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(window.SelectionRandomnessHeight, f.taskKey, types.VerifyRoundV1))
	require.NoError(t, err)
	require.True(t, scheduled, "the pre-V1 sampling is still scheduled")
	fallback, err := f.keeper.VerifyOpenDeadlineIndex.Has(f.ctx, types.NewDeadlineIndexKey(window.AssignmentDeadlineHeight, f.taskKey))
	require.NoError(t, err)
	require.True(t, fallback)
	f.zeroAuditRate(t)
	state := f.sampleRound(t)
	require.NotEmpty(t, state.AuditBasis, "the bond-weighted audit rate still decides")
	settlement, err := f.settleNow(t, f.settlementDeadline(t))
	require.NoError(t, err)
	f.requirePaidInFull(t, settlement)
	require.Equal(t, shared.NewAmount(0), amountOrZero(settlement.UnpaidSeatTotal))
	for height := int64(10); height < 60; height++ {
		require.NoError(t, f.keeper.BeginBlocker(f.at(height)))
		require.NoError(t, f.keeper.v1EndBlock(f.at(height)))
	}
	require.Zero(t, v1CountRows(t, f.ctx, f.keeper), "no V1 row on a chain that never enabled the V1 protocol")

	// The V1 messages do nothing.
	_, err = f.server.BuilderHeartbeat(f.at(60), &types.MsgBuilderHeartbeat{BuilderAddress: f.builders[0], ClientHeight: 60})
	require.ErrorIs(t, err, types.ErrV1ProtocolDisabled)
	_, err = f.server.SetInfraOutage(f.at(60), &types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 10, SubmitterAddress: f.builders[0]})
	require.ErrorIs(t, err, types.ErrV1ProtocolDisabled)
	require.Zero(t, v1CountRows(t, f.ctx, f.keeper))
	exported := types.GenesisState{}
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.True(t, proto.Equal(&types.GenesisState{}, &exported), "the V1 genesis fields of such a chain are absent")
}

func amountOrZero(amount shared.Amount) shared.Amount {
	if amount.AtomicUnits == "" {
		return shared.NewAmount(0)
	}
	return amount
}

// A receipt batch for a task that does not run under V1 is rejected entry by
// entry and writes nothing.
func TestV1ReceiptBatchRefusesAPreV1Task(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000, true)
	hub := v1HubStub{anchorOnlyHubStub: f.keeper.hubKeeper.(anchorOnlyHubStub), st: &v1HubState{builders: f.builders, earnings: map[string]uint64{}}, bank: newV1TestBank()}
	f.keeper.hubKeeper = hub
	f.server = msgServer{k: f.keeper}
	response, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt: f.receiptMsg(t).Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
	_, err = f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.Error(t, err, "the receipt was not accepted")
	require.Zero(t, v1CountRows(t, f.ctx, f.keeper))
}

// ---- genesis ------------------------------------------------------------------------

// The V1 rows survive an export and an import at every stage of a task, and
// the indexes are rebuilt from them.
func TestV1GenesisRoundTrip(t *testing.T) {
	stages := map[string]func(*testing.T, *v1Fixture){
		"dispatched": func(*testing.T, *v1Fixture) {},
		"queued": func(t *testing.T, f *v1Fixture) {
			f.fastReceipt(t, 10, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, true, anchorOnlyGenerated)
		},
		"slow, unchecked": func(t *testing.T, f *v1Fixture) { f.slowReceipt(t, 10) },
		"sampled": func(t *testing.T, f *v1Fixture) {
			f.verifiedReceipt(t, 10)
			f.drawWith(t, 10, types.BasisPointsMaximum, true)
		},
		"held with arrears": func(t *testing.T, f *v1Fixture) {
			f.slowReceipt(t, 10)
			f.blocks(t, 10, 29)
			f.drawWith(t, 30, types.BasisPointsMaximum, true)
			require.NoError(t, f.conclude(t, 90, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, Fees: f.seatFees()}))
			_, err := f.setOutage(95, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 40, SubmitterAddress: f.builders[0]})
			require.NoError(t, err)
			require.NoError(t, f.heartbeat(96, 96, f.builders[1]))
		},
		"settled": func(t *testing.T, f *v1Fixture) {
			f.verifiedReceipt(t, 10)
			f.drawWith(t, 10, types.BasisPointsMaximum, true)
			require.NoError(t, f.conclude(t, 90, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS}))
		},
	}
	for name, stage := range stages {
		t.Run(name, func(t *testing.T) {
			f := newV1Fixture(t, false)
			stage(t, f)
			var exported types.GenesisState
			require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
			require.NoError(t, types.ValidateV1Genesis(exported))
			require.NotEmpty(t, exported.TaskAuditMetas)
			require.NotNil(t, exported.OutagePauseClock)

			restarted := newAnchorOnlyFixture(t, 1_000_000, false)
			require.Zero(t, v1CountRows(t, restarted.ctx, restarted.keeper))
			if exported.AuditPoolLedger != nil {
				// An import whose pool account does not hold what the ledger
				// records is refused; with the account funded it is accepted.
				pool, err := shared.ParseAmount(exported.AuditPoolLedger.BalanceTotal)
				require.NoError(t, err)
				bank := newV1TestBank()
				restarted.keeper.bankKeeper = bank
				if pool != 0 {
					refused := newAnchorOnlyFixture(t, 1_000_000, false)
					refused.keeper.bankKeeper = newV1TestBank()
					require.ErrorContains(t, refused.keeper.initV1Genesis(refused.ctx, exported), "does not match its ledger")
				}
				bank.fund(types.AuditPoolModuleName, int64(pool))
			}
			require.NoError(t, restarted.keeper.initV1Genesis(restarted.ctx, exported))
			var again types.GenesisState
			require.NoError(t, restarted.keeper.exportV1Genesis(restarted.ctx, &again))
			require.True(t, proto.Equal(&exported, &again), "export, import, export must be a fixed point")

			// The rebuilt indexes are the ones the running chain had.
			for index, pair := range map[string][2]func() (bool, error){
				"slow receipt due": {func() (bool, error) { return v1AnyDue(f.ctx, f.keeper.V1.SlowReceiptDue) }, func() (bool, error) { return v1AnyDue(restarted.ctx, restarted.keeper.V1.SlowReceiptDue) }},
				"billing hold due": {func() (bool, error) { return v1AnyDue(f.ctx, f.keeper.V1.BillingHoldDue) }, func() (bool, error) { return v1AnyDue(restarted.ctx, restarted.keeper.V1.BillingHoldDue) }},
				"pending draw":     {func() (bool, error) { return v1AnyDue(f.ctx, f.keeper.V1.PendingDraw) }, func() (bool, error) { return v1AnyDue(restarted.ctx, restarted.keeper.V1.PendingDraw) }},
			} {
				before, err := pair[0]()
				require.NoError(t, err)
				after, err := pair[1]()
				require.NoError(t, err)
				require.Equal(t, before, after, index)
			}
			for _, state := range exported.DrawHeightStates {
				collecting, err := restarted.keeper.V1.CollectingHeights.Has(restarted.ctx, state.AnchorHeight)
				require.NoError(t, err)
				require.Equal(t, state.Status == types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_COLLECTING, collecting)
			}
		})
	}

	// A draw height that miscounts its queue is refused.
	f := newV1Fixture(t, false)
	f.verifiedReceipt(t, 10)
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	exported.DrawHeightStates[0].PendingCount = 2
	restarted := newAnchorOnlyFixture(t, 1_000_000, false)
	require.ErrorContains(t, restarted.keeper.initV1Genesis(restarted.ctx, exported), "pending tasks")
}

// The whole-module export of a chain with V1 state validates.
func TestV1StateIsPartOfTheModuleExport(t *testing.T) {
	f := newV1Fixture(t, false)
	f.verifiedReceipt(t, 10)
	genesis := types.DefaultGenesis()
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, genesis))
	require.NoError(t, types.ValidateV1Genesis(*genesis))
	require.Len(t, genesis.TaskAuditMetas, 1)
	require.Len(t, genesis.DrawHeightStates, 1)
	require.Len(t, genesis.WorkerPeriodDispatchSeqs, 1)
	require.Len(t, genesis.WorkerPeriodFloors, 1)
	require.NotEmpty(t, genesis.WorkerPeriodFenwicks)
	require.Len(t, genesis.WorkerPeriodPruneDues, 1)
}

// The counters of a Worker period are removed once its batch has ended, a
// bounded number of tree nodes per block.
func TestV1PeriodCountersArePrunedAfterTheBatchEnds(t *testing.T) {
	f := newV1Fixture(t, false)
	worker := f.workerKey(t)
	for seq := uint64(1); seq <= 100; seq++ {
		require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, worker, 0, seq, 1, 10))
	}
	due := 2 * v1PeriodBlocks
	// The batch is still open at the first look: the row is pushed back.
	f.quietBlocks(t, due, due)
	live, err := f.keeper.v1PeriodCountersLive(f.ctx, worker, 0)
	require.NoError(t, err)
	require.True(t, live, "an open batch keeps its counters")

	batch, err := f.keeper.WorkerBatch.Get(f.ctx, v1ActorPeriodKey(worker, 0))
	require.NoError(t, err)
	batch.Status = types.WorkerBatchStatusV1_WORKER_BATCH_STATUS_V1_SETTLED
	require.NoError(t, f.keeper.WorkerBatch.Set(f.ctx, v1ActorPeriodKey(worker, 0), batch))
	params := f.v1Params
	params.Cleanup.MaxFenwickPruneNodesPerBlock = 32
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	next := due + v1PeriodBlocks/8 + 1
	f.quietBlocks(t, due+1, next)
	nodes := 0
	require.NoError(t, v1CollectMap(f.ctx, f.keeper.V1.Fenwick, func(_ collections.Triple[types.AddrKey, uint64, uint32], _ types.WorkerPeriodFenwickNodeState) error {
		nodes++
		return nil
	}))
	require.Greater(t, nodes, 0, "at most 32 nodes go per block")
	live, err = f.keeper.v1PeriodCountersLive(f.ctx, worker, 0)
	require.NoError(t, err)
	require.True(t, live)
	f.quietBlocks(t, next+1, next+10)
	nodes = 0
	require.NoError(t, v1CollectMap(f.ctx, f.keeper.V1.Fenwick, func(_ collections.Triple[types.AddrKey, uint64, uint32], _ types.WorkerPeriodFenwickNodeState) error {
		nodes++
		return nil
	}))
	require.Zero(t, nodes)
	live, err = f.keeper.v1PeriodCountersLive(f.ctx, worker, 0)
	require.NoError(t, err)
	require.False(t, live)
	_, err = f.keeper.V1.WorkerFloor.Get(f.ctx, v1ActorPeriodKey(worker, 0))
	require.True(t, errIsNotFound(err))
}
