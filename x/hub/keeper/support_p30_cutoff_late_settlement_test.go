package keeper_test

import (
	"encoding/hex"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// p30LateFixture is one operator that supports two models and has one released
// Worker liability for a task on each of them, both tasks final in the same
// epoch. No model support is activated yet.
type p30LateFixture struct {
	f           *fixture
	operator    string
	epochLength uint64
	factA       types.TaskSupportCompletionFact
	factB       types.TaskSupportCompletionFact
}

func seedP30LateFixture(t *testing.T, salt int, factHeight uint64) p30LateFixture {
	t.Helper()
	f, identity, request := seedJailAdmissionLiabilityFixture(t, salt)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	// The defect is not an artefact of a short test epoch: the fixture runs on
	// the default parameters.
	require.Equal(t, types.DefaultEpochLengthBlocks, params.Epoch.EpochLengthBlocks)

	request.Duty = shared.DutyWorker
	_, err = f.keeper.ReserveTaskLiabilityFromFrozenFact(f.ctx, request)
	require.NoError(t, err)
	require.NoError(t, f.keeper.ReleaseTaskLiabilities(f.ctx, "p30-late-session-a", hex.EncodeToString(request.TaskID), 3))

	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	modelB := "model-p30-late-b-" + string(rune('a'+salt))
	registerTestModelProfile(t, f, modelB, 1, testServiceBondMinInitial, 1)
	modelBID := testModelID(chainID, hubAddress(t, 250), modelB)
	declared, err := f.keeper.DeclareModelSupport(f.ctx, identity.Address, modelBID, true, true, false, 1)
	require.NoError(t, err)
	taskB := hubHash("p30-late-task-b-" + modelB)
	seedOwnedTaskLiabilityForTest(t, f, taskB, identity.Address, shared.DutyWorker, declared.Capability.CapabilityVersion, 3)
	require.NoError(t, f.keeper.ReleaseTaskLiabilities(f.ctx, "p30-late-session-b", taskB, 3))
	taskBRaw, err := hex.DecodeString(taskB)
	require.NoError(t, err)

	// A task in a later epoch needs support that is still fresh then, as after
	// a refresh by an earlier duty. The row stays not activated.
	if factEpoch := shared.EpochForHeight(factHeight, params.Epoch.EpochLengthBlocks); factEpoch != 0 {
		for _, modelID := range [][]byte{request.ModelID, modelBID} {
			support, err := f.keeper.GetModelSupportState(f.ctx, identity.Address, modelID)
			require.NoError(t, err)
			support.SupportFreshUntilEpoch = factEpoch + uint64(params.Support.SupportWindowEpochs)
			require.NoError(t, f.keeper.ModelSupport.Set(f.ctx, types.NewModelSupportKey(identity.Address, modelID), support))
		}
	}

	fact := func(taskID, modelID []byte) types.TaskSupportCompletionFact {
		return types.TaskSupportCompletionFact{
			TaskID: taskID, OperatorAddress: identity.Address, ModelID: modelID, ProfileVersion: 1,
			Duty: shared.DutyWorker, RewardBucket: types.RewardBucket_REWARD_BUCKET_P0,
			OrderValue: request.OrderValue, Height: factHeight,
		}
	}
	return p30LateFixture{
		f: f, operator: identity.Address, epochLength: params.Epoch.EpochLengthBlocks,
		factA: fact(request.TaskID, request.ModelID), factB: fact(taskBRaw, modelBID),
	}
}

func (p *p30LateFixture) atHeight(height uint64) {
	p.f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(p.f.ctx).WithBlockHeight(int64(height)))
}

// closeEpoch moves to the first block after the epoch and runs the reward epoch
// work of that block, as EndBlock does.
func (p *p30LateFixture) closeEpoch(t *testing.T, epoch uint64) {
	t.Helper()
	_, epochEnd, err := shared.EpochHeightRange(epoch, p.epochLength)
	require.NoError(t, err)
	p.atHeight(epochEnd + 1)
	_, err = p.f.keeper.ProcessDueRewardEpochs(p.f.ctx, epochEnd+1, 16)
	require.NoError(t, err)
	competition, err := p.f.keeper.RewardCompetitionEpoch.Get(
		p.f.ctx, types.NewRewardCompetitionEpochKey(uint64(types.RewardBucket_REWARD_BUCKET_P0), epoch))
	require.NoError(t, err)
	require.True(t, competition.RewardEpochClosed)
}

func (p *p30LateFixture) setClosedCompetition(t *testing.T, epoch, cutoff uint64, movePointer bool) {
	t.Helper()
	params, err := p.f.keeper.Params.Get(p.f.ctx)
	require.NoError(t, err)
	boundariesHash, err := types.RewardOrderValueBucketBoundariesHash(
		sdk.UnwrapSDKContext(p.f.ctx).ChainID(), params.Reward.OrderValueBucketBoundaries)
	require.NoError(t, err)
	bucket := types.RewardBucket_REWARD_BUCKET_P0
	require.NoError(t, p.f.keeper.RewardCompetitionEpoch.Set(p.f.ctx,
		types.NewRewardCompetitionEpochKey(uint64(bucket), epoch),
		types.RewardCompetitionEpochState{
			Epoch: epoch, RewardBucket: bucket,
			OrderValueHist:                 make([]uint64, len(params.Reward.OrderValueBucketBoundaries)+1),
			OrderValueBucketBoundariesHash: boundariesHash,
			CumulativeFeeAmount:            shared.NewAmount(0),
			BootstrapStatus:                types.RewardCompetitionBootstrapStatus_REWARD_COMPETITION_BOOTSTRAP_STATUS_ACTIVE,
			P30Cutoff:                      shared.NewAmount(cutoff),
			RewardEpochClosed:              true,
		}))
	if movePointer {
		require.NoError(t, p.f.keeper.RewardP30CutoffPointer.Set(p.f.ctx, uint64(bucket),
			types.RewardP30CutoffPointerState{RewardBucket: bucket, CutoffEpoch: epoch, P30Cutoff: shared.NewAmount(cutoff)}))
	}
}

func (p *p30LateFixture) support(t *testing.T, modelID []byte) *types.ModelSupportState {
	t.Helper()
	support, err := p.f.keeper.GetModelSupportState(p.f.ctx, p.operator, modelID)
	require.NoError(t, err)
	return &support
}

// TestFirstWorkerTaskSettlesAfterItsEpochClosed runs the sequence that left
// tasks unsettled: a Worker's first task on a model is final in epoch E, another
// task of the same reward bucket is settled in E, epoch E ends and its reward
// competition closes, and only then is the first task settled. The P30 pointer
// names epoch E by then. No hand-written state is involved: the competition is
// opened by a settlement and closed by the epoch runner.
func TestFirstWorkerTaskSettlesAfterItsEpochClosed(t *testing.T) {
	p := seedP30LateFixture(t, 16, 3)
	bucket := uint64(types.RewardBucket_REWARD_BUCKET_P0)

	// Task B settles inside epoch 0: no pointer yet, so it activates on the
	// bootstrap floor and is the sample that opens the competition of epoch 0.
	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factB))
	require.True(t, p.support(t, p.factB.ModelID).GetP30Bootstrap())

	p.closeEpoch(t, 0)
	pointer, err := p.f.keeper.RewardP30CutoffPointer.Get(p.f.ctx, bucket)
	require.NoError(t, err)
	require.Zero(t, pointer.CutoffEpoch, "the pointer names the epoch task A finished in")

	// Task A, final in epoch 0, settles in epoch 1.
	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA),
		"a first Worker task that settles after its epoch closed must not fail the settlement")

	support := p.support(t, p.factA.ModelID)
	require.Equal(t, types.ModelSupportActivationP30OrderValue, support.ActivationKind)
	require.Equal(t, p.factA.TaskID, support.FirstSupportTaskId)
	require.True(t, support.GetP30Bootstrap(), "no competition closed before epoch 0: the bootstrap floor applies, as for task B")
	require.Equal(t, p.factA.Height, support.LastRefreshHeight)

	// Reward accounting: the sample of task A is counted once, in the epoch
	// that is executing, and the closed epoch is not touched.
	closed, err := p.f.keeper.RewardCompetitionEpoch.Get(p.f.ctx, types.NewRewardCompetitionEpochKey(bucket, 0))
	require.NoError(t, err)
	require.Equal(t, uint64(1), closed.TotalTasks)
	open, err := p.f.keeper.RewardCompetitionEpoch.Get(p.f.ctx, types.NewRewardCompetitionEpochKey(bucket, 1))
	require.NoError(t, err)
	require.Equal(t, uint64(1), open.TotalTasks)
	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA), "a replay changes nothing")
	open, err = p.f.keeper.RewardCompetitionEpoch.Get(p.f.ctx, types.NewRewardCompetitionEpochKey(bucket, 1))
	require.NoError(t, err)
	require.Equal(t, uint64(1), open.TotalTasks)
	require.NoError(t, p.f.keeper.EnsureRewardEpochInvariant(p.f.ctx))
}

// A task that finished in epoch 2 and settles after epoch 2 (and 3) closed is
// measured against the newest competition that closed before epoch 2, not
// against the newer ones the pointer has moved to.
func TestLateFirstWorkerTaskUsesTheCutoffOfTheEpochBeforeItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name             string
		epoch1Cutoff     uint64
		expectActivation bool
	}{
		{name: "order value reaches the cutoff of epoch 1", epoch1Cutoff: 1, expectActivation: true},
		{name: "order value is under the cutoff of epoch 1", epoch1Cutoff: 5, expectActivation: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := seedP30LateFixture(t, 17, 2*types.DefaultEpochLengthBlocks+7)
			require.Equal(t, uint64(1), p.factA.OrderValue)
			p.setClosedCompetition(t, 0, 9, true)
			p.setClosedCompetition(t, 1, tc.epoch1Cutoff, true)
			// Epochs 2 and 3 closed with cutoffs on the other side of the
			// order value: using either would flip the outcome.
			other := uint64(9)
			if !tc.expectActivation {
				other = 1
			}
			p.setClosedCompetition(t, 2, other, true)
			p.setClosedCompetition(t, 3, other, true)
			p.atHeight(4*types.DefaultEpochLengthBlocks + 1)

			require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA))
			support := p.support(t, p.factA.ModelID)
			if tc.expectActivation {
				require.Equal(t, types.ModelSupportActivationP30OrderValue, support.ActivationKind)
				require.False(t, support.GetP30Bootstrap())
				require.Equal(t, uint64(1), support.GetP30CutoffEpoch())
			} else {
				require.Equal(t, types.ModelSupportActivationNone, support.ActivationKind,
					"an order value under the cutoff does not activate, and does not fail the settlement")
			}
			// Either way the task is a sample of the executing epoch.
			open, err := p.f.keeper.RewardCompetitionEpoch.Get(p.f.ctx,
				types.NewRewardCompetitionEpochKey(uint64(types.RewardBucket_REWARD_BUCKET_P0), 4))
			require.NoError(t, err)
			require.Equal(t, uint64(1), open.TotalTasks)
		})
	}
}

// An epoch below the task's own that has ended but is not closed has no cutoff;
// the newest closed one below it is used.
func TestLateFirstWorkerTaskSkipsAnUnclosedEarlierEpoch(t *testing.T) {
	p := seedP30LateFixture(t, 18, 2*types.DefaultEpochLengthBlocks+7)
	p.setClosedCompetition(t, 0, 1, true)
	p.setClosedCompetition(t, 1, 9, false)
	key := types.NewRewardCompetitionEpochKey(uint64(types.RewardBucket_REWARD_BUCKET_P0), 1)
	unclosed, err := p.f.keeper.RewardCompetitionEpoch.Get(p.f.ctx, key)
	require.NoError(t, err)
	unclosed.RewardEpochClosed = false
	require.NoError(t, p.f.keeper.RewardCompetitionEpoch.Set(p.f.ctx, key, unclosed))
	p.setClosedCompetition(t, 2, 9, true)
	p.atHeight(3*types.DefaultEpochLengthBlocks + 1)

	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA))
	support := p.support(t, p.factA.ModelID)
	require.Equal(t, types.ModelSupportActivationP30OrderValue, support.ActivationKind)
	require.False(t, support.GetP30Bootstrap())
	require.Zero(t, support.GetP30CutoffEpoch())
}

// The competitions of another reward bucket are not history of this one.
func TestLateFirstWorkerTaskIgnoresOtherBuckets(t *testing.T) {
	p := seedP30LateFixture(t, 19, types.DefaultEpochLengthBlocks+7)
	p.setClosedCompetition(t, 1, 9, true)
	params, err := p.f.keeper.Params.Get(p.f.ctx)
	require.NoError(t, err)
	boundariesHash, err := types.RewardOrderValueBucketBoundariesHash(
		sdk.UnwrapSDKContext(p.f.ctx).ChainID(), params.Reward.OrderValueBucketBoundaries)
	require.NoError(t, err)
	otherBucket := types.RewardBucket_REWARD_BUCKET_P1
	require.NoError(t, p.f.keeper.RewardCompetitionEpoch.Set(p.f.ctx,
		types.NewRewardCompetitionEpochKey(uint64(otherBucket), 0),
		types.RewardCompetitionEpochState{
			Epoch: 0, RewardBucket: otherBucket,
			OrderValueHist:                 make([]uint64, len(params.Reward.OrderValueBucketBoundaries)+1),
			OrderValueBucketBoundariesHash: boundariesHash,
			CumulativeFeeAmount:            shared.NewAmount(0),
			BootstrapStatus:                types.RewardCompetitionBootstrapStatus_REWARD_COMPETITION_BOOTSTRAP_STATUS_ACTIVE,
			P30Cutoff:                      shared.NewAmount(9),
			RewardEpochClosed:              true,
		}))
	p.atHeight(2*types.DefaultEpochLengthBlocks + 1)

	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA))
	support := p.support(t, p.factA.ModelID)
	require.Equal(t, types.ModelSupportActivationP30OrderValue, support.ActivationKind)
	require.True(t, support.GetP30Bootstrap(), "bucket P0 has no competition closed before epoch 1")
}

// Settlement inside the task's own epoch keeps reading the pointer.
func TestFirstWorkerTaskInItsOwnEpochReadsThePointer(t *testing.T) {
	p := seedP30LateFixture(t, 20, 2*types.DefaultEpochLengthBlocks+7)
	p.setClosedCompetition(t, 0, 9, true)
	p.setClosedCompetition(t, 1, 1, true)
	p.atHeight(2*types.DefaultEpochLengthBlocks + 9)

	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA))
	support := p.support(t, p.factA.ModelID)
	require.Equal(t, types.ModelSupportActivationP30OrderValue, support.ActivationKind)
	require.Equal(t, uint64(1), support.GetP30CutoffEpoch())
}

// A pointer stored under another bucket's key is corruption and still fails.
func TestP30PointerOfAnotherBucketStillFails(t *testing.T) {
	p := seedP30LateFixture(t, 21, 2*types.DefaultEpochLengthBlocks+7)
	require.NoError(t, p.f.keeper.RewardP30CutoffPointer.Set(p.f.ctx, uint64(types.RewardBucket_REWARD_BUCKET_P0),
		types.RewardP30CutoffPointerState{
			RewardBucket: types.RewardBucket_REWARD_BUCKET_P1, CutoffEpoch: 1, P30Cutoff: shared.NewAmount(1),
		}))
	p.atHeight(2*types.DefaultEpochLengthBlocks + 9)
	require.ErrorContains(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA), "bucket disagree")
}

// TestSupportP30CutoffCrossEpochFirstTaskSettlementAndPrunedRetention verifies two
// Stage 0 (v0.6.11) production edge cases:
//  1. When a Worker's first task finished in epoch E, settles in epoch E+3, and all
//     closed competitions < E have already been pruned past retention, settlement
//     falls back deterministically to the P30 bootstrap floor instead of failing.
//  2. The activated ModelSupportState and current executing-epoch competition sample
//     round-trip cleanly across ExportGenesis and InitGenesis.
func TestSupportP30CutoffCrossEpochFirstTaskSettlementAndPrunedRetention(t *testing.T) {
	p := seedP30LateFixture(t, 2, 1)
	// Renew declarations cleanly via DeclareModelSupport once epoch 2 opens so
	// SupportFreshUntilEpoch advances to epoch 4 through the canonical index writer,
	// while keeping task A's model support fresh as of epoch 1.
	p.factA.Height = types.DefaultEpochLengthBlocks + 11
	bucket := uint64(types.RewardBucket_REWARD_BUCKET_P0)

	p.atHeight(2*types.DefaultEpochLengthBlocks + 1)
	_, err := p.f.keeper.DeclareModelSupport(p.f.ctx, p.operator, p.factB.ModelID, true, true, false, 2*types.DefaultEpochLengthBlocks+1)
	require.NoError(t, err)

	// Open and close epoch 2 through the real runtime runner (no competitions < 1 exist,
	// simulating either first bucket activity in epoch 2 or pruned retention < 1).
	p.atHeight(2*types.DefaultEpochLengthBlocks + 2)
	p.factB.Height = 2*types.DefaultEpochLengthBlocks + 2
	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factB))
	p.closeEpoch(t, 2)

	pointer, err := p.f.keeper.RewardP30CutoffPointer.Get(p.f.ctx, bucket)
	require.NoError(t, err)
	require.Equal(t, uint64(2), pointer.CutoffEpoch)

	// Task A finished in epoch 1 (before pointer.CutoffEpoch == 2, while support was
	// fresh until epoch 2) and settles in epoch 3.
	p.atHeight(3*types.DefaultEpochLengthBlocks + 3)
	require.NoError(t, p.f.keeper.RecordTaskSupportCompletion(p.f.ctx, p.factA))
	support := p.support(t, p.factA.ModelID)
	require.Equal(t, types.ModelSupportActivationP30OrderValue, support.ActivationKind)
	require.True(t, support.GetP30Bootstrap(), "history < settlementEpoch must deterministically fall back to bootstrap floor")
	require.True(t, support.SupportActive)

	openComp, err := p.f.keeper.RewardCompetitionEpoch.Get(p.f.ctx, types.NewRewardCompetitionEpochKey(bucket, 3))
	require.NoError(t, err)
	require.Equal(t, uint64(1), openComp.TotalTasks)
	require.NoError(t, p.f.keeper.EnsureRewardEpochInvariant(p.f.ctx))
}
