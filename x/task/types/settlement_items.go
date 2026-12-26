package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// SettlementItems derives where every amount of a settled task went, in
// SettlementItemKindV1 order. It is the one derivation the settled event and
// QuerySettlement share, so both always list the same items. The list is not
// committed by any hash: it is a pure function of the plan, the Worker, the
// session owner and whether the Worker's net was held for its batch.
//
// Zero amounts are omitted. Fee rule 2 lists worker_net and maintenance_fee
// whole, because that rule does not split out the verify share or the unpaid
// panel seats.
func SettlementItems(plan SettlementPlanV1, worker, sessionOwner string, workerNetHeldForBatch bool) ([]SettlementItemV1, error) {
	var items []SettlementItemV1
	add := func(kind SettlementItemKindV1, beneficiary string, amount uint64, held bool) error {
		if amount == 0 {
			return nil
		}
		if beneficiary == "" && kind != SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_NETWORK_FEE &&
			kind != SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_UNPAID_SEAT &&
			kind != SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_VALIDATOR_FEE {
			return fmt.Errorf("settlement item %s has an amount but no beneficiary", kind)
		}
		items = append(items, SettlementItemV1{Kind: kind, Beneficiary: beneficiary, Amount: shared.NewAmount(amount), HeldForBatch: held})
		return nil
	}
	amount := func(name string, value shared.Amount) (uint64, error) {
		parsed, err := shared.ParseAmount(value)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", name, err)
		}
		return parsed, nil
	}
	workerNet, err := amount("worker_net", plan.WorkerNet)
	if err != nil {
		return nil, err
	}
	maintenance, err := amount("maintenance_fee", plan.MaintenanceFee)
	if err != nil {
		return nil, err
	}
	refund, err := amount("refund_amount", plan.RefundAmount)
	if err != nil {
		return nil, err
	}
	var shareNet, unpaid, routing, model, validator uint64
	switch plan.FeeRuleVersion {
	case TaskFeeRuleVersionV2:
		if err := requireFeeRule2PlanFields(plan); err != nil {
			return nil, err
		}
	case TaskFeeRuleVersionV3, TaskFeeRuleVersionV4:
		if plan.FeeRuleVersion == TaskFeeRuleVersionV3 {
			if err := requireFeeRule3PlanFields(plan); err != nil {
				return nil, err
			}
		} else if validator, err = amount("validator_fee", plan.ValidatorFee); err != nil {
			return nil, err
		}
		shareGross, err := amount("worker_verify_share_gross", plan.WorkerVerifyShareGross)
		if err != nil {
			return nil, err
		}
		shareMaintenance, err := amount("worker_verify_share_maintenance", plan.WorkerVerifyShareMaintenance)
		if err != nil {
			return nil, err
		}
		if shareMaintenance > shareGross {
			return nil, fmt.Errorf("worker verify share maintenance exceeds its gross")
		}
		shareNet = shareGross - shareMaintenance
		if shareNet > workerNet {
			return nil, fmt.Errorf("worker verify share exceeds worker_net")
		}
		if unpaid, err = amount("unpaid_seat_total", plan.UnpaidSeatTotal); err != nil {
			return nil, err
		}
		if unpaid > maintenance {
			return nil, fmt.Errorf("unpaid_seat_total exceeds maintenance_fee")
		}
		if routing, err = amount("routing_fee", plan.RoutingFee); err != nil {
			return nil, err
		}
		if model, err = amount("model_revenue", plan.ModelRevenue); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("settlement plan fee_rule_version %d is not registered", plan.FeeRuleVersion)
	}

	// worker_net - share_net is the inference net: worker_net is the sum of the
	// two parts, each with its own maintenance.
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_WORKER_INFERENCE, worker, workerNet-shareNet, workerNetHeldForBatch); err != nil {
		return nil, err
	}
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_WORKER_VERIFY_SHARE, worker, shareNet, workerNetHeldForBatch); err != nil {
		return nil, err
	}
	for i, payout := range plan.VerifierPayouts {
		net, err := amount(fmt.Sprintf("verifier_payouts[%d].net", i), payout.Net)
		if err != nil {
			return nil, err
		}
		if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_VERIFIER_FEE, payout.OperatorAddress, net, false); err != nil {
			return nil, err
		}
	}
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_ROUTING_FEE, plan.RoutingFeePayee, routing, false); err != nil {
		return nil, err
	}
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_MODEL_REVENUE, plan.ModelRevenuePayee, model, false); err != nil {
		return nil, err
	}
	for i, item := range plan.GasReimbursements {
		reimbursed, err := amount(fmt.Sprintf("gas_reimbursements[%d].reimbursed_amount", i), item.ReimbursedAmount)
		if err != nil {
			return nil, err
		}
		if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_GAS_REIMBURSEMENT, item.FeePayer, reimbursed, false); err != nil {
			return nil, err
		}
	}
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_NETWORK_FEE, "", maintenance-unpaid, false); err != nil {
		return nil, err
	}
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_UNPAID_SEAT, "", unpaid, false); err != nil {
		return nil, err
	}
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_REFUND, sessionOwner, refund, false); err != nil {
		return nil, err
	}
	if err := add(SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_VALIDATOR_FEE, "", validator, false); err != nil {
		return nil, err
	}
	return items, nil
}

// ValidateTaskBudgetFeeRule checks TaskBudgetState fields 19-24 against the
// budget's fee rule: zero or empty under fee rule 2, and under fee rule 3 the
// admission snapshots, with each maximum equal to the one its rate gives.
func ValidateTaskBudgetFeeRule(budget TaskBudgetState) error {
	switch budget.FeeRuleVersion {
	case TaskFeeRuleVersionV2:
		if budget.RoutingFeeBpsSnapshot != 0 || budget.ModelRevenueBpsSnapshot != 0 ||
			!amountIsZeroOrUnset(budget.RoutingFeeMax) || !amountIsZeroOrUnset(budget.ModelRevenueMax) ||
			budget.RoutingFeePayee != "" || budget.ModelRevenuePayee != "" {
			return fmt.Errorf("a fee rule %d task budget must leave the routing fee and model revenue fields empty", TaskFeeRuleVersionV2)
		}
		return RequireFeeRuleV4BudgetFieldsUnset(budget)
	case TaskFeeRuleVersionV3:
		if err := RequireFeeRuleV4BudgetFieldsUnset(budget); err != nil {
			return err
		}
	case TaskFeeRuleVersionV4:
		return ValidateFeeRuleV4Budget(budget)
	default:
		return fmt.Errorf("task budget fee_rule_version %d is not registered", budget.FeeRuleVersion)
	}
	workerMax, err := shared.ParseAmount(budget.WorkerMax)
	if err != nil {
		return fmt.Errorf("worker_max: %w", err)
	}
	for _, fee := range []struct {
		name    string
		bps     uint32
		maximum shared.Amount
		payee   string
	}{
		{"routing_fee", budget.RoutingFeeBpsSnapshot, budget.RoutingFeeMax, budget.RoutingFeePayee},
		{"model_revenue", budget.ModelRevenueBpsSnapshot, budget.ModelRevenueMax, budget.ModelRevenuePayee},
	} {
		if fee.bps > BasisPointsMaximum {
			return fmt.Errorf("%s_bps_snapshot exceeds %d", fee.name, BasisPointsMaximum)
		}
		maximum, err := shared.ParseAmount(fee.maximum)
		if err != nil {
			return fmt.Errorf("%s_max: %w", fee.name, err)
		}
		want, ok := mulDivFloorUint64(workerMax, uint64(fee.bps), uint64(BasisPointsMaximum))
		if !ok || maximum != want {
			return fmt.Errorf("%s_max is not worker_max at its rate snapshot", fee.name)
		}
		if _, err := CanonicalOperatorAddressBytes(fee.name+"_payee", fee.payee); err != nil {
			return err
		}
	}
	return nil
}

// ValidateTaskSettlementFeeRule checks TaskSettlementState fields 29-37 against
// the settlement's fee rule: zero or empty under fee rule 2, canonical amounts,
// bounded rates and both payees under fee rule 3. Field 38 is a plain flag.
func ValidateTaskSettlementFeeRule(state TaskSettlementState) error {
	plan := SettlementPlanV1{
		FeeRuleVersion: state.FeeRuleVersion, WorkerGross: state.WorkerGross, WorkerMaintenance: state.WorkerMaintenance,
		WorkerVerifyShareGross: state.WorkerVerifyShareGross, WorkerVerifyShareMaintenance: state.WorkerVerifyShareMaintenance,
		UnpaidSeatTotal: state.UnpaidSeatTotal, MaintenanceFee: state.MaintenanceFee,
		RoutingFeeBps: state.RoutingFeeBps, RoutingFeePayee: state.RoutingFeePayee, RoutingFee: state.RoutingFee,
		ModelRevenueBps: state.ModelRevenueBps, ModelRevenuePayee: state.ModelRevenuePayee, ModelRevenue: state.ModelRevenue,
		TreasuryBps: state.TreasuryBps, TreasuryFee: state.TreasuryFee, ValidatorBps: state.ValidatorBps,
		ValidatorFee: state.ValidatorFee, VerifyShareBps: state.VerifyShareBps,
	}
	switch state.FeeRuleVersion {
	case TaskFeeRuleVersionV2:
		return requireFeeRule2PlanFields(plan)
	case TaskFeeRuleVersionV3:
		if err := requireFeeRule3PlanFields(plan); err != nil {
			return err
		}
	case TaskFeeRuleVersionV4:
		if err := validateFeeRuleV4SettlementFields(plan); err != nil {
			return err
		}
	default:
		return fmt.Errorf("task settlement fee_rule_version %d is not registered", state.FeeRuleVersion)
	}
	if plan.RoutingFeeBps > BasisPointsMaximum || plan.ModelRevenueBps > BasisPointsMaximum {
		return fmt.Errorf("settlement fee rates exceed %d", BasisPointsMaximum)
	}
	for _, payee := range []struct{ name, address string }{
		{"routing_fee_payee", plan.RoutingFeePayee}, {"model_revenue_payee", plan.ModelRevenuePayee},
	} {
		if _, err := CanonicalOperatorAddressBytes(payee.name, payee.address); err != nil {
			return err
		}
	}
	values := map[string]uint64{}
	for _, item := range []struct {
		name   string
		amount shared.Amount
	}{
		{"worker_gross", plan.WorkerGross}, {"worker_maintenance", plan.WorkerMaintenance},
		{"worker_verify_share_gross", plan.WorkerVerifyShareGross},
		{"worker_verify_share_maintenance", plan.WorkerVerifyShareMaintenance},
		{"unpaid_seat_total", plan.UnpaidSeatTotal}, {"maintenance_fee", plan.MaintenanceFee},
		{"routing_fee", plan.RoutingFee}, {"model_revenue", plan.ModelRevenue},
	} {
		value, err := shared.ParseAmount(item.amount)
		if err != nil {
			return fmt.Errorf("%s: %w", item.name, err)
		}
		values[item.name] = value
	}
	switch {
	case values["worker_verify_share_gross"] > values["worker_gross"],
		values["worker_verify_share_maintenance"] > values["worker_verify_share_gross"],
		values["worker_verify_share_maintenance"] > values["worker_maintenance"]:
		return fmt.Errorf("worker verify share is not part of the Worker's gross and maintenance")
	case values["unpaid_seat_total"] > values["maintenance_fee"]:
		return fmt.Errorf("unpaid_seat_total exceeds maintenance_fee")
	}
	return nil
}

// validateFeeRuleV4SettlementFields checks fields 29-33 of a fee rule 4
// settlement: bounded rates, canonical amounts, and the treasury share inside
// the maintenance total.
func validateFeeRuleV4SettlementFields(plan SettlementPlanV1) error {
	if uint64(plan.TreasuryBps)+uint64(plan.RoutingFeeBps)+uint64(plan.ValidatorBps) > uint64(BasisPointsMaximum) ||
		plan.VerifyShareBps > BasisPointsMaximum {
		return fmt.Errorf("fee rule %d settlement rates are out of range", TaskFeeRuleVersionV4)
	}
	treasury, err := shared.ParseAmount(plan.TreasuryFee)
	if err != nil {
		return fmt.Errorf("treasury_fee: %w", err)
	}
	if _, err := shared.ParseAmount(plan.ValidatorFee); err != nil {
		return fmt.Errorf("validator_fee: %w", err)
	}
	maintenance, err := shared.ParseAmount(plan.MaintenanceFee)
	if err != nil {
		return fmt.Errorf("maintenance_fee: %w", err)
	}
	unpaid, err := shared.ParseAmount(plan.UnpaidSeatTotal)
	if err != nil {
		return fmt.Errorf("unpaid_seat_total: %w", err)
	}
	if total, overflow := shared.CheckedAddUint64(treasury, unpaid); overflow || total != maintenance {
		return fmt.Errorf("a fee rule %d maintenance_fee must be treasury_fee + unpaid_seat_total", TaskFeeRuleVersionV4)
	}
	return nil
}
