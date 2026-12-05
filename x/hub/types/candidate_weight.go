package types

import (
	"fmt"

	"github.com/TrueOpen/wire/dispatch"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// FrozenWorkerCandidateWeight evaluates only the epoch header and its member facts.
// Zero means ineligible; malformed retained facts are errors, never live-state fallbacks.
func FrozenWorkerCandidateWeight(snapshot CandidatePoolSnapshotState, inputs *CandidateWeightInputsV1, profile *CandidateProfileWeightInputV1) (uint32, error) {
	if err := snapshot.ValidateWorkerWeightPolicy(); err != nil {
		return 0, err
	}
	if snapshot.PublishedHeight == 0 {
		return 0, fmt.Errorf("candidate snapshot has not activated")
	}
	if inputs == nil {
		return 0, fmt.Errorf("candidate snapshot weight inputs are missing")
	}
	if profile == nil {
		return 0, nil
	}
	active, err := shared.ParseAmount(inputs.ActiveBond)
	if err != nil {
		return 0, err
	}
	available, err := shared.ParseAmount(inputs.AvailableBond)
	if err != nil {
		return 0, err
	}
	minimum, err := shared.ParseAmount(profile.MinStakeSnapshot)
	if err != nil {
		return 0, err
	}
	if available > active || minimum == 0 {
		return 0, fmt.Errorf("candidate bond/profile facts are invalid")
	}
	if uint64(inputs.PerformanceMethodVersion) != PerformanceScoreMethodVersionV1 {
		return 0, fmt.Errorf("candidate performance method is invalid")
	}
	if inputs.Unbonding || inputs.Tombstoned || !profile.InferenceCapable || !profile.ProfileSupportFresh {
		return 0, nil
	}
	if snapshot.UsesWeightRuleV2() {
		// The minimum stake stops being an admission floor only with stakeless
		// admission; under rule 2 alone it still gates, while the penalty factor
		// replaces the jail factor.
		if !snapshot.StakelessAdmission && (active < minimum || available < minimum) {
			return 0, nil
		}
		if inputs.WorkerPenaltyFactorPpm == 0 || profile.WorkerPerformancePpm == 0 {
			return 0, fmt.Errorf("candidate rule 2 facts are missing")
		}
		return dispatch.CandidateWeightV2(active, minimum, snapshot.ScoreFloorPpm,
			profile.WorkerPerformancePpm, inputs.WorkerPenaltyFactorPpm,
			snapshot.WorkerStakeWeightPpm, snapshot.WorkerPerformanceWeightPpm, uint32(CandidateWeightScale))
	}
	if active < minimum || available < minimum || inputs.CandidateJailFactorPpm == 0 {
		return 0, nil
	}
	return shared.CandidateWeightPPM(active, minimum, inputs.PerformanceScorePpm, inputs.CandidateJailFactorPpm,
		snapshot.WorkerStakeWeightPpm, snapshot.WorkerPerformanceWeightPpm, uint32(CandidateWeightScale))
}
