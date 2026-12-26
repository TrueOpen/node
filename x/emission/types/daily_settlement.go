package types

import (
	"fmt"
	"math/bits"

	shared "github.com/TrueOpen/node/x/shared/types"
)

const (
	// EmissionRateDenominator is the unit of DailyParams.EmissionRatePPM.
	EmissionRateDenominator = uint64(1_000_000)
	// BuilderRateDenominator is the unit of the three builder rates. 9.375%
	// needs five decimal places, so basis points are not enough.
	BuilderRateDenominator = uint64(100_000)

	maxSplitWeight = uint64(1_000_000)
)

// DailyParams are the rates of one UTC day. The caller snapshots them, so a
// parameter change only reaches the days after it.
type DailyParams struct {
	// EmissionRatePPM is the reward per unit of qualified net flow.
	EmissionRatePPM uint64
	// Weights of the supply-side split. The rounding remainder goes to GPU.
	SplitGPU       uint64
	SplitGateway   uint64
	SplitValidator uint64
	// Builder rates over BuilderRateDenominator, applied to the order-driven
	// payout. The rounding remainder goes to the foundation.
	BuilderTeam       uint64
	BuilderInvestor   uint64
	BuilderFoundation uint64
	// BucketCapDays is the bucket capacity and ReliefMultiple the largest
	// order-driven payout of a day, both in daily supply-side quotas.
	BucketCapDays  uint64
	ReliefMultiple uint64
	// Every PeriodDays days the quotas are multiplied by DecayNum/DecayDen.
	DecayNum   uint64
	DecayDen   uint64
	PeriodDays uint64
}

// Validate refuses parameters the settlement has no meaning for.
func (p DailyParams) Validate() error {
	if p.EmissionRatePPM > EmissionRateDenominator {
		return fmt.Errorf("emission rate %d ppm exceeds %d", p.EmissionRatePPM, EmissionRateDenominator)
	}
	if p.SplitGPU > maxSplitWeight || p.SplitGateway > maxSplitWeight || p.SplitValidator > maxSplitWeight {
		return fmt.Errorf("a split weight exceeds %d", maxSplitWeight)
	}
	if p.SplitGPU+p.SplitGateway+p.SplitValidator == 0 {
		return fmt.Errorf("the split weights are all zero")
	}
	builder, overflow := shared.CheckedSumUint64(p.BuilderTeam, p.BuilderInvestor, p.BuilderFoundation)
	if overflow || builder > BuilderRateDenominator {
		return fmt.Errorf("the builder rates exceed %d", BuilderRateDenominator)
	}
	if p.DecayDen == 0 || p.DecayNum > p.DecayDen {
		return fmt.Errorf("decay %d/%d is not a fraction in [0, 1]", p.DecayNum, p.DecayDen)
	}
	if p.PeriodDays == 0 {
		return fmt.Errorf("the decay period is zero days")
	}
	return nil
}

func (p DailyParams) builderRate() uint64 {
	return p.BuilderTeam + p.BuilderInvestor + p.BuilderFoundation
}

// BucketState is what one day hands to the next. All amounts are uto1.
type BucketState struct {
	// Day is the day to settle next, counted from 0 at genesis.
	Day uint64
	// Water is what earlier days left in the bucket.
	Water uint64
	// The daily quotas and the validator floor of the most recently settled
	// day. SettleDay decays them itself when Day starts a new period.
	SupplyQuota    uint64
	BuilderQuota   uint64
	ValidatorFloor uint64
}

// DayResult is the settlement of one day, in uto1.
type DayResult struct {
	Day uint64
	// The quotas and floor in force on this day, after any decay.
	SupplyQuota    uint64
	BuilderQuota   uint64
	ValidatorFloor uint64
	// WaterBefore + SupplyQuota is what the day had available.
	WaterBefore uint64
	// MaxOut bounds Paid.
	MaxOut uint64
	// Paid is the order-driven payout: GPU + Gateway + ValidatorShare.
	Paid           uint64
	GPU            uint64
	Gateway        uint64
	ValidatorShare uint64
	// ValidatorTopUp lifts the validators to the floor. It is drawn from the
	// bucket and never triggers a builder unlock.
	ValidatorTopUp uint64
	Team           uint64
	Investor       uint64
	Foundation     uint64
	// Overflow is the water above the bucket capacity, and OverflowBuilder the
	// builder quota that goes with it. Both go to the sealed treasury account.
	Overflow        uint64
	OverflowBuilder uint64
	WaterAfter      uint64
}

// SupplySideMint is what the day adds to MintTotals.SupplySide. The sum cannot
// wrap for a result of SettleDay: it is part of the day's available water.
func (r DayResult) SupplySideMint() uint64 {
	return r.Paid + r.ValidatorTopUp + r.Overflow
}

// BuilderSideMint is what the day adds to MintTotals.BuilderSide.
func (r DayResult) BuilderSideMint() uint64 {
	return r.Team + r.Investor + r.Foundation + r.OverflowBuilder
}

// CheckConservation verifies that no coin appeared or vanished:
//
//	WaterBefore + SupplyQuota = Paid + ValidatorTopUp + Overflow + WaterAfter
//	Paid = GPU + Gateway + ValidatorShare, Paid <= MaxOut
func (r DayResult) CheckConservation() error {
	in, inOverflow := shared.CheckedAddUint64(r.WaterBefore, r.SupplyQuota)
	out, outOverflow := shared.CheckedSumUint64(r.Paid, r.ValidatorTopUp, r.Overflow, r.WaterAfter)
	if inOverflow || outOverflow || in != out {
		return fmt.Errorf("day %d does not balance: in %d, out %d", r.Day, in, out)
	}
	split, overflow := shared.CheckedSumUint64(r.GPU, r.Gateway, r.ValidatorShare)
	if overflow || split != r.Paid {
		return fmt.Errorf("day %d split %d is not the payout %d", r.Day, split, r.Paid)
	}
	if r.Paid > r.MaxOut {
		return fmt.Errorf("day %d payout %d exceeds the limit %d", r.Day, r.Paid, r.MaxOut)
	}
	return nil
}

// DecayedQuota applies periods decays to first, rounding down each time, which
// is not the same as rounding first * (num/den)^periods once. The loop ends at
// zero or as soon as a step changes nothing, so a huge periods is harmless.
func DecayedQuota(first, num, den, periods uint64) (uint64, error) {
	if den == 0 || num > den {
		return 0, fmt.Errorf("decay %d/%d is not a fraction in [0, 1]", num, den)
	}
	quota := first
	for ; periods > 0 && quota > 0; periods-- {
		next := mulDivFloor(quota, num, den)
		if next == quota {
			break
		}
		quota = next
	}
	return quota, nil
}

// SettleDay settles state.Day for a qualified net flow (uto1) and returns the
// result and the state of the next day. It is pure, rounds every division
// down and computes products in 128 bits:
//
//	quotas  decay once when the day starts a new period
//	avail   = water + quota
//	max_out = min(avail, quota * relief)
//	paid    = min(floor(flow * rate), max_out)
//	split   = validator and gateway floored, remainder to GPU
//	top_up  = min(max(0, floor - validator), avail - paid)
//	builder = team and investor floored, remainder of the total to foundation
//	rest    = avail - paid - top_up
//	over    = max(0, rest - quota * cap_days), water' = rest - over
//
// On error nothing may be minted and state is unchanged.
func SettleDay(state BucketState, params DailyParams, flow uint64) (DayResult, BucketState, error) {
	fail := func(err error) (DayResult, BucketState, error) { return DayResult{}, state, err }
	if err := params.Validate(); err != nil {
		return fail(err)
	}
	nextDay, overflow := shared.CheckedAddUint64(state.Day, 1)
	if overflow {
		return fail(fmt.Errorf("the day counter overflows"))
	}

	result := DayResult{
		Day: state.Day, WaterBefore: state.Water,
		SupplyQuota: state.SupplyQuota, BuilderQuota: state.BuilderQuota, ValidatorFloor: state.ValidatorFloor,
	}
	if state.Day > 0 && state.Day%params.PeriodDays == 0 {
		result.SupplyQuota = mulDivFloor(result.SupplyQuota, params.DecayNum, params.DecayDen)
		result.BuilderQuota = mulDivFloor(result.BuilderQuota, params.DecayNum, params.DecayDen)
		result.ValidatorFloor = mulDivFloor(result.ValidatorFloor, params.DecayNum, params.DecayDen)
	}

	available, overflow := shared.CheckedAddUint64(state.Water, result.SupplyQuota)
	if overflow {
		return fail(fmt.Errorf("day %d available water overflows", state.Day))
	}
	// Saturating is exact here: the product is only compared with a uint64.
	result.MaxOut = min(available, shared.SaturatingMulUint64(result.SupplyQuota, params.ReliefMultiple))
	result.Paid = min(mulDivFloor(flow, params.EmissionRatePPM, EmissionRateDenominator), result.MaxOut)

	weights := params.SplitGPU + params.SplitGateway + params.SplitValidator
	result.ValidatorShare = mulDivFloor(result.Paid, params.SplitValidator, weights)
	result.Gateway = mulDivFloor(result.Paid, params.SplitGateway, weights)
	result.GPU = result.Paid - result.ValidatorShare - result.Gateway
	if result.ValidatorFloor > result.ValidatorShare {
		result.ValidatorTopUp = min(result.ValidatorFloor-result.ValidatorShare, available-result.Paid)
	}

	result.Team = mulDivFloor(result.Paid, params.BuilderTeam, BuilderRateDenominator)
	result.Investor = mulDivFloor(result.Paid, params.BuilderInvestor, BuilderRateDenominator)
	result.Foundation = mulDivFloor(result.Paid, params.builderRate(), BuilderRateDenominator) - result.Team - result.Investor

	rest := available - result.Paid - result.ValidatorTopUp
	if capacity := shared.SaturatingMulUint64(result.SupplyQuota, params.BucketCapDays); rest > capacity {
		result.Overflow = rest - capacity
	}
	result.OverflowBuilder = mulDivFloor(result.Overflow, params.builderRate(), BuilderRateDenominator)
	result.WaterAfter = rest - result.Overflow

	if err := result.CheckConservation(); err != nil {
		return fail(err)
	}
	return result, BucketState{
		Day: nextDay, Water: result.WaterAfter,
		SupplyQuota: result.SupplyQuota, BuilderQuota: result.BuilderQuota, ValidatorFloor: result.ValidatorFloor,
	}, nil
}

// mulDivFloor is floor(value * num / den) for num <= den and den > 0, where the
// quotient is at most value and so always fits.
func mulDivFloor(value, num, den uint64) uint64 {
	high, low := bits.Mul64(value, num)
	quotient, _ := bits.Div64(high, low, den)
	return quotient
}
