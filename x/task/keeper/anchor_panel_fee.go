package keeper

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Fees of Verifier panels.
//
// A task that was judged by a panel pays the panel from its verify share (the
// share of the price a verification round takes), in the task's own
// settlement plan: the Worker of such a task does not carry that share. Each
// drawn round other than the re-audit is worth one verify share, divided into
// one seat per member. A member that voted is paid its seat, less maintenance;
// the seat of a member that did not vote, or abstained, goes to the treasury.
// A member whose vote a re-audit overturned is not paid for the round either:
// its seat is not spent and stays with the user's refund. The panel round always fits the
// task's budget; the round on a late submission is paid only while the budget
// the user reserved for the task still covers a whole round fee. Whatever of
// the reservation is not spent goes back to the user with the task's refund.
//
// The re-audit is paid from the fee its opener put up, outside the plan.

// anchorPanelWithoutDecision reports a Verifier-panel audit that ended
// without a verdict: no decision in its round, no panel that could be formed,
// or a schedule that ran out.
func anchorPanelWithoutDecision(anchor *types.AnchorAuditState) bool {
	if anchor == nil || !isAnchorPanelAudit(*anchor) || anchor.TaskVerdict != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT {
		return false
	}
	// Before a position draw the Worker has done its part once it posts the
	// list. Missing chain randomness is not a panel without consensus.
	return !(isAnchorTwoStep(*anchor) && anchorListRecorded(*anchor) && len(anchor.Positions) == 0)
}

// anchorPanelUnverified reports a panel audit that settles without a
// decision: the task fails without a fault, nobody is paid and the user is
// refunded (ADR-0040 decision 6). Plan v0.6.9 paid the Worker of a drawn
// panel that stated nothing against it; plan v0.6.10-audit3 withdrew that,
// because members who fall silent or abstain have checked nothing. A round
// in which a member positively revealed PASS and nobody stated anything
// against the Worker does not end here: it closes as a provisional PASS
// (anchorPanelEndorsed), open to a re-audit like any published verdict.
func anchorPanelUnverified(anchor *types.AnchorAuditState) bool {
	return anchorPanelWithoutDecision(anchor)
}

// anchorPanelPaidRounds lists the rounds of an audit that are paid from the
// task: drawn, closed, and not the re-audit.
func anchorPanelPaidRounds(anchor *types.AnchorAuditState) []types.AnchorPanelRoundState {
	if anchor == nil || !isAnchorPanelAudit(*anchor) || anchorPanelUnverified(anchor) {
		// An audit that settles without a decision pays nobody.
		return nil
	}
	var rounds []types.AnchorPanelRoundState
	for _, round := range anchor.PanelRounds {
		if len(round.Members) == 0 || round.ClosedHeight == 0 ||
			round.Kind == types.AnchorPanelRoundKindV1_ANCHOR_PANEL_ROUND_KIND_V1_REAUDIT {
			continue
		}
		rounds = append(rounds, round)
	}
	return rounds
}

// anchorOverturnedSet is the set of members whose vote a re-audit overturned.
func anchorOverturnedSet(anchor *types.AnchorAuditState) map[string]bool {
	if anchor == nil {
		return nil
	}
	set := map[string]bool{}
	for _, member := range anchorOverturnedVoters(*anchor) {
		set[member] = true
	}
	return set
}

// appendAnchorPanelPayouts adds the payouts of the paid panel rounds to a
// settlement plan under construction and returns the updated payouts, the
// seat value of the first round, the updated net and maintenance totals and
// the seats of members that did not vote (already inside the maintenance
// total). committedElsewhere is what the plan already spends outside the
// payouts: the gas reimbursements and, under fee rule 3, the routing fee and
// the model revenue.
func appendAnchorPanelPayouts(
	payouts []types.VerifierPayoutV1,
	rounds []types.AnchorPanelRoundState,
	overturned map[string]bool,
	roundFee, maintenanceBps, totalNet, totalMaintenance, committedElsewhere, reserved uint64,
) ([]types.VerifierPayoutV1, uint64, uint64, uint64, uint64, error) {
	firstSeat, unpaidSeats := uint64(0), uint64(0)
	index := uint32(len(payouts))
	for number, round := range rounds {
		committed, ok := checkedAddU64(totalNet, totalMaintenance)
		if ok {
			committed, ok = checkedAddU64(committed, committedElsewhere)
		}
		if ok {
			committed, ok = checkedAddU64(committed, roundFee)
		}
		if !ok || committed > reserved || roundFee == 0 {
			break
		}
		seat := roundFee / uint64(len(round.Members))
		if number == 0 {
			firstSeat = seat
		}
		for _, member := range round.Members {
			// A member that did not vote, or abstained, earns no seat: its seat
			// goes to the treasury.
			if vote, voted := anchorPanelVoteOf(round, member); !voted || vote.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT {
				totalMaintenance += seat
				unpaidSeats += seat
				continue
			}
			if overturned[member] {
				continue
			}
			maintenance, ok := mulDivFloorRound(seat, maintenanceBps, uint64(types.BasisPointsMaximum))
			if !ok || maintenance > seat {
				return nil, 0, 0, 0, 0, fmt.Errorf("panel seat maintenance is out of range")
			}
			totalNet += seat - maintenance
			totalMaintenance += maintenance
			payouts = append(payouts, types.VerifierPayoutV1{
				OperatorAddress: member, SelectedVerifierIndex: index,
				Gross: shared.NewAmount(seat), Maintenance: shared.NewAmount(maintenance), Net: shared.NewAmount(seat - maintenance),
			})
			index++
		}
	}
	return payouts, firstSeat, totalNet, totalMaintenance, unpaidSeats, nil
}
