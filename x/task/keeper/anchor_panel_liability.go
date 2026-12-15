package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// What a panel Verifier holds and risks is what a Verifier of a verification
// round holds and risks.
//
//   - At assignment every drawn member reserves the task liability of the
//     Verifier duty, from the facts frozen with its hand-raise (slot, slot
//     version, bond version, effective bond, required liability, capability
//     and support versions). The only difference to a verification round is
//     the capability the Hub checks: the audit capability. If the reservation
//     of any drawn member cannot be taken, none is taken and the round ends as
//     a round that could not be formed.
//   - The reservations are released with every other liability of the task
//     when the task settles. One case is earlier: a round whose members
//     revealed UNAVAILABLE and that is followed by the round of a late
//     submission releases the members that revealed, so that the task never
//     holds more reservations than the Hub admits per task.
//   - At the task's settlement a member without a commit gets the Hub fault
//     verifier_miss and a member with a commit and no result gets
//     commit_no_result with the task's frozen result_reveal_missing_slash_bps,
//     through the Hub's task role fault entry, on the task's settlement
//     classification. A member that revealed gets nothing, whatever it revealed.
//   - A member that abstained (anchor commitment schema version 3) is released
//     without credit, before the task's other liabilities: its reveal shows no
//     check the chain can confirm, so it must not advance the member's jail
//     clearing or penalty recovery.
//
// A member is faulted only on facts that show it had its turn: no commit is a
// miss only when the round ran past its commit deadline, and a missing result
// is counted only when the round had a reveal phase and ran past its reveal
// deadline. A member that holds no reservation (a round drawn before
// reservations existed) is not faulted. None of this is read as a statement
// about the Worker.

// reserveAnchorPanelLiabilities reserves the Verifier liability of every drawn
// member, all or none. An error means the round cannot be formed.
//
// It reports the member whose own reservation failed, if one did: the draw
// that picked it cannot be completed, and the member is not offered a seat
// on the task again (excludeAnchorPanelMember), so failing its own
// reservation cannot buy a member a redraw of the panel.
func (k Keeper) reserveAnchorPanelLiabilities(
	ctx context.Context,
	taskKey types.TaskKey,
	selection anchorPanelSelection,
	members []string,
	height uint64,
) (string, error) {
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return "", err
	}
	orderValue, err := shared.ParseAmount(core.OrderValue)
	if err != nil {
		return "", err
	}
	facts := make(map[string]types.TaskCandidateFactState, len(selection.Facts))
	for _, fact := range selection.Facts {
		facts[fact.OperatorAddress] = fact
	}
	cacheCtx, write := sdk.UnwrapSDKContext(ctx).CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	for _, member := range members {
		fact, ok := facts[member]
		if !ok {
			return "", fmt.Errorf("drawn member has no frozen fact")
		}
		amounts := make([]uint64, 0, 4)
		for _, amount := range []shared.Amount{
			fact.RequiredTaskLiabilitySnapshot, fact.ActiveBondSnapshot, fact.AvailableBondSnapshot, fact.MinStakeSnapshot,
		} {
			value, err := shared.ParseAmount(amount)
			if err != nil {
				return "", err
			}
			amounts = append(amounts, value)
		}
		if _, err := k.hubKeeper.ReserveTaskLiabilityFromFrozenFact(cache, hubtypes.FrozenFactLiabilityRequest{
			TaskID: core.TaskId, CandidatePoolSnapshotID: selection.Window.CandidatePoolSnapshotId,
			OperatorAddress: member, Duty: shared.DutyVerifier, OrderValue: orderValue,
			Slot: fact.Slot, SlotVersion: fact.SlotVersion,
			RequiredTaskLiability: amounts[0], ActiveBondSnapshot: amounts[1], AvailableBondSnapshot: amounts[2],
			MinStakeSnapshot: amounts[3], BondVersionSnapshot: fact.BondVersionSnapshot,
			CapabilityVersionSnapshot: fact.CapabilityVersionSnapshot, SupportVersionSnapshot: fact.SupportVersionSnapshot,
			ModelID: core.ModelId, ProfileVersion: core.ProfileVersion, Height: height, AuditPanel: true,
		}); err != nil {
			return member, err
		}
	}
	write()
	return "", nil
}

// excludeAnchorPanelMember keeps operator out of every later candidate
// window of the task's panel audit.
func (k Keeper) excludeAnchorPanelMember(ctx context.Context, taskKey types.TaskKey, operator string) error {
	raw, err := k.sessionAddressToStore("excluded panel member", operator)
	if err != nil {
		return err
	}
	return k.AnchorPanelExcluded.Set(ctx, collections.Join(taskKey, types.AddrKey(raw)))
}

// anchorPanelExcluded reports whether operator is excluded from the task's
// panel windows.
func (k Keeper) anchorPanelExcluded(ctx context.Context, taskKey types.TaskKey, operatorBytes []byte) bool {
	found, err := k.AnchorPanelExcluded.Has(ctx, collections.Join(taskKey, types.AddrKey(operatorBytes)))
	return err == nil && found
}

// clearAnchorPanelExcluded drops the task's exclusions.
func (k Keeper) clearAnchorPanelExcluded(ctx context.Context, taskKey types.TaskKey) error {
	return k.AnchorPanelExcluded.Clear(ctx, collections.NewPrefixedPairRange[types.TaskKey, types.AddrKey](taskKey))
}

// releaseAnchorPanelRevealed releases the reservation of every member of a
// closed round that revealed a verdict, an abstention without credit. It is
// used for a round that the round of a late submission follows. A release that
// cannot be made is left for the task's settlement.
func (k Keeper) releaseAnchorPanelRevealed(ctx context.Context, taskID []byte, round types.AnchorPanelRoundState, height uint64) {
	for _, member := range round.Members {
		vote, revealed := anchorPanelVoteOf(round, member)
		if !revealed {
			continue
		}
		release := k.hubKeeper.ReleaseTaskLiability
		if vote.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT {
			release = k.hubKeeper.ReleaseTaskLiabilityWithoutCredit
		}
		cacheCtx, write := sdk.UnwrapSDKContext(ctx).CacheContext()
		if err := release(sdk.WrapSDKContext(cacheCtx), taskID, shared.DutyVerifier, member, height); err == nil {
			write()
		}
	}
}

// releaseAnchorPanelAbstainers releases, at the task's settlement and before
// the task's other liabilities are released with credit, the reservation of
// every panel member that abstained, without credit. Only an audit of anchor
// commitment schema version 3 has abstentions. A release the Hub cannot make
// is left out, like a member fault: it must not hold up the settlement, and
// the reservation is then released with the task's other liabilities.
func (k Keeper) releaseAnchorPanelAbstainers(ctx context.Context, audit *types.AnchorAuditState, height uint64) {
	if audit == nil || !isAnchorPanelAudit(*audit) {
		return
	}
	for _, round := range audit.PanelRounds {
		for _, member := range round.Members {
			vote, revealed := anchorPanelVoteOf(round, member)
			if !revealed || vote.Verdict != types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT {
				continue
			}
			cacheCtx, write := sdk.UnwrapSDKContext(ctx).CacheContext()
			if err := k.hubKeeper.ReleaseTaskLiabilityWithoutCredit(sdk.WrapSDKContext(cacheCtx), audit.TaskId, shared.DutyVerifier, member, height); err == nil {
				write()
			}
		}
	}
}

// anchorPanelMemberFault is one member's fault of a closed panel round.
type anchorPanelMemberFault struct {
	PanelRound uint32
	Operator   string
	FaultType  string
	// AssignedHeight is the height the round's members were drawn at.
	AssignedHeight uint64
	// MissHeight is the deadline the member missed: the commit deadline for
	// verifier_miss, the reveal deadline for commit_no_result.
	MissHeight uint64
}

// anchorPanelMemberFaults classifies the members of the audit's closed panel
// rounds, in round then member order. A row that cannot be read faults nobody.
func (k Keeper) anchorPanelMemberFaults(ctx context.Context, audit types.AnchorAuditState, params types.TaskParamsV1) []anchorPanelMemberFault {
	var out []anchorPanelMemberFault
	if !isAnchorPanelAudit(audit) {
		return nil
	}
	for _, round := range audit.PanelRounds {
		if len(round.Members) == 0 || round.ClosedHeight == 0 || round.VoteDeadlineHeight == 0 {
			continue
		}
		clock, err := k.anchorPanelRoundClock(ctx, audit.TaskId, round, params, round.ClosedHeight)
		if err != nil || round.ClosedHeight <= clock.CommitDeadline && !clock.AllCommitted {
			// The round did not run past its commit deadline: nobody missed it.
			continue
		}
		// A result was due only if the round had a reveal phase that ran out:
		// one commit is enough for a reveal phase (plan v0.6.10-audit3). A
		// round closed at its commit deadline closed before its reveal
		// deadline, so nobody in it owes a result.
		resultDue := clock.revealing() && clock.Commits > 0 && round.ClosedHeight > clock.RevealDeadline
		for _, member := range round.Members {
			if _, revealed := anchorPanelVoteOf(round, member); revealed {
				continue
			}
			key, err := types.DeriveCommitKey(sdkChainID(ctx), audit.TaskId, round.PanelRound, member)
			if err != nil {
				continue
			}
			_, committed, err := k.getCommitStateIfExists(ctx, types.NewCommitKey(key[:]))
			if err != nil {
				continue
			}
			switch {
			case !committed && round.ClosedHeight > clock.CommitDeadline:
				out = append(out, anchorPanelMemberFault{PanelRound: round.PanelRound, Operator: member, FaultType: hubtypes.FaultTypeVerifierMiss,
					AssignedHeight: round.AssignmentHeight, MissHeight: clock.CommitDeadline})
			case committed && resultDue:
				out = append(out, anchorPanelMemberFault{PanelRound: round.PanelRound, Operator: member, FaultType: hubtypes.FaultTypeCommitNoResult,
					AssignedHeight: round.AssignmentHeight, MissHeight: clock.RevealDeadline})
			}
		}
	}
	return out
}

// applyAnchorPanelMemberFaults applies, at the task's settlement, the Hub
// faults of the panel members that sent no commit or no result. The faults
// are recorded on the classification of the task's effective round, like the
// faults of the Verifiers of a verification round.
func (k Keeper) applyAnchorPanelMemberFaults(
	ctx context.Context,
	inputs settlementInputs,
	rows []types.TaskFailureClassState,
	height uint64,
) []taskRoleFaultRecord {
	if inputs.Anchor == nil || !isAnchorPanelAudit(*inputs.Anchor) || len(rows) == 0 || inputs.V1Draw {
		// V1 tasks (C2 §1, R3-01) are never judged by the anchor panel rules.
		return nil
	}
	row := rows[0]
	for _, candidate := range rows {
		if candidate.VerifyRound == inputs.EffectiveRound {
			row = candidate
		}
	}
	if len(row.EvidenceDigest) != types.Hash32Len {
		return nil
	}
	params, err := k.ParamsForTask(ctx, types.NewTaskKey(inputs.Core.TaskId))
	if err != nil {
		return nil
	}
	var faults []taskRoleFaultRecord
	for _, fault := range k.anchorPanelMemberFaults(ctx, *inputs.Anchor, params) {
		reservation, err := k.hubKeeper.GetTaskLiabilityReservation(ctx, inputs.Core.TaskId, shared.DutyVerifier, fault.Operator)
		if err != nil || reservation.Status != hubtypes.TaskLiabilityStatusReserved {
			// No reservation to close: the member was drawn without one.
			continue
		}
		slashBps := uint32(0)
		if fault.FaultType == hubtypes.FaultTypeCommitNoResult {
			slashBps = inputs.Assignment.ResultRevealMissingSlashBps
		}
		// A fault the Hub cannot apply is left out: it must not hold up the
		// settlement of the task, which is the Worker's and the user's.
		cacheCtx, write := sdk.UnwrapSDKContext(ctx).CacheContext()
		applied, err := k.hubKeeper.ApplyTaskRoleFault(sdk.WrapSDKContext(cacheCtx), hubtypes.TaskRoleFaultFact{
			SessionID: append([]byte(nil), inputs.Core.SessionId...), TaskID: append([]byte(nil), inputs.Core.TaskId...),
			OperatorAddress: fault.Operator, Duty: shared.DutyVerifier, FaultType: fault.FaultType,
			ClassificationSource: row.ClassificationSource,
			EvidenceDigest:       append([]byte(nil), row.EvidenceDigest...), SlashBps: slashBps, Height: height,
			// A member that missed a duty it already held when an earlier miss
			// jailed it is not jailed again for it (one overload, one jail).
			DutyAssignedHeight: fault.AssignedHeight, DutyMissHeight: fault.MissHeight,
		})
		if err != nil {
			continue
		}
		write()
		faults = append(faults, taskRoleFaultRecord{
			faultID: append([]byte(nil), applied.FaultId...), operatorAddress: applied.OperatorAddress,
			duty: applied.Duty, faultClass: applied.FaultClass,
			classificationSource: applied.ClassificationSource,
			evidenceDigest:       append([]byte(nil), applied.EvidenceDigest...),
			jailDelta:            applied.JailDelta, status: applied.Status,
		})
	}
	return faults
}
