package keeper

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: the audit draw.
//
// Whether a task is audited is decided after its receipt is on chain, from
// randomness that did not exist then. Every receipt anchored at height H
// shares one seed, built from the proposer VRF beacons of the first two blocks
// from H+2 on that were proposed by two different validators. A task that
// waits longer in the queue is drawn from the same seed.

// v1EnqueueDraw queues a task for the draw seeded after anchorHeight. The
// caller stores meta.
func (k Keeper) v1EnqueueDraw(ctx context.Context, taskKey types.TaskKey, meta *types.TaskAuditMetaState, anchorHeight uint64) error {
	state, err := k.V1.DrawHeight.Get(ctx, anchorHeight)
	switch {
	case errIsNotFound(err):
		state = types.DrawHeightSeedState{AnchorHeight: anchorHeight, Status: types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_COLLECTING}
		if err := k.V1.CollectingHeights.Set(ctx, anchorHeight); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	state.PendingCount++
	if err := k.V1.DrawHeight.Set(ctx, anchorHeight, state); err != nil {
		return err
	}
	meta.AnchorHeight = anchorHeight
	return k.V1.PendingDraw.Set(ctx, types.NewDeadlineIndexKey(anchorHeight, taskKey))
}

// v1VerifiedBeacon reads the block beacon of height and reports whether it is
// a verified proposer VRF beacon.
func (k Keeper) v1VerifiedBeacon(ctx context.Context, hub V1AuditHubKeeper, height uint64) (proposer string, randomness []byte, valid bool) {
	beacon, err := hub.GetBeaconAtHeight(ctx, height)
	if err != nil || !beacon.Verified || beacon.SourceTag != hubtypes.BeaconSourceProposerVRFV1 ||
		beacon.ProposerConsensusAddress == "" || beacon.Height != height {
		return "", nil, false
	}
	randomness, err = hex.DecodeString(beacon.RandomnessHex)
	if err != nil || len(randomness) != types.Hash32Len {
		return "", nil, false
	}
	return beacon.ProposerConsensusAddress, randomness, true
}

// v1EffectiveDistinctProposers is min_distinct_vrf_proposers as the chain
// applies it: one proposer is enough only while a single validator is bonded.
func (k Keeper) v1EffectiveDistinctProposers(ctx context.Context, params types.TaskParamsV1) uint32 {
	if params.Verification.MinDistinctVrfProposers != 1 {
		return 2
	}
	if count, ok := k.v1BondedValidatorCount(ctx, 2); ok && count >= 2 {
		return 2
	}
	return 1
}

// v1CollectBeacons is the first EndBlock step of the draw: it reads this
// block's beacon once and offers it to every anchor height still collecting.
// The number of collecting heights is bounded by max_vrf_wait_blocks + 2,
// because each one is settled, by a seed or by the degraded rule, at the
// latest that many blocks after it.
func (k Keeper) v1CollectBeacons(ctx context.Context, height uint64, params types.TaskParamsV1) error {
	hub, ok := k.v1Hub()
	if !ok {
		return nil
	}
	wait := params.Verification.MaxVrfWaitBlocks
	if wait == 0 {
		wait = types.RecommendedMaxVRFWaitBlocks
	}
	iter, err := k.V1.CollectingHeights.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	// Each anchor height is settled at the latest wait + 2 blocks after it,
	// so no more than that many are ever collecting; the cap makes the bound
	// explicit and holds if the wait was lowered while heights were waiting.
	maxAnchors := wait + 3
	var anchors []uint64
	for ; iter.Valid() && uint64(len(anchors)) < maxAnchors; iter.Next() {
		anchor, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return err
		}
		// Only beacons of heights from anchor + 2 on may seed the anchor.
		if anchor > height || height-anchor < 2 {
			break
		}
		anchors = append(anchors, anchor)
	}
	if err := iter.Close(); err != nil || len(anchors) == 0 {
		return err
	}
	proposer, randomness, valid := k.v1VerifiedBeacon(ctx, hub, height)
	distinct := k.v1EffectiveDistinctProposers(ctx, params)
	chainID := []byte(sdk.UnwrapSDKContext(ctx).ChainID())
	for _, anchor := range anchors {
		state, err := k.V1.DrawHeight.Get(ctx, anchor)
		if err != nil {
			if errIsNotFound(err) {
				if err := k.V1.CollectingHeights.Remove(ctx, anchor); err != nil {
					return err
				}
				continue
			}
			return err
		}
		changed, ready, degraded := false, false, ""
		switch {
		case valid && state.H1 == 0:
			state.H1, state.Proposer1Bech32, state.Rand1 = height, proposer, append([]byte(nil), randomness...)
			changed = true
			if distinct == 1 {
				state.HeightSeed = v1SeedHash(types.V1HeightSeedSingleDomain,
					chainID, shared.Uint64BE(anchor), shared.Uint64BE(state.H1), []byte(state.Proposer1Bech32), state.Rand1)
				ready = true
			}
		case valid && state.H1 > 0 && height > state.H1 && proposer != state.Proposer1Bech32:
			state.H2, state.Proposer2Bech32, state.Rand2 = height, proposer, append([]byte(nil), randomness...)
			state.HeightSeed = v1SeedHash(types.V1HeightSeedDualDomain,
				chainID, shared.Uint64BE(anchor), shared.Uint64BE(state.H1), []byte(state.Proposer1Bech32), state.Rand1,
				shared.Uint64BE(state.H2), []byte(state.Proposer2Bech32), state.Rand2)
			changed, ready = true, true
		}
		if !ready && height-anchor >= 2+wait {
			// The wait is over. Nothing recorded before anchor + 2 and no block
			// hash is ever mixed in: a Worker could have known either before it
			// submitted the receipt.
			state.BeaconDegraded = true
			if state.H1 != 0 {
				state.HeightSeed = v1SeedHash(types.V1HeightSeedDegradedDomain,
					chainID, shared.Uint64BE(anchor), shared.Uint64BE(state.H1), []byte(state.Proposer1Bech32), state.Rand1)
				degraded = types.V1BeaconDegradedSingle
			} else {
				// Not one verified beacon: the seed below is predictable, so it
				// decides nothing. Every task of the height is audited.
				state.ForceSampleAll = true
				state.HeightSeed = v1SeedHash(types.V1HeightSeedForcedDomain, chainID, shared.Uint64BE(anchor))
				degraded = types.V1BeaconDegradedForced
			}
			changed, ready = true, true
		}
		if !changed {
			continue
		}
		if ready {
			state.Status = types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_READY
			if err := k.V1.CollectingHeights.Remove(ctx, anchor); err != nil {
				return err
			}
		}
		if ready && state.PendingCount == 0 {
			if err := k.V1.DrawHeight.Remove(ctx, anchor); err != nil {
				return err
			}
		} else if err := k.V1.DrawHeight.Set(ctx, anchor, state); err != nil {
			return err
		}
		if degraded != "" {
			if err := emitTypedEvent(ctx, &types.EventAuditDrawBeaconDegraded{
				AnchorHeight: anchor, Mode: degraded, PendingCount: state.PendingCount,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// v1AuditCoin is the deterministic coin of one task: a value in 0..9999.
func v1AuditCoin(taskSeed []byte) uint64 {
	h := sha256.New()
	h.Write([]byte(types.V1AuditCoinDomain))
	h.Write(taskSeed)
	return binary.BigEndian.Uint64(h.Sum(nil)[:8]) % uint64(types.BasisPointsMaximum)
}

// v1TierRate is the tiered audit rate: the first receipt of the period among
// the tasks dispatched before this one is always audited; until the verified
// revenue of those tasks reaches the Worker's floor the rate is tier 2; from
// then on tier 3.
func v1TierRate(priorReceipts, priorRevenue, floor uint64, v types.VerificationParamsV1) uint32 {
	switch {
	case priorReceipts == 0:
		return types.BasisPointsMaximum
	case priorRevenue < floor:
		return v.Tier2AuditRateBps
	default:
		return v.Tier3AuditRateBps
	}
}

type v1DrawDecision struct {
	sampled      bool
	rateBps      uint32
	trigger      types.AuditTriggerKindV1
	escalationID uint64
}

// v1DecideDraw applies the audit priorities to one task, in order: a height
// without any verified beacon audits everything; a pending billing check, an
// active escalation and the forced-audit flag each audit the task whatever the
// coin says; everything else is the tiered random draw.
func (k Keeper) v1DecideDraw(ctx context.Context, meta types.TaskAuditMetaState, state types.DrawHeightSeedState, taskSeed []byte, params types.TaskParamsV1) (v1DrawDecision, error) {
	forced := types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_UNSPECIFIED
	escalationID := uint64(0)
	switch {
	case meta.BillingStatus == types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING ||
		meta.BillingAnomalyClass != types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED:
		forced = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING
	default:
		id, consumed, err := k.v1Hooks().ConsumeEscalationSlot(ctx, meta)
		if err != nil {
			return v1DrawDecision{}, err
		}
		if consumed {
			forced, escalationID = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION, id
		} else if meta.OpsForceAudit {
			forced = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_OPS_FORCE
		}
	}
	if forced == types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_UNSPECIFIED && state.ForceSampleAll {
		// Never RANDOM_TIER: a forced audit must not enter the C2 gray window.
		forced = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_OPS_FORCE
	}
	if forced != types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_UNSPECIFIED {
		return v1DrawDecision{sampled: true, rateBps: types.BasisPointsMaximum, trigger: forced, escalationID: escalationID}, nil
	}
	workerKey, err := k.sessionAddressToStore("worker_operator_address", meta.Worker)
	if err != nil {
		return v1DrawDecision{}, err
	}
	priorReceipts, priorRevenue, err := k.v1FenwickPrefix(ctx, workerKey, meta.DispatchPeriod, meta.DispatchSeq-1)
	if err != nil {
		return v1DrawDecision{}, err
	}
	floor, err := k.V1.WorkerFloor.Get(ctx, v1ActorPeriodKey(workerKey, meta.DispatchPeriod))
	if err != nil && !errIsNotFound(err) {
		return v1DrawDecision{}, err
	}
	rate := v1TierRate(priorReceipts, priorRevenue, floor, params.Verification)
	return v1DrawDecision{
		sampled: v1AuditCoin(taskSeed) < uint64(rate), rateBps: rate,
		trigger: types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER,
	}, nil
}

// v1DrawTask draws one queued task and applies the outcome: an unselected
// task is settled as passed in this block; a selected one is handed to the
// audit hooks. The caller runs it in a cache of its own.
func (k Keeper) v1DrawTask(ctx context.Context, taskKey types.TaskKey, anchor, height uint64) error {
	state, err := k.V1.DrawHeight.Get(ctx, anchor)
	if err != nil || state.Status != types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_READY || len(state.HeightSeed) != types.Hash32Len {
		return errorsmod.Wrap(types.ErrInvariantBroken, "draw height seed is not ready")
	}
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil || meta.AnchorHeight != anchor || meta.DrawHeight != 0 || meta.DispatchSeq == 0 {
		return errorsmod.Wrap(types.ErrInvariantBroken, "queued task has no matching audit record")
	}
	infer, err := k.ReadInferReceipt(ctx, taskKey)
	if err != nil {
		return errorsmod.Wrapf(types.ErrInvariantBroken, "queued task has no receipt: %v", err)
	}
	if len(infer.InferReceiptHash) != types.Hash32Len {
		return errorsmod.Wrapf(types.ErrInvariantBroken, "queued task receipt hash is %d bytes", len(infer.InferReceiptHash))
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return err
	}
	taskSeed := v1SeedHash(types.V1TaskDrawSeedDomain, state.HeightSeed, taskKey, infer.InferReceiptHash)
	decision, err := k.v1DecideDraw(ctx, meta, state, taskSeed, params)
	if err != nil {
		return err
	}
	v1ResetQueueProgress(&meta)
	meta.DrawHeight, meta.Sampled, meta.AuditRateBps = height, decision.sampled, decision.rateBps
	meta.TriggerKind, meta.EscalationId = decision.trigger, decision.escalationID
	meta.DrawSeed, meta.BeaconDegraded = taskSeed, state.BeaconDegraded
	meta.ForcedNoBeacon = state.ForceSampleAll
	if clock, found, err := k.v1Clock(ctx); err != nil {
		return err
	} else if found {
		meta.WindowStartPausedClock = clock.CumulativePausedBlocks
	}
	if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return err
	}
	if err := k.V1.PendingDraw.Remove(ctx, types.NewDeadlineIndexKey(anchor, taskKey)); err != nil {
		return err
	}
	if state.PendingCount > 0 {
		state.PendingCount--
	}
	if state.PendingCount == 0 {
		if err := k.V1.DrawHeight.Remove(ctx, anchor); err != nil {
			return err
		}
	} else if err := k.V1.DrawHeight.Set(ctx, anchor, state); err != nil {
		return err
	}
	if !decision.sampled {
		if err := k.v1ApplyConclusion(ctx, taskKey, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS}); err != nil {
			return err
		}
		return emitTypedEvent(ctx, &types.EventTaskUnselectedSettled{
			TaskId: append([]byte(nil), taskKey...), Worker: meta.Worker, DispatchPeriod: meta.DispatchPeriod,
		})
	}
	uploadDeadline, err := k.v1Hooks().OnTaskSampled(ctx, meta)
	if err != nil {
		return err
	}
	// One event for every audited task, whatever the reason: the trigger kind
	// and the rate stay in chain state.
	return emitTypedEvent(ctx, &types.EventTaskSampledForAudit{
		TaskId: append([]byte(nil), taskKey...), Worker: meta.Worker,
		UploadDeadlineHeight: uploadDeadline, DispatchPeriod: meta.DispatchPeriod,
	})
}

// v1ProcessDraws is the second EndBlock step: it draws queued tasks in
// (anchor_height, task_id) order, at most limit per block. Readiness is
// monotone in the anchor height (a beacon that seeds a later height also seeds
// every earlier one still collecting), so the scan stops at the first height
// that is not ready. A task whose draw fails stays queued and is retried; the
// failure costs that one task's turn and never the block, and after
// V1QueueFailureQuarantineThreshold failures the task is quarantined, which
// frees its place in the queue. Its draw height keeps its seed for a retry.
func (k Keeper) v1ProcessDraws(ctx context.Context, height uint64, limit uint32) error {
	iter, err := k.V1.PendingDraw.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	type queued struct {
		anchor uint64
		task   types.TaskKey
	}
	var batch []queued
	readyAnchor, haveAnchor := uint64(0), false
	for ; iter.Valid() && uint32(len(batch)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return err
		}
		if !haveAnchor || key.K1() != readyAnchor {
			state, err := k.V1.DrawHeight.Get(ctx, key.K1())
			if err != nil || state.Status != types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_READY {
				break
			}
			readyAnchor, haveAnchor = key.K1(), true
		}
		batch = append(batch, queued{anchor: key.K1(), task: append(types.TaskKey(nil), key.K2()...)})
	}
	if err := iter.Close(); err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, item := range batch {
		cacheCtx, write := sdkCtx.CacheContext()
		if err := k.v1DrawTask(sdk.WrapSDKContext(cacheCtx), item.task, item.anchor, height); err != nil {
			sdkCtx.Logger().Error("V1 audit draw failed; the task stays queued",
				"task_id", hex.EncodeToString(item.task), "anchor_height", item.anchor, "error", err.Error())
			if err := k.v1NoteTaskQueueFailure(ctx, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW,
				types.NewDeadlineIndexKey(item.anchor, item.task), height); err != nil {
				return err
			}
			continue
		}
		write()
	}
	return nil
}

// v1SeedHash is H_FIELDS_V1 over a registered V1 draw domain. The inputs are
// fixed-shape, so the builder cannot fail.
func v1SeedHash(domain string, fields ...[]byte) []byte {
	digest, err := shared.NewCanonicalHashBuilderV1(shared.MustDomain(domain)).Raw(fields...).Sum()
	if err != nil {
		panic(err)
	}
	return digest
}
