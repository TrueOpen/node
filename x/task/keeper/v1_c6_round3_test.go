package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// C6 code audit round 3, item new-1: a RULE_UNCOVERED billing check carries
// the receipt's own quantity as attested_billing_units, never a metering
// figure the Task Builder may not have (an audio order without a reported
// duration, a task whose check overflowed the queue). The reason is the
// reference panel timeout: nobody verified the quantity, so the task settles
// at min(receipt, attested) (v1_conclusion.go), and an attested 0 would settle
// it at 0 and refund the user although the Worker did the work.

type c6r3Channel int

const (
	c6r3Fast c6r3Channel = iota // the Task Builder's receipt batch
	c6r3Slow                    // the Worker's own receipt, attested in the check window
)

// c6r3UncoveredTimeout submits the fixture task's receipt with receiptUnits,
// marks it RULE_UNCOVERED with attested units through channel, runs the
// mandatory draw and concludes the audit as a reference panel timeout. It
// returns the task's settlement.
func (f *v1Fixture) c6r3UncoveredTimeout(t *testing.T, channel c6r3Channel, receiptUnits, attested uint64) types.TaskSettlementState {
	t.Helper()
	pending := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING
	uncovered := types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED
	anchor := uint64(10)
	switch channel {
	case c6r3Fast:
		receipt := f.receiptMsg(t).Receipt
		receipt.GeneratedTokenCount = receiptUnits
		response, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
			SubmitterAddress: f.builders[0],
			Entries: []types.BatchReceiptEntryV1{{
				Receipt: receipt, BillingStatus: pending, BillingAnomalyClass: uncovered, AttestedBillingUnits: attested,
			}},
		})
		require.NoError(t, err)
		require.Len(t, response.Results, 1)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
	case c6r3Slow:
		msg := f.receiptMsg(t)
		msg.Receipt.GeneratedTokenCount = receiptUnits
		response, err := f.server.SubmitInferReceipt(f.at(10), msg)
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
		anchor = 15
		attestation, err := f.server.AttestSlowReceipts(f.at(int64(anchor)), &types.MsgAttestSlowReceipts{
			SubmitterAddress: f.builders[0],
			Items: []types.SlowReceiptAttestationV1{{
				TaskId: f.taskID, BillingStatus: pending, BillingAnomalyClass: uncovered, AttestedBillingUnits: attested,
			}},
		})
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, attestation.Results[0].Status)
	}
	meta := f.meta(t)
	require.Equal(t, pending, meta.BillingStatus)
	require.Equal(t, uncovered, meta.BillingAnomalyClass)
	require.True(t, meta.HasBuilderAttestation)
	require.Equal(t, attested, meta.AttestedBillingUnits)
	require.Empty(t, meta.AttestedBillingDigest)

	// The coin would not select the task; the pending billing does.
	f.drawWith(t, anchor, types.RecommendedTier3AuditRateBps, false)
	meta = f.meta(t)
	require.True(t, meta.Sampled)
	require.Equal(t, types.BasisPointsMaximum, meta.AuditRateBps)
	require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING, meta.TriggerKind)

	// The reference panel times out: nobody verified the quantity.
	require.NoError(t, f.conclude(t, meta.DrawHeight+5, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT}))
	meta = f.meta(t)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, meta.Conclusion)
	require.False(t, meta.SettlementHeldForBilling, "a Task Builder figure is on chain: nothing is held")
	settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.NoError(t, err)
	f.requireConserved(t)
	return settlement
}

// requireC6r3PaidInFull checks that the task settled at its full receipt:
// the Worker is paid workUnits at the fixture's price and the user keeps the
// rest of the reservation.
func (f *v1Fixture) requireC6r3PaidInFull(t *testing.T, settlement types.TaskSettlementState, receiptUnits, workUnits, wantGross uint64) {
	t.Helper()
	require.Equal(t, workUnits*v1Price/1_000_000, wantGross)
	meta := f.meta(t)
	require.Equal(t, receiptUnits, meta.SettledUnits, "settled at the receipt's own quantity, not 0")
	require.Equal(t, types.TaskVerdict_TASK_VERDICT_PASS, settlement.Verdict)
	require.Equal(t, workUnits, settlement.GeneratedTokenCount)
	require.Equal(t, shared.NewAmount(wantGross), settlement.WorkerGross)
	maintenance := wantGross * 500 / 10_000
	require.Equal(t, shared.NewAmount(wantGross-maintenance), settlement.WorkerNet)
	refund := v1Reserved - wantGross - wantGross*2_500/10_000 - wantGross*100/10_000 - wantGross*200/10_000
	require.Equal(t, shared.NewAmount(refund), settlement.RefundAmount)
	balance, frozen := f.sessionBalance(t)
	require.Equal(t, refund, balance)
	require.Zero(t, frozen)
}

// requireC6r3PaidNothing checks the settlement of an attested 0: the Worker
// is paid nothing and the user is refunded the whole reservation.
func (f *v1Fixture) requireC6r3PaidNothing(t *testing.T, settlement types.TaskSettlementState) {
	t.Helper()
	require.Zero(t, f.meta(t).SettledUnits)
	require.Equal(t, types.TaskVerdict_TASK_VERDICT_NO_CONSENSUS, settlement.Verdict)
	gross, err := shared.ParseAmount(settlement.WorkerGross)
	require.NoError(t, err)
	require.Zero(t, gross, "the Worker is paid nothing for work it did")
	balance, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, balance, "the user is refunded in full")
	require.Zero(t, frozen)
}

// (a) An ASR or TTS receipt counted in milliseconds, RULE_UNCOVERED (for
// example, no duration in the audio metadata), attested at the receipt's own
// milliseconds: the reference panel timeout settles it at the full receipt
// duration, which V1SpeechPayableWorkUnits pays as the order's W work units.
func TestTC6R3SpeechRuleUncoveredPanelTimeoutPaysTheFullReceipt(t *testing.T) {
	for _, taskType := range []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION, shared.TaskType_TASK_TYPE_SPEECH_GENERATION} {
		t.Run(taskType.String(), func(t *testing.T) {
			f := newV1SpeechFixture(t, taskType)
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			f.dispatch(t, 5)
			settlement := f.c6r3UncoveredTimeout(t, c6r3Fast, c6SpeechMs, c6SpeechMs)
			// W = 640 work units at 20 per unit.
			f.requireC6r3PaidInFull(t, settlement, c6SpeechMs, c6SpeechWorkUnits, 12_800)
		})
	}
}

// (b) A text receipt, RULE_UNCOVERED through either channel (the slow one is
// where an overflowed check queue lands), attested at the receipt's own token
// count: the reference panel timeout pays the full receipt.
func TestTC6R3TextRuleUncoveredPanelTimeoutPaysTheFullReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		channel c6r3Channel
	}{{"fast", c6r3Fast}, {"slow", c6r3Slow}} {
		channel := tc.channel
		t.Run(tc.name, func(t *testing.T) {
			f := newV1FixtureUndispatched(t, false)
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			f.dispatch(t, 5)
			settlement := f.c6r3UncoveredTimeout(t, channel, anchorOnlyGenerated, anchorOnlyGenerated)
			// 10 tokens at 20 per token.
			f.requireC6r3PaidInFull(t, settlement, anchorOnlyGenerated, anchorOnlyGenerated, v1Gross)
		})
	}
}

// The contrast that makes the Task Builder fill the receipt's units: the same
// RULE_UNCOVERED tasks attested at 0 (a metering figure that was never
// measured) settle at min(receipt, 0) = 0 when the reference panel times out,
// so the honest Worker would be paid nothing.
func TestTC6R3RuleUncoveredAttestedZeroWouldSettleNothing(t *testing.T) {
	t.Run("speech", func(t *testing.T) {
		f := newV1SpeechFixture(t, shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION)
		f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		f.dispatch(t, 5)
		f.requireC6r3PaidNothing(t, f.c6r3UncoveredTimeout(t, c6r3Fast, c6SpeechMs, 0))
	})
	for _, tc := range []struct {
		name    string
		channel c6r3Channel
	}{{"text_fast", c6r3Fast}, {"text_slow", c6r3Slow}} {
		channel := tc.channel
		t.Run(tc.name, func(t *testing.T) {
			f := newV1FixtureUndispatched(t, false)
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			f.dispatch(t, 5)
			f.requireC6r3PaidNothing(t, f.c6r3UncoveredTimeout(t, channel, anchorOnlyGenerated, 0))
		})
	}
}
