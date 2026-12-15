package keeper

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

func (f *v1Fixture) clock(t *testing.T) types.OutagePauseClockState {
	t.Helper()
	clock, found, err := f.keeper.v1Clock(f.ctx)
	require.NoError(t, err)
	require.True(t, found)
	return clock
}

func (f *v1Fixture) heartbeat(height, clientHeight uint64, signer string) error {
	_, err := f.server.BuilderHeartbeat(f.at(int64(height)), &types.MsgBuilderHeartbeat{BuilderAddress: signer, ClientHeight: clientHeight})
	return err
}

// quietBlocks runs blocks with a Task Builder heartbeating every 15 blocks, so
// that the silence watch stays off.
func (f *v1Fixture) quietBlocks(t *testing.T, from, to uint64) {
	t.Helper()
	for height := from; height <= to; height++ {
		ctx := f.at(int64(height))
		require.NoError(t, f.keeper.v1BeginBlock(ctx))
		if height%15 == 0 {
			require.NoError(t, f.heartbeat(height, height, f.builders[0]))
		}
		require.NoError(t, f.keeper.v1EndBlock(ctx))
	}
}

func hasEvent(events sdk.Events, kind string) bool {
	for _, event := range events {
		if event.Type == kind {
			return true
		}
	}
	return false
}

// ---- heartbeat ----------------------------------------------------------------------

// The four admission rules of MsgBuilderHeartbeat.
func TestV1HeartbeatAdmission(t *testing.T) {
	f := newV1Fixture(t, false)
	outsider := v1TestAddress(0xf1)
	interval := types.RecommendedBuilderHeartbeatIntervalBlocks // 15

	// 1. Only the service address of a registered, active Task Builder.
	err := f.heartbeat(100, 100, outsider)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Equal(t, codes.PermissionDenied, status.Code(f.heartbeat(100, 100, f.worker)), "a Worker is not a Task Builder")
	require.Equal(t, uint64(5), f.clock(t).LastBuilderTxHeight, "a refused heartbeat does not touch the clock")

	// 2. client_height not ahead of the block, and at most two intervals behind.
	require.ErrorIs(t, f.heartbeat(100, 101, f.builders[0]), types.ErrInvalidBuilderHeartbeat)
	require.ErrorIs(t, f.heartbeat(100, 100-2*interval-1, f.builders[0]), types.ErrInvalidBuilderHeartbeat)
	require.NoError(t, f.heartbeat(100, 100-2*interval, f.builders[0]))
	require.Equal(t, uint64(100), f.clock(t).LastBuilderTxHeight)

	// 3. At least half an interval after the same Builder's previous one.
	require.ErrorIs(t, f.heartbeat(100, 100, f.builders[0]), types.ErrInvalidBuilderHeartbeat)
	require.ErrorIs(t, f.heartbeat(107, 107, f.builders[0]), types.ErrInvalidBuilderHeartbeat, "7 blocks is less than half of 15")
	require.NoError(t, f.heartbeat(108, 108, f.builders[0]))
	// The spacing is per Builder.
	require.NoError(t, f.heartbeat(108, 108, f.builders[1]))

	// 4. Not while the V1 protocol is off.
	off := types.DefaultTaskParams()
	require.NoError(t, f.keeper.Params.Set(f.ctx, off))
	require.ErrorIs(t, f.heartbeat(200, 200, f.builders[0]), types.ErrV1ProtocolDisabled)
}

// A quiet network with a Task Builder heartbeating at the configured interval
// is never mistaken for an outage.
func TestV1HeartbeatsKeepAQuietNetworkRunning(t *testing.T) {
	f := newV1Fixture(t, false)
	interval := types.RecommendedBuilderHeartbeatIntervalBlocks
	for height := uint64(6); height <= 2_000; height++ {
		sdkCtx := sdk.UnwrapSDKContext(f.at(int64(height)))
		require.NoError(t, f.keeper.v1BeginBlock(sdk.WrapSDKContext(sdkCtx)))
		if height%interval == 0 {
			require.NoError(t, f.heartbeat(height, height, f.builders[0]))
		}
		require.NoError(t, f.keeper.v1EndBlock(sdk.WrapSDKContext(sdkCtx)))
		require.False(t, f.clock(t).AutoOutageActive, "height %d", height)
	}
	require.Zero(t, f.clock(t).CumulativePausedBlocks)
}

// With every Task Builder silent for the threshold the clock pauses by
// itself; heartbeats forged by anyone else are refused and do not hold the
// pause off; the first real Task Builder transaction ends it.
func TestV1SilencePausesTheClockAndForgedHeartbeatsDoNotPreventIt(t *testing.T) {
	f := newV1Fixture(t, false) // the dispatch at height 5 is the last Builder activity
	threshold := types.RecommendedBuilderSilentOutageThresholdBlocks
	outsider := v1TestAddress(0xf1)
	var triggered sdk.Events
	for height := uint64(6); height <= 5+threshold; height++ {
		// An attacker tries to keep the clock running.
		require.Error(t, f.heartbeat(height, height, outsider))
		require.Error(t, f.heartbeat(height, height, f.worker))
		triggered = f.block(t, height)
		if height < 5+threshold {
			require.False(t, f.clock(t).AutoOutageActive, "height %d: %d silent blocks", height, height-5)
		}
	}
	clock := f.clock(t)
	require.True(t, clock.AutoOutageActive, "the forged heartbeats did not count")
	require.Equal(t, 5+threshold, clock.AutoTriggeredHeight)
	require.True(t, hasEvent(triggered, "task.v1.EventAutoInfraOutageTriggered"))
	require.Zero(t, clock.CumulativePausedBlocks, "the pause counts from the next block")

	f.blocks(t, 6+threshold, 15+threshold)
	require.Equal(t, uint64(10), f.clock(t).CumulativePausedBlocks)

	// A Task Builder comes back in block 16+threshold: that block is still
	// counted (it began paused), the next is not.
	height := 16 + threshold
	sdkCtx := sdk.UnwrapSDKContext(f.at(int64(height))).WithEventManager(sdk.NewEventManager())
	ctx := sdk.WrapSDKContext(sdkCtx)
	require.NoError(t, f.keeper.v1BeginBlock(ctx))
	_, err := f.server.BuilderHeartbeat(ctx, &types.MsgBuilderHeartbeat{BuilderAddress: f.builders[0], ClientHeight: height})
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1EndBlock(ctx))
	require.True(t, hasEvent(sdkCtx.EventManager().Events(), "task.v1.EventAutoInfraOutageCleared"))
	clock = f.clock(t)
	require.False(t, clock.AutoOutageActive)
	require.Equal(t, uint64(11), clock.CumulativePausedBlocks)
	f.blocks(t, height+1, height+10)
	require.Equal(t, uint64(11), f.clock(t).CumulativePausedBlocks)
}

// ---- declared outage ----------------------------------------------------------------

func (f *v1Fixture) setOutage(height uint64, msg types.MsgSetInfraOutage) (*types.MsgSetInfraOutageResponse, error) {
	return f.server.SetInfraOutage(f.at(int64(height)), &msg)
}

// A declared outage needs a duration within the extension cap, comes only
// from a Task Builder or governance, and ends by itself.
func TestV1DeclaredOutageExpiresByItself(t *testing.T) {
	f := newV1Fixture(t, false)
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	f.quietBlocks(t, 6, 99)

	_, err = f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 500, SubmitterAddress: v1TestAddress(0xf1)})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = f.setOutage(100, types.MsgSetInfraOutage{Active: true, SubmitterAddress: f.builders[0]})
	require.ErrorIs(t, err, types.ErrInvalidInfraOutage, "a declaration without a duration could stay forever")
	_, err = f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: types.RecommendedOutageExtensionMaxBlocks + 1, SubmitterAddress: f.builders[0]})
	require.ErrorIs(t, err, types.ErrInvalidInfraOutage)
	_, err = f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 10, RetroactiveFromHeight: 100, SubmitterAddress: f.builders[0]})
	require.ErrorIs(t, err, types.ErrInvalidInfraOutage)

	f.quietBlocks(t, 100, 100)
	response, err := f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 500, Reason: "object store down", SubmitterAddress: authority})
	require.NoError(t, err)
	require.Equal(t, uint64(600), response.ManualOutageExpiresHeight)
	// Keep the Builders alive so that only the declaration pauses the clock.
	f.quietBlocks(t, 101, 700)
	clock := f.clock(t)
	require.False(t, clock.ManualOutageActive, "never extended, the declaration lapsed at height 600")
	require.Equal(t, uint64(499), clock.CumulativePausedBlocks, "blocks 101..599")

	// Lifting an outage carries no duration.
	_, err = f.setOutage(700, types.MsgSetInfraOutage{Active: false, MaxDurationBlocks: 5, SubmitterAddress: f.builders[0]})
	require.ErrorIs(t, err, types.ErrInvalidInfraOutage)
	_, err = f.setOutage(700, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, SubmitterAddress: f.builders[0]})
	require.NoError(t, err)
	// Package B (第 10 项): another Task Builder lifts only its own row.
	_, err = f.setOutage(700, types.MsgSetInfraOutage{Active: false, SubmitterAddress: f.builders[1]})
	require.NoError(t, err)
	require.True(t, f.clock(t).ManualOutageActive)
	_, err = f.setOutage(700, types.MsgSetInfraOutage{Active: false, SubmitterAddress: f.builders[0]})
	require.NoError(t, err)
	require.False(t, f.clock(t).ManualOutageActive)
}

// Back-dating counts only blocks not yet counted, at most 300 back, and is
// idempotent.
func TestV1DeclaredOutageBackDatesAtMostThreeHundredBlocksOnce(t *testing.T) {
	f := newV1Fixture(t, false)
	// Heartbeats keep the automatic pause off except for a stretch that is
	// counted automatically: silence from 600 on, pausing blocks 641..660.
	for height := uint64(6); height <= 1_000; height++ {
		sdkCtx := sdk.UnwrapSDKContext(f.at(int64(height)))
		require.NoError(t, f.keeper.v1BeginBlock(sdk.WrapSDKContext(sdkCtx)))
		if height%15 == 0 && (height <= 600 || height >= 660) {
			require.NoError(t, f.heartbeat(height, height, f.builders[0]))
		}
		require.NoError(t, f.keeper.v1EndBlock(sdk.WrapSDKContext(sdkCtx)))
	}
	require.Equal(t, uint64(20), f.clock(t).CumulativePausedBlocks)

	// Declared at 1000, back-dated to 100: clipped to [700, 1000).
	response, err := f.setOutage(1_000, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 10, RetroactiveFromHeight: 100, SubmitterAddress: f.builders[0]})
	require.NoError(t, err)
	require.Equal(t, uint64(300), response.RetroactiveBlocksAdded)
	require.Equal(t, uint64(320), response.CumulativePausedBlocks)
	require.Equal(t, [][3]uint64{{700, 1_000, 300}}, f.hooks.retro)

	// Declaring it again adds nothing.
	response, err = f.setOutage(1_000, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 10, RetroactiveFromHeight: 100, SubmitterAddress: f.builders[0]})
	require.NoError(t, err)
	require.Zero(t, response.RetroactiveBlocksAdded)
	require.Len(t, f.hooks.retro, 1)

	// A window that overlaps automatically counted blocks counts the rest only.
	g := newV1Fixture(t, false)
	for height := uint64(6); height <= 700; height++ {
		sdkCtx := sdk.UnwrapSDKContext(g.at(int64(height)))
		require.NoError(t, g.keeper.v1BeginBlock(sdk.WrapSDKContext(sdkCtx)))
		if height%15 == 0 && (height <= 600 || height >= 660) {
			require.NoError(t, g.heartbeat(height, height, g.builders[0]))
		}
		require.NoError(t, g.keeper.v1EndBlock(sdk.WrapSDKContext(sdkCtx)))
	}
	response, err = g.setOutage(700, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 10, RetroactiveFromHeight: 630, SubmitterAddress: g.builders[0]})
	require.NoError(t, err)
	require.Equal(t, uint64(70-20), response.RetroactiveBlocksAdded, "blocks 641..660 were already counted")
	require.Equal(t, uint64(70), response.CumulativePausedBlocks)
}

// ---- window extension ---------------------------------------------------------------

// The two extension rules. Worker side: extended by the pause until the
// task's allowance is used up, then it runs out like any window. Verifier
// side: extended while the pause fits; a pause beyond the allowance is a
// no-fault close.
func TestV1WindowExtensionRules(t *testing.T) {
	const allowance = uint64(100)
	clock := types.OutagePauseClockState{CumulativePausedBlocks: 1_000}

	meta := types.TaskAuditMetaState{WindowStartPausedClock: 1_000}
	require.Zero(t, v1WorkerSideExtension(&meta, clock, allowance), "no pause, no extension")
	clock.CumulativePausedBlocks = 1_060
	require.Equal(t, uint64(60), v1WorkerSideExtension(&meta, clock, allowance))
	require.Equal(t, uint64(60), meta.OutageExtUsed)
	clock.CumulativePausedBlocks = 1_160
	require.Equal(t, uint64(40), v1WorkerSideExtension(&meta, clock, allowance), "only what is left of the allowance")
	require.Equal(t, allowance, meta.OutageExtUsed)
	clock.CumulativePausedBlocks = 5_000
	require.Zero(t, v1WorkerSideExtension(&meta, clock, allowance), "the allowance is used up: the window counts down again")
	require.Equal(t, allowance, meta.OutageExtUsed)

	meta = types.TaskAuditMetaState{WindowStartPausedClock: 1_000}
	clock.CumulativePausedBlocks = 1_000
	extension, outcome := v1VerifierSideExtension(&meta, clock, allowance)
	require.Zero(t, extension)
	require.Equal(t, V1WindowExpired, outcome)
	clock.CumulativePausedBlocks = 1_100
	extension, outcome = v1VerifierSideExtension(&meta, clock, allowance)
	require.Equal(t, allowance, extension)
	require.Equal(t, V1WindowExtended, outcome)
	clock.CumulativePausedBlocks = 1_101
	_, outcome = v1VerifierSideExtension(&meta, clock, allowance)
	require.Equal(t, V1WindowUnverifiedTimeout, outcome, "a pause beyond the allowance closes the task without fault")

	// The two sides share the one allowance of the task.
	meta = types.TaskAuditMetaState{WindowStartPausedClock: 0}
	clock.CumulativePausedBlocks = 70
	require.Equal(t, uint64(70), v1WorkerSideExtension(&meta, clock, allowance))
	clock.CumulativePausedBlocks = 110
	_, outcome = v1VerifierSideExtension(&meta, clock, allowance)
	require.Equal(t, V1WindowUnverifiedTimeout, outcome, "40 paused blocks exceed the 30 left")
}

// A slow receipt's check window is a Worker-side window: an outage extends
// it, and once the allowance is used up it runs out and the receipt turns
// billing-pending. It never becomes a no-fault close.
func TestV1SlowReceiptWindowIsExtendedUntilTheAllowanceIsUsedUp(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	params := f.v1Params
	params.Verification.OutageExtensionMaxBlocks = 100
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	f.seedPriorReceipt(t, 0, 0)
	f.dispatch(t, 5)
	f.blocks(t, 6, 9)
	f.slowReceipt(t, 10)
	require.Equal(t, uint64(30), f.meta(t).SlowDueHeight)

	// An outage is declared at 15 and kept up (renewed) for 400 blocks.
	for height := uint64(10); height <= 600; height++ {
		sdkCtx := sdk.UnwrapSDKContext(f.at(int64(height)))
		require.NoError(t, f.keeper.v1BeginBlock(sdk.WrapSDKContext(sdkCtx)))
		if height == 15 || height == 110 || height == 205 || height == 300 {
			_, err := f.setOutage(height, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 100, SubmitterAddress: f.builders[0]})
			require.NoError(t, err)
		}
		if height%15 == 0 {
			require.NoError(t, f.heartbeat(height, height, f.builders[1]))
		}
		require.NoError(t, f.keeper.v1EndBlock(sdk.WrapSDKContext(sdkCtx)))
		meta := f.meta(t)
		if meta.BillingStatus != types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_UNCHECKED_SLOW {
			// 20 blocks of window plus exactly 100 of extension.
			require.Equal(t, uint64(130), height, "the window ran out at 30 + 100")
			require.Equal(t, uint64(100), meta.OutageExtUsed)
			require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, meta.BillingStatus)
			require.Equal(t, uint64(130), meta.AnchorHeight)
			require.False(t, meta.HasBuilderAttestation)
			return
		}
		require.LessOrEqual(t, meta.OutageExtUsed, uint64(100))
	}
	t.Fatal("the slow receipt window never ran out")
}

// ---- slow channel -------------------------------------------------------------------

// Outside an outage a Worker holds at most the configured number of
// unchecked slow receipts per period; during a pause the limit is not applied.
func TestV1SlowChannelQuota(t *testing.T) {
	f := newV1Fixture(t, false)
	key := v1ActorPeriodKey(f.workerKey(t), 0)
	limit := types.RecommendedMaxUnattestedSlowReceiptsPerPeriod
	require.NoError(t, f.keeper.V1.WorkerSlowCnt.Set(f.ctx, key, limit))
	_, err := f.server.SubmitInferReceipt(f.at(10), f.receiptMsg(t))
	require.ErrorIs(t, err, types.ErrSlowChannelQuotaExceeded, "the seventeenth unchecked slow receipt is refused")

	// The Task Builder channel is not limited.
	g := newV1Fixture(t, false)
	require.NoError(t, g.keeper.V1.WorkerSlowCnt.Set(g.ctx, v1ActorPeriodKey(g.workerKey(t), 0), limit))
	g.verifiedReceipt(t, 10)

	// During an outage pause the slow channel is the only one there is.
	h := newV1Fixture(t, false)
	require.NoError(t, h.keeper.V1.WorkerSlowCnt.Set(h.ctx, v1ActorPeriodKey(h.workerKey(t), 0), limit))
	_, err = h.setOutage(9, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, SubmitterAddress: h.builders[0]})
	require.NoError(t, err)
	h.slowReceipt(t, 10)
	count, err := h.keeper.V1.WorkerSlowCnt.Get(h.ctx, v1ActorPeriodKey(h.workerKey(t), 0))
	require.NoError(t, err)
	require.Equal(t, limit+1, count)

	// One below the limit is admitted and counted.
	i := newV1Fixture(t, false)
	require.NoError(t, i.keeper.V1.WorkerSlowCnt.Set(i.ctx, v1ActorPeriodKey(i.workerKey(t), 0), limit-1))
	i.slowReceipt(t, 10)
	count, err = i.keeper.V1.WorkerSlowCnt.Get(i.ctx, v1ActorPeriodKey(i.workerKey(t), 0))
	require.NoError(t, err)
	require.Equal(t, limit, count)
}

// A slow receipt waits for the Task Builder. Checked inside the window it is
// queued at the height of the check, with its revenue entered; resubmitting
// the receipt in a batch is the same check.
func TestV1SlowReceiptIsQueuedByTheTaskBuilderCheck(t *testing.T) {
	for _, replay := range []bool{false, true} {
		f := newV1FixtureUndispatched(t, false)
		f.seedPriorReceipt(t, 0, 0)
		f.dispatch(t, 5)
		f.slowReceipt(t, 10)
		meta := f.meta(t)
		require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_UNCHECKED_SLOW, meta.BillingStatus)
		require.Zero(t, meta.AnchorHeight, "an unchecked receipt is not queued for the draw")
		queued, err := v1AnyDue(f.ctx, f.keeper.V1.PendingDraw)
		require.NoError(t, err)
		require.False(t, queued)
		receipts, revenue, err := f.keeper.v1FenwickPrefix(f.ctx, f.workerKey(t), 0, 2)
		require.NoError(t, err)
		require.Equal(t, uint64(2), receipts, "the receipt counts as a receipt at once")
		require.Zero(t, revenue, "and adds no revenue before it is checked")

		// A stranger and a Builder that is not this task's cannot check it.
		response, err := f.server.AttestSlowReceipts(f.at(15), &types.MsgAttestSlowReceipts{
			SubmitterAddress: v1TestAddress(0xf1),
			Items:            []types.SlowReceiptAttestationV1{{TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated}},
		})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Nil(t, response)
		// VERIFIED must attest the receipt's own quantity.
		response, err = f.server.AttestSlowReceipts(f.at(15), &types.MsgAttestSlowReceipts{
			SubmitterAddress: f.builders[0],
			Items:            []types.SlowReceiptAttestationV1{{TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated - 1}},
		})
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)

		if replay {
			result := f.fastReceipt(t, 15, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, false, anchorOnlyGenerated)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
		} else {
			response, err = f.server.AttestSlowReceipts(f.at(15), &types.MsgAttestSlowReceipts{
				SubmitterAddress: f.builders[0],
				Items:            []types.SlowReceiptAttestationV1{{TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated}},
			})
			require.NoError(t, err)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
		}
		meta = f.meta(t)
		require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, meta.BillingStatus)
		require.True(t, meta.HasBuilderAttestation)
		require.Equal(t, uint64(15), meta.AnchorHeight, "the draw is anchored at the check, not at the receipt")
		require.Zero(t, meta.SlowDueHeight)
		_, revenue, err = f.keeper.v1FenwickPrefix(f.ctx, f.workerKey(t), 0, 2)
		require.NoError(t, err)
		require.Equal(t, v1Gross, revenue)
		count, err := f.keeper.V1.WorkerSlowCnt.Get(f.ctx, v1ActorPeriodKey(f.workerKey(t), 0))
		require.NoError(t, err)
		require.Zero(t, count)
		due, err := v1AnyDue(f.ctx, f.keeper.V1.SlowReceiptDue)
		require.NoError(t, err)
		require.False(t, due)

		// A second check, or the same batch again, changes nothing.
		again := f.fastReceipt(t, 16, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, true, anchorOnlyGenerated)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, again.Status)
		require.False(t, f.meta(t).OpsForceAudit)
		require.Equal(t, uint64(15), f.meta(t).AnchorHeight)

		// The old window's expiry finds nothing.
		f.setBeacon(17, "valcons-a", bytes32(1))
		f.setBeacon(18, "valcons-b", bytes32(2))
		f.blocks(t, 15, 40)
		require.Equal(t, uint64(18), f.meta(t).DrawHeight)
	}
}

// A receipt of an image or video Profile has no slow channel under V1.
func TestV1DiffusionReceiptHasNoSlowChannel(t *testing.T) {
	aof := newAnchorOnlyFixtureWithSchema(t, 1_000_000, true, shared.WorkerAnchorCommitmentSchemaVersionV3)
	params, err := aof.keeper.Params.Get(aof.ctx)
	require.NoError(t, err)
	params = params.WithV1Recommended(2)
	require.NoError(t, aof.keeper.Params.Set(aof.ctx, params))
	// The diffusion fixture submits through MsgSubmitInferReceipt as a Task Builder.
	_, err = aof.server.SubmitInferReceipt(aof.at(10), aof.receiptMsg(t))
	require.ErrorContains(t, err, "MsgBatchSubmitInferReceipts")
}

// A batch from a signer that is not an active Task Builder is refused as a
// whole; an entry for a task whose Task Builder the signer is not is rejected
// on its own.
func TestV1ReceiptBatchAuthority(t *testing.T) {
	f := newV1Fixture(t, false)
	entry := types.BatchReceiptEntryV1{Receipt: f.receiptMsg(t).Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated}
	_, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{SubmitterAddress: f.worker, Entries: []types.BatchReceiptEntryV1{entry}})
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	// An active Builder that is not one of the task's selected Builders.
	other := v1TestAddress(0xb9)
	f.st.builders = append(f.st.builders, other)
	response, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{SubmitterAddress: other, Entries: []types.BatchReceiptEntryV1{entry}})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
	require.Zero(t, f.meta(t).ReceiptHeight)

	// A billing status the Builder may not write, and a verified check of a
	// different quantity, are refused entry by entry (CHAINFIX1: one
	// non-conforming entry no longer fails the batch).
	for _, bad := range []types.BatchReceiptEntryV1{
		{Receipt: entry.Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_UNCHECKED_SLOW},
		{Receipt: entry.Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_UNSPECIFIED},
		{Receipt: entry.Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: 1},
	} {
		response, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{SubmitterAddress: f.builders[0], Entries: []types.BatchReceiptEntryV1{bad}})
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status)
		require.Zero(t, f.meta(t).ReceiptHeight)
	}
	_, err = f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{SubmitterAddress: f.builders[0]})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	tooMany := make([]types.BatchReceiptEntryV1, types.RecommendedMaxBatchReceiptItems+1)
	for i := range tooMany {
		tooMany[i] = entry
	}
	_, err = f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{SubmitterAddress: f.builders[0], Entries: tooMany})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
