package keeper

import (
	"bytes"
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// The decision rules of a Verifier-panel audit, as pure functions of the round
// rows. Nothing here reads state or the block height on its own, so the same
// rows always give the same outcome on every node, and every rule can be
// tested over all vote combinations.
//
// A panel round has members drawn by the chain. Each member casts at most one
// vote: PASS (the proof holds), REJECT (it does not), UNAVAILABLE (the member
// could not download the material), or, on an audit of anchor commitment
// schema version 3 only, an abstention (NO_VERDICT with a reason), which counts
// toward no side. The round closes when `threshold` members agree or when its
// vote deadline passes.

// anchorPanelNextStep says what follows a closed round.
type anchorPanelNextStep uint8

const (
	// anchorPanelStepNone: the round is still open.
	anchorPanelStepNone anchorPanelNextStep = iota
	// anchorPanelStepProvisional: the round's PASS or REJECT becomes the
	// provisional verdict and the publication period starts.
	anchorPanelStepProvisional
	// anchorPanelStepNoVerdict: the round reached no decision. An audit has
	// one automatic panel round; members that do not respond are their own
	// loss, so the audit ends without a verdict. Its task is settled like a
	// verification round without consensus: refunded, nobody paid, no fault.
	// A round without a decision that a member endorsed (anchorPanelEndorsed)
	// takes the provisional step with PASS instead.
	anchorPanelStepNoVerdict
	// anchorPanelStepWorkerTimeout: the threshold of members could not obtain
	// the Worker's material.
	anchorPanelStepWorkerTimeout
	// anchorPanelStepReauditDone: a re-audit round closed; anchorReauditOutcome
	// gives the final verdict.
	anchorPanelStepReauditDone
)

func isAnchorPanelVoteValue(v types.AnchorVerdictV1) bool {
	return v == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS ||
		v == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT ||
		v == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE
}

// anchorPanelMember reports whether operator is a member of the round.
func anchorPanelMember(round types.AnchorPanelRoundState, operator string) bool {
	for _, m := range round.Members {
		if m == operator {
			return true
		}
	}
	return false
}

// anchorPanelVoteOf returns the member's vote in the round, if it cast one.
func anchorPanelVoteOf(round types.AnchorPanelRoundState, operator string) (types.AnchorPanelVoteState, bool) {
	for _, v := range round.Votes {
		if v.VerifierOperatorAddress == operator {
			return v, true
		}
	}
	return types.AnchorPanelVoteState{}, false
}

// anchorPanelTally counts the votes of members only; a vote row of a
// non-member (which the message handler never writes) is ignored, and an
// abstention is counted on no side.
func anchorPanelTally(round types.AnchorPanelRoundState) (pass, reject, unavailable uint32) {
	for _, m := range round.Members {
		v, ok := anchorPanelVoteOf(round, m)
		if !ok {
			continue
		}
		switch v.Verdict {
		case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS:
			pass++
		case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT:
			reject++
		case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE:
			unavailable++
		}
	}
	return pass, reject, unavailable
}

// anchorPanelEndorsed reports a round without a decision that still passes
// the Worker: at least one member checked the material and revealed PASS,
// no member revealed REJECT or UNAVAILABLE, and no member abstained because
// no Builder could serve the delivered file (GATEWAY_FILE) or because the
// order should not have been dispatched (REQUEST_INVALID); the user is never
// charged for either. Members that stayed silent or abstained for their own
// encoding environment (ENCODING_ENV) state nothing about the Worker. Such a
// round closes as a provisional PASS (closeAnchorPanelRound): published,
// open to a re-audit, and a PASS a re-audit overturns is a wrong vote of the
// member that cast it. A round with silence or abstentions only is not
// endorsed and ends without a decision (refund, nobody paid).
func anchorPanelEndorsed(round types.AnchorPanelRoundState) bool {
	if round.RejectUnbacked {
		return false
	}
	pass, reject, unavailable := anchorPanelTally(round)
	if pass == 0 || reject != 0 || unavailable != 0 {
		return false
	}
	for _, m := range round.Members {
		v, ok := anchorPanelVoteOf(round, m)
		if !ok || v.Verdict != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT {
			continue
		}
		switch v.AbstainReason {
		case types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE,
			types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_REQUEST_INVALID:
			return false
		}
	}
	return true
}

// anchorPanelRejectBackers is how many REJECT results of members whose bond
// met the minimum stake when drawn a REJECT conclusion needs.
const anchorPanelRejectBackers = 2

// anchorPanelRejectBacked reports whether enough members that revealed REJECT
// had met the minimum stake when drawn. A round drawn before the per-member
// record existed required the minimum stake of every member.
func anchorPanelRejectBacked(round types.AnchorPanelRoundState) bool {
	backed := 0
	for i, member := range round.Members {
		vote, ok := anchorPanelVoteOf(round, member)
		if !ok || vote.Verdict != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT {
			continue
		}
		if len(round.MemberMinStakeMet) == 0 || i < len(round.MemberMinStakeMet) && round.MemberMinStakeMet[i] {
			backed++
		}
	}
	return backed >= anchorPanelRejectBackers
}

// anchorPanelEffectiveRevealedResult returns the round's revealed result after
// applying the minimum-stake backing rule for REJECT convictions, matching
// closeAnchorPanelRound (F-12).
func anchorPanelEffectiveRevealedResult(round types.AnchorPanelRoundState) types.AnchorVerdictV1 {
	result := anchorPanelRevealedResult(round)
	if result == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT && !anchorPanelRejectBacked(round) {
		return types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
	}
	return result
}

// anchorPanelMinStakeMet lists, in member order, whether each drawn member's
// frozen effective bond reached the task's minimum stake.
func anchorPanelMinStakeMet(members []string, facts []types.TaskCandidateFactState) ([]bool, error) {
	byOperator := make(map[string]types.TaskCandidateFactState, len(facts))
	for _, fact := range facts {
		byOperator[fact.OperatorAddress] = fact
	}
	met := make([]bool, len(members))
	for i, member := range members {
		fact, ok := byOperator[member]
		if !ok {
			return nil, fmt.Errorf("drawn panel member has no candidate fact")
		}
		active, err := shared.ParseAmount(fact.ActiveBondSnapshot)
		if err != nil {
			return nil, err
		}
		minimum, err := shared.ParseAmount(fact.MinStakeSnapshot)
		if err != nil {
			return nil, err
		}
		met[i] = active >= minimum
	}
	return met, nil
}

// anchorPanelStepAfter maps a closed round to what follows it.
func anchorPanelStepAfter(kind types.AnchorPanelRoundKindV1, result types.AnchorVerdictV1) (anchorPanelNextStep, types.AnchorTimeoutReasonV1) {
	none := types.AnchorTimeoutReasonV1_ANCHOR_TIMEOUT_REASON_V1_UNSPECIFIED
	if result == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNSPECIFIED {
		return anchorPanelStepNone, none
	}
	if kind == types.AnchorPanelRoundKindV1_ANCHOR_PANEL_ROUND_KIND_V1_REAUDIT {
		return anchorPanelStepReauditDone, none
	}
	switch result {
	case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT:
		return anchorPanelStepProvisional, none
	case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE:
		return anchorPanelStepWorkerTimeout, types.AnchorTimeoutReasonV1_ANCHOR_TIMEOUT_REASON_V1_PANEL_UNAVAILABLE
	default: // no decision
		return anchorPanelStepNoVerdict, types.AnchorTimeoutReasonV1_ANCHOR_TIMEOUT_REASON_V1_PANEL_INCONCLUSIVE
	}
}

// anchorReauditOutcome combines a provisional verdict with the result of the
// re-audit round: the final verdict, whether the provisional verdict was
// overturned (the opener's fee is refunded and the earlier voters of the
// overturned value voted wrongly), and the result source to record.
//
// A re-audit that reaches no conclusion, or cannot obtain the material, leaves
// the provisional verdict in force and overturns nothing.
func anchorReauditOutcome(provisional, reaudit types.AnchorVerdictV1) (final types.AnchorVerdictV1, overturned bool, source types.AnchorResultSourceV1) {
	isDecision := func(v types.AnchorVerdictV1) bool {
		return v == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS || v == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT
	}
	if isDecision(provisional) && isDecision(reaudit) && reaudit != provisional {
		return reaudit, true, types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_REAUDIT
	}
	return provisional, false, types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_VERIFIER_PANEL
}

// anchorPanelWrongVoters lists, in round then member order and without
// duplicates, the members whose PASS or REJECT vote is the opposite of the
// final verdict. UNAVAILABLE is never a wrong vote, and a final verdict that
// is not PASS or REJECT makes nobody wrong.
func anchorPanelWrongVoters(rounds []types.AnchorPanelRoundState, final types.AnchorVerdictV1) []string {
	var opposite types.AnchorVerdictV1
	switch final {
	case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS:
		opposite = types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT
	case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT:
		opposite = types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS
	default:
		return nil
	}
	seen := map[string]struct{}{}
	var wrong []string
	for _, round := range rounds {
		for _, m := range round.Members {
			v, ok := anchorPanelVoteOf(round, m)
			if !ok || v.Verdict != opposite {
				continue
			}
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
			wrong = append(wrong, m)
		}
	}
	return wrong
}

// anchorPanelPriorMembers is every operator that sat on any round of the task;
// none of them may be drawn again for the same task.
func anchorPanelPriorMembers(rounds []types.AnchorPanelRoundState) map[string]struct{} {
	prior := map[string]struct{}{}
	for _, round := range rounds {
		for _, m := range round.Members {
			prior[m] = struct{}{}
		}
	}
	return prior
}

// isAnchorAbstainReason reports whether reason is one an abstention may carry.
func isAnchorAbstainReason(reason types.AnchorAbstainReasonV1) bool {
	return reason == types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_ENCODING_ENV ||
		reason == types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE ||
		reason == types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_REQUEST_INVALID
}

// validateAnchorPanelVote checks one vote against the audit row and the round
// it names. It returns replay = true for an exact repetition of the member's
// recorded vote (the caller answers NOOP), and an error for anything else that
// must not be recorded.
//
// diffusion is set for an audit of anchor commitment schema version 3. Its
// votes may also be an abstention (NO_VERDICT with a reason, no position
// verdicts), and a REJECT may mark positions NO_VERDICT and need not reject
// any; its positions are raw values that may repeat, so entries are matched
// one by one in recorded order. Every other audit keeps the rules it had, and
// none of its votes carries an abstain reason.
func validateAnchorPanelVote(state types.AnchorAuditState, round types.AnchorPanelRoundState, receipt types.ResultReceiptV3, height uint64, diffusion bool) (replay bool, err error) {
	verdict := receipt.ProofVerdict
	abstain := verdict != nil && diffusion && verdict.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
	if verdict == nil || (!isAnchorPanelVoteValue(verdict.Verdict) && !abstain) {
		if diffusion {
			return false, fmt.Errorf("vote must be PASS, REJECT, UNAVAILABLE or an abstention")
		}
		return false, fmt.Errorf("vote must be PASS, REJECT or UNAVAILABLE")
	}
	if abstain != isAnchorAbstainReason(verdict.AbstainReason) ||
		(!abstain && verdict.AbstainReason != types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_UNSPECIFIED) {
		return false, fmt.Errorf("an abstention carries one of the abstain reasons and no other vote carries any")
	}
	if round.PanelRound == 0 || round.PanelRound != receipt.VerifyRound {
		return false, fmt.Errorf("vote names panel round %d, not round %d", receipt.VerifyRound, round.PanelRound)
	}
	if len(state.OpeningHash) != types.Hash32Len || len(state.WorkerProofHash) != types.Hash32Len {
		return false, fmt.Errorf("audit has no recorded opening and proof")
	}
	if !bytes.Equal(state.OpeningHash, verdict.OpeningHash) || !bytes.Equal(state.WorkerProofHash, verdict.ProofHash) {
		return false, fmt.Errorf("vote names a different opening or proof than the chain recorded")
	}
	if !anchorPanelMember(round, receipt.VerifierOperatorAddress) {
		return false, fmt.Errorf("operator is not a member of panel round %d", round.PanelRound)
	}
	if round.AssignmentHeight == 0 || height < round.AssignmentHeight {
		return false, fmt.Errorf("panel round %d is not assigned yet", round.PanelRound)
	}
	if round.VoteDeadlineHeight != 0 && height > round.VoteDeadlineHeight {
		return false, fmt.Errorf("vote deadline %d of panel round %d has passed", round.VoteDeadlineHeight, round.PanelRound)
	}
	if abstain {
		if len(verdict.Verdicts) != 0 {
			return false, fmt.Errorf("an abstention carries no position verdicts")
		}
	} else if verdict.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE {
		if len(verdict.Verdicts) != 0 {
			return false, fmt.Errorf("an UNAVAILABLE vote carries no position verdicts")
		}
	} else if diffusion {
		if len(verdict.Verdicts) != len(state.Positions) {
			return false, fmt.Errorf("vote must judge exactly the %d sampled positions", len(state.Positions))
		}
		for i, pv := range verdict.Verdicts {
			if pv.Position != state.Positions[i] {
				return false, fmt.Errorf("position verdict %d names position %d, the audit sampled %d", i, pv.Position, state.Positions[i])
			}
			switch pv.Verdict {
			case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS:
			case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT, types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT:
				// A REJECT names where the member found the fault or stopped
				// checking; a check that fails before any step is reached (the
				// opening, the structure) leaves both positions unjudged.
				if verdict.Verdict != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT {
					return false, fmt.Errorf("a PASS vote passes both positions")
				}
			default:
				return false, fmt.Errorf("position verdict %d must be PASS, REJECT or NO_VERDICT", i)
			}
		}
	} else {
		if len(verdict.Verdicts) != len(state.Positions) {
			return false, fmt.Errorf("vote must judge exactly the %d sampled positions", len(state.Positions))
		}
		anyReject := false
		for i, pv := range verdict.Verdicts {
			if pv.Position != state.Positions[i] {
				return false, fmt.Errorf("position verdict %d names position %d, the audit sampled %d", i, pv.Position, state.Positions[i])
			}
			switch pv.Verdict {
			case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS:
			case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT:
				anyReject = true
			default:
				return false, fmt.Errorf("position verdict %d must be PASS or REJECT", i)
			}
		}
		if anyReject != (verdict.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT) {
			return false, fmt.Errorf("a REJECT vote needs at least one rejected position and a PASS vote none")
		}
	}
	if existing, voted := anchorPanelVoteOf(round, receipt.VerifierOperatorAddress); voted {
		if existing.Verdict == verdict.Verdict && existing.AbstainReason == verdict.AbstainReason &&
			anchorPositionVerdictsEqual(existing.Verdicts, verdict.Verdicts) {
			return true, nil
		}
		return false, fmt.Errorf("member already voted in panel round %d; a vote cannot be changed", round.PanelRound)
	}
	return false, nil
}

func anchorPositionVerdictsEqual(a, b []types.AnchorPositionVerdictV1) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Position != b[i].Position || a[i].Verdict != b[i].Verdict {
			return false
		}
	}
	return true
}

// validAnchorPanelShape checks that the frozen threshold matches the quorum
// derived from the target size.
func validAnchorPanelShape(size, threshold uint32) bool {
	want, err := types.ConsensusThreshold(size)
	return err == nil && threshold == want
}
