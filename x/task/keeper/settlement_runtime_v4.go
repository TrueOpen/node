package keeper

import (
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// buildSettlementPlanV4 is BuildSettlementPlan under fee rule 4.
//
// T = floor(n * price_bid / 1e6) is what the user pays. When the verdict is
// PASS and the Worker is not falsified, T is split by types.FeeRuleV4Split
// into the treasury, Builder, Validator, royalty and compute (C) shares, and
// C is divided between the Verifiers and the Worker:
//
//   - a task verified by a round-1 cluster pays each selected Verifier slot
//     floor(Verify / selected_count) and each panel round of an anchor audit
//     one Verify, divided into one seat per member; a seat nobody collects
//     (absent, minority, silent or overturned) stays with the Worker;
//   - a V1 protocol task pays Verify into the audit pool, which pays the
//     Verifiers of the audited tasks (the pool replaces the per-task seat);
//   - a task nobody verifies leaves all of C to the Worker.
//
// Every share is floored on its own and the remainder is the Worker's, so the
// shares add up to T exactly. When the Worker is not paid, no protocol share
// and no royalty is charged: only the Verifier seats are, at the value they
// would have had, and the rest is refunded. Nothing carries maintenance.
func (k Keeper) buildSettlementPlanV4(
	ctx context.Context,
	inputs settlementInputs,
	facts types.SettlementFactsV1,
	settlementID []byte,
	reimbursements []types.TaskGasReimbursementV1,
) (types.SettlementPlanV1, types.TaskSettlementBillV1, error) {
	fail := func(err error) (types.SettlementPlanV1, types.TaskSettlementBillV1, error) {
		return types.SettlementPlanV1{}, types.TaskSettlementBillV1{}, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	budget := inputs.Budget
	if err := types.ValidateFeeRuleV4Budget(budget); err != nil {
		return fail(err)
	}
	priceBid, err := shared.ParseAmount(budget.PriceBid)
	if err != nil {
		return fail(fmt.Errorf("price_bid: %w", err))
	}
	originalReserved, err := shared.ParseAmount(budget.OriginalReservedAmount)
	if err != nil {
		return fail(fmt.Errorf("original_reserved_amount: %w", err))
	}
	applyStartReserved, err := shared.ParseAmount(budget.ReservedAmount)
	if err != nil {
		return fail(fmt.Errorf("reserved_amount: %w", err))
	}
	if applyStartReserved > originalReserved {
		return fail(fmt.Errorf("reserved_amount exceeds the original reservation"))
	}
	n := inputs.EffectiveResult.GeneratedTokenCount
	if budget.MaxOutputTokens == 0 || n > budget.MaxOutputTokens {
		return fail(fmt.Errorf("generated_token_count exceeds the frozen Task max_output_tokens"))
	}
	gross, ok := mulDivFloorRound(n, priceBid, 1_000_000)
	if !ok {
		return fail(fmt.Errorf("worker gross overflows"))
	}
	split, err := types.BudgetFeeRuleV4Split(budget, gross)
	if err != nil {
		return fail(err)
	}
	pays := facts.Verdict == types.TaskVerdict_TASK_VERDICT_PASS && !inputs.isDisqualified(inputs.Assignment.WinnerWorker)
	panelRounds := anchorPanelPaidRounds(inputs.Anchor)

	// Verifier seats, paid whether or not the Worker is.
	payouts := make([]types.VerifierPayoutV1, 0, len(inputs.Round1Cluster))
	seatsPaid, verifyAllocated, verifierSlotGross := uint64(0), uint64(0), uint64(0)
	appendPayout := func(operator string, index uint32, seat uint64) error {
		next, ok := checkedAddU64(seatsPaid, seat)
		if !ok {
			return fmt.Errorf("verifier payouts overflow")
		}
		seatsPaid = next
		payouts = append(payouts, types.VerifierPayoutV1{
			OperatorAddress: operator, SelectedVerifierIndex: index,
			Gross: shared.NewAmount(seat), Maintenance: shared.NewAmount(0), Net: shared.NewAmount(seat),
		})
		return nil
	}
	if len(inputs.Round1Cluster) > 0 {
		verifyAllocated = split.Verify
		if selected := uint64(inputs.EffectiveResultSelectedCount()); selected > 0 {
			verifierSlotGross = split.Verify / selected
		}
		for _, member := range inputs.Round1Cluster {
			if inputs.isDisqualified(member.VerifierOperatorAddress) {
				continue
			}
			if err := appendPayout(member.VerifierOperatorAddress, member.SelectedVerifierIndex, verifierSlotGross); err != nil {
				return fail(err)
			}
		}
	}
	if inputs.AnchorOnly && len(panelRounds) > 0 && split.Verify > 0 {
		// Each paid round is worth one Verify, all of them out of C.
		overturned := anchorOverturnedSet(inputs.Anchor)
		index := uint32(len(payouts))
		for number, round := range panelRounds {
			next, ok := checkedAddU64(verifyAllocated, split.Verify)
			if !ok || next > split.Compute {
				break
			}
			verifyAllocated = next
			seat := split.Verify / uint64(len(round.Members))
			if number == 0 {
				verifierSlotGross = seat
			}
			for _, member := range round.Members {
				if vote, voted := anchorPanelVoteOf(round, member); !voted || vote.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT {
					continue
				}
				if overturned[member] {
					continue
				}
				if err := appendPayout(member, index, seat); err != nil {
					return fail(err)
				}
				index++
			}
		}
	}
	if seatsPaid > split.Compute {
		return fail(fmt.Errorf("verifier seats exceed the compute share"))
	}

	var treasury, builder, validator, royalty, workerGross, workerFromSeats, poolShare uint64
	if pays {
		treasury, builder, validator, royalty = split.Treasury, split.Builder, split.Validator, split.Royalty
		if inputs.V1Draw {
			// V1 protocol: the verify share goes to the audit pool whether or
			// not this task is audited.
			poolShare = split.Verify
		}
		verifySpent, ok := checkedAddU64(seatsPaid, poolShare)
		if !ok || verifySpent > split.Compute {
			return fail(fmt.Errorf("verification spend exceeds the compute share"))
		}
		workerGross = split.Compute - verifySpent
		if verifyAllocated > seatsPaid {
			workerFromSeats = min(verifyAllocated-seatsPaid, workerGross)
		}
	}
	if err := requireWithinFeeMaxima(budget, builder, royalty); err != nil {
		return fail(err)
	}

	totalGas := uint64(0)
	for i, item := range reimbursements {
		amount, err := shared.ParseAmount(item.ReimbursedAmount)
		if err != nil {
			return fail(fmt.Errorf("gas reimbursement %d: %w", i, err))
		}
		if totalGas, ok = checkedAddU64(totalGas, amount); !ok {
			return fail(fmt.Errorf("gas reimbursement total overflows"))
		}
	}
	maintenance, ok := checkedAddU64(treasury, poolShare)
	if !ok {
		return fail(fmt.Errorf("settlement maintenance total overflows"))
	}
	spent, overflow := shared.CheckedSumUint64(workerGross, seatsPaid, maintenance, builder, royalty, validator, totalGas)
	if overflow {
		return fail(fmt.Errorf("settlement spend overflows"))
	}
	if spent > applyStartReserved {
		return fail(fmt.Errorf("settlement spend exceeds the reserved escrow"))
	}
	refund := applyStartReserved - spent

	bill := types.TaskSettlementBillV1{
		WorkerOperatorAddress: inputs.Assignment.WinnerWorker,
		InferReceiptRef:       append([]byte(nil), inputs.Infer.InferReceiptHash...),
		FeeRuleVersion:        budget.FeeRuleVersion,
		GeneratedTokenCount:   n,
		WorkUnit:              n,
	}
	billHash, err := types.SettlementBillHash(bill)
	if err != nil {
		return fail(err)
	}
	gasHash, err := types.GasReimbursementsHash(sdkCtx.ChainID(), inputs.Core.TaskId, reimbursements)
	if err != nil {
		return fail(err)
	}
	factsHash, err := types.SettlementFactsHash(sdkCtx.ChainID(), settlementID, facts)
	if err != nil {
		return fail(err)
	}
	summaryHash := inputs.Summary.GetTaskRoundSummaryHash()
	if len(summaryHash) != types.Hash32Len {
		return fail(fmt.Errorf("task round summary hash is not frozen"))
	}
	plan := types.SettlementPlanV1{
		TaskId: append([]byte(nil), inputs.Core.TaskId...), SettlementId: append([]byte(nil), settlementID...),
		FeeRuleVersion: budget.FeeRuleVersion, EffectiveVerifyRound: inputs.EffectiveRound,
		GeneratedTokenCount: n, WorkUnit: n,
		WorkerGross: shared.NewAmount(workerGross), WorkerMaintenance: shared.NewAmount(0),
		WorkerNet: shared.NewAmount(workerGross), VerifierSlotGross: shared.NewAmount(verifierSlotGross),
		VerifierPayouts: payouts, GasReimbursements: reimbursements, GasReimbursementsHash: gasHash[:],
		MaintenanceFee: shared.NewAmount(maintenance), RefundAmount: shared.NewAmount(refund),
		OriginalReservedAmount: budget.OriginalReservedAmount,
		SettlementFactsHash:    factsHash[:], TaskRoundSummaryHash: append([]byte(nil), summaryHash...),
		SettlementBillHash: billHash[:],
		// The part of the Worker's share that is Verifier seats nobody
		// collected, listed as its verify share.
		WorkerVerifyShareGross:       shared.NewAmount(workerFromSeats),
		WorkerVerifyShareMaintenance: shared.NewAmount(0),
		UnpaidSeatTotal:              shared.NewAmount(poolShare),
	}
	setPlanFeeSnapshots(&plan, budget, builder, royalty)
	setPlanFeeRuleV4Fields(&plan, budget, treasury, validator)
	return plan, bill, nil
}

// setPlanFeeRuleV4Fields writes SettlementPlanV1 fields 29-33.
func setPlanFeeRuleV4Fields(plan *types.SettlementPlanV1, budget types.TaskBudgetState, treasury, validator uint64) {
	plan.TreasuryBps, plan.TreasuryFee = budget.TreasuryBpsSnapshot, shared.NewAmount(treasury)
	plan.ValidatorBps, plan.ValidatorFee = budget.ValidatorBpsSnapshot, shared.NewAmount(validator)
	plan.VerifyShareBps = budget.VerifyRatioBpsSnapshot
}
