package keeper

import (
	"context"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// recordSettlementPerformance counts a normal settlement: the Worker when it
// is paid, and every Verifier selected in any round of the task, with whether
// it earned a seat fee and whether its result matched the final conclusion.
func (k Keeper) recordSettlementPerformance(ctx context.Context, inputs settlementInputs, facts types.SettlementFactsV1, plan types.SettlementPlanV1, height uint64) {
	k.notePerformance(ctx, "settlement", func(ctx context.Context) error {
		bucket, anchor, err := k.taskPerformanceBucket(ctx, inputs.Core.ModelId, inputs.Core.ProfileVersion)
		if err != nil {
			return err
		}
		verifiers, err := k.settledVerifierSelections(ctx, inputs, plan)
		if err != nil {
			return err
		}
		return k.hubKeeper.RecordSettlementPerformance(ctx, hubtypes.SettlementPerformanceFact{
			BucketID: bucket, AnchorBucket: anchor, Height: height,
			Worker:       inputs.Assignment.WinnerWorker,
			WorkerPaid:   facts.Verdict == types.TaskVerdict_TASK_VERDICT_PASS && !inputs.isDisqualified(inputs.Assignment.WinnerWorker),
			RecordHeight: inputs.Core.CreatedHeight, ReceiptHeight: inputs.Infer.ReceiptHeight,
			GeneratedTokens: plan.GeneratedTokenCount, Verifiers: verifiers,
		})
	})
}

// settledVerifierSelections lists every Verifier selection of the task.
// Round-1 seats are paid by the plan and a challenge round's by its applied
// round effects; with logprob verification a paid seat is a reliable one.
// Anchor panel members are paid by the plan, and are reliable when their
// revealed result matched the conclusion the audit ended on.
func (k Keeper) settledVerifierSelections(ctx context.Context, inputs settlementInputs, plan types.SettlementPlanV1) ([]hubtypes.VerifierSelectionFact, error) {
	planPaid := make(map[string]bool, len(plan.VerifierPayouts))
	for _, payout := range plan.VerifierPayouts {
		if gross, err := shared.ParseAmount(payout.Gross); err == nil && gross != 0 {
			planPaid[payout.OperatorAddress] = true
		}
	}
	var out []hubtypes.VerifierSelectionFact
	for _, selected := range inputs.Round1Assignment.SelectedVerifiers {
		paid := planPaid[selected.OperatorAddress]
		out = append(out, hubtypes.VerifierSelectionFact{Operator: selected.OperatorAddress, Paid: paid, Reliable: paid})
	}
	challenge, err := k.challengeRoundSelections(ctx, inputs)
	if err != nil {
		return nil, err
	}
	out = append(out, challenge...)
	if inputs.Anchor != nil && isAnchorPanelAudit(*inputs.Anchor) {
		for _, round := range inputs.Anchor.PanelRounds {
			for _, member := range round.Members {
				vote, voted := anchorPanelVoteOf(round, member)
				out = append(out, hubtypes.VerifierSelectionFact{
					Operator: member, Paid: planPaid[member],
					Reliable: voted && anchorPanelVoteReliable(inputs.Anchor.TaskVerdict, round.Result, vote.Verdict),
				})
			}
		}
	}
	return out, nil
}

// challengeRoundSelections lists the members of a closed challenge round, paid
// when one of its applied round effects carried them a Verifier fee.
func (k Keeper) challengeRoundSelections(ctx context.Context, inputs settlementInputs) ([]hubtypes.VerifierSelectionFact, error) {
	taskKey := types.NewTaskKey(inputs.Core.TaskId)
	if inputs.Summary.MaxClosedRound < types.ChallengeVerifyRoundV1 {
		return nil, nil
	}
	assignment, err := k.ReadVerifierAssignment(ctx, types.NewVerifyRoundKey(taskKey, types.ChallengeVerifyRoundV1))
	if errIsNotFound(err) {
		// The round closed before any Verifier was drawn.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	round, err := k.ReadVerificationRound(ctx, types.NewVerifyRoundKey(taskKey, types.ChallengeVerifyRoundV1))
	if err != nil {
		return nil, err
	}
	paid := make(map[string]bool)
	for index := uint32(0); index < round.RoundEffectCount; index++ {
		state, err := k.RoundEconomicEffect.Get(ctx, types.NewRoundEconomicEffectKey(taskKey, types.ChallengeVerifyRoundV1, index))
		if err != nil {
			return nil, err
		}
		effect := state.Effect
		if effect.EffectKind == shared.RoundEconomicEffectKindV1_ROUND_ECONOMIC_EFFECT_KIND_V1_VERIFIER_FEE && effect.GetDestinationAddress() != "" {
			if applied, err := shared.ParseAmount(effect.AppliedAmount); err == nil && applied != 0 {
				paid[effect.GetDestinationAddress()] = true
			}
		}
	}
	out := make([]hubtypes.VerifierSelectionFact, 0, len(assignment.SelectedVerifiers))
	for _, selected := range assignment.SelectedVerifiers {
		got := paid[selected.OperatorAddress]
		out = append(out, hubtypes.VerifierSelectionFact{Operator: selected.OperatorAddress, Paid: got, Reliable: got})
	}
	return out, nil
}

// anchorPanelVoteReliable judges one revealed panel result. An audit without a
// conclusion makes nobody reliable. A round that concluded the material could
// not be fetched judges availability at that time, so its UNAVAILABLE results
// are the reliable ones; otherwise a result is reliable when it matches the
// conclusion the audit ended on, after any re-audit.
func anchorPanelVoteReliable(final, roundResult, vote types.AnchorVerdictV1) bool {
	switch {
	case final != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS && final != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT &&
		final != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE:
		return false
	case roundResult == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE:
		return vote == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE
	default:
		return vote == final
	}
}
