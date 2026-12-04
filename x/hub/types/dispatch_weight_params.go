package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

const (
	// WeightRuleVersionV1 keeps the original stake-over-minimum formula with the
	// neutral performance constant and the operator-global jail factor.
	WeightRuleVersionV1 = uint32(1)
	// WeightRuleVersionV2 scores stake against a reference bond with a floor,
	// reads frozen method-version-2 performance and per-duty penalty factors.
	WeightRuleVersionV2 = uint32(2)

	// MaxTaskLiabilityOrderCoverageBps bounds the governable order coverage at
	// one hundred times the order value.
	MaxTaskLiabilityOrderCoverageBps = uint32(1_000_000)
	// MaxSpeedSmoothingOrders bounds speed_smoothing_orders, the bucket-average
	// orders blended into a Worker's speed, so the smoothing prior stays far
	// inside uint64.
	MaxSpeedSmoothingOrders = uint32(1_000_000)
)

// DefaultDispatchWeightParams keeps both switches off, so an upgraded chain
// counts and shadows the new scores without changing any weight or admission.
func DefaultDispatchWeightParams() DispatchWeightParamsV1 {
	return DispatchWeightParamsV1{
		WeightRuleVersion:                      WeightRuleVersionV1,
		StakelessAdmission:                     false,
		ScoreFloorPpm:                          200_000,
		WorkerRejectWeightPpm:                  400_000,
		WorkerSpeedWeightPpm:                   200_000,
		WorkerVolumeWeightPpm:                  200_000,
		WorkerSeniorityWeightPpm:               200_000,
		VerifierReliabilityWeightPpm:           400_000,
		VerifierResponseWeightPpm:              200_000,
		VerifierAuditedWeightPpm:               200_000,
		VerifierSeniorityWeightPpm:             200_000,
		PerformanceDayBlocks:                   86_400,
		RateSmoothingCount:                     20,
		SpeedSmoothingOrders:                   100,
		EffectiveWeekMinSettled:                20,
		AnchorVerifierEffectiveWeekMinSettled:  1,
		SeniorityFullWeeks:                     12,
		NewbieFullCount:                        1_000,
		NewbieRampCount:                        1_000,
		AnchorVerifierNewbieFullCount:          50,
		AnchorVerifierNewbieRampCount:          50,
		PenaltyCheatPpm:                        500_000,
		PenaltyJailTier1Ppm:                    850_000,
		PenaltyJailTier2Ppm:                    700_000,
		PenaltyJailTier3Ppm:                    550_000,
		RecoveryJailUnits:                      1_000,
		RecoveryCheatUnits:                     10_000,
		AnchorVerifierRecoveryUnit:             20,
		CollisionWindowBlocks:                  10,
		UnstakedInflightCap:                    300,
		UnstakedSlotSharePpm:                   250_000,
		MaxCandidateSlotWaitlistScanPerRelease: 32,
		MaxJailMigrationItemsPerBlock:          64,
		UnstakedSlotIdleBlocks:                 604_800,
		UnstakedIdleExitBlocks:                 2_592_000,
		MaxIdleExitItemsPerBlock:               64,
	}
}

func validateDispatchWeightParams(p DispatchWeightParamsV1) error {
	if p.WeightRuleVersion != WeightRuleVersionV1 && p.WeightRuleVersion != WeightRuleVersionV2 {
		return fmt.Errorf("dispatch_weight.weight_rule_version must be 1 or 2")
	}
	// Admission without a bond needs the floor on the stake score: under rule 1
	// a zero bond has no weight at all.
	if p.StakelessAdmission && p.WeightRuleVersion != WeightRuleVersionV2 {
		return fmt.Errorf("dispatch_weight.stakeless_admission requires weight_rule_version 2")
	}
	if p.ScoreFloorPpm == 0 || p.ScoreFloorPpm >= uint32(CandidateWeightScale) {
		return fmt.Errorf("dispatch_weight.score_floor_ppm must be in 1..999999")
	}
	if !ppmSumIsScale(p.WorkerRejectWeightPpm, p.WorkerSpeedWeightPpm, p.WorkerVolumeWeightPpm, p.WorkerSeniorityWeightPpm) ||
		!ppmSumIsScale(p.VerifierReliabilityWeightPpm, p.VerifierResponseWeightPpm, p.VerifierAuditedWeightPpm, p.VerifierSeniorityWeightPpm) {
		return fmt.Errorf("dispatch_weight performance item weights must each sum to 1000000")
	}
	if p.PerformanceDayBlocks == 0 {
		return fmt.Errorf("dispatch_weight.performance_day_blocks must be positive")
	}
	// The lowest weight is floor * cheat / 1e6; below one it would round to a
	// zero weight that no draw can carry.
	if uint64(p.ScoreFloorPpm)*uint64(p.PenaltyCheatPpm) < CandidateWeightScale {
		return fmt.Errorf("dispatch_weight score_floor_ppm * penalty_cheat_ppm must reach 1000000")
	}
	if p.PenaltyCheatPpm == 0 || p.PenaltyJailTier1Ppm > uint32(CandidateWeightScale) ||
		p.PenaltyJailTier2Ppm > p.PenaltyJailTier1Ppm || p.PenaltyJailTier3Ppm > p.PenaltyJailTier2Ppm ||
		p.PenaltyJailTier3Ppm < p.PenaltyCheatPpm {
		return fmt.Errorf("dispatch_weight penalty factors must satisfy 1000000 >= tier1 >= tier2 >= tier3 >= cheat > 0")
	}
	if p.RecoveryJailUnits == 0 || p.RecoveryCheatUnits == 0 || p.AnchorVerifierRecoveryUnit == 0 ||
		p.AnchorVerifierRecoveryUnit > p.RecoveryJailUnits {
		return fmt.Errorf("dispatch_weight recovery units are invalid")
	}
	if p.UnstakedSlotIdleBlocks == 0 || p.UnstakedIdleExitBlocks < p.UnstakedSlotIdleBlocks {
		return fmt.Errorf("dispatch_weight idle thresholds must satisfy exit >= slot idle > 0")
	}
	if p.UnstakedSlotSharePpm > uint32(CandidateWeightScale) {
		return fmt.Errorf("dispatch_weight.unstaked_slot_share_ppm must not exceed 1000000")
	}
	if p.SpeedSmoothingOrders > MaxSpeedSmoothingOrders {
		return fmt.Errorf("dispatch_weight.speed_smoothing_orders must not exceed %d", MaxSpeedSmoothingOrders)
	}
	if p.RateSmoothingCount == 0 || p.SpeedSmoothingOrders == 0 || p.EffectiveWeekMinSettled == 0 ||
		p.AnchorVerifierEffectiveWeekMinSettled == 0 || p.SeniorityFullWeeks == 0 ||
		p.NewbieFullCount == 0 || p.NewbieRampCount == 0 ||
		p.AnchorVerifierNewbieFullCount == 0 || p.AnchorVerifierNewbieRampCount == 0 ||
		p.UnstakedInflightCap == 0 || p.MaxCandidateSlotWaitlistScanPerRelease == 0 ||
		p.MaxJailMigrationItemsPerBlock == 0 || p.MaxIdleExitItemsPerBlock == 0 {
		return fmt.Errorf("dispatch_weight counts and per-block limits must be positive")
	}
	return nil
}

func ppmSumIsScale(values ...uint32) bool {
	var sum uint64
	for _, value := range values {
		sum += uint64(value)
	}
	return sum == CandidateWeightScale
}

// ValidateDispatchWeightTransition holds the two switches one-way. Turning a
// switch back would let snapshots frozen under the new rule coexist with
// state the old rule no longer maintains (retired jail counters, unbonded
// slot holders).
func ValidateDispatchWeightTransition(current, next DispatchWeightParamsV1) error {
	if next.WeightRuleVersion < current.WeightRuleVersion {
		return fmt.Errorf("dispatch_weight.weight_rule_version cannot move back from %d to %d", current.WeightRuleVersion, next.WeightRuleVersion)
	}
	if current.StakelessAdmission && !next.StakelessAdmission {
		return fmt.Errorf("dispatch_weight.stakeless_admission cannot be turned off")
	}
	return nil
}

func canonicalDispatchWeightParams(p DispatchWeightParamsV1) canonicalHubParamsValue {
	u32 := func(v uint32) canonicalHubParamsValue { return hubParamsScalar(shared.Uint32BE(v)) }
	u64 := func(v uint64) canonicalHubParamsValue { return hubParamsScalar(shared.Uint64BE(v)) }
	return hubParamsMessage(
		u32(p.WeightRuleVersion), hubParamsScalar(shared.BoolByte(p.StakelessAdmission)), u32(p.ScoreFloorPpm),
		u32(p.WorkerRejectWeightPpm), u32(p.WorkerSpeedWeightPpm), u32(p.WorkerVolumeWeightPpm), u32(p.WorkerSeniorityWeightPpm),
		u32(p.VerifierReliabilityWeightPpm), u32(p.VerifierResponseWeightPpm), u32(p.VerifierAuditedWeightPpm), u32(p.VerifierSeniorityWeightPpm),
		u64(p.PerformanceDayBlocks), u32(p.RateSmoothingCount), u32(p.SpeedSmoothingOrders),
		u32(p.EffectiveWeekMinSettled), u32(p.AnchorVerifierEffectiveWeekMinSettled), u32(p.SeniorityFullWeeks),
		u32(p.NewbieFullCount), u32(p.NewbieRampCount), u32(p.AnchorVerifierNewbieFullCount), u32(p.AnchorVerifierNewbieRampCount),
		u32(p.PenaltyCheatPpm), u32(p.PenaltyJailTier1Ppm), u32(p.PenaltyJailTier2Ppm), u32(p.PenaltyJailTier3Ppm),
		u32(p.RecoveryJailUnits), u32(p.RecoveryCheatUnits), u32(p.AnchorVerifierRecoveryUnit),
		u64(p.CollisionWindowBlocks), u32(p.UnstakedInflightCap), u32(p.UnstakedSlotSharePpm),
		u32(p.MaxCandidateSlotWaitlistScanPerRelease), u32(p.MaxJailMigrationItemsPerBlock),
		u64(p.UnstakedSlotIdleBlocks), u64(p.UnstakedIdleExitBlocks), u32(p.MaxIdleExitItemsPerBlock),
	)
}
