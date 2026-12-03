package types

import (
	"fmt"
	"math/big"
	"math/bits"
)

const candidateWeightScalePPM = uint64(1_000_000)

// WorkerCandidateWeightPolicy is frozen once in each activated epoch header.
type WorkerCandidateWeightPolicy struct {
	StakeWeightPPM       uint32
	PerformanceWeightPPM uint32
}

// Validate accepts the two endpoint policies as well as mixed policies.
func (p WorkerCandidateWeightPolicy) Validate() error {
	if uint64(p.StakeWeightPPM)+uint64(p.PerformanceWeightPPM) != candidateWeightScalePPM {
		return fmt.Errorf("Worker candidate weight coefficients must sum to 1000000")
	}
	return nil
}

// CandidateJailFactorPPM is the fixed V1 candidate scoring schedule.
func CandidateJailFactorPPM(jailCount uint64) uint32 {
	switch jailCount {
	case 0:
		return uint32(candidateWeightScalePPM)
	case 1:
		return uint32(candidateWeightScalePPM / 2)
	case 2:
		return uint32(candidateWeightScalePPM / 4)
	default:
		return 0
	}
}

// CandidateWeightPPM is shared by frozen dispatch weights and Verifier selection.
// All multiplications after the stake division are bounded by the PPM scale;
// the only unbounded product uses full-width multiplication and division.
func CandidateWeightPPM(activeBond, minStake uint64, performance, jailFactor, stakeWeight, performanceWeight, maximum uint32) (uint32, error) {
	if activeBond == 0 || minStake == 0 || performance == 0 || uint64(performance) > candidateWeightScalePPM || jailFactor == 0 || uint64(jailFactor) > candidateWeightScalePPM || uint64(stakeWeight)+uint64(performanceWeight) != candidateWeightScalePPM || maximum == 0 || uint64(maximum) > candidateWeightScalePPM {
		return 0, fmt.Errorf("candidate weight inputs are invalid")
	}
	stakeScore := candidateWeightScalePPM
	if minStake > ^uint64(0)/3 || activeBond < minStake*3 {
		high, low := bits.Mul64(activeBond, candidateWeightScalePPM)
		// activeBond < 3*minStake bounds the quotient independently of the
		// potentially overflowing denominator 3*minStake.
		scaled, _ := bits.Div64(high, low, minStake)
		stakeScore = min(candidateWeightScalePPM, scaled/3)
	}
	weighted := (stakeScore*uint64(stakeWeight) + uint64(performance)*uint64(performanceWeight)) / candidateWeightScalePPM
	weight := weighted * uint64(jailFactor) / candidateWeightScalePPM
	if weight == 0 || weight > uint64(maximum) {
		return 0, fmt.Errorf("candidate weight is outside the registered range")
	}
	return uint32(weight), nil
}

// CandidateWeightV2PPM scores stake against the reference bond
// stakeCapMultiplier * minStake with a floor, so a node without a bond keeps
// the floor score. performance and penaltyFactor are frozen snapshot values.
// Keeper and dispatch Builders must agree bit for bit, so every step floors.
func CandidateWeightV2PPM(activeBond, minStake, stakeCapMultiplier uint64, scoreFloor, performance, penaltyFactor, stakeWeight, performanceWeight, maximum uint32) (uint32, error) {
	if minStake == 0 || stakeCapMultiplier == 0 || scoreFloor == 0 || uint64(scoreFloor) >= candidateWeightScalePPM ||
		uint64(performance) > candidateWeightScalePPM || penaltyFactor == 0 || uint64(penaltyFactor) > candidateWeightScalePPM ||
		uint64(stakeWeight)+uint64(performanceWeight) != candidateWeightScalePPM || maximum == 0 || uint64(maximum) > candidateWeightScalePPM {
		return 0, fmt.Errorf("candidate weight v2 inputs are invalid")
	}
	// r = min(floor(activeBond * 1e6 / (stakeCapMultiplier * minStake)), 1e6)
	// with both products at full width.
	referenceHigh, reference := bits.Mul64(minStake, stakeCapMultiplier)
	var ratio uint64
	if referenceHigh == 0 {
		high, low := bits.Mul64(activeBond, candidateWeightScalePPM)
		if high >= reference {
			ratio = candidateWeightScalePPM
		} else {
			quotient, _ := bits.Div64(high, low, reference)
			ratio = min(quotient, candidateWeightScalePPM)
		}
	} else {
		numerator := new(big.Int).Mul(new(big.Int).SetUint64(activeBond), new(big.Int).SetUint64(candidateWeightScalePPM))
		denominator := new(big.Int).Mul(new(big.Int).SetUint64(minStake), new(big.Int).SetUint64(stakeCapMultiplier))
		ratio = min(numerator.Quo(numerator, denominator).Uint64(), candidateWeightScalePPM)
	}
	stakeScore := uint64(scoreFloor) + (candidateWeightScalePPM-uint64(scoreFloor))*ratio/candidateWeightScalePPM
	mixed := (uint64(stakeWeight)*stakeScore + uint64(performanceWeight)*uint64(performance)) / candidateWeightScalePPM
	weight := mixed * uint64(penaltyFactor) / candidateWeightScalePPM
	if weight == 0 || weight > uint64(maximum) {
		return 0, fmt.Errorf("candidate weight is outside the registered range")
	}
	return uint32(weight), nil
}
