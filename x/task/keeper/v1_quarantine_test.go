package keeper

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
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
	return v1QuarantineListed(t, f.ctx, f.keeper, queue, f.taskKey)
}

// v1QuarantineListed reports whether the quarantine lists the task under
// queue, whatever its retry height.
func v1QuarantineListed(t *testing.T, ctx context.Context, k Keeper, queue types.V1QueueKindV1, taskKey types.TaskKey) bool {
	t.Helper()
	iter, err := k.V1.Quarantine.Iterate(ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	found := false
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		require.NoError(t, err)
		if key.K2() == uint32(queue) && bytes.Equal(key.K3(), taskKey) {
			require.False(t, found, "a task is listed once")
			found = true
		}
	}
	return found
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
	// The no-op hooks cannot be declared wired, nor can a set that does not
	// conclude every sampled task (C2's alone).
	require.ErrorIs(t, f.keeper.MarkV1AuditWired(), types.ErrV1AuditNotWired)
	f.keeper.SetV1AuditHooks(v1PartialHooks{})
	require.ErrorIs(t, f.keeper.MarkV1AuditWired(), types.ErrV1AuditNotWired)
	require.False(t, f.keeper.V1AuditWired())
	require.ErrorContains(t, f.updateParams(f.v1Params), types.ErrV1AuditNotWired.Error())
	// Binding the full set is not enough either until it is declared.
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
	require.NoError(t, f.keeper.MarkV1AuditWired())
	require.True(t, f.keeper.V1AuditWired())
	require.NoError(t, f.updateParams(func() types.TaskParamsV1 { p := f.v1Params; p.Verification.MaxDrawsPerBlock = 64; return p }()))
	wired := newAnchorOnlyFixture(t, 1_000_000, false)
	requireV1Wired(t, wired.keeper)
	require.NoError(t, wired.keeper.initV1Genesis(wired.ctx, types.GenesisState{Params: f.v1Params}))
	// Binding a partial set later withdraws the declaration.
	f.keeper.SetV1AuditHooks(v1PartialHooks{})
	require.False(t, f.keeper.V1AuditWired())
}

// v1PartialHooks implements the hooks without concluding audits, as C2's
// consequences alone would.
type v1PartialHooks struct{ noopV1AuditHooks }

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
	require.True(t, v1QuarantineListed(t, restarted.ctx, restarted.keeper, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, f.taskKey))
	has, err := restarted.keeper.V1.Quarantine.Has(restarted.ctx, collections.Join3(meta.QuarantineRetryHeight, uint32(types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW), f.taskKey))
	require.NoError(t, err)
	require.True(t, has, "under its retry height")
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
			BillingAnomalyClass: types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED,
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

// ---- backoff and lifecycle ------------------------------------------------------------

// v1EventAttr returns the value of one attribute of the first event of a kind.
func v1EventAttr(events sdk.Events, kind, key string) (string, bool) {
	for _, event := range events {
		if event.Type != kind {
			continue
		}
		for _, attr := range event.Attributes {
			if attr.Key == key {
				return attr.Value, true
			}
		}
	}
	return "", false
}

// failingDraw queues the fixture task for a draw that fails in every block
// (the escalation lookup errs) and runs blocks until it is quarantined. It
// returns the height of the quarantine.
func (f *v1Fixture) failingDraw(t *testing.T) uint64 {
	t.Helper()
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	f.hooks.escalationErr = errors.New("escalation table unreadable")
	f.setBeacon(12, "valcons-a", bytes32(1))
	f.setBeacon(13, "valcons-b", bytes32(2))
	quarantined := 13 + uint64(types.V1QueueFailureQuarantineThreshold) - 1
	f.quietBlocks(t, 10, quarantined)
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW))
	return quarantined
}

// batchWithOtherIncome gives the fixture task's batch the held pay of another
// member that settled normally, and ends the batch's period: the batch then
// waits for the fixture task alone.
func (f *v1Fixture) batchWithOtherIncome(t *testing.T, income int64, height uint64) collections.Pair[types.AddrKey, uint64] {
	t.Helper()
	key := collections.Join(f.workerKey(t), uint64(0))
	batch, err := f.keeper.WorkerBatch.Get(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, uint32(1), batch.OpenTaskCount)
	batch.TaskCount++
	batch.WorkerDue = shared.NewAmount(uint64(income))
	require.NoError(t, f.keeper.WriteWorkerBatch(f.ctx, key, batch))
	f.bank.fund(shared.TaskChallengeEffectModuleName, income)
	f.total = f.bank.total()
	_, err = f.keeper.processWorkerBatchCloses(f.at(int64(height)), height, 16)
	require.NoError(t, err)
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, key)
	require.NoError(t, err)
	// C2: a V1 batch first spends its publication window in PUBLISHING; when
	// the window ends with a task still open it waits in CLOSING, as before.
	require.Equal(t, batchPublishing, batch.Status, "the period is over; the batch is published")
	require.NoError(t, f.keeper.v1ProcessBatchPublications(f.at(int64(batch.PublicationEndHeight)), batch.PublicationEndHeight, 16))
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, batchClosing, batch.Status, "the period is over; the batch waits for the quarantined task")
	return key
}

// requireBatchPaid pays the queued batches and checks that the batch paid its
// Worker the other member's income.
func (f *v1Fixture) requireBatchPaid(t *testing.T, key collections.Pair[types.AddrKey, uint64], income int64, height uint64) {
	t.Helper()
	member, batch, _, found, err := f.keeper.workerBatchOfTask(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, member.Final)
	require.Equal(t, shared.NewAmount(0), member.WorkerNet, "the Worker is paid nothing for the closed task")
	require.Zero(t, batch.OpenTaskCount)
	require.Equal(t, batchQueued, batch.Status, "nothing holds the batch up any more")
	before := f.st.earnings[f.worker]
	_, err = f.keeper.processWorkerBatchQueue(f.at(int64(height)), height, 16)
	require.NoError(t, err)
	batch, err = f.keeper.WorkerBatch.Get(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, batchSettled, batch.Status)
	require.Equal(t, before+uint64(income), f.st.earnings[f.worker], "the rest of the batch is paid")
	require.Zero(t, f.bank.module(shared.TaskChallengeEffectModuleName))
}

// A quarantined task is sent back to its queue when its wait is over, without
// governance. Each further quarantine waits twice as long; once its turn
// succeeds, the record starts afresh.
func TestV1QuarantinedDrawIsSentBackWithGrowingWaits(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	first := f.failingDraw(t)
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	meta := f.meta(t)
	require.Equal(t, uint32(1), meta.QuarantineCount)
	require.Equal(t, first, meta.FirstQuarantinedHeight)
	require.Equal(t, first+types.V1QuarantineBackoffBaseBlocks, meta.QuarantineRetryHeight)

	// Nothing happens before the wait is over.
	f.quietBlocks(t, first+1, meta.QuarantineRetryHeight-1)
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW))
	require.Equal(t, types.V1QueueFailureQuarantineThreshold, f.meta(t).QueueFailures)

	// The wait is over: back in the queue, where it fails again.
	retry := meta.QuarantineRetryHeight
	events := f.block(t, retry)
	automatic, found := v1EventAttr(events, "task.v1.EventV1QuarantineRetried", "automatic")
	require.True(t, found)
	require.Equal(t, "true", automatic)
	require.False(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW))
	meta = f.meta(t)
	require.Equal(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, meta.QuarantinedQueue)
	require.Equal(t, uint32(1), meta.QueueFailures, "it took its turn in the same block")
	require.Equal(t, first, meta.FirstQuarantinedHeight, "the lifecycle keeps running")

	// The second quarantine waits twice as long.
	second := retry + threshold - 1
	f.quietBlocks(t, retry+1, second)
	meta = f.meta(t)
	require.Equal(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, meta.QuarantinedQueue)
	require.Equal(t, uint32(2), meta.QuarantineCount)
	require.Equal(t, second+2*types.V1QuarantineBackoffBaseBlocks, meta.QuarantineRetryHeight)

	// The cause is fixed; at the end of the second wait the task is drawn and
	// its record starts afresh.
	f.hooks.escalationErr = nil
	f.quietBlocks(t, second+1, meta.QuarantineRetryHeight)
	meta = f.meta(t)
	require.Equal(t, second+2*types.V1QuarantineBackoffBaseBlocks, meta.DrawHeight)
	require.Zero(t, meta.QueueFailures)
	require.Zero(t, meta.QuarantineCount)
	require.Zero(t, meta.FirstQuarantinedHeight)
	require.Zero(t, meta.QuarantineRetryHeight)
	require.Zero(t, meta.ForceClosedHeight)
	f.requireConserved(t)
}

// The wait doubles up to about a day.
func TestV1QuarantineBackoffDoublesUpToADay(t *testing.T) {
	require.Equal(t, uint64(256), types.V1QuarantineBackoff(0))
	require.Equal(t, uint64(256), types.V1QuarantineBackoff(1))
	require.Equal(t, uint64(512), types.V1QuarantineBackoff(2))
	require.Equal(t, uint64(131_072), types.V1QuarantineBackoff(10))
	require.Equal(t, types.V1QuarantineBackoffMaxBlocks, types.V1QuarantineBackoff(11))
	require.Equal(t, types.V1QuarantineBackoffMaxBlocks, types.V1QuarantineBackoff(^uint32(0)))
}

// runQuarantineCycles lets a task that keeps failing go through its retries
// until its next look is the end of its lifecycle, checking that each wait
// is twice the one before. It returns that height.
func (f *v1Fixture) runQuarantineCycles(t *testing.T, queue types.V1QueueKindV1) uint64 {
	t.Helper()
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	meta := f.meta(t)
	end := meta.FirstQuarantinedHeight + types.V1QuarantineLifecycleBlocks
	quarantinedAt := meta.FirstQuarantinedHeight
	for cycle := uint32(1); ; cycle++ {
		meta = f.meta(t)
		require.Equal(t, queue, meta.QuarantinedQueue)
		require.Equal(t, cycle, meta.QuarantineCount)
		require.Equal(t, min(quarantinedAt+types.V1QuarantineBackoff(cycle), end), meta.QuarantineRetryHeight)
		if meta.QuarantineRetryHeight == end {
			return end
		}
		require.Less(t, cycle, uint32(32), "the lifecycle ends the retries")
		retry := meta.QuarantineRetryHeight
		quarantinedAt = retry + threshold - 1
		f.quietBlocks(t, retry, quarantinedAt)
	}
}

// A draw task that is still failing in quarantine at the end of its lifecycle
// is closed: the user is refunded in full, the Worker is paid nothing for it
// and is not faulted, and the rest of its batch is paid.
func TestV1TaskStillQuarantinedAtTheEndOfItsLifecycleIsRefunded(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	first := f.failingDraw(t)
	key := f.batchWithOtherIncome(t, 77, v1PeriodBlocks)
	end := f.runQuarantineCycles(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW)
	require.Equal(t, first+types.V1QuarantineLifecycleBlocks, end)
	_, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, frozen, "the reservation waits until the end")

	events := f.block(t, end)
	refunded, found := v1EventAttr(events, "task.v1.EventV1QuarantinedTaskClosed", "refunded")
	require.True(t, found)
	require.Equal(t, "true", refunded)
	require.False(t, hasEvent(events, "task.v1.EventTaskAuditConcluded"), "nothing about the Worker is concluded")
	meta := f.meta(t)
	require.Equal(t, end, meta.ForceClosedHeight)
	require.Equal(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, meta.QuarantinedQueue)
	require.Zero(t, meta.QuarantineRetryHeight)
	require.Zero(t, meta.DrawHeight, "it was never drawn")
	require.Zero(t, meta.SettledUnits)
	require.False(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW))
	queued, err := v1AnyDue(f.ctx, f.keeper.V1.PendingDraw)
	require.NoError(t, err)
	require.False(t, queued)
	_, found = f.drawState(t, 10)
	require.False(t, found, "the draw height no longer waits for it")

	settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(v1Reserved), settlement.RefundAmount)
	require.Equal(t, shared.NewAmount(0), settlement.WorkerNet)
	balance, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, balance, "the reservation is free session balance again")
	require.Zero(t, frozen)
	require.Empty(t, *f.faults, "the Worker is not faulted")
	require.Empty(t, f.hooks.concluded, "the audit hooks are not called")
	f.requireConserved(t)
	f.requireBatchPaid(t, key, 77, end+1)
	f.requireConserved(t)

	// A late check, a conclusion and a retry change nothing.
	response, err := f.server.AttestSlowReceipts(f.at(int64(end+2)), &types.MsgAttestSlowReceipts{
		SubmitterAddress: f.builders[0],
		Items: []types.SlowReceiptAttestationV1{{
			TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: anchorOnlyGenerated,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, response.Results[0].Status)
	require.Error(t, f.conclude(t, end+2, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS}))
	require.ErrorIs(t, f.retry(end+2, types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, f.taskID, 0), types.ErrInvalidQuarantineRetry)

	// The closed task survives an export and an import without being queued again.
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NoError(t, types.ValidateV1Genesis(exported))
	restarted := newAnchorOnlyFixture(t, 1_000_000, false)
	require.NoError(t, restarted.keeper.initV1Genesis(restarted.ctx, exported))
	queued, err = v1AnyDue(restarted.ctx, restarted.keeper.V1.PendingDraw)
	require.NoError(t, err)
	require.False(t, queued)
}

// When even the refund cannot be settled (here a held settlement whose round
// is unreadable), the closed task is still taken out of its batch so that the
// rest of the batch is paid; its reservation stays in escrow, and no money
// moves.
func TestV1QuarantinedTaskWhoseRefundFailsStillReleasesItsBatch(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	held := f.heldTask(t)
	expire := held + types.RecommendedBillingAttestMaxHoldBlocks
	windowKey := types.NewVerifyRoundKey(f.taskKey, types.VerifyRoundV1)
	require.NoError(t, f.keeper.VerifierCandidateWindow.Remove(f.ctx, windowKey))
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	f.quietBlocks(t, expire, expire+threshold-1)
	require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD))
	key := f.batchWithOtherIncome(t, 41, expire+threshold)
	end := f.runQuarantineCycles(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD)

	before := f.balances()
	calls := len(f.hooks.concluded)
	events := f.block(t, end)
	refunded, found := v1EventAttr(events, "task.v1.EventV1QuarantinedTaskClosed", "refunded")
	require.True(t, found)
	require.Equal(t, "false", refunded)
	// The task was sampled and concluded: the hooks hear of it once.
	require.Len(t, f.hooks.concluded, calls+1)
	closed := f.hooks.concluded[calls]
	require.True(t, closed.Sampled)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, closed.Conclusion)
	require.Equal(t, end, closed.ForceClosedHeight)
	meta := f.meta(t)
	require.Equal(t, end, meta.ForceClosedHeight)
	require.False(t, meta.SettlementHeldForBilling)
	require.False(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD))
	due, err := v1AnyDue(f.ctx, f.keeper.V1.BillingHoldDue)
	require.NoError(t, err)
	require.False(t, due)
	_, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, frozen, "without a settlement the reservation stays where it is")
	require.Equal(t, before, f.balances(), "no money moves")
	require.Empty(t, *f.faults)
	f.requireConserved(t)
	f.requireBatchPaid(t, key, 41, end+1)
	f.requireConserved(t)
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NoError(t, types.ValidateV1Genesis(exported))
}

// An arrears row is retried when its wait is over, with doubling waits, and
// is never closed: it is paid once the cause is fixed.
func TestV1QuarantinedArrearsRowIsRetriedAutomatically(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	ctx := f.at(100)
	bad := f.verifiers[0]
	require.NoError(t, f.keeper.v1PoolPayFees(ctx, f.taskID, bytes32(0x61), []V1VerifierFee{
		{Verifier: bad, Beneficiary: bad, Gross: 40},
	}, 500, 100))
	f.bank.fund(types.AuditPoolModuleName, 500)
	f.total = f.bank.total()
	ledger, _, arrears, err := f.keeper.v1PoolLedger(ctx)
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1SetPoolLedger(ctx, ledger, 500, arrears))
	require.NoError(t, f.keeper.v1EnsureClock(ctx, 100))
	f.st.failEarnings = bad
	threshold := uint64(types.V1QueueFailureQuarantineThreshold)
	first := 100 + threshold
	f.quietBlocks(t, 101, first)
	row, err := f.keeper.V1.ArrearsQuarantine.Get(f.ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(1), row.QuarantineCount)
	require.Equal(t, first+types.V1QuarantineBackoffBaseBlocks, row.QuarantineRetryHeight)

	// Sent back when the wait is over; it fails again and waits twice as long.
	f.quietBlocks(t, first+1, row.QuarantineRetryHeight+threshold-1)
	second := row.QuarantineRetryHeight + threshold - 1
	row, err = f.keeper.V1.ArrearsQuarantine.Get(f.ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(2), row.QuarantineCount)
	require.Equal(t, second+2*types.V1QuarantineBackoffBaseBlocks, row.QuarantineRetryHeight)
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(f.ctx, true))

	// Fixed: paid in the block it is sent back in.
	f.st.failEarnings = ""
	f.quietBlocks(t, second+1, row.QuarantineRetryHeight)
	require.Equal(t, uint64(38), f.st.earnings[bad])
	_, err = f.keeper.V1.ArrearsQuarantine.Get(f.ctx, 1)
	require.True(t, errIsNotFound(err))
	ledger, _, arrears, err = f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Zero(t, arrears)
	require.Equal(t, shared.NewAmount(0), ledger.QuarantinedTotal)
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(f.ctx, true))
	require.Equal(t, f.total, f.bank.total())
}

// A billing hold task was sampled and concluded UNVERIFIED_TIMEOUT before it
// was held; the hook call of that conclusion waits for the hold to end. When
// the task is closed in quarantine and refunded, the hooks hear of it exactly
// once, with no fault for the Worker. Here the hook itself is what kept the
// hold from expiring; the close stands even if it still fails.
func TestV1ClosedBillingHoldTaskIsHandedToTheHooksOnce(t *testing.T) {
	for _, hookStillFails := range []bool{false, true} {
		f := newV1FixtureUndispatched(t, false)
		held := f.heldTask(t)
		expire := held + types.RecommendedBillingAttestMaxHoldBlocks
		f.hooks.concludeErr = errors.New("panel state unreadable")
		threshold := uint64(types.V1QueueFailureQuarantineThreshold)
		f.quietBlocks(t, expire, expire+threshold-1)
		require.True(t, f.quarantined(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD))
		key := f.batchWithOtherIncome(t, 23, expire+threshold)
		end := f.runQuarantineCycles(t, types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD)
		if !hookStillFails {
			f.hooks.concludeErr = nil
		}

		calls := len(f.hooks.concluded)
		events := f.block(t, end)
		refunded, found := v1EventAttr(events, "task.v1.EventV1QuarantinedTaskClosed", "refunded")
		require.True(t, found)
		require.Equal(t, "true", refunded)
		require.Len(t, f.hooks.concluded, calls+1, "the hooks are called once")
		closed := f.hooks.concluded[calls]
		require.True(t, closed.Sampled)
		require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, closed.Conclusion)
		require.Equal(t, end, closed.ForceClosedHeight)
		require.Zero(t, closed.SettledUnits)
		meta := f.meta(t)
		require.Equal(t, end, meta.ForceClosedHeight, "the close stands")
		require.False(t, meta.SettlementHeldForBilling)
		settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
		require.NoError(t, err)
		require.Equal(t, shared.NewAmount(v1Reserved), settlement.RefundAmount)
		require.Equal(t, shared.NewAmount(0), settlement.WorkerNet)
		balance, frozen := f.sessionBalance(t)
		require.Equal(t, v1Reserved, balance)
		require.Zero(t, frozen)
		require.Empty(t, *f.faults, "UNVERIFIED_TIMEOUT is no fault of the Worker's")
		f.requireConserved(t)
		f.requireBatchPaid(t, key, 23, end+1)
		f.requireConserved(t)
		// Later blocks do not call the hooks again.
		f.quietBlocks(t, end+1, end+20)
		require.Len(t, f.hooks.concluded, calls+1)
	}
}
