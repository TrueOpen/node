package keeper_test

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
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

// TestHubEndBlockRowIsolationStepErrorEventAndCircuitBreaker_R3Node02 proves R3-node-02:
//  1. A failing row in a money/parameter queue (ProcessParameterBucketActivations)
//     does NOT roll back healthy sibling rows due in the same block;
//  2. EndBlocker increments EndBlockStepFailures[step] and emits
//     EventTypeHubEndBlockStepError ("hub_endblock_step_error");
//  3. Once the failing row is fixed/removed, EndBlocker resets the counter to 0;
//  4. Reaching MaxConsecutiveHubEndBlockStepFailures consecutive failures halts
//     EndBlocker loudly instead of silently freezing a subsystem forever.
func TestHubEndBlockRowIsolationStepErrorEventAndCircuitBreaker_R3Node02(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))

	kind := shared.BucketKind_BUCKET_KIND_TIMEOUT
	healthyKey := "r3-healthy-timeout-bucket"
	badKey := "r3-corrupt-timeout-bucket"
	baseSdkCtx := sdk.UnwrapSDKContext(f.ctx)
	chainID := baseSdkCtx.ChainID()
	entriesV1 := []types.TimeoutBucketEntryV1{{UpperWorkUnitsInclusive: math.MaxUint64, TimeoutBlocks: 20}}
	_, encSize1, err := types.CanonicalTimeoutBucketEntries(entriesV1)
	require.NoError(t, err)
	v1State := types.ParameterBucketVersionState{
		BucketKind: kind, BucketKey: healthyKey, Version: 1, SchemaVersion: types.ParameterBucketSchemaVersionV1,
		TimeoutEntries: types.TimeoutBucketEntriesV1{Entries: entriesV1}, EntryCount: 1, EncodedSizeBytes: encSize1,
		CreatedHeight: 1, EffectiveHeight: 1,
	}
	v1Hash, err := types.ParameterBucketContentHash(chainID, v1State)
	require.NoError(t, err)
	v1State.ContentHash = v1Hash

	entriesV2 := []types.TimeoutBucketEntryV1{{UpperWorkUnitsInclusive: math.MaxUint64, TimeoutBlocks: 30}}
	_, encSize2, err := types.CanonicalTimeoutBucketEntries(entriesV2)
	require.NoError(t, err)
	v2State := types.ParameterBucketVersionState{
		BucketKind: kind, BucketKey: healthyKey, Version: 2, SchemaVersion: types.ParameterBucketSchemaVersionV1,
		TimeoutEntries: types.TimeoutBucketEntriesV1{Entries: entriesV2}, EntryCount: 1, EncodedSizeBytes: encSize2,
		CreatedHeight: 5, EffectiveHeight: 10,
	}
	v2Hash, err := types.ParameterBucketContentHash(chainID, v2State)
	require.NoError(t, err)
	v2State.ContentHash = v2Hash

	// Seed healthy bucket v1 (active) -> v2 (pending effective at height 10).
	require.NoError(t, f.keeper.ParameterBucketVersion.Set(f.ctx, types.NewParameterBucketVersionKey(kind, healthyKey, 1), v1State))
	require.NoError(t, f.keeper.ParameterBucketVersion.Set(f.ctx, types.NewParameterBucketVersionKey(kind, healthyKey, 2), v2State))
	require.NoError(t, f.keeper.ParameterBucketCurrentPointer.Set(f.ctx, types.NewParameterBucketPointerKey(kind, healthyKey), types.ParameterBucketCurrentPointerState{
		BucketKind: kind, BucketKey: healthyKey, CurrentVersion: 1, CurrentContentHash: v1Hash,
	}))
	require.NoError(t, f.keeper.ParameterBucketPendingPointer.Set(f.ctx, types.NewParameterBucketPointerKey(kind, healthyKey), types.ParameterBucketPendingPointerState{
		BucketKind: kind, BucketKey: healthyKey, PendingVersion: 2, PendingContentHash: v2Hash, EffectiveHeight: 10,
	}))
	healthyIdx := types.NewParameterBucketEffectiveIndexKey(10, kind, healthyKey, 2)
	require.NoError(t, f.keeper.ParameterBucketEffectiveIndex.Set(f.ctx, healthyIdx))

	// Seed a bad sibling row sorting BEFORE healthyKey ("r3-corrupt..." < "r3-healthy...")
	// whose PendingPointer version mismatches the index key!
	require.NoError(t, f.keeper.ParameterBucketPendingPointer.Set(f.ctx, types.NewParameterBucketPointerKey(kind, badKey), types.ParameterBucketPendingPointerState{
		BucketKind: kind, BucketKey: badKey, PendingVersion: 99, PendingContentHash: v2Hash, EffectiveHeight: 10,
	}))
	badIdx := types.NewParameterBucketEffectiveIndexKey(10, kind, badKey, 2)
	require.NoError(t, f.keeper.ParameterBucketEffectiveIndex.Set(f.ctx, badIdx))

	ctx10 := baseSdkCtx.WithBlockHeight(10).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlocker(ctx10))

	// 1. Healthy sibling bucket MUST have activated to version 2 despite badKey failing ahead of it!
	curHealthy, err := f.keeper.ParameterBucketCurrentPointer.Get(ctx10, types.NewParameterBucketPointerKey(kind, healthyKey))
	require.NoError(t, err)
	require.Equal(t, uint64(2), curHealthy.CurrentVersion, "healthy sibling row must commit even when an earlier row in the same step fails")
	hasHealthyIdx, err := f.keeper.ParameterBucketEffectiveIndex.Has(ctx10, healthyIdx)
	require.NoError(t, err)
	require.False(t, hasHealthyIdx)

	// 2. Persisted failure counter == 1 and hub_endblock_step_error event emitted!
	count10, err := f.keeper.GetEndBlockStepConsecutiveFailures(ctx10, "parameter_bucket_activations")
	require.NoError(t, err)
	require.Equal(t, uint64(1), count10)

	var foundStepEvent bool
	for _, ev := range ctx10.EventManager().Events() {
		if ev.Type == hubkeeper.EventTypeHubEndBlockStepError {
			foundStepEvent = true
			attrs := make(map[string]string, len(ev.Attributes))
			for _, a := range ev.Attributes {
				attrs[a.Key] = a.Value
			}
			require.Equal(t, "parameter_bucket_activations", attrs["step"])
			require.Equal(t, "1", attrs["consecutive_failures"])
			require.Equal(t, "10", attrs["height"])
			require.NotEmpty(t, attrs["error"])
		}
	}
	require.True(t, foundStepEvent, "EndBlocker must emit hub_endblock_step_error")

	// 3. Remove the bad pending pointer so height 11 recovers and clears the counter to 0!
	require.NoError(t, f.keeper.ParameterBucketPendingPointer.Remove(ctx10, types.NewParameterBucketPointerKey(kind, badKey)))
	ctx11 := baseSdkCtx.WithBlockHeight(11).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlocker(ctx11))
	count11, err := f.keeper.GetEndBlockStepConsecutiveFailures(ctx11, "parameter_bucket_activations")
	require.NoError(t, err)
	require.Zero(t, count11, "consecutive failure counter must clear to 0 once step succeeds")

	// 4. Re-introduce bad row and prove EndBlocker halts loudly on block #MaxConsecutiveHubEndBlockStepFailures!
	require.NoError(t, f.keeper.ParameterBucketPendingPointer.Set(ctx11, types.NewParameterBucketPointerKey(kind, badKey), types.ParameterBucketPendingPointerState{
		BucketKind: kind, BucketKey: badKey, PendingVersion: 99, PendingContentHash: v2Hash, EffectiveHeight: 12,
	}))
	require.NoError(t, f.keeper.ParameterBucketEffectiveIndex.Set(ctx11, types.NewParameterBucketEffectiveIndexKey(12, kind, badKey, 2)))

	startH := int64(12)
	for i := uint64(1); i < hubkeeper.MaxConsecutiveHubEndBlockStepFailures; i++ {
		hCtx := baseSdkCtx.WithBlockHeight(startH + int64(i-1)).WithEventManager(sdk.NewEventManager())
		require.NoError(t, f.keeper.EndBlocker(hCtx))
		c, cErr := f.keeper.GetEndBlockStepConsecutiveFailures(hCtx, "parameter_bucket_activations")
		require.NoError(t, cErr)
		require.Equal(t, i, c)
	}
	haltHeight := startH + int64(hubkeeper.MaxConsecutiveHubEndBlockStepFailures-1)
	haltCtx := baseSdkCtx.WithBlockHeight(haltHeight).WithEventManager(sdk.NewEventManager())
	err = f.keeper.EndBlocker(haltCtx)
	require.Error(t, err, "EndBlocker must fail loudly once consecutive failures reach MaxConsecutiveHubEndBlockStepFailures")
	require.ErrorContains(t, err, "parameter_bucket_activations")
}

// TestServiceKeyRotationAndVrfActivationCancellationEventsAndAtomicity_R3Node03
// proves R3-node-03: failed due service-key rotations and VRF key activations at
// the epoch boundary atomically clear both their primary pending state and their
// activation index (preserving bidirectional invariants) and emit explicit
// cancellation events without rolling back healthy operators.
func TestServiceKeyRotationAndVrfActivationCancellationEventsAndAtomicity_R3Node03(t *testing.T) {
	f, healthyBuilder, healthyNext := rotationFixture(t)
	requestBuilderRotation(t, f, healthyBuilder, healthyNext)

	// Register a Cortex node, schedule a due rotation for height 240 via MsgServer,
	// then mark its service bond EXITED before epochEnd (height 239) so rotation fails!
	exitedOp, exitedNext := hubIdentity(t, 231), hubIdentity(t, 232)
	registerCortexNodeIdentityForTest(t, f, exitedOp.Address, exitedOp, 2*testServiceBondMinInitial, 2, 10)
	activateServiceBondForTest(t, f, exitedOp.Address, 10)
	rotProof := serviceKeyRotationProofBytes(
		sdk.UnwrapSDKContext(f.ctx).ChainID(),
		shared.ParticipantType_PARTICIPANT_TYPE_CORTEX,
		sdk.MustAccAddressFromBech32(exitedOp.Address).Bytes(),
		exitedNext.PubKey,
		1,
		2,
	)
	_, err := hubkeeper.NewMsgServerImpl(f.keeper).RotateServiceKey(f.ctx, &types.MsgRotateServiceKey{
		ParticipantType:                          shared.ParticipantType_PARTICIPANT_TYPE_CORTEX,
		OperatorAddress:                          exitedOp.Address,
		NewServicePubkey:                         exitedNext.PubKey,
		ExpectedCurrentServiceAuthorizationNonce: 1,
		NewServiceKeyProof:                       hubSign(t, exitedNext, rotProof),
	})
	require.NoError(t, err)
	// Replace exitedOp's activation index height (240 -> 120) so applySingleServiceKeyRotation
	// fails validation ("service key activation index does not match its fixed height") at epochEnd!
	require.NoError(t, f.keeper.ServiceKeyRotationActivationIndex.Remove(f.ctx, collections.Join3(uint64(240), int32(shared.ParticipantType_PARTICIPANT_TYPE_CORTEX), exitedOp.Address)))
	require.NoError(t, f.keeper.ServiceKeyRotationActivationIndex.Set(f.ctx, collections.Join3(uint64(120), int32(shared.ParticipantType_PARTICIPANT_TYPE_CORTEX), exitedOp.Address)))

	// Also seed a due VRF key activation at nextEpoch=2 with an invalid 1-byte pending pubkey
	// (so ValidateVrfKeyState fails on promotion), alongside a healthy VRF rotation!
	healthyVrfOp := hubAddress(t, 0x61)
	badVrfOp := hubAddress(t, 0x62)
	require.NoError(t, f.keeper.StoreVrfKey(f.ctx, types.VrfKeyState{
		ParticipantType:       validatorVrfRole,
		OperatorAddress:       healthyVrfOp,
		ActiveVrfPubkey:       vrfPubkey(0x11),
		ActiveFromEpoch:       1,
		XPendingVrfPubkey:     &types.VrfKeyState_PendingVrfPubkey{PendingVrfPubkey: vrfPubkey(0x12)},
		XPendingFromEpoch:     &types.VrfKeyState_PendingFromEpoch{PendingFromEpoch: 2},
		VrfAuthorizationNonce: 2,
	}))
	require.NoError(t, f.keeper.VrfKeyActivationIndex.Set(f.ctx, types.NewVrfKeyActivationKey(2, validatorVrfRole, healthyVrfOp)))

	require.NoError(t, f.keeper.StoreVrfKey(f.ctx, types.VrfKeyState{
		ParticipantType:       validatorVrfRole,
		OperatorAddress:       badVrfOp,
		ActiveVrfPubkey:       vrfPubkey(0x21),
		ActiveFromEpoch:       1,
		XPendingVrfPubkey:     &types.VrfKeyState_PendingVrfPubkey{PendingVrfPubkey: []byte{0x99}},
		XPendingFromEpoch:     &types.VrfKeyState_PendingFromEpoch{PendingFromEpoch: 2},
		VrfAuthorizationNonce: 2,
	}))
	require.NoError(t, f.keeper.VrfKeyActivationIndex.Set(f.ctx, types.NewVrfKeyActivationKey(2, validatorVrfRole, badVrfOp)))

	epochEndCtx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(239).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlocker(epochEndCtx))

	// Healthy builder service key rotation AND healthy VRF key rotation MUST succeed!
	builderAfter, err := f.keeper.GetBuilderState(epochEndCtx, healthyBuilder.Address)
	require.NoError(t, err)
	require.Equal(t, uint64(2), builderAfter.ServiceAuthorizationNonce)

	healthyVrfAfter, err := f.keeper.GetVrfKey(epochEndCtx, validatorVrfRole, healthyVrfOp)
	require.NoError(t, err)
	require.Equal(t, vrfPubkey(0x12), healthyVrfAfter.ActiveVrfPubkey)
	require.Nil(t, healthyVrfAfter.XPendingVrfPubkey)

	// Failed service key rotation & VRF activation MUST be atomically cancelled,
	// emit cancellation events, and satisfy both bidirectional index invariants!
	require.NoError(t, f.keeper.EnsureServiceKeyRotationInvariant(epochEndCtx))
	require.NoError(t, f.keeper.EnsureVrfKeyActivationIndexInvariant(epochEndCtx))

	badVrfAfter, err := f.keeper.GetVrfKey(epochEndCtx, validatorVrfRole, badVrfOp)
	require.NoError(t, err)
	require.Nil(t, badVrfAfter.XPendingVrfPubkey, "cancelled VRF rotation must clear XPendingVrfPubkey so operator is not permanently wedged")
	require.Nil(t, badVrfAfter.XPendingFromEpoch)

	var sawRotCancel, sawVrfCancel bool
	for _, ev := range epochEndCtx.EventManager().Events() {
		switch ev.Type {
		case hubkeeper.EventTypeServiceKeyRotationCancelled:
			sawRotCancel = true
		case hubkeeper.EventTypeVrfKeyActivationCancelled:
			sawVrfCancel = true
		}
	}
	require.True(t, sawRotCancel, "must emit service_key_rotation_cancelled")
	require.True(t, sawVrfCancel, "must emit vrf_key_activation_cancelled")
}

// TestServiceKeyRotationDoubleFailureDropsCorruptIndexAndAdvancesSiblingOperators_R4Node01
// proves R4-node-01: when an inconsistent pending service-key rotation (or VRF
// key activation) causes BOTH activation and pending-state cancellation to fail,
// EndBlocker drops only that operator's due activation index entry inside a
// dedicated CacheContext, emits EventTypeServiceKeyRotationIndexDropped /
// EventTypeVrfKeyActivationIndexDropped, and continues so every healthy sibling
// operator queued behind it activates cleanly in the same EndBlock.
func TestServiceKeyRotationDoubleFailureDropsCorruptIndexAndAdvancesSiblingOperators_R4Node01(t *testing.T) {
	f, firstBuilder, firstNext := rotationFixture(t)
	secondBuilder, secondNext := hubIdentity(t, 235), hubIdentity(t, 236)
	registerBuilderIdentityForTest(t, f, secondBuilder, 10)

	// Order opA < opB by raw address bytes so opA is guaranteed to be visited
	// BEFORE opB in ServiceKeyRotationActivationIndex at EffectiveHeight=240.
	opA, opANext := firstBuilder, firstNext
	opB, opBNext := secondBuilder, secondNext
	if bytes.Compare(
		sdk.MustAccAddressFromBech32(opA.Address).Bytes(),
		sdk.MustAccAddressFromBech32(opB.Address).Bytes(),
	) > 0 {
		opA, opANext, opB, opBNext = opB, opBNext, opA, opANext
	}

	requestBuilderRotation(t, f, opA, opANext)
	requestBuilderRotation(t, f, opB, opBNext)

	// Corrupt opA's PendingServiceAddressIndex so BOTH applySingleServiceKeyRotation
	// and cancelFailedServiceKeyRotation fail on opA!
	require.NoError(t, f.keeper.PendingServiceAddressIndex.Remove(f.ctx, opANext.Address))

	// Also seed vrfA < vrfB at epoch=2 where vrfA fails BOTH activation and cancellation!
	vrfA := sdk.AccAddress(bytes.Repeat([]byte{0x01}, 20)).String()
	vrfB := sdk.AccAddress(bytes.Repeat([]byte{0x7f}, 20)).String()
	require.NoError(t, f.keeper.StoreVrfKey(f.ctx, types.VrfKeyState{
		ParticipantType:       validatorVrfRole,
		OperatorAddress:       vrfA,
		ActiveVrfPubkey:       []byte{0xaa}, // invalid active key makes ValidateVrfKeyState fail during cancel too!
		ActiveFromEpoch:       1,
		XPendingVrfPubkey:     &types.VrfKeyState_PendingVrfPubkey{PendingVrfPubkey: []byte{0xbb}},
		XPendingFromEpoch:     &types.VrfKeyState_PendingFromEpoch{PendingFromEpoch: 2},
		VrfAuthorizationNonce: 2,
	}))
	require.NoError(t, f.keeper.VrfKeyActivationIndex.Set(f.ctx, types.NewVrfKeyActivationKey(2, validatorVrfRole, vrfA)))

	require.NoError(t, f.keeper.StoreVrfKey(f.ctx, types.VrfKeyState{
		ParticipantType:       validatorVrfRole,
		OperatorAddress:       vrfB,
		ActiveVrfPubkey:       vrfPubkey(0x31),
		ActiveFromEpoch:       1,
		XPendingVrfPubkey:     &types.VrfKeyState_PendingVrfPubkey{PendingVrfPubkey: vrfPubkey(0x32)},
		XPendingFromEpoch:     &types.VrfKeyState_PendingFromEpoch{PendingFromEpoch: 2},
		VrfAuthorizationNonce: 2,
	}))
	require.NoError(t, f.keeper.VrfKeyActivationIndex.Set(f.ctx, types.NewVrfKeyActivationKey(2, validatorVrfRole, vrfB)))

	epochEndCtx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(239).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlocker(epochEndCtx))

	// 1. opA's corrupt due activation index row is dropped, while opB behind opA activated cleanly!
	hasOpAIdx, err := f.keeper.ServiceKeyRotationActivationIndex.Has(
		epochEndCtx,
		collections.Join3(uint64(240), int32(shared.ParticipantType_PARTICIPANT_TYPE_BUILDER), opA.Address),
	)
	require.NoError(t, err)
	require.False(t, hasOpAIdx, "double-failing rotation row must drop its activation index entry")

	opBAfter, err := f.keeper.GetBuilderState(epochEndCtx, opB.Address)
	require.NoError(t, err)
	require.Equal(t, uint64(2), opBAfter.ServiceAuthorizationNonce, "sibling operator behind double-failing row must still rotate")
	require.Equal(t, opBNext.PubKey, opBAfter.CurrentServicePubkey)

	// 2. vrfA's corrupt due activation index row is dropped, while vrfB behind vrfA activated cleanly!
	hasVrfAIdx, err := f.keeper.VrfKeyActivationIndex.Has(epochEndCtx, types.NewVrfKeyActivationKey(2, validatorVrfRole, vrfA))
	require.NoError(t, err)
	require.False(t, hasVrfAIdx, "double-failing VRF row must drop its activation index entry")

	vrfBAfter, err := f.keeper.GetVrfKey(epochEndCtx, validatorVrfRole, vrfB)
	require.NoError(t, err)
	require.Equal(t, vrfPubkey(0x32), vrfBAfter.ActiveVrfPubkey, "sibling VRF operator behind double-failing row must still activate")
	require.Nil(t, vrfBAfter.XPendingVrfPubkey)

	// 3. Both operator-scoped index-dropped events were emitted with activation_error and cancel_error!
	var sawRotDrop, sawVrfDrop bool
	for _, ev := range epochEndCtx.EventManager().Events() {
		attrs := make(map[string]string, len(ev.Attributes))
		for _, a := range ev.Attributes {
			attrs[a.Key] = a.Value
		}
		switch ev.Type {
		case hubkeeper.EventTypeServiceKeyRotationIndexDropped:
			require.Equal(t, opA.Address, attrs["operator"])
			require.NotEmpty(t, attrs["activation_error"])
			require.NotEmpty(t, attrs["cancel_error"])
			sawRotDrop = true
		case hubkeeper.EventTypeVrfKeyActivationIndexDropped:
			require.Equal(t, vrfA, attrs["operator"])
			require.NotEmpty(t, attrs["activation_error"])
			require.NotEmpty(t, attrs["cancel_error"])
			sawVrfDrop = true
		}
	}
	require.True(t, sawRotDrop, "must emit service_key_rotation_index_dropped")
	require.True(t, sawVrfDrop, "must emit vrf_key_activation_index_dropped")
}
