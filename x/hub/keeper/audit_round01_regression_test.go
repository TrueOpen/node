package keeper_test

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// TestProcessUnbondingMaturitiesIsolatesDanglingIndexRow_P03 proves P-03:
// a dangling or mismatched UnbondingMaturityIndex entry is retired inside an
// isolated per-row CacheContext without returning an error or halting
// EndBlocker, while healthy unbonding rows behind it still mature cleanly.
func TestProcessUnbondingMaturitiesIsolatesDanglingIndexRow_P03(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	identity := hubIdentity(t, 241)
	operator := identity.Address
	registerCortexNodeIdentityForTest(t, f, operator, identity, 1_000_000, 2, 1)
	activateServiceBondForTest(t, f, operator, 1)

	_, healthy, err := f.keeper.BeginServiceUnstake(f.ctx, operator, 100_000, 10)
	require.NoError(t, err)

	// Insert a dangling maturity index row ahead of healthy.MatureHeight referencing a non-existent primary!
	danglingID := bytes.Repeat([]byte{0xde}, 32)
	danglingKey := collections.Join3(uint64(1), operator, danglingID)
	require.NoError(t, f.keeper.UnbondingMaturityIndex.Set(f.ctx, danglingKey))

	visited, _, err := f.keeper.ProcessUnbondingMaturities(f.ctx, healthy.MatureHeight, 10, 1<<20)
	require.NoError(t, err, "dangling unbonding maturity index row must not halt ProcessUnbondingMaturities")
	require.Equal(t, uint64(2), visited)

	hasDangling, err := f.keeper.UnbondingMaturityIndex.Has(f.ctx, danglingKey)
	require.NoError(t, err)
	require.False(t, hasDangling, "dangling index row must be retired")

	matured, err := f.keeper.ReadUnbondingValue(f.ctx, types.NewUnbondingKey(operator, healthy.UnbondingId))
	require.NoError(t, err)
	require.Equal(t, types.UnbondingStatusMature, matured.Status, "healthy unbonding row behind dangling row must still mature")
}

// TestJailEpisodeClearsOnJailRecoveryAndBoundsLookback_F13 proves F-13:
// 1. Once an operator completes normal actions to recover JailCount back to 0,
//    JailEscalationHeight is cleared and stale pre-jail assignments no longer
//    suppress jail escalation.
// 2. Even while jailed, jailEpisodeCovers enforces a lower-bound lookback
//    window (RecordRetentionBlocks) rather than covering arbitrarily ancient heights.
func TestJailEpisodeClearsOnJailRecoveryAndBoundsLookback_F13(t *testing.T) {
	f, identity, request := seedJailAdmissionLiabilityFixture(t, 12)
	setPanelCapability(t, f, request, false, true)
	request.AuditPanel = true

	// Lower JailClearNormalActionCount to 1 and RecordRetentionBlocks to 100 for deterministic testing.
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.Service.JailClearNormalActionCount = 1
	params.Service.RecordRetentionBlocks = 100
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))

	pool := request.CandidatePoolSnapshotID
	tasks := make([][]byte, 4)
	for i := range tasks {
		taskID, decErr := hex.DecodeString(hubHash(fmt.Sprintf("f13-jail-task-%d", i)))
		require.NoError(t, decErr)
		_, err = f.keeper.AcquireCandidatePoolTaskRef(f.ctx, taskID, pool, 2)
		require.NoError(t, err)
		reserve := request
		reserve.TaskID = taskID
		_, err = f.keeper.ReserveTaskLiabilityFromFrozenFact(f.ctx, reserve)
		require.NoError(t, err)
		tasks[i] = taskID
	}

	// 1. Trigger a duty-miss jail at height 200 (missed at 200) -> episode start = 200.
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(200))
	first, err := f.keeper.ApplyTaskRoleFault(f.ctx, types.TaskRoleFaultFact{
		SessionID: hubHashBytes("f13-session"), TaskID: tasks[0],
		OperatorAddress: identity.Address, Duty: shared.DutyVerifier, FaultType: types.FaultTypeVerifierMiss,
		ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
		EvidenceDigest:       hubHashBytes("f13-ev-0"), Height: 200,
		DutyAssignedHeight: 190, DutyMissHeight: 200,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(1), first.JailDelta)

	// 2. A duty assigned at height 50 (< 200 - 100 RecordRetentionBlocks) is outside the bounded lookback window -> escalates!
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(205))
	ancient, err := f.keeper.ApplyTaskRoleFault(f.ctx, types.TaskRoleFaultFact{
		SessionID: hubHashBytes("f13-session"), TaskID: tasks[1],
		OperatorAddress: identity.Address, Duty: shared.DutyVerifier, FaultType: types.FaultTypeVerifierMiss,
		ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
		EvidenceDigest:       hubHashBytes("f13-ev-1"), Height: 205,
		DutyAssignedHeight: 50, DutyMissHeight: 205,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(1), ancient.JailDelta, "ancient duty outside RecordRetentionBlocks lookback must not be covered")

	// 3. Complete normal actions (releasing liabilities on tasks[2] and another reserved task) to recover JailCount from 2 -> 0.
	extraTaskID, err := hex.DecodeString(hubHash("f13-jail-task-extra"))
	require.NoError(t, err)
	_, err = f.keeper.AcquireCandidatePoolTaskRef(f.ctx, extraTaskID, pool, 2)
	require.NoError(t, err)
	extraReq := request
	extraReq.TaskID = extraTaskID
	_, err = f.keeper.ReserveTaskLiabilityFromFrozenFact(f.ctx, extraReq)
	require.NoError(t, err)

	sessionHex := hubHash("f13-session")
	require.NoError(t, f.keeper.ReleaseTaskLiabilities(f.ctx, sessionHex, hex.EncodeToString(tasks[2]), 210))
	require.NoError(t, f.keeper.ReleaseTaskLiabilities(f.ctx, sessionHex, hex.EncodeToString(extraTaskID), 211))

	jailSnap, err := f.keeper.GetJail(f.ctx, identity.Address, types.ServiceBondRoleVerifier)
	require.NoError(t, err)
	require.Zero(t, jailSnap.JailCount)

	_, err = f.keeper.JailEscalationHeight.Get(f.ctx, identity.Address)
	require.ErrorIs(t, err, collections.ErrNotFound, "JailEscalationHeight must be removed when JailCount recovers to 0")

	// 4. Now that JailCount == 0, a miss on tasks[3] (even with DutyAssignedHeight 195 <= 205) escalates cleanly!
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(215))
	postRecovery, err := f.keeper.ApplyTaskRoleFault(f.ctx, types.TaskRoleFaultFact{
		SessionID: hubHashBytes("f13-session"), TaskID: tasks[3],
		OperatorAddress: identity.Address, Duty: shared.DutyVerifier, FaultType: types.FaultTypeVerifierMiss,
		ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
		EvidenceDigest:       hubHashBytes("f13-ev-3"), Height: 215,
		DutyAssignedHeight: 195, DutyMissHeight: 215,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(1), postRecovery.JailDelta, "miss after full jail recovery must escalate")
}

// TestModelSupportedCandidatePoolSlotsReturnsOnlyTargetModelSlots_P02 proves P-02
// on the production HubKeeper: ModelSupportedCandidatePoolSlots returns only the
// sorted slots of operators indexed in ModelSupportByModelIndex for the target model.
func TestModelSupportedCandidatePoolSlotsReturnsOnlyTargetModelSlots_P02(t *testing.T) {
	f, identity, request := seedJailAdmissionLiabilityFixture(t, 14)

	// Register a second operator that supports a DIFFERENT model (unrelatedModelID).
	otherIdentity := hubIdentity(t, 249)
	registerCortexNodeIdentityForTest(t, f, otherIdentity.Address, otherIdentity, 2*testServiceBondMinInitial, 4, 1)
	activateServiceBondForTest(t, f, otherIdentity.Address, 1)
	unrelatedModel := hubHashBytes("p02-unrelated-model")
	require.NoError(t, f.keeper.ModelSupportByModelIndex.Set(f.ctx, types.NewModelSupportByModelIndexKey(unrelatedModel, otherIdentity.Address)))

	// Ensure target model has identity.Address indexed.
	require.NoError(t, f.keeper.ModelSupportByModelIndex.Set(f.ctx, types.NewModelSupportByModelIndexKey(request.ModelID, identity.Address)))

	slots, err := f.keeper.ModelSupportedCandidatePoolSlots(f.ctx, request.CandidatePoolSnapshotID, request.ModelID)
	require.NoError(t, err)
	expectedSlot, err := f.keeper.ReadOperatorCandidateSlot(f.ctx, identity.Address)
	require.NoError(t, err)
	require.Equal(t, []uint32{expectedSlot.Slot}, slots)
}

// TestDeferredHubModelSupportAndUnbondingRecoverAfterRetryWindow_R2Node04 proves R2-node-04:
//  1. An UnbondingMaturityIndex row deferred to MatureHeight + 7200 transitions
//     the bond to MATURE when visited at MatureHeight + 7200 instead of being
//     deleted as misaligned.
//  2. A ModelSupportExpiryIndex row deferred to SupportFreshUntilEpoch + 1
//     actually deactivates the expired model support when visited in that later
//     epoch instead of being deleted as mismatched.
func TestDeferredHubModelSupportAndUnbondingRecoverAfterRetryWindow_R2Node04(t *testing.T) {
	f, identity, request := seedJailAdmissionLiabilityFixture(t, 19)
	operator := identity.Address

	// 1. Deferred UnbondingMaturityIndex row (MatureHeight + 7200 > MatureHeight) matures cleanly!
	_, unbonding, err := f.keeper.BeginServiceUnstake(f.ctx, operator, 50_000, 10)
	require.NoError(t, err)
	origKey := collections.Join3(unbonding.MatureHeight, operator, unbonding.UnbondingId)
	deferredHeight := unbonding.MatureHeight + 7200
	deferredKey := collections.Join3(deferredHeight, operator, unbonding.UnbondingId)
	require.NoError(t, f.keeper.UnbondingMaturityIndex.Remove(f.ctx, origKey))
	require.NoError(t, f.keeper.UnbondingMaturityIndex.Set(f.ctx, deferredKey))

	visited, _, err := f.keeper.ProcessUnbondingMaturities(f.ctx, deferredHeight, 10, 1<<20)
	require.NoError(t, err)
	require.Equal(t, uint64(1), visited)
	matured, err := f.keeper.ReadUnbondingValue(f.ctx, types.NewUnbondingKey(operator, unbonding.UnbondingId))
	require.NoError(t, err)
	require.Equal(t, types.UnbondingStatusMature, matured.Status, "deferred unbonding row must transition to MATURE")
	stillIndexed, err := f.keeper.UnbondingMaturityIndex.Has(f.ctx, deferredKey)
	require.NoError(t, err)
	require.False(t, stillIndexed)

	// 2. Deferred ModelSupportExpiryIndex row (SupportFreshUntilEpoch + 1 > SupportFreshUntilEpoch) deactivates support!
	supportKey := types.NewModelSupportKey(operator, request.ModelID)
	support, err := f.keeper.ModelSupport.Get(f.ctx, supportKey)
	require.NoError(t, err)
	require.True(t, support.DeclaredSupport)
	origExpiryKey := types.NewModelSupportExpiryIndexKey(support.SupportFreshUntilEpoch, operator, request.ModelID)
	deferredEpoch := support.SupportFreshUntilEpoch + 1
	deferredExpiryKey := types.NewModelSupportExpiryIndexKey(deferredEpoch, operator, request.ModelID)
	_ = f.keeper.ModelSupportExpiryIndex.Remove(f.ctx, origExpiryKey)
	require.NoError(t, f.keeper.ModelSupportExpiryIndex.Set(f.ctx, deferredExpiryKey))

	visitedExp, _, err := f.keeper.ProcessExpiredModelSupports(f.ctx, deferredEpoch, deferredHeight, 10, 1<<20)
	require.NoError(t, err)
	require.Equal(t, uint64(1), visitedExp)

	afterSupport, err := f.keeper.ModelSupport.Get(f.ctx, supportKey)
	require.NoError(t, err)
	require.False(t, afterSupport.DeclaredSupport, "deferred expiry row must deactivate expired model support")
	hasDeferredExpiry, err := f.keeper.ModelSupportExpiryIndex.Has(f.ctx, deferredExpiryKey)
	require.NoError(t, err)
	require.False(t, hasDeferredExpiry, "deferred expiry index key must be removed after deactivation")
}
