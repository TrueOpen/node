package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// FeeRuleV4SplitV1 is the fee rule 4 split of T, the list price of the billed
// work units (floor(n * price_bid / 1e6)), which is what the user pays for
// the task. Each share is floored on its own; the rounding remainder stays in
// Compute, the Worker's part:
//
//	Treasury  = floor(T * treasury_bps / 10000)
//	Builder   = floor(T * builder_bps / 10000)
//	Validator = floor(T * validator_bps / 10000)
//	Pool      = T - Treasury - Builder - Validator
//	Royalty   = floor(Pool * royalty_bps / 10000)
//	Compute   = Pool - Royalty
//	Verify    = floor(Compute * verify_share_bps / 10000)
//
// Verify is the part of Compute a verified task pays its Verifiers (or the
// V1 audit pool); what no Verifier collects stays with the Worker.
type FeeRuleV4SplitV1 struct {
	Gross     uint64
	Treasury  uint64
	Builder   uint64
	Validator uint64
	Pool      uint64
	Royalty   uint64
	Compute   uint64
	Verify    uint64
}

// FeeRuleV4Split computes the fee rule 4 split of gross. It refuses rates
// that do not leave a non-negative pool; with valid parameters it cannot
// fail.
func FeeRuleV4Split(gross uint64, treasuryBps, builderBps, validatorBps, royaltyBps, verifyShareBps uint32) (FeeRuleV4SplitV1, error) {
	if uint64(treasuryBps)+uint64(builderBps)+uint64(validatorBps) > uint64(BasisPointsMaximum) ||
		royaltyBps > BasisPointsMaximum || verifyShareBps > BasisPointsMaximum {
		return FeeRuleV4SplitV1{}, fmt.Errorf("fee rule %d rates are out of range", TaskFeeRuleVersionV4)
	}
	split := FeeRuleV4SplitV1{Gross: gross}
	var ok bool
	if split.Treasury, ok = mulDivFloorUint64(gross, uint64(treasuryBps), uint64(BasisPointsMaximum)); !ok {
		return FeeRuleV4SplitV1{}, fmt.Errorf("treasury share overflows")
	}
	if split.Builder, ok = mulDivFloorUint64(gross, uint64(builderBps), uint64(BasisPointsMaximum)); !ok {
		return FeeRuleV4SplitV1{}, fmt.Errorf("builder share overflows")
	}
	if split.Validator, ok = mulDivFloorUint64(gross, uint64(validatorBps), uint64(BasisPointsMaximum)); !ok {
		return FeeRuleV4SplitV1{}, fmt.Errorf("validator share overflows")
	}
	protocol := split.Treasury + split.Builder + split.Validator
	if protocol < split.Treasury || protocol > gross {
		return FeeRuleV4SplitV1{}, fmt.Errorf("protocol shares exceed the gross")
	}
	split.Pool = gross - protocol
	if split.Royalty, ok = mulDivFloorUint64(split.Pool, uint64(royaltyBps), uint64(BasisPointsMaximum)); !ok {
		return FeeRuleV4SplitV1{}, fmt.Errorf("royalty overflows")
	}
	split.Compute = split.Pool - split.Royalty
	if split.Verify, ok = mulDivFloorUint64(split.Compute, uint64(verifyShareBps), uint64(BasisPointsMaximum)); !ok {
		return FeeRuleV4SplitV1{}, fmt.Errorf("verify share overflows")
	}
	return split, nil
}

// BudgetFeeRuleV4Split is FeeRuleV4Split at the rates a fee rule 4 budget
// froze at admission: the Builder share in the routing fee snapshot, the
// royalty in the model revenue snapshot and the verify share in the verify
// ratio snapshot.
func BudgetFeeRuleV4Split(budget TaskBudgetState, gross uint64) (FeeRuleV4SplitV1, error) {
	if budget.FeeRuleVersion != TaskFeeRuleVersionV4 {
		return FeeRuleV4SplitV1{}, fmt.Errorf("task budget is not fee rule %d", TaskFeeRuleVersionV4)
	}
	return FeeRuleV4Split(gross, budget.TreasuryBpsSnapshot, budget.RoutingFeeBpsSnapshot, budget.ValidatorBpsSnapshot,
		budget.ModelRevenueBpsSnapshot, budget.VerifyRatioBpsSnapshot)
}

// TaskVerifyShareOfGross is the verify share of a task for a billed gross:
// gross * verify_ratio_bps_snapshot under fee rules 2 and 3, where the user
// pays it on top of the gross, and the Verify part of the fee rule 4 split,
// which is taken out of the gross.
func TaskVerifyShareOfGross(budget TaskBudgetState, gross uint64) (uint64, error) {
	if budget.FeeRuleVersion == TaskFeeRuleVersionV4 {
		split, err := BudgetFeeRuleV4Split(budget, gross)
		if err != nil {
			return 0, err
		}
		return split.Verify, nil
	}
	share, ok := mulDivFloorUint64(gross, uint64(budget.VerifyRatioBpsSnapshot), uint64(BasisPointsMaximum))
	if !ok {
		return 0, fmt.Errorf("verify share overflows")
	}
	return share, nil
}

// FeeRuleV4Maxima are the admission maxima of the two shares a fee rule 4
// budget names a payee for, at worker_max. They are taken out of the order,
// not reserved on top of it.
func FeeRuleV4Maxima(workerMax uint64, p TaskFeeParamsV1, royaltyBps uint32) (builderMax, royaltyMax uint64, err error) {
	split, err := FeeRuleV4Split(workerMax, p.TreasuryBps, p.BuilderBps, p.ValidatorBps, royaltyBps, p.VerifyShareBps)
	if err != nil {
		return 0, 0, err
	}
	return split.Builder, split.Royalty, nil
}

// ValidateFeeRuleV4Budget checks a fee rule 4 budget's snapshots: bounded
// rates, both payees, no verify share reserved on top, and each maximum equal
// to the split of worker_max.
func ValidateFeeRuleV4Budget(budget TaskBudgetState) error {
	if budget.MaintenanceRateBpsSnapshot != 0 || !amountIsZeroOrUnset(budget.VerifyMax) {
		return fmt.Errorf("a fee rule %d task budget carries no maintenance rate and no verify_max", TaskFeeRuleVersionV4)
	}
	workerMax, err := shared.ParseAmount(budget.WorkerMax)
	if err != nil {
		return fmt.Errorf("worker_max: %w", err)
	}
	split, err := BudgetFeeRuleV4Split(budget, workerMax)
	if err != nil {
		return err
	}
	for _, fee := range []struct {
		name    string
		maximum shared.Amount
		want    uint64
		payee   string
	}{
		{"routing_fee", budget.RoutingFeeMax, split.Builder, budget.RoutingFeePayee},
		{"model_revenue", budget.ModelRevenueMax, split.Royalty, budget.ModelRevenuePayee},
	} {
		maximum, err := shared.ParseAmount(fee.maximum)
		if err != nil {
			return fmt.Errorf("%s_max: %w", fee.name, err)
		}
		if maximum != fee.want {
			return fmt.Errorf("%s_max is not the fee rule %d share of worker_max", fee.name, TaskFeeRuleVersionV4)
		}
		if _, err := CanonicalOperatorAddressBytes(fee.name+"_payee", fee.payee); err != nil {
			return err
		}
	}
	return nil
}

// RequireFeeRuleV4BudgetFieldsUnset refuses a fee rule 2 or 3 budget that sets
// a fee rule 4 field.
func RequireFeeRuleV4BudgetFieldsUnset(budget TaskBudgetState) error {
	if budget.TreasuryBpsSnapshot != 0 || budget.ValidatorBpsSnapshot != 0 {
		return fmt.Errorf("a fee rule %d task budget must leave fields 25-26 zero", budget.FeeRuleVersion)
	}
	return nil
}

// Fee rule 4 store prefixes. Both stores stay empty on a chain whose fee rule
// is not 4.
var (
	PendingFeeChangeKey      = MustVersionedStorePrefix("fee_v4_pending_fee_change", CurrentStoreSchemaVersion)
	BuilderTeeAttestationKey = MustVersionedStorePrefix("fee_v4_builder_tee", CurrentStoreSchemaVersion)
)
