package types

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// A quarantine imported by a genesis must name a queue the task still stands
// in, so that a retry has a row to put back; and an arrears row is either
// queued or quarantined, never both.
func TestV1GenesisRefusesAnInconsistentQuarantine(t *testing.T) {
	hash := func(b byte) []byte { return bytes.Repeat([]byte{b}, Hash32Len) }
	withMeta := func(queue V1QueueKindV1, edits ...func(*TaskAuditMetaState)) GenesisState {
		row := TaskAuditMetaState{
			TaskId: hash(1), DispatchSeq: 1, Worker: "worker",
			ReceiptGrossAmount: shared.NewAmount(0), FenwickRevenue: shared.NewAmount(0), QuarantinedQueue: queue,
		}
		if queue != V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED {
			row.QuarantineCount, row.FirstQuarantinedHeight, row.QuarantineRetryHeight = 1, 20, 276
		}
		for _, edit := range edits {
			edit(&row)
		}
		return GenesisState{TaskAuditMetas: []TaskAuditMetaState{row}}
	}
	draw := func(m *TaskAuditMetaState) { m.ReceiptHeight, m.AnchorHeight = 10, 10 }
	drawn := func(m *TaskAuditMetaState) { m.DrawHeight, m.DrawSeed = 13, hash(2) }
	hold := func(m *TaskAuditMetaState) {
		m.SettlementHeldForBilling, m.HoldExpireHeight = true, 90
		m.Conclusion = AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT
	}
	slow := func(m *TaskAuditMetaState) {
		m.BillingStatus, m.SlowDueHeight = BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_UNCHECKED_SLOW, 30
	}

	require.NoError(t, ValidateV1Genesis(withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, draw, drawn)))
	require.NoError(t, ValidateV1Genesis(withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, draw)))
	require.NoError(t, ValidateV1Genesis(withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD, draw, drawn, hold)))
	require.NoError(t, ValidateV1Genesis(withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT, slow)))

	for name, gs := range map[string]GenesisState{
		"draw quarantine of a drawn task":       withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, draw, drawn),
		"draw quarantine without an anchor":     withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW),
		"hold quarantine without a hold":        withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD, draw, drawn),
		"slow quarantine of a checked receipt":  withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT, draw),
		"arrears queue named on a task":         withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_ARREARS, draw),
		"queue kind that is not registered (9)": withMeta(V1QueueKindV1(9), draw),
		"quarantine without a retry":            withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, draw, func(m *TaskAuditMetaState) { m.QuarantineRetryHeight = 0 }),
		"quarantine without a first height":     withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, draw, func(m *TaskAuditMetaState) { m.FirstQuarantinedHeight = 0 }),
		"quarantine of a closed task":           withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW, draw, func(m *TaskAuditMetaState) { m.ForceClosedHeight = 300 }),
		"retry without a quarantine":            withMeta(V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED, draw, func(m *TaskAuditMetaState) { m.QuarantineRetryHeight = 276 }),
	} {
		require.ErrorContains(t, ValidateV1Genesis(gs), "quarantined_queue", name)
	}

	row := func(seq uint64) VerifierArrearsState {
		return VerifierArrearsState{Seq: seq, TaskId: hash(1), SessionId: hash(2), NetDue: shared.NewAmount(4), MaintDue: shared.NewAmount(1)}
	}
	ledger := AuditPoolLedgerState{
		BalanceTotal: shared.NewAmount(0), ArrearsTotal: shared.NewAmount(5), QuarantinedTotal: shared.NewAmount(5), NextSeq: 3, HeadSeq: 1,
	}
	held := func(seq uint64) VerifierArrearsState {
		r := row(seq)
		r.QuarantineCount, r.QuarantineRetryHeight = 1, 300
		return r
	}
	pool := GenesisState{AuditPoolLedger: &ledger, VerifierArrears: []VerifierArrearsState{row(1)}, QuarantinedVerifierArrears: []VerifierArrearsState{held(2)}}
	require.NoError(t, ValidateV1Genesis(pool))
	both := pool
	both.QuarantinedVerifierArrears = []VerifierArrearsState{held(1)}
	require.ErrorContains(t, ValidateV1Genesis(both), "also queued")
	noRetry := pool
	noRetry.QuarantinedVerifierArrears = []VerifierArrearsState{row(2)}
	require.ErrorContains(t, ValidateV1Genesis(noRetry), "has no retry")
}
