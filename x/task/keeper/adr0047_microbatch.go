package keeper

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

var (
	// ErrChainNotHalted rejects unilateral task expiration during normal block production (<= 20,000 ms).
	ErrChainNotHalted = errors.New("task: unilateral timeout expiry forbidden; CometBFT block delta <= 20,000 ms")
)

const (
	// TerminalStatusExpiredChainHalt identifies a zero-fault bidirectional refund
	// proven by CometBFT consensus timestamps (> 20s true chain halt).
	TerminalStatusExpiredChainHalt = "EXPIRED_CHAIN_HALT"
)

func shardHeaderFromProto(p types.ShardMicrobatchHeaderV1) (dispatch.ShardMicrobatchHeader, error) {
	var out dispatch.ShardMicrobatchHeader
	addrRaw, err := dispatch.AddressBytes(p.NexusOperatorAddress)
	if err != nil {
		return out, fmt.Errorf("shard nexus_operator_address: %w", err)
	}
	copy(out.NexusAddr20[:], addrRaw)
	root, err := mstNodeFromProto(p.MstRoot)
	if err != nil {
		return out, err
	}
	if len(p.PrevChainAcc) != types.Hash32Len || len(p.ChainAcc) != types.Hash32Len {
		return out, fmt.Errorf("prev_chain_acc and chain_acc must be 32 bytes")
	}
	if len(p.NexusSignature) != dispatch.SignatureSize {
		return out, fmt.Errorf("nexus_signature must be 64 bytes")
	}
	out.MBSeq = p.MbSeq
	out.WindowUnixMs = p.WindowUnixMs
	out.MSTRoot = root
	out.LeafCount = p.LeafCount
	copy(out.PrevChainAcc[:], p.PrevChainAcc)
	copy(out.ChainAcc[:], p.ChainAcc)
	copy(out.NexusSig[:], p.NexusSignature)
	return out, nil
}

// ConfigureRotatingAggregatorCommittee sets the M=5 staked rotating L4 Aggregator committee.
func (k Keeper) ConfigureRotatingAggregatorCommittee(ctx context.Context, operators []string) error {
	if len(operators) == 0 || len(operators) > dispatch.AggregatorCommitteeSize {
		return fmt.Errorf("aggregator committee size %d must be in [1, %d]", len(operators), dispatch.AggregatorCommitteeSize)
	}
	seen := make(map[string]bool, len(operators))
	rawAddrs := make([][]byte, 0, len(operators))
	for _, op := range operators {
		raw, canonical, err := k.canonicalAddress("aggregator_operator_address", op)
		if err != nil || canonical != op {
			return fmt.Errorf("aggregator_operator_address %q must be canonical", op)
		}
		if seen[canonical] {
			return fmt.Errorf("duplicate aggregator operator %s", canonical)
		}
		if err := k.verifyActiveBuilderAuthority(ctx, canonical); err != nil {
			return fmt.Errorf("aggregator %s lacks staked authority: %w", canonical, err)
		}
		seen[canonical] = true
		rawAddrs = append(rawAddrs, raw)
	}
	var rec internaltypes.GlobalMicrobatchCursorRecord
	if existing, err := k.GlobalMicrobatchCursor.Get(ctx); err == nil {
		rec = existing
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	rec.CommitteeOperators = rawAddrs
	return k.GlobalMicrobatchCursor.Set(ctx, rec)
}

// ResolveRotatingAggregatorCommittee returns the active M=5 staked Aggregator committee.
func (k Keeper) ResolveRotatingAggregatorCommittee(ctx context.Context, height uint64) ([]string, internaltypes.GlobalMicrobatchCursorRecord, error) {
	var rec internaltypes.GlobalMicrobatchCursorRecord
	if existing, err := k.GlobalMicrobatchCursor.Get(ctx); err == nil {
		rec = existing
	} else if !errors.Is(err, collections.ErrNotFound) {
		return nil, rec, err
	}
	if len(rec.CommitteeOperators) > 0 {
		out := make([]string, len(rec.CommitteeOperators))
		for i, raw := range rec.CommitteeOperators {
			addr, err := k.sessionAddressFromStore("committee operator", raw)
			if err != nil {
				return nil, rec, err
			}
			out[i] = addr
		}
		return out, rec, nil
	}
	// Fallback to first M=5 active staked Builders in the active BuilderSet.
	set, err := k.hubKeeper.GetBuilderSetForHeight(sdk.UnwrapSDKContext(ctx), height)
	if err != nil || len(set.ActiveBuilders) == 0 {
		return nil, rec, fmt.Errorf("no active staked aggregator committee configured")
	}
	limit := len(set.ActiveBuilders)
	if limit > dispatch.AggregatorCommitteeSize {
		limit = dispatch.AggregatorCommitteeSize
	}
	return append([]string(nil), set.ActiveBuilders[:limit]...), rec, nil
}

// AnchorGlobalMicrobatch processes a 0.5 TPS GlobalMicrobatchAnchorV1 from the
// M=5 height-rotated Aggregator committee:
//   - Validates primary leader = (height / 4) mod M, or backup (leader + 1) mod M
//     after 2 missed blocks ((height mod 4) >= 2), plus staked authority;
//   - Verifies global_seq monotonicity and GlobalMstRoot 2D Merkle-Sum Tree integrity;
//   - Advances each Regional Edge Nexus shard's last_anchored_mb_seq and chain_acc_k
//     monotonically and gap-free (idempotently tolerating shards already advanced via
//     the 3s direct escape hatch).
func (k Keeper) AnchorGlobalMicrobatch(
	ctx context.Context,
	anchor types.GlobalMicrobatchAnchorV1,
) (appliedShards int, err error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	if len(anchor.ShardHeaders) == 0 {
		return 0, fmt.Errorf("global microbatch anchor requires at least one shard header")
	}
	_, canonicalAgg, err := k.canonicalAddress("aggregator_operator_address", anchor.AggregatorOperatorAddress)
	if err != nil || canonicalAgg != anchor.AggregatorOperatorAddress {
		return 0, fmt.Errorf("aggregator_operator_address must be canonical")
	}
	if err := k.verifyActiveBuilderAuthority(ctx, canonicalAgg); err != nil {
		return 0, fmt.Errorf("aggregator %s lacks active staked authority: %w", canonicalAgg, err)
	}

	committee, cursor, err := k.ResolveRotatingAggregatorCommittee(ctx, height)
	if err != nil {
		return 0, err
	}
	primaryIdx, backupIdx, backupEligible := dispatch.RotatingAggregatorLeader(height, len(committee))
	isPrimary := committee[primaryIdx] == canonicalAgg
	isBackup := backupEligible && committee[backupIdx] == canonicalAgg
	if !isPrimary && !isBackup {
		return 0, fmt.Errorf("aggregator %s is unauthorized at height %d (primary=%s backup=%s backup_eligible=%v)",
			canonicalAgg, height, committee[primaryIdx], committee[backupIdx], backupEligible)
	}
	if anchor.GlobalSeq != cursor.LastGlobalSeq+1 {
		return 0, fmt.Errorf("non-contiguous global_seq: got %d want %d", anchor.GlobalSeq, cursor.LastGlobalSeq+1)
	}

	globalRoot, err := mstNodeFromProto(anchor.GlobalMstRoot)
	if err != nil {
		return 0, err
	}

	shardHeaders := make([]dispatch.ShardMicrobatchHeader, 0, len(anchor.ShardHeaders))
	seenNexusInBatch := make(map[string]uint64, len(anchor.ShardHeaders))

	for i, shProto := range anchor.ShardHeaders {
		nexusRaw, canonicalNexus, addrErr := k.canonicalAddress("nexus_operator_address", shProto.NexusOperatorAddress)
		if addrErr != nil || canonicalNexus != shProto.NexusOperatorAddress {
			return 0, fmt.Errorf("shard[%d] nexus_operator_address must be canonical", i)
		}
		hdr, convErr := shardHeaderFromProto(shProto)
		if convErr != nil {
			return 0, fmt.Errorf("shard[%d]: %w", i, convErr)
		}
		if prevSeq, seen := seenNexusInBatch[canonicalNexus]; seen && hdr.MBSeq <= prevSeq {
			return 0, fmt.Errorf("shard[%d] duplicate/unordered mb_seq for nexus %s", i, canonicalNexus)
		}
		seenNexusInBatch[canonicalNexus] = hdr.MBSeq

		nexusPub, pubErr := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeBuilder, canonicalNexus)
		if pubErr != nil {
			return 0, fmt.Errorf("shard[%d] resolve nexus pubkey: %w", i, pubErr)
		}
		sigDigest := hdr.SigningDigest(sdkCtx.ChainID())
		if sigErr := dispatch.VerifyDigestSignature(nexusPub, sigDigest[:], hdr.NexusSig[:]); sigErr != nil {
			return 0, fmt.Errorf("shard[%d] invalid nexus signature: %w", i, sigErr)
		}

		shardHeaders = append(shardHeaders, hdr)

		shardCur, curErr := k.loadShardMicrobatchCursor(ctx, nexusRaw)
		if curErr != nil {
			return 0, curErr
		}
		if hdr.MBSeq <= shardCur.LastAnchoredMbSeq {
			// Idempotent overlap when Nexus already used the 3s direct escape hatch!
			if hdr.MBSeq == shardCur.LastAnchoredMbSeq && !bytes.Equal(shardCur.LastChainAcc, hdr.ChainAcc[:]) {
				return 0, fmt.Errorf("shard[%d] equivocating chain_acc at already-anchored mb_seq %d", i, hdr.MBSeq)
			}
			continue
		}
		var lastAcc [32]byte
		copy(lastAcc[:], shardCur.LastChainAcc)
		if err := hdr.ValidateContinuity(shardCur.LastAnchoredMbSeq, lastAcc); err != nil {
			return 0, fmt.Errorf("shard[%d] continuity failed for nexus %s: %w", i, canonicalNexus, err)
		}
		shardCur.LastAnchoredMbSeq = hdr.MBSeq
		shardCur.LastChainAcc = hdr.ChainAcc[:]
		shardCur.LastAnchoredHeight = height
		shardCur.LastWindowUnixMs = hdr.WindowUnixMs
		if err := k.ShardMicrobatchCursor.Set(ctx, nexusRaw, shardCur); err != nil {
			return 0, err
		}
		appliedShards++
	}

	expectedGlobalRoot, _, err := dispatch.BuildGlobalMicrobatchMST2D(shardHeaders)
	if err != nil {
		return 0, err
	}
	if globalRoot != expectedGlobalRoot {
		return 0, fmt.Errorf("global_mst_root mismatch: got (hash=%x,fee=%d,work=%d) want (hash=%x,fee=%d,work=%d)",
			globalRoot.Hash, globalRoot.FeeMicro, globalRoot.AuditWorkTokens,
			expectedGlobalRoot.Hash, expectedGlobalRoot.FeeMicro, expectedGlobalRoot.AuditWorkTokens)
	}

	cursor.LastGlobalSeq = anchor.GlobalSeq
	cursor.LastGlobalMstRootHash = globalRoot.Hash[:]
	cursor.LastAnchoredHeight = height
	if err := k.GlobalMicrobatchCursor.Set(ctx, cursor); err != nil {
		return 0, err
	}
	return appliedShards, nil
}

// AnchorShardMicrobatchRange implements the 3.0s (6-block) anti-censorship direct-shard
// escape hatch: any staked Regional Edge Nexus may bundle 1..4 consecutive 2s microbatches
// directly to L5, automatically and idempotently skipping any prefix mb_seq already
// anchored by a late GlobalMicrobatchAnchor.
func (k Keeper) AnchorShardMicrobatchRange(
	ctx context.Context,
	bundle types.ShardMicrobatchRangeBundleV1,
) (applied []dispatch.ShardMicrobatchHeader, finalChainAcc [32]byte, err error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, [32]byte{}, err
	}
	nexusRaw, canonicalNexus, err := k.canonicalAddress("nexus_operator_address", bundle.NexusOperatorAddress)
	if err != nil || canonicalNexus != bundle.NexusOperatorAddress {
		return nil, [32]byte{}, fmt.Errorf("nexus_operator_address must be canonical")
	}
	if err := k.verifyActiveBuilderAuthority(ctx, canonicalNexus); err != nil {
		return nil, [32]byte{}, fmt.Errorf("nexus %s lacks active staked authority: %w", canonicalNexus, err)
	}
	nexusPub, err := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeBuilder, canonicalNexus)
	if err != nil {
		return nil, [32]byte{}, err
	}

	headers := make([]dispatch.ShardMicrobatchHeader, len(bundle.Headers))
	for i, hp := range bundle.Headers {
		if hp.NexusOperatorAddress != canonicalNexus {
			return nil, [32]byte{}, fmt.Errorf("header[%d] nexus %s != bundle nexus %s", i, hp.NexusOperatorAddress, canonicalNexus)
		}
		headers[i], err = shardHeaderFromProto(hp)
		if err != nil {
			return nil, [32]byte{}, fmt.Errorf("header[%d]: %w", i, err)
		}
	}

	shardCur, err := k.loadShardMicrobatchCursor(ctx, nexusRaw)
	if err != nil {
		return nil, [32]byte{}, err
	}
	var lastAcc [32]byte
	copy(lastAcc[:], shardCur.LastChainAcc)

	applied, finalChainAcc, err = dispatch.ValidateShardEscapeHatchBundle(
		sdkCtx.ChainID(),
		nexusPub,
		shardCur.LastAnchoredMbSeq,
		lastAcc,
		headers,
	)
	if err != nil {
		return nil, [32]byte{}, err
	}
	if len(applied) > 0 {
		tail := applied[len(applied)-1]
		shardCur.LastAnchoredMbSeq = tail.MBSeq
		shardCur.LastChainAcc = finalChainAcc[:]
		shardCur.LastAnchoredHeight = height
		shardCur.LastWindowUnixMs = tail.WindowUnixMs
		if err := k.ShardMicrobatchCursor.Set(ctx, nexusRaw, shardCur); err != nil {
			return nil, [32]byte{}, err
		}
	}
	return applied, finalChainAcc, nil
}

func (k Keeper) loadShardMicrobatchCursor(ctx context.Context, nexusRaw []byte) (internaltypes.ShardMicrobatchCursorRecord, error) {
	cur, err := k.ShardMicrobatchCursor.Get(ctx, nexusRaw)
	if errors.Is(err, collections.ErrNotFound) {
		return internaltypes.ShardMicrobatchCursorRecord{
			NexusOperator:     bytes.Clone(nexusRaw),
			LastAnchoredMbSeq: 0,
			LastChainAcc:      make([]byte, 32),
		}, nil
	}
	if err != nil {
		return internaltypes.ShardMicrobatchCursorRecord{}, err
	}
	if len(cur.LastChainAcc) != 32 {
		cur.LastChainAcc = make([]byte, 32)
	}
	return cur, nil
}

// GetShardMicrobatchCursor returns (lastAnchoredMBSeq, lastChainAcc) for nexusOperator.
func (k Keeper) GetShardMicrobatchCursor(ctx context.Context, nexusOperator string) (uint64, [32]byte, error) {
	var acc [32]byte
	nexusRaw, _, err := k.canonicalAddress("nexus_operator_address", nexusOperator)
	if err != nil {
		return 0, acc, err
	}
	cur, err := k.loadShardMicrobatchCursor(ctx, nexusRaw)
	if err != nil {
		return 0, acc, err
	}
	copy(acc[:], cur.LastChainAcc)
	return cur.LastAnchoredMbSeq, acc, nil
}

// RecordBlockConsensusTimestampMs stores the CometBFT consensus block timestamp (ms)
// and returns the previous block's consensus timestamp (ms).
func (k Keeper) RecordBlockConsensusTimestampMs(ctx context.Context, curBlockUnixMs int64) (prevBlockUnixMs int64, err error) {
	if curBlockUnixMs < 0 {
		return 0, fmt.Errorf("negative block unix timestamp %d", curBlockUnixMs)
	}
	var height uint64
	if h := sdk.UnwrapSDKContext(ctx).BlockHeight(); h > 0 {
		height = uint64(h)
	}
	if height > 0 {
		if horizon, hErr := k.BlockTimestampHorizon.Get(ctx); hErr == nil && horizon.RecordedHeight == height && horizon.CurBlockUnixMs == uint64(curBlockUnixMs) {
			return int64(horizon.PrevBlockUnixMs), nil
		}
	}
	prev, err := k.PrevBlockTimestampMs.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return 0, err
	}
	if err := k.PrevBlockTimestampMs.Set(ctx, uint64(curBlockUnixMs)); err != nil {
		return 0, err
	}
	if err := k.BlockTimestampHorizon.Set(ctx, internaltypes.BlockTimestampHorizonRecord{
		RecordedHeight:  height,
		PrevBlockUnixMs: prev,
		CurBlockUnixMs:  uint64(curBlockUnixMs),
	}); err != nil {
		return 0, err
	}
	return int64(prev), nil
}

// ResolveBlockConsensusTimestampsMs returns (prevBlockUnixMs, curBlockUnixMs) for
// the currently executing block, reading the BeginBlock-recorded horizon when present
// or falling back to PrevBlockTimestampMs + sdkCtx.BlockTime() in direct unit tests.
func (k Keeper) ResolveBlockConsensusTimestampsMs(ctx context.Context) (prevBlockUnixMs, curBlockUnixMs int64, err error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	curBlockUnixMs = sdkCtx.BlockTime().UnixMilli()
	var height uint64
	if h := sdkCtx.BlockHeight(); h > 0 {
		height = uint64(h)
	}
	if height > 0 {
		if horizon, hErr := k.BlockTimestampHorizon.Get(ctx); hErr == nil && horizon.RecordedHeight == height {
			prevBlockUnixMs = int64(horizon.PrevBlockUnixMs)
			if horizon.CurBlockUnixMs > 0 && curBlockUnixMs <= 0 {
				curBlockUnixMs = int64(horizon.CurBlockUnixMs)
			}
			return prevBlockUnixMs, curBlockUnixMs, nil
		}
	}
	prev, err := k.PrevBlockTimestampMs.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return 0, 0, err
	}
	return int64(prev), curBlockUnixMs, nil
}

// ExpireTaskOnChainHalt enforces the ADR-0047 rule abolishing unilateral normal-block
// timeout expiry:
//   - STRICTLY calls dispatch.CanExpireOnChainHalt(prevBlockUnixMs, curBlockUnixMs);
//   - Rejects with ErrChainNotHalted whenever CometBFT block delta <= 20,000 ms;
//   - When true chain halt > 20,000 ms is proven by consensus timestamps, executes
//     a bidirectional zero-fault EXPIRED_CHAIN_HALT refund:
//       * Customer receives 100% full refund back to StreamState.Balance;
//       * Worker receives 0% slash, 0 jail delta, and 0 timeout fault!
func (k Keeper) ExpireTaskOnChainHalt(
	ctx context.Context,
	taskID []byte,
	prevBlockUnixMs, curBlockUnixMs int64,
) (refundedMicro uint64, terminalStatus string, err error) {
	if !dispatch.CanExpireOnChainHalt(prevBlockUnixMs, curBlockUnixMs) {
		return 0, "", fmt.Errorf("%w: prev_ms=%d cur_ms=%d delta_ms=%d",
			ErrChainNotHalted, prevBlockUnixMs, curBlockUnixMs, curBlockUnixMs-prevBlockUnixMs)
	}
	if len(taskID) != types.Hash32Len {
		return 0, "", fmt.Errorf("task_id must be 32 bytes")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, "", err
	}

	taskKey := types.NewTaskKey(taskID)
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return 0, "", fmt.Errorf("task %x not found: %w", taskID, err)
	}
	if core.FinalityStatus == shared.TaskFinalityStatusV1_TASK_FINALITY_STATUS_V1_FINAL {
		return 0, "", fmt.Errorf("task %x is already final", taskID)
	}

	budget, err := k.TaskBudget.Get(ctx, taskKey)
	if err != nil {
		return 0, "", fmt.Errorf("task budget %x not found: %w", taskID, err)
	}
	if budget.BudgetStatus != types.TaskBudgetStatus_TASK_BUDGET_STATUS_RESERVED {
		return 0, "", fmt.Errorf("task budget %x is not in RESERVED state", taskID)
	}
	reservedAmt, err := shared.ParseAmount(budget.ReservedAmount)
	if err != nil {
		return 0, "", err
	}

	// 1. Refund 100% of reserved task escrow back to customer's available session balance.
	if err := k.finalizeSessionTaskFunds(ctx, core.SessionId, budget.ReservedAmount, reservedAmt); err != nil {
		return 0, "", err
	}
	budget.BudgetStatus = types.TaskBudgetStatus_TASK_BUDGET_STATUS_FINALIZED
	budget.ReservedAmount = shared.NewAmount(0)
	if err := k.TaskBudget.Set(ctx, taskKey, budget); err != nil {
		return 0, "", err
	}

	// 2. Release any Worker / Verifier task liabilities WITHOUT slash, jail, or timeout fault (0% penalty).
	_ = k.hubKeeper.ReleaseTaskLiabilities(ctx, hex.EncodeToString(core.SessionId), hex.EncodeToString(core.TaskId), height)
	if assignment, aErr := k.ReadTaskAssignment(ctx, taskKey); aErr == nil && assignment.WinnerWorker != "" {
		_ = k.hubKeeper.ReleaseTaskLiabilityWithoutCredit(ctx, core.TaskId, shared.DutyWorker, assignment.WinnerWorker, height)
	}

	// 3. Mark OrderSequence and TaskCore as terminal zero-fault REFUNDED (EXPIRED_CHAIN_HALT).
	seqKey := types.NewOrderSequenceStateKey(core.SessionId, core.OrderSequence)
	if seqState, sErr := k.OrderSequence.Get(ctx, seqKey); sErr == nil {
		seqState.Status = types.OrderSequenceStatus_ORDER_SEQUENCE_STATUS_REFUNDED
		if err := k.OrderSequence.Set(ctx, seqKey, seqState); err != nil {
			return 0, "", err
		}
	}
	if stream, stErr := k.ReadStream(ctx, core.SessionId); stErr == nil && stream.OpenPendingCount > 0 {
		prev := stream
		stream.OpenPendingCount--
		stream.LastActiveHeight = height
		if err := k.replaceStreamState(ctx, prev, stream); err != nil {
			return 0, "", err
		}
	}

	core.TaskPhase = types.TaskPhase_TASK_PHASE_FAILED
	core.SettlementStatus = types.SettlementStatus_SETTLEMENT_STATUS_REFUNDED
	core.FinalityStatus = shared.TaskFinalityStatusV1_TASK_FINALITY_STATUS_V1_FINAL
	core.XTaskFinalityHeight = &types.TaskCoreState_TaskFinalityHeight{TaskFinalityHeight: height}
	core.UpdatedHeight = height
	if err := k.TaskCore.Set(ctx, taskKey, core); err != nil {
		return 0, "", err
	}

	return reservedAmt, TerminalStatusExpiredChainHalt, nil
}
