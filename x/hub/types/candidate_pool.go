package types

import (
	"fmt"
	shared "github.com/TrueOpen/node/x/shared/types"
)

const (
	CandidateWeightScale        = uint64(1_000_000)
	CandidateStakeCapMultiplier = uint64(3)
)

// ValidateWorkerWeightPolicy checks retained scoring facts independently of live params.
// A never-activated READY snapshot may expire without acquiring a policy.
func (s CandidatePoolSnapshotState) ValidateWorkerWeightPolicy() error {
	if s.Status == CandidatePoolSnapshotStatus_CANDIDATE_POOL_SNAPSHOT_STATUS_READY && s.PublishedHeight != 0 {
		return fmt.Errorf("READY candidate snapshot has an activation height")
	}
	if s.PublishedHeight == 0 {
		if s.Status == CandidatePoolSnapshotStatus_CANDIDATE_POOL_SNAPSHOT_STATUS_ACTIVE || s.WorkerStakeWeightPpm != 0 || s.WorkerPerformanceWeightPpm != 0 ||
			s.WeightRuleVersion != 0 || s.StakelessAdmission || s.ScoreFloorPpm != 0 {
			return fmt.Errorf("unactivated candidate snapshot has an invalid Worker policy")
		}
		return nil
	}
	if err := s.validateWeightRule(); err != nil {
		return err
	}
	return (shared.WorkerCandidateWeightPolicy{
		StakeWeightPPM:       s.WorkerStakeWeightPpm,
		PerformanceWeightPPM: s.WorkerPerformanceWeightPpm,
	}).Validate()
}

// validateWeightRule checks the facts frozen on activation. The upgrade
// migration backfills headers activated earlier, so every activated header
// carries rule 1 or 2.
func (s CandidatePoolSnapshotState) validateWeightRule() error {
	if s.WeightRuleVersion != WeightRuleVersionV1 && s.WeightRuleVersion != WeightRuleVersionV2 {
		return fmt.Errorf("candidate snapshot weight rule is invalid")
	}
	if s.ScoreFloorPpm == 0 || uint64(s.ScoreFloorPpm) >= CandidateWeightScale || (s.StakelessAdmission && s.WeightRuleVersion != WeightRuleVersionV2) {
		return fmt.Errorf("candidate snapshot weight rule facts are invalid")
	}
	return nil
}

// UsesWeightRuleV2 reports whether the frozen header selects weight rule 2.
func (s CandidatePoolSnapshotState) UsesWeightRuleV2() bool {
	return s.WeightRuleVersion == WeightRuleVersionV2
}
