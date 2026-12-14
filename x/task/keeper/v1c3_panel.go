package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: the panel's life after the draw — the verify window on a
// locked material, substitutes, the move to the reference group and the
// release of the panel when the task concludes.

// v1PanelVotes returns the seats of a panel in seat order (seat index, then
// backups after primaries of the same seat by operator key order).
func (k Keeper) v1PanelVotes(ctx context.Context, taskID []byte) ([]types.V1PanelVoteState, error) {
	iter, err := k.V1C3.Vote.Iterate(ctx, collections.NewPrefixedPairRange[types.Hash32Key, types.AddrKey](types.Hash32Key(taskID)))
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var votes []types.V1PanelVoteState
	for ; iter.Valid(); iter.Next() {
		vote, err := iter.Value()
		if err != nil {
			return nil, err
		}
		votes = append(votes, vote)
	}
	// At most three primary seats and three substitutes exist per panel.
	for i := 1; i < len(votes); i++ {
		for j := i; j > 0 && v1VoteBefore(votes[j], votes[j-1]); j-- {
			votes[j], votes[j-1] = votes[j-1], votes[j]
		}
	}
	return votes, nil
}

func v1VoteBefore(a, b types.V1PanelVoteState) bool {
	if a.SeatIndex != b.SeatIndex {
		return a.SeatIndex < b.SeatIndex
	}
	if a.IsBackup != b.IsBackup {
		return !a.IsBackup
	}
	return a.Verifier < b.Verifier
}

func (k Keeper) v1SetVote(ctx context.Context, vote types.V1PanelVoteState) error {
	raw, err := k.v1C3AddrKey("verifier", vote.Verifier)
	if err != nil {
		return err
	}
	return k.V1C3.Vote.Set(ctx, collections.Join(types.Hash32Key(vote.TaskId), raw), vote)
}

func (k Keeper) v1GetVote(ctx context.Context, taskID []byte, verifier string) (types.V1PanelVoteState, bool, error) {
	raw, err := k.addressCodec.StringToBytes(verifier)
	if err != nil {
		return types.V1PanelVoteState{}, false, nil
	}
	vote, err := k.V1C3.Vote.Get(ctx, collections.Join(types.Hash32Key(taskID), types.AddrKey(raw)))
	if errIsNotFound(err) {
		return vote, false, nil
	}
	return vote, err == nil, err
}

// v1ReleaseSeat frees the in-flight slot a seat holds.
func (k Keeper) v1ReleaseSeat(ctx context.Context, vote *types.V1PanelVoteState) error {
	if !vote.HoldsInflight {
		return nil
	}
	raw, err := k.v1C3AddrKey("verifier", vote.Verifier)
	if err != nil {
		return err
	}
	vote.HoldsInflight = false
	return k.v1AddInflight(ctx, raw, -1)
}

// v1PanelOnMaterialLocked opens (or reopens after a re-upload) the verify
// window, or starts the reference window of a task already with the
// reference group.
func (k Keeper) v1PanelOnMaterialLocked(ctx context.Context, taskKey types.TaskKey, verifyDeadline uint64) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	if panel.Stage == types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_ASSIGNMENT {
		// The queue has not reached the task yet: draw it now; the draw sees
		// the lock and opens the verify window itself. A task without its
		// frozen class stays in the queue (L4).
		if _, hasFrozen, err := k.v1FrozenTaskEnv(ctx, taskKey); err != nil || !hasFrozen {
			return err
		}
		return k.v1PanelAssign(ctx, taskKey, height)
	}
	oldDue := panel.NextDueHeight
	panel.MaterialLockedHeight = height
	switch panel.Stage {
	case types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE:
		deadline, overflow := checkedHeightAdd(height, params.Verification.ReferenceWindowBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "reference window overflows")
		}
		panel.ReferenceArbDeadlineHeight, panel.NextDueHeight = deadline, deadline
		// A task that reached the reference group before its first lock gets
		// its step seed here.
		k.v1DrawStepSeed(ctx, &panel, height)
	case types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING:
		if err := k.v1PanelStartVerify(ctx, &panel, params, height, verifyDeadline); err != nil {
			return err
		}
	default:
		return nil
	}
	return k.v1SavePanel(ctx, panel, oldDue)
}

// v1PanelStartVerify opens the primary commit window of the current seats.
// A re-locked material clears every unrevealed commit without fault: it was
// made on the previous bundle.
//
// On the first lock it also draws the panel's step seed: every seat holder
// and reference Verifier checks the material at the positions it selects.
func (k Keeper) v1PanelStartVerify(ctx context.Context, panel *types.V1PanelAssignmentState, params types.TaskParamsV1, height, verifyDeadline uint64) error {
	primary, overflow := checkedHeightAdd(height, params.Verification.PrimaryCommitWindowBlocks)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "primary commit window overflows")
	}
	k.v1DrawStepSeed(ctx, panel, height)
	panel.Stage = types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING
	panel.PrimaryCommitDeadlineHeight, panel.VerifyDeadlineHeight = primary, verifyDeadline
	panel.BackupCommitDeadlineHeight, panel.EarlyRevealOpen = 0, false
	panel.NextDueHeight = primary
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	for _, vote := range votes {
		if vote.Missed || vote.Revealed || !v1IsOccupant(*panel, vote) {
			continue
		}
		vote.CommitHash, vote.CommitHeight, vote.CommitDeadlineHeight = nil, 0, primary
		if err := k.v1SetVote(ctx, vote); err != nil {
			return err
		}
	}
	return k.v1SyncSubstituteIndex(ctx, *panel)
}

// v1DrawStepSeed sets the panel's step seed, once, from the proposer beacon
// of the current block (CHAINFIX1). The block that first locks the material,
// or that opens the verify window on a material locked earlier, is proposed
// after the Worker handed the material over, so the Worker cannot choose its
// material knowing which positions will be checked. A re-lock after a
// re-upload keeps the seed (package C round 2 N6): a holding Task Builder in
// league with the Worker could otherwise force re-uploads to redraw the
// positions. While the V1 protocol is on every block carries a verified
// proposer VRF beacon (vrf_required_from_height is part of the V1 switch);
// without one the block hash stands in and the seed is marked degraded. It
// cannot fail: it runs inside EndBlock too.
func (k Keeper) v1DrawStepSeed(ctx context.Context, panel *types.V1PanelAssignmentState, height uint64) {
	if len(panel.StepSeed) != 0 {
		return
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	proposer, randomness, valid := "", []byte(nil), false
	if hub, ok := k.v1Hub(); ok {
		proposer, randomness, valid = k.v1VerifiedBeacon(ctx, hub, height)
	}
	if !valid {
		proposer, randomness = "", append([]byte(nil), sdkCtx.HeaderHash()...)
	}
	panel.StepSeed = types.V1StepSeed(sdkCtx.ChainID(), panel.TaskId, height, proposer, randomness, !valid)
	panel.StepSeedHeight, panel.StepSeedDegraded = height, !valid
}

// v1IsOccupant reports whether the vote holds its seat now.
func v1IsOccupant(panel types.V1PanelAssignmentState, vote types.V1PanelVoteState) bool {
	return int(vote.SeatIndex) < len(panel.SeatOccupants) && panel.SeatOccupants[vote.SeatIndex] == vote.Verifier
}

// v1PanelToReference hands the task to the reference group. The reference
// window runs from the material lock (now, when the material is locked).
// Every in-flight slot of the panel is released (§2.2).
func (k Keeper) v1PanelToReference(ctx context.Context, panel *types.V1PanelAssignmentState, reason types.ReferenceArbReasonV1, params types.TaskParamsV1, height uint64) error {
	panel.Stage, panel.AwaitingReferenceArb, panel.ReferenceArbReason = types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, true, reason
	// No substitute is woken with the reference group: release them.
	if err := k.v1SyncSubstituteIndex(ctx, *panel); err != nil {
		return err
	}
	panel.ReferenceRequestedHeight, panel.NextDueHeight = height, 0
	if panel.MaterialLockedHeight != 0 {
		deadline, overflow := checkedHeightAdd(height, params.Verification.ReferenceWindowBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "reference window overflows")
		}
		panel.ReferenceArbDeadlineHeight, panel.NextDueHeight = deadline, deadline
	}
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	for _, vote := range votes {
		if vote.HoldsInflight {
			if err := k.v1ReleaseSeat(ctx, &vote); err != nil {
				return err
			}
			if err := k.v1SetVote(ctx, vote); err != nil {
				return err
			}
		}
	}
	if err := k.v1BacklogReferenceEnter(ctx, panel.ModelId, panel.RequiredEnvClassId, params, height); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1ReferenceArbRequested{
		TaskId: v1CloneBytes(panel.TaskId), Reason: reason, DeadlineHeight: panel.ReferenceArbDeadlineHeight,
	})
}

// v1PanelClose releases a concluded panel: in-flight slots, seat indexes,
// deadlines and the backlog counts; the panel and its seats are deleted
// (their outcome is in the events).
func (k Keeper) v1PanelClose(ctx context.Context, taskKey types.TaskKey) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	for _, vote := range votes {
		if err := k.v1ReleaseSeat(ctx, &vote); err != nil {
			return err
		}
		raw, err := k.v1C3AddrKey("verifier", vote.Verifier)
		if err != nil {
			return err
		}
		if err := k.V1C3.VerifierTaskIdx.Remove(ctx, collections.Join(raw, types.Hash32Key(panel.TaskId))); err != nil {
			return err
		}
		if err := k.V1C3.Vote.Remove(ctx, collections.Join(types.Hash32Key(panel.TaskId), raw)); err != nil {
			return err
		}
	}
	// Substitutes never woken leave with the panel (CHAINFIX1).
	for _, substitute := range v1PanelSubstitutes(panel) {
		raw, err := k.v1C3AddrKey("verifier", substitute)
		if err != nil {
			return err
		}
		if err := k.V1C3.VerifierTaskIdx.Remove(ctx, collections.Join(raw, types.Hash32Key(panel.TaskId))); err != nil {
			return err
		}
	}
	if panel.NextDueHeight != 0 {
		if err := k.V1C3.PanelDue.Remove(ctx, types.NewDeadlineIndexKey(panel.NextDueHeight, taskKey)); err != nil {
			return err
		}
	}
	if err := k.V1C3.AssignQueue.Remove(ctx, types.NewDeadlineIndexKey(panel.SampledHeight, taskKey)); err != nil {
		return err
	}
	if err := k.v1BacklogPanelClosed(ctx, panel, params, height); err != nil {
		return err
	}
	return k.V1C3.Panel.Remove(ctx, taskKey)
}

// v1PanelOnFalseReport records the miss of a Verifier whose "material
// unavailable" report the Task Builder found false, frees its seat and wakes
// a substitute.
func (k Keeper) v1PanelOnFalseReport(ctx context.Context, taskKey types.TaskKey, verifier string) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	vote, found, err := k.v1GetVote(ctx, panel.TaskId, verifier)
	if err == nil && found && vote.Missed && !vote.Revealed {
		// Package B: the seat was vacated at its commit deadline while this
		// report waited for the ruling; the miss deferred then is due now,
		// in whatever stage the panel has reached (audit round 1, 问题 3).
		return k.v1ChargeDeferredMiss(ctx, panel, vote)
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING {
		return nil
	}
	if err != nil || !found || vote.Missed || vote.Revealed || !v1IsOccupant(panel, vote) {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	oldDue := panel.NextDueHeight
	if err := k.v1MissSeat(ctx, &panel, vote, params, height); err != nil {
		return err
	}
	if panel.EarlyRevealOpen {
		// H4: after the reveals opened a false report only costs the miss;
		// no substitute is woken and no deadline moves.
		return k.v1SavePanel(ctx, panel, oldDue)
	}
	if err := k.v1ActivateBackups(ctx, &panel, params, height); err != nil {
		return err
	}
	if err := k.v1RefreshRevealOpen(ctx, &panel, height); err != nil {
		return err
	}
	return k.v1SavePanel(ctx, panel, oldDue)
}

// v1MissSeat records a missed seat: the seat is vacated, its slot released
// and the Verifier charged a miss (unless excused).
func (k Keeper) v1MissSeat(ctx context.Context, panel *types.V1PanelAssignmentState, vote types.V1PanelVoteState, params types.TaskParamsV1, height uint64) error {
	vote.Missed, vote.CommitHash, vote.CommitHeight = true, nil, 0
	if err := k.v1ReleaseSeat(ctx, &vote); err != nil {
		return err
	}
	if err := k.v1SetVote(ctx, vote); err != nil {
		return err
	}
	panel.SeatOccupants[vote.SeatIndex] = ""
	excused, err := k.v1PanelExcused(ctx, *panel)
	if err != nil {
		return err
	}
	if excused || vote.IsReference {
		return nil
	}
	// Package B: a seat waiting for the ruling on its BUILDER_UNAVAILABLE
	// report is not charged now; a false-report ruling charges it.
	if deferred, err := k.v1DeferMissOnOpenReport(ctx, panel.TaskId, vote.Verifier); err != nil || deferred {
		return err
	}
	_, err = k.v1FaultMiss(ctx, vote.Verifier, panel.TaskId, params, height, true)
	return err
}

// v1ActivateBackups fills vacated seats with substitutes of the same kind
// (§3.2 第 1 条): a reference seat only with the reference substitute; an
// independent seat with an independent substitute first, else with the
// reference substitute. A woken substitute commits within
// backup_commit_window_blocks, never after the verify deadline.
func (k Keeper) v1ActivateBackups(ctx context.Context, panel *types.V1PanelAssignmentState, params types.TaskParamsV1, height uint64) error {
	if panel.EarlyRevealOpen {
		// H4: once the reveals are open no substitute is woken.
		return nil
	}
	deadline, overflow := checkedHeightAdd(height, params.Verification.BackupCommitWindowBlocks)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "backup commit window overflows")
	}
	// H4: a substitute commits at least V1RevealMarginBlocks before the
	// verify deadline; when the verify deadline is too close for that, it
	// gets the minimum commit window and the reveals that open after it move
	// the verify deadline (v1OpenReveals).
	if panel.VerifyDeadlineHeight >= height+types.V1RevealMarginBlocks+types.V1BackupMinCommitBlocks {
		deadline = min(deadline, panel.VerifyDeadlineHeight-types.V1RevealMarginBlocks)
	} else {
		deadline = min(deadline, height+types.V1BackupMinCommitBlocks)
	}
	activated := false
	for seat := range panel.SeatOccupants {
		if panel.SeatOccupants[seat] != "" {
			continue
		}
		substitute, isReference, err := k.v1NextSubstitute(ctx, panel, panel.SeatIsReference[seat])
		if err != nil {
			return err
		}
		if substitute == "" {
			continue
		}
		if _, taken, err := k.v1GetVote(ctx, panel.TaskId, substitute); err != nil || taken {
			if err != nil {
				return err
			}
			continue
		}
		if err := k.v1OpenSeat(ctx, panel.TaskId, substitute, uint32(seat), isReference, true); err != nil {
			return err
		}
		vote, _, err := k.v1GetVote(ctx, panel.TaskId, substitute)
		if err != nil {
			return err
		}
		vote.CommitDeadlineHeight = deadline
		if err := k.v1SetVote(ctx, vote); err != nil {
			return err
		}
		panel.SeatOccupants[seat] = substitute
		panel.SeatIsReference[seat] = isReference
		activated = true
		if err := emitTypedEvent(ctx, &types.EventV1PanelBackupActivated{
			TaskId: v1CloneBytes(panel.TaskId), SeatIndex: uint32(seat), Verifier: substitute, CommitDeadlineHeight: deadline,
		}); err != nil {
			return err
		}
	}
	if activated {
		panel.BackupCommitDeadlineHeight = max(panel.BackupCommitDeadlineHeight, deadline)
		if panel.NextDueHeight == 0 || deadline < panel.NextDueHeight {
			panel.NextDueHeight = deadline
		}
	}
	return nil
}

// v1NextSubstitute takes the next substitute for a vacated seat: for a
// reference seat only the reference substitute; for an independent seat the
// independent substitutes in draw order, then the reference substitute. A
// substitute is re-checked when it is reached (CHAINFIX1, package C audit
// 15): one no longer eligible is passed over for good, leaves the panel's
// obligations, and the next one is tried. It returns "" when none is left.
func (k Keeper) v1NextSubstitute(ctx context.Context, panel *types.V1PanelAssignmentState, referenceSeat bool) (string, bool, error) {
	takeReference := func() (string, bool, error) {
		if panel.BackupRefActivated || panel.BackupReferenceVerifier == "" {
			return "", false, nil
		}
		panel.BackupRefActivated = true
		eligible, err := k.v1SubstituteEligible(ctx, *panel, panel.BackupReferenceVerifier, true)
		if err != nil || eligible {
			return panel.BackupReferenceVerifier, true, err
		}
		return "", false, k.v1UnindexSubstitute(ctx, panel.TaskId, panel.BackupReferenceVerifier)
	}
	if referenceSeat {
		return takeReference()
	}
	for i, backup := range panel.BackupIndependentVerifiers {
		if i >= len(panel.BackupIndActivated) || panel.BackupIndActivated[i] {
			continue
		}
		panel.BackupIndActivated[i] = true
		eligible, err := k.v1SubstituteEligible(ctx, *panel, backup, false)
		if err != nil {
			return "", false, err
		}
		if eligible {
			return backup, false, nil
		}
		if err := k.v1UnindexSubstitute(ctx, panel.TaskId, backup); err != nil {
			return "", false, err
		}
	}
	return takeReference()
}

// v1SubstituteEligible re-checks a substitute when it is to be woken. The
// draw checked it against the pool snapshot; since then it may have switched
// to the Worker role, been paused or suspended, lost its bond, service key,
// model support or reference coverage, or filled its slots.
//
//   - An independent substitute must pass what the draw asks of a live
//     candidate (v1VerifierEligible, idle under its cap, as v1NodeAlive):
//     role lock, pause, suspension, bond, service key, jail, model capability
//     and fresh declared support (CHAINFIX1, round 1 M2: a node that withdrew
//     its support because it cannot judge the model is not woken).
//   - A reference substitute must still be an active reference Verifier
//     covering the task, with a clear service identity and, if it has a bond,
//     not be locked to the Worker role, paused or suspended. The draw asks
//     the reference group for no model support.
func (k Keeper) v1SubstituteEligible(ctx context.Context, panel types.V1PanelAssignmentState, operator string, reference bool) (bool, error) {
	if operator == panel.Worker {
		return false, nil
	}
	raw, err := k.addressCodec.StringToBytes(operator)
	if err != nil {
		return false, nil
	}
	if !reference {
		height, err := currentBlockHeight(ctx)
		if err != nil {
			return false, err
		}
		check, err := k.v1PoolEligibilityAt(ctx, height)
		if err != nil {
			return false, err
		}
		params, _, err := k.v1C3TaskParams(ctx, types.NewTaskKey(panel.TaskId))
		if err != nil {
			return false, err
		}
		live, ok := k.v1VerifierEligible(ctx, check.hub, operator, panel.ModelId, check.minBond, check.epoch, params)
		return ok && live.idle, nil
	}
	hub, err := k.v1C3Hub()
	if err != nil {
		return false, err
	}
	bond, exists, err := hub.V1VerifierBond(ctx, operator)
	if err != nil {
		return false, err
	}
	if exists && (bond.RoleLock == hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER || bond.VerifierPaused || bond.VerifierAutoSuspended) {
		return false, nil
	}
	if _, ok := k.v1ServiceIdentityClear(ctx, operator); !ok {
		return false, nil
	}
	ref, err := k.V1C3.Reference.Get(ctx, raw)
	if errIsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return v1ReferenceCovers(ref, panel.ModelId, panel.RequiredEnvClassId), nil
}

// v1RefreshRevealOpen opens the reveals once every current seat has
// committed (§3.2 第 1 条: the third commit opens them at once).
func (k Keeper) v1RefreshRevealOpen(ctx context.Context, panel *types.V1PanelAssignmentState, height uint64) error {
	if panel.EarlyRevealOpen || panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING {
		return nil
	}
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	occupied := 0
	for _, vote := range votes {
		if !v1IsOccupant(*panel, vote) {
			continue
		}
		occupied++
		if len(vote.CommitHash) == 0 {
			return nil
		}
	}
	if occupied == 0 {
		return nil
	}
	return k.v1OpenReveals(ctx, panel, height)
}

// v1OpenReveals opens the reveals at height. The verify deadline is moved
// to leave at least V1RevealMarginBlocks to reveal in (H4). It moves only
// when a substitute was woken too close to the verify deadline to keep the
// margin (v1ActivateBackups), and then by at most V1RevealMarginBlocks +
// V1BackupMinCommitBlocks: the primary commit deadline is at least the
// margin before the verify deadline by the parameter rules.
func (k Keeper) v1OpenReveals(ctx context.Context, panel *types.V1PanelAssignmentState, height uint64) error {
	panel.EarlyRevealOpen, panel.RevealOpenHeight = true, height
	// No substitute is woken once the reveals are open: release them.
	if err := k.v1SyncSubstituteIndex(ctx, *panel); err != nil {
		return err
	}
	if floor, overflow := checkedHeightAdd(height, types.V1RevealMarginBlocks); !overflow && panel.VerifyDeadlineHeight < floor {
		panel.VerifyDeadlineHeight = floor
	}
	panel.NextDueHeight = panel.VerifyDeadlineHeight
	return emitTypedEvent(ctx, &types.EventV1PanelRevealOpened{TaskId: v1CloneBytes(panel.TaskId)})
}

// v1PanelExcused reports the double exemption of §3.3 第 3 条: the material
// was found unreachable for infrastructure reasons, or the task's (model,
// environment class) has paused since the panel was drawn (backlog or lost
// coverage). Outage pauses of the block clock extend the windows instead
// (C1 V1ExtendVerifierSideWindow).
func (k Keeper) v1PanelExcused(ctx context.Context, panel types.V1PanelAssignmentState) (bool, error) {
	if panel.InfraOutageExcused {
		return true, nil
	}
	backlog, err := k.v1Backlog(ctx, panel.ModelId, panel.RequiredEnvClassId)
	if err != nil {
		return false, err
	}
	return backlog.PauseSeq != panel.BacklogPauseSeqAtAssign || backlog.PausedNewDispatch || backlog.UncoveredSinceHeight != 0, nil
}
