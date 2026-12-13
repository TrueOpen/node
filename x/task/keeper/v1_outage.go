package keeper

import (
	"bytes"
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: the outage pause clock.
//
// One global clock counts the blocks during which an infrastructure outage was
// in force: a declared one (MsgSetInfraOutage, which always carries its own
// expiry) or an automatic one (no transaction of any active Task Builder for
// builder_silent_outage_threshold_blocks). Every window of a V1 task snapshots
// the counter when it opens and, when it falls due, is extended by the blocks
// counted since, up to outage_extension_max_blocks per task.
//
// The clock exists from the first V1 dispatch record or the first accepted
// MsgBuilderHeartbeat on; before that no block hook writes anything.

const v1BitmapBits = types.V1OutageBitmapWords * 64

func v1ClockPaused(clock types.OutagePauseClockState) bool {
	return clock.ManualOutageActive || clock.AutoOutageActive
}

func v1BitmapWords(clock *types.OutagePauseClockState) []uint64 {
	if len(clock.RecentPausedBitmap_300) != types.V1OutageBitmapWords {
		clock.RecentPausedBitmap_300 = make([]uint64, types.V1OutageBitmapWords)
	}
	return clock.RecentPausedBitmap_300
}

// v1BitmapShift moves every bit n positions up; bits beyond the window drop.
func v1BitmapShift(words []uint64, n uint64) {
	if n == 0 {
		return
	}
	if n >= v1BitmapBits {
		for i := range words {
			words[i] = 0
		}
		return
	}
	wordShift, bitShift := int(n/64), uint(n%64)
	for i := len(words) - 1; i >= 0; i-- {
		var value uint64
		if source := i - wordShift; source >= 0 {
			value = words[source] << bitShift
			if bitShift != 0 && source > 0 {
				value |= words[source-1] >> (64 - bitShift)
			}
		}
		words[i] = value
	}
}

func v1BitmapGet(words []uint64, index uint64) bool {
	return index < v1BitmapBits && words[index/64]&(uint64(1)<<(index%64)) != 0
}

func v1BitmapSet(words []uint64, index uint64) {
	if index < v1BitmapBits {
		words[index/64] |= uint64(1) << (index % 64)
	}
}

// v1ClockTick advances the bitmap to height and counts the block when paused.
// It is idempotent within a block.
func v1ClockTick(clock *types.OutagePauseClockState, height uint64) {
	words := v1BitmapWords(clock)
	if clock.BitmapTipHeight >= height {
		return
	}
	if clock.BitmapTipHeight != 0 {
		v1BitmapShift(words, height-clock.BitmapTipHeight)
	}
	clock.BitmapTipHeight = height
	if v1ClockPaused(*clock) {
		v1BitmapSet(words, 0)
		clock.CumulativePausedBlocks++
	}
}

func (k Keeper) v1Clock(ctx context.Context) (types.OutagePauseClockState, bool, error) {
	clock, err := k.V1.OutageClock.Get(ctx)
	if err != nil {
		if errIsNotFound(err) {
			return types.OutagePauseClockState{}, false, nil
		}
		return types.OutagePauseClockState{}, false, err
	}
	return clock, true, nil
}

// v1EnsureClock creates the clock at the first V1 activity. The Builder
// silence watch starts at that height, so a chain is not declared silent for
// the time before the V1 protocol was in use.
func (k Keeper) v1EnsureClock(ctx context.Context, height uint64) error {
	if _, found, err := k.v1Clock(ctx); err != nil || found {
		return err
	}
	clock := types.OutagePauseClockState{
		LastBuilderTxHeight: height, WatchFromHeight: height, BitmapTipHeight: height,
		RecentPausedBitmap_300: make([]uint64, types.V1OutageBitmapWords),
	}
	return k.V1.OutageClock.Set(ctx, clock)
}

// v1BeginBlock expires a declared outage that reached its expiry and records
// whether this block is paused.
func (k Keeper) v1BeginBlock(ctx context.Context) error {
	clock, found, err := k.v1Clock(ctx)
	if err != nil || !found {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	if clock.ManualOutageActive && height >= clock.ManualOutageExpiresHeight {
		clock.ManualOutageActive = false
		clock.ManualOutageExpiresHeight = 0
		if err := emitTypedEvent(ctx, &types.EventManualInfraOutageExpired{Height: height}); err != nil {
			return err
		}
	}
	v1ClockTick(&clock, height)
	return k.V1.OutageClock.Set(ctx, clock)
}

// v1AutoOutageCheck is the EndBlock half: it pauses the clock when no active
// Task Builder transaction has been seen for the silence threshold.
func (k Keeper) v1AutoOutageCheck(ctx context.Context, height uint64, params types.TaskParamsV1) error {
	if !v1TaskEnabled(params) {
		return nil
	}
	clock, found, err := k.v1Clock(ctx)
	if err != nil || !found || clock.AutoOutageActive {
		return err
	}
	reference := max(clock.LastBuilderTxHeight, clock.WatchFromHeight)
	if height < reference || height-reference < params.Verification.BuilderSilentOutageThresholdBlocks {
		return nil
	}
	clock.AutoOutageActive = true
	clock.AutoTriggeredHeight = height
	if err := k.V1.OutageClock.Set(ctx, clock); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventAutoInfraOutageTriggered{
		Height: height, LastBuilderTxHeight: clock.LastBuilderTxHeight, SilentBlocks: height - reference,
	})
}

// v1NoteBuilderTx records a transaction of a registered, active Task Builder
// that passed its admission checks. Only such a transaction keeps the
// automatic pause off, and one of them ends it at once. Callers have already
// authenticated the Builder; nothing an unregistered signer sends gets here.
func (k Keeper) v1NoteBuilderTx(ctx context.Context, height uint64) error {
	clock, found, err := k.v1Clock(ctx)
	if err != nil || !found {
		return err
	}
	if clock.LastBuilderTxHeight == height && !clock.AutoOutageActive {
		return nil
	}
	clock.LastBuilderTxHeight = max(clock.LastBuilderTxHeight, height)
	if clock.AutoOutageActive {
		paused := uint64(0)
		if height > clock.AutoTriggeredHeight {
			paused = height - clock.AutoTriggeredHeight
		}
		clock.AutoOutageActive = false
		clock.AutoTriggeredHeight = 0
		if err := emitTypedEvent(ctx, &types.EventAutoInfraOutageCleared{Height: height, PausedBlocks: paused}); err != nil {
			return err
		}
	}
	return k.V1.OutageClock.Set(ctx, clock)
}

// BuilderHeartbeat is the keep-alive of an idle Task Builder. It is admitted
// only from the current service address of a registered, active Task Builder,
// for a client_height that is not ahead of the block and at most twice the
// heartbeat interval behind it, and no sooner than half an interval after the
// same Builder's previous heartbeat. It pays the ordinary transaction fee.
func (m msgServer) BuilderHeartbeat(ctx context.Context, req *types.MsgBuilderHeartbeat) (*types.MsgBuilderHeartbeatResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "builder heartbeat request is required")
	}
	if _, _, err := m.k.canonicalAddress("builder_address", req.BuilderAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	params, err := m.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if !v1TaskEnabled(params) {
		return nil, errorsmod.Wrap(types.ErrV1ProtocolDisabled, "builder heartbeat requires the V1 protocol")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	authority, err := m.k.dispatchSubmitterAuthority(ctx, req.BuilderAddress, height)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	interval := params.Verification.BuilderHeartbeatIntervalBlocks
	if req.ClientHeight > height {
		return nil, errorsmod.Wrap(types.ErrInvalidBuilderHeartbeat, "client_height is ahead of the block height")
	}
	if height-req.ClientHeight > 2*interval {
		return nil, errorsmod.Wrap(types.ErrInvalidBuilderHeartbeat, "client_height is more than twice the heartbeat interval behind")
	}
	builderKey, err := m.k.sessionAddressToStore("builder_operator_address", authority.Binding.OperatorAddress)
	if err != nil {
		return nil, err
	}
	last, err := m.k.V1.BuilderHeartbeat.Get(ctx, builderKey)
	if err != nil && !errIsNotFound(err) {
		return nil, err
	}
	if err == nil && (height < last || 2*(height-last) < interval) {
		return nil, errorsmod.Wrap(types.ErrInvalidBuilderHeartbeat, "heartbeat follows the previous one by less than half the heartbeat interval")
	}
	if err := m.k.V1.BuilderHeartbeat.Set(ctx, builderKey, height); err != nil {
		return nil, err
	}
	if err := m.k.v1EnsureClock(ctx, height); err != nil {
		return nil, err
	}
	if err := m.k.v1NoteBuilderTx(ctx, height); err != nil {
		return nil, err
	}
	return &types.MsgBuilderHeartbeatResponse{}, nil
}

// SetInfraOutage declares or lifts an infrastructure outage. Only the current
// service address of an active Task Builder or the governance authority may
// send it. A declaration expires by itself after max_duration_blocks and may
// back-date the pause by at most V1OutageRetroactiveMaxBlocks blocks; a block
// already counted is never counted twice.
func (m msgServer) SetInfraOutage(ctx context.Context, req *types.MsgSetInfraOutage) (*types.MsgSetInfraOutageResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "infra outage request is required")
	}
	submitterBytes, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(req.Reason) > types.V1MaxInfraOutageReasonBytes {
		return nil, errorsmod.Wrap(types.ErrInvalidInfraOutage, "reason is too long")
	}
	params, err := m.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if !v1TaskEnabled(params) {
		return nil, errorsmod.Wrap(types.ErrV1ProtocolDisabled, "infra outage requires the V1 protocol")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	fromBuilder := false
	if !bytes.Equal(submitterBytes, m.k.authority) {
		if _, err := m.k.dispatchSubmitterAuthority(ctx, req.SubmitterAddress, height); err != nil {
			return nil, status.Error(codes.PermissionDenied, "submitter is neither an active Task Builder service nor the governance authority")
		}
		fromBuilder = true
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	if err := m.k.v1EnsureClock(cache, height); err != nil {
		return nil, err
	}
	clock, _, err := m.k.v1Clock(cache)
	if err != nil {
		return nil, err
	}
	v1ClockTick(&clock, height)
	added, from := uint64(0), uint64(0)
	if req.Active {
		if req.MaxDurationBlocks == 0 || req.MaxDurationBlocks > params.Verification.OutageExtensionMaxBlocks {
			return nil, errorsmod.Wrap(types.ErrInvalidInfraOutage, "max_duration_blocks must be in 1..outage_extension_max_blocks")
		}
		expires, overflow := checkedHeightAdd(height, req.MaxDurationBlocks)
		if overflow {
			return nil, errorsmod.Wrap(types.ErrInvalidInfraOutage, "outage expiry height overflows")
		}
		if req.RetroactiveFromHeight != 0 {
			if req.RetroactiveFromHeight >= height {
				return nil, errorsmod.Wrap(types.ErrInvalidInfraOutage, "retroactive_from_height must be below the block height")
			}
			from = req.RetroactiveFromHeight
			if height > types.V1OutageRetroactiveMaxBlocks {
				from = max(from, height-types.V1OutageRetroactiveMaxBlocks)
			}
			// Blocks before the clock existed were never watched.
			from = max(from, clock.WatchFromHeight)
			words := v1BitmapWords(&clock)
			for block := from; block < height; block++ {
				index := clock.BitmapTipHeight - block
				if !v1BitmapGet(words, index) {
					v1BitmapSet(words, index)
					added++
				}
			}
			clock.CumulativePausedBlocks += added
		}
		clock.ManualOutageActive = true
		clock.ManualOutageExpiresHeight = expires
	} else {
		if req.RetroactiveFromHeight != 0 || req.MaxDurationBlocks != 0 {
			return nil, errorsmod.Wrap(types.ErrInvalidInfraOutage, "lifting an outage carries no retroactive height and no duration")
		}
		clock.ManualOutageActive = false
		clock.ManualOutageExpiresHeight = 0
	}
	if err := m.k.V1.OutageClock.Set(cache, clock); err != nil {
		return nil, err
	}
	if added > 0 {
		if err := m.k.v1Hooks().OnRetroactiveOutage(cache, from, height, added); err != nil {
			return nil, err
		}
	}
	if fromBuilder {
		if err := m.k.v1NoteBuilderTx(cache, height); err != nil {
			return nil, err
		}
	}
	if err := emitTypedEvent(cache, &types.EventManualInfraOutageUpdated{
		Height: height, Active: req.Active, ExpiresHeight: clock.ManualOutageExpiresHeight,
		RetroactiveFromHeight: from, RetroactiveBlocksAdded: added, Submitter: req.SubmitterAddress, Reason: req.Reason,
	}); err != nil {
		return nil, err
	}
	write()
	return &types.MsgSetInfraOutageResponse{
		ManualOutageExpiresHeight: clock.ManualOutageExpiresHeight,
		CumulativePausedBlocks:    clock.CumulativePausedBlocks, RetroactiveBlocksAdded: added,
	}, nil
}

// V1WindowOutcome is what an outage-aware window does when it falls due.
type V1WindowOutcome int

const (
	// V1WindowExpired: no pause to make up for (or, on the Worker side, the
	// task's extension allowance is used up): the window has run out.
	V1WindowExpired V1WindowOutcome = iota
	// V1WindowExtended: the window moves to the returned due height.
	V1WindowExtended
	// V1WindowUnverifiedTimeout: Verifier side only. The pause outlasted the
	// task's extension allowance; the task closes as UNVERIFIED_TIMEOUT.
	V1WindowUnverifiedTimeout
)

// v1WorkerSideExtension applies the Worker-side rule to a window that fell
// due: it is extended by the blocks paused since it opened, as far as the
// task's allowance reaches. Once the allowance is used up the window counts
// down normally again and expires like any other; it never turns into a
// no-fault close.
func v1WorkerSideExtension(meta *types.TaskAuditMetaState, clock types.OutagePauseClockState, maxExtension uint64) uint64 {
	paused := uint64(0)
	if clock.CumulativePausedBlocks > meta.WindowStartPausedClock {
		paused = clock.CumulativePausedBlocks - meta.WindowStartPausedClock
	}
	remaining := uint64(0)
	if maxExtension > meta.OutageExtUsed {
		remaining = maxExtension - meta.OutageExtUsed
	}
	extension := min(paused, remaining)
	meta.OutageExtUsed += extension
	meta.WindowStartPausedClock = clock.CumulativePausedBlocks
	return extension
}

// v1VerifierSideExtension applies the Verifier-side rule: the window is
// extended by the whole pause while that fits the allowance; a pause that
// exceeds it closes the task without fault.
func v1VerifierSideExtension(meta *types.TaskAuditMetaState, clock types.OutagePauseClockState, maxExtension uint64) (uint64, V1WindowOutcome) {
	paused := uint64(0)
	if clock.CumulativePausedBlocks > meta.WindowStartPausedClock {
		paused = clock.CumulativePausedBlocks - meta.WindowStartPausedClock
	}
	if paused == 0 {
		return 0, V1WindowExpired
	}
	remaining := uint64(0)
	if maxExtension > meta.OutageExtUsed {
		remaining = maxExtension - meta.OutageExtUsed
	}
	if paused > remaining {
		meta.OutageExtUsed = maxExtension
		meta.WindowStartPausedClock = clock.CumulativePausedBlocks
		return 0, V1WindowUnverifiedTimeout
	}
	meta.OutageExtUsed += paused
	meta.WindowStartPausedClock = clock.CumulativePausedBlocks
	return paused, V1WindowExtended
}

func (k Keeper) v1WindowState(ctx context.Context, taskKey types.TaskKey) (types.TaskAuditMetaState, types.OutagePauseClockState, uint64, error) {
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return meta, types.OutagePauseClockState{}, 0, errorsmod.Wrap(types.ErrInvalidAuditConclusion, "task has no V1 audit record")
	}
	clock, _, err := k.v1Clock(ctx)
	if err != nil {
		return meta, clock, 0, err
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		return meta, clock, 0, err
	}
	return meta, clock, params.Verification.OutageExtensionMaxBlocks, nil
}

// V1StartOutageWindow snapshots the pause counter for a window that opens now.
// C2 and C3 call it at every phase change of a sampled task; the pair
// (window_start_paused_clock, outage_ext_used) of the audit record is the only
// copy of the task's extension use.
func (k Keeper) V1StartOutageWindow(ctx context.Context, taskKey types.TaskKey) error {
	meta, clock, _, err := k.v1WindowState(ctx, taskKey)
	if err != nil {
		return err
	}
	meta.WindowStartPausedClock = clock.CumulativePausedBlocks
	return k.V1.AuditMeta.Set(ctx, taskKey, meta)
}

// V1ExtendWorkerSideWindow is called when a Worker-side window (slow receipt
// check, first upload, re-upload, late submission) reaches currentDue.
func (k Keeper) V1ExtendWorkerSideWindow(ctx context.Context, taskKey types.TaskKey, currentDue uint64) (uint64, V1WindowOutcome, error) {
	meta, clock, maxExtension, err := k.v1WindowState(ctx, taskKey)
	if err != nil {
		return currentDue, V1WindowExpired, err
	}
	extension := v1WorkerSideExtension(&meta, clock, maxExtension)
	if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return currentDue, V1WindowExpired, err
	}
	if extension == 0 {
		return currentDue, V1WindowExpired, nil
	}
	due, overflow := checkedHeightAdd(currentDue, extension)
	if overflow {
		return currentDue, V1WindowExpired, errorsmod.Wrap(types.ErrInvariantBroken, "extended window height overflows")
	}
	return due, V1WindowExtended, nil
}

// V1ExtendVerifierSideWindow is called when a Verifier-side or reference-group
// window (commit, substitute commit, total verification, arbitration) reaches
// currentDue.
func (k Keeper) V1ExtendVerifierSideWindow(ctx context.Context, taskKey types.TaskKey, currentDue uint64) (uint64, V1WindowOutcome, error) {
	meta, clock, maxExtension, err := k.v1WindowState(ctx, taskKey)
	if err != nil {
		return currentDue, V1WindowExpired, err
	}
	extension, outcome := v1VerifierSideExtension(&meta, clock, maxExtension)
	if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
		return currentDue, V1WindowExpired, err
	}
	if outcome != V1WindowExtended {
		return currentDue, outcome, nil
	}
	due, overflow := checkedHeightAdd(currentDue, extension)
	if overflow {
		return currentDue, V1WindowExpired, errorsmod.Wrap(types.ErrInvariantBroken, "extended window height overflows")
	}
	return due, V1WindowExtended, nil
}
