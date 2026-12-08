package keeper_test

import (
	"encoding/hex"
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// An overloaded honest Verifier holds several duties when it misses the first
// one. The miss that settles first jails it; the misses of the duties it
// already held when that jail struck are recorded (seat lost, liability
// closed) but do not jail it again. A duty assigned after the jail escalates
// as before, and so does a fault whose assignment height Task does not know.
// Without this, three duties in flight tombstoned an honest Verifier within
// one burst (devnet, 2026-12-07: imgV2 and imgV3).
func TestMissesOfDutiesHeldWhenTheJailStruckDoNotJailAgain(t *testing.T) {
	f, identity, request := seedJailAdmissionLiabilityFixture(t, 5)
	setPanelCapability(t, f, request, false, true)
	request.AuditPanel = true
	pool := request.CandidatePoolSnapshotID
	tasks := make([][]byte, 5)
	for i := range tasks {
		taskID, err := hex.DecodeString(hubHash(fmt.Sprintf("jail-episode-task-%d", i)))
		require.NoError(t, err)
		_, err = f.keeper.AcquireCandidatePoolTaskRef(f.ctx, taskID, pool, 2)
		require.NoError(t, err)
		reserve := request
		reserve.TaskID = taskID
		_, err = f.keeper.ReserveTaskLiabilityFromFrozenFact(f.ctx, reserve)
		require.NoError(t, err)
		tasks[i] = taskID
	}
	apply := func(task int, faultType string, assigned, height uint64) types.RoleFaultState {
		t.Helper()
		f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(height)))
		state, err := f.keeper.ApplyTaskRoleFault(f.ctx, types.TaskRoleFaultFact{
			SessionID: hubHashBytes("jail-episode-session"), TaskID: tasks[task],
			OperatorAddress: identity.Address, Duty: shared.DutyVerifier, FaultType: faultType,
			ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
			EvidenceDigest:       hubHashBytes(fmt.Sprintf("jail-episode-evidence-%d", task)), Height: height,
			DutyAssignedHeight: assigned,
		})
		require.NoError(t, err)
		return state
	}
	jailCount := func() uint64 {
		t.Helper()
		jail, err := f.keeper.GetJail(f.ctx, identity.Address, types.ServiceBondRoleVerifier)
		require.NoError(t, err)
		return jail.JailCount
	}
	require.Zero(t, jailCount())

	// Three duties were assigned at height 2; the first miss settles at 10.
	require.Equal(t, uint32(1), apply(0, types.FaultTypeVerifierMiss, 2, 10).JailDelta)
	require.Equal(t, uint64(1), jailCount())
	// The other two were in flight at 10: recorded, not jailed again.
	second := apply(1, types.FaultTypeVerifierMiss, 2, 11)
	require.Zero(t, second.JailDelta)
	require.Equal(t, types.RoleFaultStatus_ROLE_FAULT_STATUS_CONFIRMED, second.Status)
	require.Zero(t, apply(2, types.FaultTypeCommitNoResult, 10, 12).JailDelta, "assigned in the block of the jail: same episode")
	require.Equal(t, uint64(1), jailCount())
	for _, task := range tasks[:3] {
		row, err := f.keeper.ReadTaskLiabilityValue(f.ctx, types.NewTaskLiabilityReservationKey(task, shared.DutyVerifier, identity.Address))
		require.NoError(t, err)
		require.Equal(t, types.TaskLiabilityStatusSlashed, row.Status, "every miss still closes its liability without credit")
	}
	bond, err := f.keeper.GetServiceBondState(f.ctx, identity.Address)
	require.NoError(t, err)
	require.NotEqual(t, types.ServiceBondStatusTombstoned, bond.Status)

	// A duty taken after the jail is the operator's own new choice.
	require.Equal(t, uint32(1), apply(3, types.FaultTypeVerifierMiss, 11, 20).JailDelta)
	require.Equal(t, uint64(2), jailCount())
	// A fault whose assignment height is unknown escalates as before.
	require.Equal(t, uint32(1), apply(4, types.FaultTypeVerifierMiss, 0, 21).JailDelta)
	require.Equal(t, uint64(3), jailCount())
	requirePanelLiabilityInvariants(t, f)
}

// Only a missed duty can be covered: a fault about what the operator did
// escalates even on a duty it held when the jail struck.
func TestOnlyDutyMissesAreCoveredByTheJailEpisode(t *testing.T) {
	f, identity, request := seedJailAdmissionLiabilityFixture(t, 6)
	setPanelCapability(t, f, request, false, true)
	request.AuditPanel = true
	tasks := make([][]byte, 2)
	for i := range tasks {
		taskID, err := hex.DecodeString(hubHash(fmt.Sprintf("jail-episode-cheat-%d", i)))
		require.NoError(t, err)
		_, err = f.keeper.AcquireCandidatePoolTaskRef(f.ctx, taskID, request.CandidatePoolSnapshotID, 2)
		require.NoError(t, err)
		reserve := request
		reserve.TaskID = taskID
		_, err = f.keeper.ReserveTaskLiabilityFromFrozenFact(f.ctx, reserve)
		require.NoError(t, err)
		tasks[i] = taskID
	}
	fact := func(task int, faultType string, height uint64) types.TaskRoleFaultFact {
		return types.TaskRoleFaultFact{
			SessionID: hubHashBytes("jail-episode-cheat-session"), TaskID: tasks[task],
			OperatorAddress: identity.Address, Duty: shared.DutyVerifier, FaultType: faultType,
			ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
			EvidenceDigest:       hubHashBytes(fmt.Sprintf("jail-episode-cheat-evidence-%d", task)), Height: height,
			DutyAssignedHeight: 2,
		}
	}
	first, err := f.keeper.ApplyTaskRoleFault(f.ctx, fact(0, types.FaultTypeVerifierMiss, 10))
	require.NoError(t, err)
	require.Equal(t, uint32(1), first.JailDelta)
	mismatch, err := f.keeper.ApplyTaskRoleFault(f.ctx, fact(1, types.FaultTypeCommitRevealMismatch, 11))
	require.NoError(t, err)
	require.Equal(t, uint32(1), mismatch.JailDelta, "a reveal that contradicts its commit is not an overload")
	jail, err := f.keeper.GetJail(f.ctx, identity.Address, types.ServiceBondRoleVerifier)
	require.NoError(t, err)
	require.Equal(t, uint64(2), jail.JailCount)
}

// The episode starts at the deadline the first miss happened at, not at the
// later settlement that applied its fault (plan v0.6.10-audit3, audit 3
// finding 3). A duty held before that miss is covered; a seat taken after it
// (while the first miss had not settled yet) escalates. A jail for something
// the operator did opens no episode, so it covers no later missed duty.
func TestMissEpisodeStartsAtTheMissNotTheSettlement(t *testing.T) {
	f, identity, request := seedJailAdmissionLiabilityFixture(t, 7)
	setPanelCapability(t, f, request, false, true)
	request.AuditPanel = true
	tasks := make([][]byte, 5)
	for i := range tasks {
		taskID, err := hex.DecodeString(hubHash(fmt.Sprintf("miss-episode-task-%d", i)))
		require.NoError(t, err)
		_, err = f.keeper.AcquireCandidatePoolTaskRef(f.ctx, taskID, request.CandidatePoolSnapshotID, 2)
		require.NoError(t, err)
		reserve := request
		reserve.TaskID = taskID
		_, err = f.keeper.ReserveTaskLiabilityFromFrozenFact(f.ctx, reserve)
		require.NoError(t, err)
		tasks[i] = taskID
	}
	apply := func(task int, faultType string, assigned, missed, height uint64) types.RoleFaultState {
		t.Helper()
		f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(height)))
		state, err := f.keeper.ApplyTaskRoleFault(f.ctx, types.TaskRoleFaultFact{
			SessionID: hubHashBytes("miss-episode-session"), TaskID: tasks[task],
			OperatorAddress: identity.Address, Duty: shared.DutyVerifier, FaultType: faultType,
			ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
			EvidenceDigest:       hubHashBytes(fmt.Sprintf("miss-episode-evidence-%d", task)), Height: height,
			DutyAssignedHeight: assigned, DutyMissHeight: missed,
		})
		require.NoError(t, err)
		return state
	}
	episode := func() uint64 {
		t.Helper()
		start, err := f.keeper.JailEscalationHeight.Get(f.ctx, identity.Address)
		require.NoError(t, err)
		return start
	}
	// Duty 0 (assigned at 2) is missed at its commit deadline 5 and settles at 10.
	require.Equal(t, uint32(1), apply(0, types.FaultTypeVerifierMiss, 2, 5, 10).JailDelta)
	require.Equal(t, uint64(5), episode(), "the episode starts at the miss")
	// Duty 1 was held at 5: covered.
	require.Zero(t, apply(1, types.FaultTypeVerifierMiss, 3, 6, 11).JailDelta)
	// Duty 2 was taken at 7, after the first miss and before it settled.
	require.Equal(t, uint32(1), apply(2, types.FaultTypeVerifierMiss, 7, 9, 12).JailDelta, "a seat taken after the first miss is no backlog")
	require.Equal(t, uint64(9), episode())
	// Duty 3 was held at 9 (the second miss): covered by the new episode.
	require.Zero(t, apply(3, types.FaultTypeCommitNoResult, 8, 14, 15).JailDelta)
	require.Equal(t, uint64(9), episode(), "a covered miss does not move the episode")
}

func TestJailForAnActionOpensNoMissEpisode(t *testing.T) {
	f, identity, request := seedJailAdmissionLiabilityFixture(t, 8)
	setPanelCapability(t, f, request, false, true)
	request.AuditPanel = true
	tasks := make([][]byte, 2)
	for i := range tasks {
		taskID, err := hex.DecodeString(hubHash(fmt.Sprintf("action-episode-task-%d", i)))
		require.NoError(t, err)
		_, err = f.keeper.AcquireCandidatePoolTaskRef(f.ctx, taskID, request.CandidatePoolSnapshotID, 2)
		require.NoError(t, err)
		reserve := request
		reserve.TaskID = taskID
		_, err = f.keeper.ReserveTaskLiabilityFromFrozenFact(f.ctx, reserve)
		require.NoError(t, err)
		tasks[i] = taskID
	}
	fact := func(task int, faultType string, height uint64) types.TaskRoleFaultFact {
		return types.TaskRoleFaultFact{
			SessionID: hubHashBytes("action-episode-session"), TaskID: tasks[task],
			OperatorAddress: identity.Address, Duty: shared.DutyVerifier, FaultType: faultType,
			ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_SETTLEMENT,
			EvidenceDigest:       hubHashBytes(fmt.Sprintf("action-episode-evidence-%d", task)), Height: height,
			DutyAssignedHeight: 2, DutyMissHeight: 5,
		}
	}
	mismatch, err := f.keeper.ApplyTaskRoleFault(f.ctx, fact(0, types.FaultTypeCommitRevealMismatch, 10))
	require.NoError(t, err)
	require.Equal(t, uint32(1), mismatch.JailDelta)
	_, err = f.keeper.JailEscalationHeight.Get(f.ctx, identity.Address)
	require.Error(t, err, "a jail for an action opens no miss episode")
	miss, err := f.keeper.ApplyTaskRoleFault(f.ctx, fact(1, types.FaultTypeVerifierMiss, 11))
	require.NoError(t, err)
	require.Equal(t, uint32(1), miss.JailDelta, "the first miss escalates although an earlier jail struck")
}
