package keeper

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

func (f *v1Fixture) retry(height uint64, queue types.V1QueueKindV1, taskID []byte, seq uint64) error {
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	if err != nil {
		return err
	}
	_, err = f.server.RetryV1Quarantined(f.at(int64(height)), &types.MsgRetryV1Quarantined{Authority: authority, Queue: queue, TaskId: taskID, ArrearsSeq: seq})
	return err
}

func (f *v1Fixture) quarantined(t *testing.T, queue types.V1QueueKindV1) bool {
	t.Helper()
	has, err := f.keeper.V1.Quarantine.Has(f.ctx, collections.Join(uint32(queue), f.taskKey))
	require.NoError(t, err)
	return has
}

// ---- wiring -------------------------------------------------------------------------

// With only C1 merged the hooks are the no-op ones: a sampled task would
// never be concluded. Until C3 declares the audit wired, V1 cannot be switched
// on by governance or by a genesis.
func TestV1CannotBeEnabledBeforeTheAuditIsWired(t *testing.T) {
	f := newV1Fixture(t, false)
	// A keeper as the app builds it when only C1 is merged: no hooks bound.
	f.keeper.v1HookSlot = &v1HookSlot{}
	f.server = msgServer{k: f.keeper}
	require.False(t, f.keeper.V1AuditWired())
	off := f.v1Params
	off.Verification.V1ProtocolEnabled = false
	require.NoError(t, f.keeper.Params.Set(f.ctx, off))

	err := f.updateParams(f.v1Params)
	require.ErrorContains(t, err, types.ErrV1AuditNotWired.Error())
	stored, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.False(t, stored.Verification.V1ProtocolEnabled, "the refused update wrote nothing")
	// Binding hooks is not enough: C2 alone gives no conclusion either.
	f.keeper.SetV1AuditHooks(&v1TestHooks{})
	require.ErrorContains(t, f.updateParams(f.v1Params), types.ErrV1AuditNotWired.Error())
	// A parameter update that leaves V1 off is unaffected.
	other := off
	other.Verification.MaxDrawsPerBlock = 64
	require.NoError(t, f.updateParams(other))

	// A genesis that starts with V1 on is refused the same way.
	fresh := newAnchorOnlyFixture(t, 1_000_000, false)
	err = fresh.keeper.initV1Genesis(fresh.ctx, types.GenesisState{Params: f.v1Params})
	require.ErrorIs(t, err, types.ErrV1AuditNotWired)
	require.Zero(t, v1CountRows(t, fresh.ctx, fresh.keeper))
	require.NoError(t, fresh.keeper.initV1Genesis(fresh.ctx, types.GenesisState{Params: other}), "a genesis with V1 off is accepted")

	// Once C3 declares the audit wired, both are accepted.
	f.keeper.MarkV1AuditWired()
	require.NoError(t, f.updateParams(func() types.TaskParamsV1 { p := f.v1Params; p.Verification.MaxDrawsPerBlock = 64; return p }()))
	wired := newAnchorOnlyFixture(t, 1_000_000, false)
	wired.keeper.MarkV1AuditWired()
	require.NoError(t, wired.keeper.initV1Genesis(wired.ctx, types.GenesisState{Params: f.v1Params}))
}

// ---- draw queue ---------------------------------------------------------------------

// A task whose draw fails every block is counted, then taken out of the queue
// and announced. It keeps its seed, and governance can send it back.
func TestV1DrawThatKeepsFailingIsQuarantinedAndCanBeRetried(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	receipt, err := f.keeper.InferReceipt.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	// The task's receipt row is gone: its draw can only fail.
	require.NoError(t, f.keeper.InferReceipt.Remove(f.ctx, f.taskKey))
	f.setBeacon(12, "valcons-a", bytes32(1))
	f.setBeacon(13, "valcons-b", bytes32(2))
	f.quietBlocks(t, 10, 12)
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	// The seed is ready at 13: failures 1..threshold fall in 13..13+threshold-1.
	for height := uint64(13); height < 13+threshold-1; height++ {
		f.quietBlocks(t, height, height)
		meta := f.meta(t)
		require.Equal(t, uint32(height-12), meta.QueueFailures)
		require.False(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW))
		queued, err := v1AnyDue(f.ctx, f.keeper.V1.PendingDraw)
		require.NoError(t, err)
		require.True(t, queued, "the task keeps its place until the threshold")
	}
	events := f.block(t, 13+threshold-1)
	meta := f.meta(t)
	require.Equal(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, meta.QuarantinedQueue)
	require.Equal(t, types.V1QueueFailureQuarantineThreshold, meta.QueueFailures)
	require.Zero(t, meta.DrawHeight)
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW))
	require.True(t, hasEvent(events, "task.v1.EventV1QueueItemQuarantined"))
	queued, err := v1AnyDue(f.ctx, f.keeper.V1.PendingDraw)
	require.NoError(t, err)
	require.False(t, queued, "the queue is free of it")
	state, found := f.drawState(t, 10)
	require.True(t, found, "the draw height keeps its seed for the retry")
	require.Equal(t, uint64(1), state.PendingCount)
	_, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, frozen, "quarantine decides nothing about the task's funds")
	f.requireConserved(t)
	// Later blocks do not touch it.
	f.quietBlocks(t, 13+threshold, 40+threshold)
	require.Equal(t, types.V1QueueFailureQuarantineThreshold, f.meta(t).QueueFailures)

	// It survives an export and an import as quarantined, not as queued.
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	restarted := newAnchorOnlyFixture(t, 1_000_000, false)
	require.NoError(t, restarted.keeper.initV1Genesis(restarted.ctx, exported))
	has, err := restarted.keeper.V1.Quarantine.Has(restarted.ctx, collections.Join(uint32(types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW), f.taskKey))
	require.NoError(t, err)
	require.True(t, has)
	queued, err = v1AnyDue(restarted.ctx, restarted.keeper.V1.PendingDraw)
	require.NoError(t, err)
	require.False(t, queued)

	// Only governance retries, and only what is quarantined, from its own queue.
	height := 50 + threshold
	_, err = f.server.RetryV1Quarantined(f.at(int64(height)), &types.MsgRetryV1Quarantined{
		Authority: f.builders[0], Queue: types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, TaskId: f.taskID})
	require.Error(t, err)
	require.ErrorIs(t, f.retry(height, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD, f.taskID, 0), types.ErrInvalidQuarantineRetry)
	require.ErrorIs(t, f.retry(height, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, bytes32(0x55), 0), types.ErrInvalidQuarantineRetry)
	require.ErrorIs(t, f.retry(height, types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, f.taskID, 0), types.ErrInvalidQuarantineRetry)

	// The cause is fixed and governance sends the task back: it is drawn from
	// the seed its height had all along.
	require.NoError(t, f.keeper.InferReceipt.Set(f.ctx, f.taskKey, receipt))
	require.NoError(t, f.retry(height, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, f.taskID, 0))
	require.False(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW))
	require.Zero(t, f.meta(t).QueueFailures)
	require.ErrorIs(t, f.retry(height, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, f.taskID, 0), types.ErrInvalidQuarantineRetry, "a retry is used once")
	f.quietBlocks(t, height, height)
	meta = f.meta(t)
	require.Equal(t, height, meta.DrawHeight)
	seed := v1DualSeed(sdkChainID(f.ctx), 10, 12, "valcons-a", bytes32(1), 13, "valcons-b", bytes32(2))
	require.Equal(t, shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, seed, f.taskKey, receipt.InferReceiptHash), meta.DrawSeed)
	_, found = f.drawState(t, 10)
	require.False(t, found)
	f.requireConserved(t)
}

// A row of the draw queue that can never succeed does not hold up the task
// behind it, and a queue row without an audit record is dropped at once.
func TestV1FailingDrawDoesNotHoldUpTheQueue(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	// A stray row ahead of the task in key order (task ids sort bytewise).
	stray := types.NewDeadlineIndexKey(10, bytes32(0x00))
	require.NoError(t, f.keeper.V1.PendingDraw.Set(f.ctx, stray))
	state, _ := f.drawState(t, 10)
	state.PendingCount++
	require.NoError(t, f.keeper.V1.DrawHeight.Set(f.ctx, 10, state))
	f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
	require.Equal(t, uint64(13), f.meta(t).DrawHeight, "the task behind the failing row is drawn in the same block")
	has, err := f.keeper.V1.PendingDraw.Has(f.ctx, stray)
	require.NoError(t, err)
	require.False(t, has)
}

// ---- billing hold -------------------------------------------------------------------

func TestV1BillingHoldExpiryThatKeepsFailingIsQuarantined(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	held := f.heldTask(t)
	expire := held + types.RecommendedBillingAttestMaxHoldBlocks
	windowKey := types.NewVerifyRoundKey(f.taskKey, types.VerifyRoundV1)
	window, err := f.keeper.VerifierCandidateWindow.Get(f.ctx, windowKey)
	require.NoError(t, err)
	// Without its receipt window the task cannot be settled.
	require.NoError(t, f.keeper.VerifierCandidateWindow.Remove(f.ctx, windowKey))
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	f.blocks(t, expire, expire+threshold-2)
	require.Equal(t, types.V1QueueFailureQuarantineThreshold-1, f.meta(t).QueueFailures)
	require.True(t, f.meta(t).SettlementHeldForBilling)
	events := f.block(t, expire+threshold-1)
	require.True(t, hasEvent(events, "task.v1.EventV1QueueItemQuarantined"))
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD))
	due, err := v1AnyDue(f.ctx, f.keeper.V1.BillingHoldDue)
	require.NoError(t, err)
	require.False(t, due)
	_, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, frozen)
	f.requireConserved(t)

	// Fixed and retried: the hold expires as it should have, in full to the user.
	require.NoError(t, f.keeper.VerifierCandidateWindow.Set(f.ctx, windowKey, window))
	require.NoError(t, f.retry(expire+threshold+5, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD, f.taskID, 0))
	f.block(t, expire+threshold+5)
	meta := f.meta(t)
	require.False(t, meta.SettlementHeldForBilling)
	require.Zero(t, meta.SettledUnits)
	balance, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, balance)
	require.Zero(t, frozen)
	f.requireConserved(t)
}

// A Task Builder check that arrives while the hold's expiry is quarantined
// releases the hold itself. The quarantine goes with it: nothing is left to
// retry, and no stale entry survives the task.
func TestV1LateBillingCheckLiftsAQuarantinedHold(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	held := f.heldTask(t)
	expire := held + types.RecommendedBillingAttestMaxHoldBlocks
	windowKey := types.NewVerifyRoundKey(f.taskKey, types.VerifyRoundV1)
	window, err := f.keeper.VerifierCandidateWindow.Get(f.ctx, windowKey)
	require.NoError(t, err)
	require.NoError(t, f.keeper.VerifierCandidateWindow.Remove(f.ctx, windowKey))
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	f.blocks(t, expire, expire+threshold-1)
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD))
	require.NoError(t, f.keeper.VerifierCandidateWindow.Set(f.ctx, windowKey, window))

	height := expire + threshold + 5
	response, err := f.server.AttestSlowReceipts(f.at(int64(height)), &types.MsgAttestSlowReceipts{
		SubmitterAddress: f.builders[0],
		Items: []types.SlowReceiptAttestationV1{{
			TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, AttestedBillingUnits: 4,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
	meta := f.meta(t)
	require.False(t, meta.SettlementHeldForBilling)
	require.Equal(t, uint64(4), meta.SettledUnits)
	require.Equal(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, meta.QuarantinedQueue)
	require.Zero(t, meta.QueueFailures)
	require.False(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD))
	require.ErrorIs(t, f.retry(height, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD, f.taskID, 0), types.ErrInvalidQuarantineRetry)
	f.requireConserved(t)
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NoError(t, types.ValidateV1Genesis(exported))
}

// ---- slow receipt -------------------------------------------------------------------

// A slow receipt whose window expiry is quarantined is still checked by the
// Task Builder: the check lifts the quarantine, the failure count starts
// afresh, and the task is drawn as any checked receipt is.
func TestV1LateBillingCheckLiftsAQuarantinedSlowReceipt(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, 0)
	f.dispatch(t, 5)
	f.slowReceipt(t, 10)
	meta := f.meta(t)
	due := types.NewDeadlineIndexKey(meta.SlowDueHeight, f.taskKey)
	// The expiry has failed in all but one block; the next failure quarantines it.
	meta.QueueFailures = types.V1QueueFailureQuarantineThreshold - 1
	require.NoError(t, f.keeper.V1.AuditMeta.Set(f.ctx, f.taskKey, meta))
	require.NoError(t, f.keeper.v1NoteTaskQueueFailure(f.at(int64(meta.SlowDueHeight)), types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT, due, meta.SlowDueHeight))
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT))
	queued, err := v1AnyDue(f.ctx, f.keeper.V1.SlowReceiptDue)
	require.NoError(t, err)
	require.False(t, queued)
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NoError(t, types.ValidateV1Genesis(exported))

	response, err := f.server.AttestSlowReceipts(f.at(40), &types.MsgAttestSlowReceipts{
		SubmitterAddress: f.builders[0],
		Items: []types.SlowReceiptAttestationV1{{
			TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
	meta = f.meta(t)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, meta.BillingStatus)
	require.Equal(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, meta.QuarantinedQueue)
	require.Zero(t, meta.QueueFailures, "the draw queue counts its own failures")
	require.Equal(t, uint64(40), meta.AnchorHeight)
	require.False(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT))
	require.ErrorIs(t, f.retry(41, types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT, f.taskID, 0), types.ErrInvalidQuarantineRetry)

	f.setBeacon(42, "valcons-a", bytes32(1))
	f.setBeacon(43, "valcons-b", bytes32(2))
	f.blocks(t, 40, 60)
	require.Equal(t, uint64(43), f.meta(t).DrawHeight)
	f.requireConserved(t)
}

// ---- arrears ------------------------------------------------------------------------

// An arrears row that cannot be paid although the pool covers it is skipped:
// the rows behind it are paid in the same block. After the threshold it is
// quarantined with what it is owed, and paid after a retry.
func TestV1ArrearsRowThatKeepsFailingIsSkippedThenQuarantined(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	ctx := f.at(100)
	bad, good := f.verifiers[0], f.verifiers[1]
	// Two fees fall due on an empty pool: both become arrears, bad first.
	require.NoError(t, f.keeper.v1PoolPayFees(ctx, f.taskID, bytes32(0x61), []V1VerifierFee{
		{Verifier: bad, Beneficiary: bad, Gross: 40}, {Verifier: good, Beneficiary: good, Gross: 60},
	}, 500, 100))
	f.bank.fund(types.AuditPoolModuleName, 500)
	f.total = f.bank.total()
	ledger, _, arrears, err := f.keeper.v1PoolLedger(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(100), arrears)
	require.NoError(t, f.keeper.v1SetPoolLedger(ctx, ledger, 500, arrears))
	require.NoError(t, f.keeper.v1EnsureClock(ctx, 100))
	f.st.failEarnings = bad

	f.quietBlocks(t, 101, 101)
	require.Equal(t, uint64(57), f.st.earnings[good], "the row behind the failing one is paid at once")
	row, err := f.keeper.V1.Arrears.Get(f.ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(1), row.Failures)
	_, balance, arrears, err := f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(440), balance)
	require.Equal(t, uint64(40), arrears)
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(f.ctx, true))

	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	f.quietBlocks(t, 102, 100+threshold-1)
	row, err = f.keeper.V1.Arrears.Get(f.ctx, 1)
	require.NoError(t, err)
	require.Equal(t, types.V1QueueFailureQuarantineThreshold-1, row.Failures)
	events := f.block(t, 100+threshold)
	require.True(t, hasEvent(events, "task.v1.EventV1QueueItemQuarantined"))
	_, err = f.keeper.V1.Arrears.Get(f.ctx, 1)
	require.True(t, errIsNotFound(err))
	quarantined, err := f.keeper.V1.ArrearsQuarantine.Get(f.ctx, 1)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(38), quarantined.NetDue)
	ledger, balance, arrears, err = f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Zero(t, arrears, "the queue owes nothing more")
	require.Equal(t, shared.NewAmount(40), ledger.QuarantinedTotal, "what the row is owed stays owed")
	require.Equal(t, uint64(440), balance, "and its money stays in the pool")
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(f.ctx, true))
	require.Equal(t, f.total, f.bank.total())

	// A new fee is paid directly: a quarantined row does not block the pool.
	require.NoError(t, f.keeper.v1PoolPayFees(f.at(200), f.taskID, bytes32(0x61), []V1VerifierFee{{Verifier: good, Beneficiary: good, Gross: 20}}, 500, 200))
	require.Equal(t, uint64(57+19), f.st.earnings[good])

	// It survives an export and an import.
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NoError(t, types.ValidateV1Genesis(exported))
	require.Len(t, exported.QuarantinedVerifierArrears, 1)

	// Fixed and retried: the row is paid in the next block.
	require.ErrorIs(t, f.retry(300, types.V1QueueKindV1_V1_QUEUE_KIND_V1_ARREARS, nil, 9), types.ErrInvalidQuarantineRetry)
	f.st.failEarnings = ""
	require.NoError(t, f.retry(300, types.V1QueueKindV1_V1_QUEUE_KIND_V1_ARREARS, nil, 1))
	ledger, _, arrears, err = f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(40), arrears)
	require.Equal(t, shared.NewAmount(0), ledger.QuarantinedTotal)
	require.Equal(t, uint64(1), ledger.HeadSeq)
	f.quietBlocks(t, 301, 301)
	require.Equal(t, uint64(38), f.st.earnings[bad])
	_, _, arrears, err = f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Zero(t, arrears)
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(f.ctx, true))
	require.Equal(t, f.total, f.bank.total())
}

// An arrears row is paid long after its task's rows are gone: the row carries
// everything the payment needs.
func TestV1ArrearsArePaidAfterTheTaskIsCleanedUp(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	drawn := f.sampleFor(t, v1TriggerFirstOrder)
	require.NoError(t, f.conclude(t, drawn+50, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY, Fees: f.seatFees()}))
	_, _, arrears, err := f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Equal(t, v1Seats*v1SeatGross, arrears)
	// Every row of the task is removed, as cleanup and compaction do.
	require.NoError(t, f.keeper.removeCompactedTaskDetails(f.ctx, f.taskKey, nil))
	for _, remove := range []func() error{
		func() error { return f.keeper.TaskCore.Remove(f.ctx, f.taskKey) },
		func() error { return f.keeper.TaskBudget.Remove(f.ctx, f.taskKey) },
		func() error { return f.keeper.TaskParamsVersion.Remove(f.ctx, f.taskKey) },
	} {
		require.NoError(t, remove())
	}
	_, err = f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.Error(t, err)
	_, err = f.keeper.V1.AuditMeta.Get(f.ctx, f.taskKey)
	require.Error(t, err)

	f.bank.fund(types.AuditPoolModuleName, 200)
	f.total = f.bank.total()
	ledger, _, arrears, err := f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1SetPoolLedger(f.ctx, ledger, 200, arrears))
	f.quietBlocks(t, drawn+60, drawn+60)
	for _, verifier := range f.verifiers {
		require.Equal(t, v1SeatGross-v1SeatMaint, f.st.earnings[verifier])
	}
	_, _, arrears, err = f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Zero(t, arrears)
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(f.ctx, true))
}
