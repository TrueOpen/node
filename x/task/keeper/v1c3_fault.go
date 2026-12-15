package keeper

import (
	"context"
	"crypto/sha256"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: Verifier faults (§3.3).
//
//   - Miss (a seat not committed in time, a false material report, or an
//     unrevealed commit counted as a miss): consecutive_misses grows and one
//     settlement period is recorded at most once in the rolling miss window;
//     a new missed period or verifier_consecutive_miss_evict consecutive
//     misses suspend the Verifier for verifier_miss_suspend_blocks; from the
//     (verifier_miss_free_periods + 1)-th period in the window every new
//     period is slashed verifier_miss_slash_bps.
//   - Unrevealed commit (R3-01, R4-1): one record per Verifier and period;
//     escalated (other reveals deviate or disagree) it costs
//     result_reveal_missing_slash_bps (= the first wrong-vote tier) once per
//     period and a wrong-vote suspension, otherwise it is a miss; it never
//     reaches 100% or a tombstone.
//   - Revealed wrong vote: the first inside the wrong-vote window costs
//     verifier_wrong_vote_slash_tier1_bps and a suspension, the second 100%
//     and a tombstone.
//
// Every slash waits out batch_publication_window_blocks (24 hours) as a
// pending penalty; the suspension is in force at once.

// v1Standing reads a Verifier's fault ledger.
func (k Keeper) v1Standing(ctx context.Context, raw types.AddrKey, verifier string) (types.V1VerifierStandingState, error) {
	standing, err := k.V1C3.Standing.Get(ctx, raw)
	if errIsNotFound(err) {
		return types.V1VerifierStandingState{Verifier: verifier}, nil
	}
	return standing, err
}

// v1FaultPeriod is the settlement period of height.
func (k Keeper) v1FaultPeriod(ctx context.Context, height uint64, params types.TaskParamsV1) (uint64, error) {
	period, ok, err := k.periodOf(ctx, height, params)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 faults need a settlement period")
	}
	return period, nil
}

func v1WindowStart(height, window uint64) uint64 {
	if height > window {
		return height - window
	}
	return 0
}

// v1FaultMiss records a miss and returns the basis points it charged.
func (k Keeper) v1FaultMiss(ctx context.Context, verifier string, taskID []byte, params types.TaskParamsV1, height uint64, trueMiss bool) (uint32, error) {
	v := params.Verification
	raw, err := k.v1C3AddrKey("verifier", verifier)
	if err != nil {
		return 0, err
	}
	period, err := k.v1FaultPeriod(ctx, height, params)
	if err != nil {
		return 0, err
	}
	standing, err := k.v1Standing(ctx, raw, verifier)
	if err != nil {
		return 0, err
	}
	if standing.ConsecutiveMisses < ^uint32(0) {
		standing.ConsecutiveMisses++
	}
	start := v1WindowStart(height, v.VerifierMissWindowBlocks)
	kept := standing.MissedPeriods_30D[:0]
	for _, entry := range standing.MissedPeriods_30D {
		if entry.Height >= start {
			kept = append(kept, entry)
		}
	}
	standing.MissedPeriods_30D = kept
	newPeriod, charged := true, uint32(0)
	for i := range standing.MissedPeriods_30D {
		if standing.MissedPeriods_30D[i].Period == period {
			newPeriod = false
			standing.MissedPeriods_30D[i].TrueMiss = standing.MissedPeriods_30D[i].TrueMiss || trueMiss
		}
	}
	if newPeriod {
		entry := types.V1MissedPeriodEntryV1{Period: period, Height: height, TrueMiss: trueMiss}
		if uint32(len(standing.MissedPeriods_30D)) >= v.VerifierMissFreePeriods {
			entry.SlashedBps, charged = v.VerifierMissSlashBps, v.VerifierMissSlashBps
			if entry.PenaltyId, err = k.v1QueuePenalty(ctx, verifier, taskID, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_MISS, charged, false, params, height); err != nil {
				return 0, err
			}
		}
		standing.MissedPeriods_30D = v1CapMissed(append(standing.MissedPeriods_30D, entry))
	}
	suspendUntil := uint64(0)
	if newPeriod || standing.ConsecutiveMisses >= v.VerifierConsecutiveMissEvict {
		if suspendUntil, err = k.v1Suspend(ctx, verifier, height, v.VerifierMissSuspendBlocks); err != nil {
			return 0, err
		}
	}
	if err := k.V1C3.Standing.Set(ctx, raw, standing); err != nil {
		return 0, err
	}
	kind := types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_MISS
	if !trueMiss {
		kind = types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_MISS
	}
	return charged, emitTypedEvent(ctx, &types.EventV1VerifierFault{
		Verifier: verifier, TaskId: v1CloneBytes(taskID), Kind: kind, SlashBps: charged, SuspendedUntilHeight: suspendUntil, Period: period,
	})
}

func v1CapMissed(entries []types.V1MissedPeriodEntryV1) []types.V1MissedPeriodEntryV1 {
	if len(entries) > types.V1VerifierLedgerEntriesMax {
		return entries[len(entries)-types.V1VerifierLedgerEntriesMax:]
	}
	return entries
}

// v1FaultUnrevealed applies R3-01 (a)-(d) with R4-1 to a commit that was not
// revealed.
func (k Keeper) v1FaultUnrevealed(ctx context.Context, verifier string, taskID []byte, escalate bool, params types.TaskParamsV1, height uint64) error {
	v := params.Verification
	raw, err := k.v1C3AddrKey("verifier", verifier)
	if err != nil {
		return err
	}
	period, err := k.v1FaultPeriod(ctx, height, params)
	if err != nil {
		return err
	}
	standing, err := k.v1Standing(ctx, raw, verifier)
	if err != nil {
		return err
	}
	start := v1WindowStart(height, v.VerifierWrongVoteWindowBlocks)
	kept := standing.UnrevealedCommitPeriods_90D[:0]
	for _, entry := range standing.UnrevealedCommitPeriods_90D {
		if entry.Height >= start {
			kept = append(kept, entry)
		}
	}
	standing.UnrevealedCommitPeriods_90D = kept
	asWrong := types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_WRONG
	asMiss := types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_MISS
	index := -1
	for i, entry := range standing.UnrevealedCommitPeriods_90D {
		if entry.Period == period {
			index = i
		}
	}
	tier1 := v.ResultRevealMissingSlashBps
	switch {
	case index >= 0 && standing.UnrevealedCommitPeriods_90D[index].Level == asWrong:
		// (a) The period already holds its one escalated record: 0 bps.
		return nil
	case index >= 0 && !escalate:
		// (a) Merged into the period's miss record.
		return nil
	case index >= 0:
		// (a)+(b) Upgrade the period's miss record: charge only the
		// difference and drop the period from the miss ledger unless a seat
		// was really missed in it.
		entry := &standing.UnrevealedCommitPeriods_90D[index]
		diff := uint32(0)
		if tier1 > entry.SlashedBps {
			diff = tier1 - entry.SlashedBps
		}
		entry.Level, entry.SlashedBps = asWrong, max(entry.SlashedBps, tier1)
		missed := standing.MissedPeriods_30D[:0]
		for _, miss := range standing.MissedPeriods_30D {
			if miss.Period != period || miss.TrueMiss {
				missed = append(missed, miss)
			}
		}
		standing.MissedPeriods_30D = missed
		id, err := k.v1EscalateUnrevealed(ctx, verifier, taskID, diff, params, height, period)
		if err != nil {
			return err
		}
		if id != 0 {
			entry.PenaltyId = id
		}
		return k.V1C3.Standing.Set(ctx, raw, standing)
	case escalate:
		id, err := k.v1EscalateUnrevealed(ctx, verifier, taskID, tier1, params, height, period)
		if err != nil {
			return err
		}
		standing.UnrevealedCommitPeriods_90D = v1CapUnrevealed(append(standing.UnrevealedCommitPeriods_90D,
			types.V1UnrevealedPeriodEntryV1{Period: period, Height: height, Level: asWrong, SlashedBps: tier1, PenaltyId: id}))
		return k.V1C3.Standing.Set(ctx, raw, standing)
	}
	// (c) A miss, with the miss ledger's free periods.
	if err := k.V1C3.Standing.Set(ctx, raw, standing); err != nil {
		return err
	}
	charged, err := k.v1FaultMiss(ctx, verifier, taskID, params, height, false)
	if err != nil {
		return err
	}
	standing, err = k.v1Standing(ctx, raw, verifier)
	if err != nil {
		return err
	}
	standing.UnrevealedCommitPeriods_90D = v1CapUnrevealed(append(standing.UnrevealedCommitPeriods_90D,
		types.V1UnrevealedPeriodEntryV1{Period: period, Height: height, Level: asMiss, SlashedBps: charged}))
	return k.V1C3.Standing.Set(ctx, raw, standing)
}

func v1CapUnrevealed(entries []types.V1UnrevealedPeriodEntryV1) []types.V1UnrevealedPeriodEntryV1 {
	if len(entries) > types.V1VerifierLedgerEntriesMax {
		return entries[len(entries)-types.V1VerifierLedgerEntriesMax:]
	}
	return entries
}

// v1EscalateUnrevealed charges an escalated unrevealed commit: bps (never a
// tombstone, R3-01 (d)) and the wrong-vote suspension. It returns the queued
// penalty, 0 when bps is 0.
func (k Keeper) v1EscalateUnrevealed(ctx context.Context, verifier string,
	taskID []byte, bps uint32, params types.TaskParamsV1, height, period uint64,
) (uint64, error) {
	until, err := k.v1Suspend(ctx, verifier, height, params.Verification.VerifierWrongVoteSuspendBlocks)
	if err != nil {
		return 0, err
	}
	id := uint64(0)
	if bps != 0 {
		if id, err = k.v1QueuePenalty(ctx, verifier, taskID, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_WRONG, bps, false, params, height); err != nil {
			return 0, err
		}
	}
	return id, emitTypedEvent(ctx, &types.EventV1VerifierFault{
		Verifier: verifier, TaskId: v1CloneBytes(taskID), Kind: types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_UNREVEALED_AS_WRONG,
		SlashBps: bps, SuspendedUntilHeight: until, Period: period,
	})
}

// v1FaultWrongVote records a revealed wrong vote judged at height (H3):
//
//   - wrong votes judged in one settlement period are one finding: only the
//     first is charged (the same rule as R3-01 (a));
//   - a finding costs 100% and a tombstone only when the vote was committed
//     after an earlier finding inside the wrong-vote window was judged (the
//     Verifier was told and fixed a wrong value again; the value is fixed at
//     the commit, N2); otherwise it costs the first tier and a suspension.
//
// A cancelled penalty takes its whole finding with it: wrong votes merged
// into the cancelled period's finding are forgiven with it and not charged
// again (L6; the review authority must know this when it cancels).
//
// A finding whose penalty was cancelled is removed from the ledger.
func (k Keeper) v1FaultWrongVote(ctx context.Context, verifier string, taskID []byte, commitHeight uint64, params types.TaskParamsV1, height uint64) error {
	v := params.Verification
	raw, err := k.v1C3AddrKey("verifier", verifier)
	if err != nil {
		return err
	}
	period, err := k.v1FaultPeriod(ctx, height, params)
	if err != nil {
		return err
	}
	standing, err := k.v1Standing(ctx, raw, verifier)
	if err != nil {
		return err
	}
	start := v1WindowStart(height, v.VerifierWrongVoteWindowBlocks)
	kept := standing.WrongVotes_90D[:0]
	for _, entry := range standing.WrongVotes_90D {
		if entry.JudgedHeight >= start {
			kept = append(kept, entry)
		}
	}
	standing.WrongVotes_90D = kept
	second := false
	for _, entry := range kept {
		if entry.Period == period {
			// Merged into the period's finding.
			return k.V1C3.Standing.Set(ctx, raw, standing)
		}
		if entry.JudgedHeight < commitHeight {
			second = true
		}
	}
	bps, tombstone, suspend := v.VerifierWrongVoteSlashTier1Bps, false, v.VerifierWrongVoteSuspendBlocks
	if second {
		bps, tombstone, suspend = types.BasisPointsMaximum, true, v.VerifierWrongVoteWindowBlocks
	}
	id, err := k.v1QueuePenalty(ctx, verifier, taskID, types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_WRONG_VOTE, bps, tombstone, params, height)
	if err != nil {
		return err
	}
	standing.WrongVotes_90D = append(standing.WrongVotes_90D, types.V1WrongVoteEntryV1{Period: period, JudgedHeight: height, PenaltyId: id, Tombstone: tombstone})
	if len(standing.WrongVotes_90D) > types.V1VerifierLedgerEntriesMax {
		standing.WrongVotes_90D = standing.WrongVotes_90D[len(standing.WrongVotes_90D)-types.V1VerifierLedgerEntriesMax:]
	}
	if err := k.V1C3.Standing.Set(ctx, raw, standing); err != nil {
		return err
	}
	until, err := k.v1Suspend(ctx, verifier, height, suspend)
	if err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1VerifierFault{
		Verifier: verifier, TaskId: v1CloneBytes(taskID), Kind: types.V1VerifierFaultKindV1_V1_VERIFIER_FAULT_KIND_V1_WRONG_VOTE,
		SlashBps: bps, SuspendedUntilHeight: until, Tombstone: tombstone, Period: period,
	})
}

// v1Suspend suspends the Verifier for blocks from height (effective at once)
// and returns the end height.
func (k Keeper) v1Suspend(ctx context.Context, verifier string, height, blocks uint64) (uint64, error) {
	hub, err := k.v1C3Hub()
	if err != nil {
		return 0, err
	}
	until, overflow := checkedHeightAdd(height, blocks)
	if overflow {
		until = ^uint64(0)
	}
	return until, hub.SuspendV1Verifier(ctx, verifier, until)
}

// v1QueuePenalty records a Verifier slash executed after the publication
// window.
func (k Keeper) v1QueuePenalty(ctx context.Context, verifier string, taskID []byte, kind types.V1VerifierFaultKindV1, bps uint32,
	tombstone bool, params types.TaskParamsV1, height uint64,
) (uint64, error) {
	raw, err := k.v1C3AddrKey("verifier", verifier)
	if err != nil {
		return 0, err
	}
	seq, err := k.V1C3.Seq.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return 0, err
	}
	if seq.NextPenaltyId == 0 {
		seq.NextPenaltyId = 1
	}
	id := seq.NextPenaltyId
	seq.NextPenaltyId++
	if err := k.V1C3.Seq.Set(ctx, seq); err != nil {
		return 0, err
	}
	execute, overflow := checkedHeightAdd(height, params.Verification.BatchPublicationWindowBlocks)
	if overflow {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "publication window overflows")
	}
	penalty := types.V1VerifierPendingPenaltyState{
		PenaltyId: id, Verifier: verifier, TaskId: v1CloneBytes(taskID), Kind: kind, SlashBps: bps, Tombstone: tombstone,
		CreatedHeight: height, ExecuteAtHeight: execute,
	}
	if err := k.V1C3.Penalty.Set(ctx, id, penalty); err != nil {
		return 0, err
	}
	if err := k.V1C3.PenaltyDue.Set(ctx, collections.Join(execute, id)); err != nil {
		return 0, err
	}
	return id, k.V1C3.VerifierPenaltyIdx.Set(ctx, collections.Join(raw, id))
}

// v1VerifierPenaltySourceID is the slash summary source of a Verifier penalty.
func v1VerifierPenaltySourceID(chainID string, id uint64) []byte {
	input := append([]byte(types.V1VerifierPenaltySourceDomain), []byte(chainID)...)
	input = append(input, shared.Uint64BE(id)...)
	sum := sha256.Sum256(input)
	return sum[:]
}

// v1ExecutePenalty slashes a pending penalty: bps of the active plus
// unbonding bond, into the security fund; a tombstone penalty also
// tombstones the operator.
func (k Keeper) v1ExecutePenalty(ctx context.Context, id, height uint64) error {
	penalty, err := k.V1C3.Penalty.Get(ctx, id)
	if err != nil {
		return err
	}
	hub, err := k.v1C3Hub()
	if err != nil {
		return err
	}
	base, err := hub.V1BondSlashBase(ctx, penalty.Verifier)
	if err != nil {
		return err
	}
	requested, ok := mulDivFloorRound(base, uint64(penalty.SlashBps), uint64(types.BasisPointsMaximum))
	if !ok {
		return errorsmod.Wrap(types.ErrInvariantBroken, "Verifier penalty overflows")
	}
	source := v1VerifierPenaltySourceID(sdk.UnwrapSDKContext(ctx).ChainID(), id)
	applied, _, err := hub.ApplyV1VerifierPenalty(ctx, penalty.Verifier, penalty.TaskId, source, requested, height)
	if err != nil {
		return err
	}
	// The penalty row goes in this transaction, so the step cannot run again:
	// its replay summary is removed at once (C2 cleanup contract).
	if c2, ok := k.v1C2Hub(); ok {
		if err := c2.DeleteV1PenaltySummary(ctx, source); err != nil {
			return err
		}
	}
	if penalty.Tombstone {
		if err := hub.SetV1Tombstone(ctx, penalty.Verifier, height); err != nil {
			return err
		}
	}
	if err := k.v1DropPenalty(ctx, penalty); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventV1VerifierPenaltyExecuted{
		PenaltyId: id, Verifier: penalty.Verifier, Slashed: applied, Tombstone: penalty.Tombstone,
	})
}

func (k Keeper) v1DropPenalty(ctx context.Context, penalty types.V1VerifierPendingPenaltyState) error {
	raw, err := k.v1C3AddrKey("verifier", penalty.Verifier)
	if err != nil {
		return err
	}
	if err := k.V1C3.PenaltyDue.Remove(ctx, collections.Join(penalty.ExecuteAtHeight, penalty.PenaltyId)); err != nil {
		return err
	}
	if err := k.V1C3.VerifierPenaltyIdx.Remove(ctx, collections.Join(raw, penalty.PenaltyId)); err != nil {
		return err
	}
	return k.V1C3.Penalty.Remove(ctx, penalty.PenaltyId)
}

// v1VerifierHasOpenObligations reports a Verifier's open panel seats, a
// pending penalty, or a suspension in force: each keeps its bond in until it
// ends (C3 counterpart of the Worker's obligations).
func (k Keeper) v1VerifierHasOpenObligations(ctx context.Context, raw types.AddrKey, operator string) (bool, error) {
	seats, err := k.V1C3.VerifierTaskIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](raw))
	if err != nil {
		return false, err
	}
	open := seats.Valid()
	if err := seats.Close(); err != nil || open {
		return open, err
	}
	penalties, err := k.V1C3.VerifierPenaltyIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, uint64](raw))
	if err != nil {
		return false, err
	}
	open = penalties.Valid()
	if err := penalties.Close(); err != nil || open {
		return open, err
	}
	hub, err := k.v1C3Hub()
	if err != nil {
		return false, nil
	}
	bond, exists, err := hub.V1VerifierBond(ctx, operator)
	if err != nil || !exists {
		return false, err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return false, err
	}
	return bond.VerifierAutoSuspended && height < bond.VerifierSuspendedUntilHeight, nil
}
