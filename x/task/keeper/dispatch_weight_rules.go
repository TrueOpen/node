package keeper

import (
	"bytes"
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/wire/dispatch"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// bondCoversDuty applies the admission mode a duty was drawn under. Without
// stakeless admission a node needs the profile's minimum stake and an available
// bond that covers the reservation. With it, a bonded node needs only the
// reservation, and a node without a bond needs no unbonding in progress and an
// in-flight count below the cap.
func bondCoversDuty(bond hubtypes.ServiceBondSnapshot, minStake uint64, stakeless bool, inflightCap uint32) bool {
	if !hubtypes.IsCandidateEligibleBondStatus(bond.Status) {
		return false
	}
	if !stakeless {
		return bond.PendingUnbonding < bond.EffectiveActiveBond && bond.RequiredTaskLiability != 0 &&
			bond.EffectiveActiveBond >= minStake && bond.AvailableBond >= bond.RequiredTaskLiability
	}
	if bond.EffectiveActiveBond == 0 {
		return bond.PendingUnbonding == 0 && bond.ActiveTaskLiabilityCount < inflightCap
	}
	return bond.PendingUnbonding < bond.EffectiveActiveBond && bond.AvailableBond >= bond.RequiredTaskLiability
}

// snapshotProfileInput finds the frozen profile facts of one model version in a
// member's weight inputs.
func snapshotProfileInput(inputs *hubtypes.CandidateWeightInputsV1, modelID []byte, profileVersion uint32) *hubtypes.CandidateProfileWeightInputV1 {
	if inputs == nil {
		return nil
	}
	for _, input := range inputs.Profiles {
		if input != nil && input.ProfileVersion == profileVersion && bytes.Equal(input.ModelId, modelID) {
			return input
		}
	}
	return nil
}

// verifierRuleTwoFacts reads the Verifier score and penalty factor frozen into
// a snapshot member. Both are positive for a member that can verify the
// profile; a missing or zero fact means the member cannot serve this duty.
func verifierRuleTwoFacts(member hubtypes.CandidatePoolMemberState, modelID []byte, profileVersion uint32) (performance, penalty uint32, err error) {
	profile := snapshotProfileInput(member.WeightInputs, modelID, profileVersion)
	if profile == nil || profile.VerifierPerformancePpm == 0 || member.WeightInputs.VerifierPenaltyFactorPpm == 0 {
		return 0, 0, fmt.Errorf("snapshot member has no Verifier facts for the task profile")
	}
	return profile.VerifierPerformancePpm, member.WeightInputs.VerifierPenaltyFactorPpm, nil
}

// candidateSnapshotHeader loads the retained header a duty was drawn from.
func (k Keeper) candidateSnapshotHeader(ctx context.Context, snapshotID []byte) (hubtypes.CandidatePoolSnapshotState, error) {
	snapshot, ok := k.hubKeeper.GetCandidatePoolSnapshot(sdk.UnwrapSDKContext(ctx), snapshotID)
	if !ok {
		return hubtypes.CandidatePoolSnapshotState{}, fmt.Errorf("candidate pool snapshot is unavailable")
	}
	return snapshot, nil
}

// taskStakelessAdmission reports the admission mode frozen in the snapshot a
// task was dispatched from; false when it cannot be read.
func (k Keeper) taskStakelessAdmission(ctx context.Context, taskKey types.TaskKey) bool {
	assignment, err := k.ReadTaskAssignment(ctx, taskKey)
	if err != nil {
		return false
	}
	snapshot, err := k.candidateSnapshotHeader(ctx, assignment.CandidatePoolSnapshotId)
	return err == nil && snapshot.StakelessAdmission
}

// frozenVerifierFacts are what a Verifier or panel candidate fact records.
type frozenVerifierFacts struct {
	Score, Version, Factor, Weight uint32
}

// frozenVerifierWeight scores a Verifier or panel candidate under the rule
// frozen in the task-locked snapshot. Rule 1 keeps the live scoring snapshot
// and jail factor. Rule 2 takes the member's frozen Verifier score and penalty
// factor and scores the live effective bond against the frozen floor.
func frozenVerifierWeight(snapshot hubtypes.CandidatePoolSnapshotState, member hubtypes.CandidatePoolMemberState, core types.TaskCoreState, params types.TaskParamsV1,
	effectiveBond, minStake uint64, score, version, jailFactor uint32) (frozenVerifierFacts, error) {
	w := params.Weights
	if !snapshot.UsesWeightRuleV2() {
		weight, err := shared.CandidateWeightPPM(effectiveBond, minStake, score, jailFactor,
			w.VerifierStakeWeightPpm, w.VerifierPerformanceWeightPpm, w.CandidateWeightPpmMax)
		return frozenVerifierFacts{Score: score, Version: version, Factor: jailFactor, Weight: weight}, err
	}
	performance, penalty, err := verifierRuleTwoFacts(member, core.ModelId, core.ProfileVersion)
	if err != nil {
		return frozenVerifierFacts{}, err
	}
	weight, err := dispatch.CandidateWeightV2(effectiveBond, minStake, snapshot.ScoreFloorPpm,
		performance, penalty, w.VerifierStakeWeightPpm, w.VerifierPerformanceWeightPpm, w.CandidateWeightPpmMax)
	if err != nil {
		return frozenVerifierFacts{}, err
	}
	return frozenVerifierFacts{Score: performance, Version: uint32(hubtypes.PerformanceMethodVersionV2), Factor: penalty, Weight: weight}, nil
}

// taskPerformanceBucket is the bucket a task's counts land in and whether the
// bucket audits by anchor opening.
func (k Keeper) taskPerformanceBucket(ctx context.Context, modelID []byte, profileVersion uint32) ([]byte, bool, error) {
	profile, ok := k.hubKeeper.GetProfileState(sdk.UnwrapSDKContext(ctx), modelID, profileVersion)
	if !ok {
		return nil, false, fmt.Errorf("task profile is unavailable")
	}
	mode := hubtypes.ProfileVerificationMode(profile.ExecutionSnapshot.VerificationProfile.EvidenceSchema)
	bucket, err := hubtypes.PerformanceBucketID(modelID, profile.ResourceTier, mode)
	return bucket, mode == hubtypes.VerificationModeAnchor, err
}

// dispatchAttemptCount classifies one recorded attempt for the reject rate.
// Expired and invalid tickets are Builder-side, and voided or revoked attempts
// never reached the Worker, so none of them is a dispatch or a reject.
func dispatchAttemptCount(attempt *types.DispatchAttemptV1) hubtypes.DispatchAttemptCount {
	switch attempt.Outcome {
	case types.DispatchAttemptOutcomeV1_DISPATCH_ATTEMPT_OUTCOME_V1_ACCEPTED:
		return hubtypes.DispatchAttemptAccepted
	case types.DispatchAttemptOutcomeV1_DISPATCH_ATTEMPT_OUTCOME_V1_TIMEOUT:
		return hubtypes.DispatchAttemptRejected
	case types.DispatchAttemptOutcomeV1_DISPATCH_ATTEMPT_OUTCOME_V1_REJECTED:
		switch attempt.RejectReason {
		case types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_NO_CAPACITY:
			return hubtypes.DispatchAttemptNoCapacity
		case types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_PROFILE_UNAVAILABLE:
			return hubtypes.DispatchAttemptRejected
		case types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_LIABILITY_EXHAUSTED:
			return hubtypes.DispatchAttemptLiabilityExhausted
		}
	}
	return hubtypes.DispatchAttemptUncounted
}

// notePerformance applies one performance count in its own cache. Counts
// never decide the course of a record or a task, so an update that fails is
// logged and dropped; every node drops the same one.
func (k Keeper) notePerformance(ctx context.Context, what string, update func(context.Context) error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	if err := update(sdk.WrapSDKContext(cacheCtx)); err != nil {
		sdkCtx.Logger().Error("performance count skipped", "count", what, "err", err)
		return
	}
	write()
}

// recordDispatchPerformance counts every attempt of an accepted record in the
// task's bucket.
func (k Keeper) recordDispatchPerformance(ctx context.Context, state types.DispatchRecordState, order types.TaskOrderV3, orderValue uint64, stakeless bool) {
	k.notePerformance(ctx, "dispatch attempts", func(ctx context.Context) error {
		bucket, _, err := k.taskPerformanceBucket(ctx, order.ModelId, order.ProfileVersion)
		if err != nil {
			return err
		}
		fact := hubtypes.DispatchAttemptsFact{BucketID: bucket, OrderValue: orderValue, StakelessAdmission: stakeless, Height: state.RecordedHeight}
		multiple := k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).WorkerQuota.BondOrderValueMultiple
		for _, round := range state.Rounds {
			for _, attempt := range round.Attempts {
				if attempt == nil || attempt.Member == nil {
					continue
				}
				count := dispatchAttemptCount(attempt)
				if attempt.Outcome == types.DispatchAttemptOutcomeV1_DISPATCH_ATTEMPT_OUTCOME_V1_TIMEOUT && multiple != 0 &&
					k.bondBelowOrderMultiple(ctx, attempt.Member.OperatorAddress, orderValue, stakeless, multiple) {
					// The member's bond in force is below
					// worker_bond_order_value_multiple times this order's value:
					// it could not have served the order, and the Builder
					// skipped it with a ticket that timed out unsent. That is no
					// reject of the member.
					count = hubtypes.DispatchAttemptUncounted
				}
				fact.Attempts = append(fact.Attempts, hubtypes.DispatchAttemptFact{Operator: attempt.Member.OperatorAddress, Count: count})
			}
		}
		return k.hubKeeper.RecordDispatchAttempts(ctx, fact)
	})
}

// recordVerifierWindowPerformance counts, when a Verifier legal set freezes,
// one window entry for every window member and one hand-raise for each member
// in the legal set.
func (k Keeper) recordVerifierWindowPerformance(ctx context.Context, taskID []byte, members []types.VerifierCandidateWindowMemberState, facts []types.TaskCandidateFactState, height uint64) {
	k.notePerformance(ctx, "verifier window", func(ctx context.Context) error {
		core, err := k.TaskCore.Get(ctx, types.NewTaskKey(taskID))
		if err != nil {
			return err
		}
		bucket, _, err := k.taskPerformanceBucket(ctx, core.ModelId, core.ProfileVersion)
		if err != nil {
			return err
		}
		raised := make(map[string]bool, len(facts))
		for _, fact := range facts {
			raised[fact.OperatorAddress] = true
		}
		fact := hubtypes.VerifierWindowFact{BucketID: bucket, Height: height}
		for _, member := range members {
			fact.Window = append(fact.Window, member.OperatorAddress)
			fact.Handraised = append(fact.Handraised, raised[member.OperatorAddress])
		}
		return k.hubKeeper.RecordVerifierWindow(ctx, fact)
	})
}

// memberUnbonded is the dispatch class of a snapshot member: true when the
// snapshot admits members without a bond and this one has none.
func memberUnbonded(stakeless bool, member hubtypes.CandidatePoolMemberState) (bool, error) {
	if !stakeless {
		return false, nil
	}
	if member.WeightInputs == nil {
		return false, fmt.Errorf("candidate snapshot member at slot %d has no weight inputs", member.Slot)
	}
	return !member.WeightInputs.Staked, nil
}

// snapshotUnbondedSlots marks which of the given slots hold a member without a
// bond under a snapshot with stakeless admission; nil when the snapshot has
// none, so callers keep a single class.
func (k Keeper) snapshotUnbondedSlots(ctx context.Context, snapshotID []byte, slots []uint32) (map[uint32]bool, error) {
	snapshot, err := k.candidateSnapshotHeader(ctx, snapshotID)
	if err != nil || !snapshot.StakelessAdmission {
		return nil, err
	}
	unbonded := make(map[uint32]bool)
	for _, slot := range slots {
		member, _, err := k.hubKeeper.ResolveCandidatePoolMember(ctx, snapshotID, slot)
		if err != nil {
			return nil, err
		}
		none, err := memberUnbonded(true, member)
		if err != nil {
			return nil, err
		}
		if none {
			unbonded[slot] = true
		}
	}
	return unbonded, nil
}

// factSlots lists the slots of candidate facts.
func factSlots(facts []types.TaskCandidateFactState) []uint32 {
	slots := make([]uint32, len(facts))
	for i, fact := range facts {
		slots[i] = fact.Slot
	}
	return slots
}

// bondBelowOrderMultiple reports whether operator's bond in force is below
// multiple times orderValue. An operator with no bond row has a bond of zero.
func (k Keeper) bondBelowOrderMultiple(ctx context.Context, operator string, orderValue uint64, stakeless bool, multiple uint32) bool {
	address, err := sdk.AccAddressFromBech32(operator)
	if err != nil {
		return false
	}
	effective := uint64(0)
	if bond, found := k.hubKeeper.GetServiceBond(sdk.UnwrapSDKContext(ctx), address, orderValue, stakeless); found {
		effective = bond.EffectiveActiveBond
	}
	return hubtypes.BondBelowOrderMultiple(effective, orderValue, multiple)
}
