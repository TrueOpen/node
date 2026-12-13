package keeper

import (
	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/codec"

	"github.com/TrueOpen/node/x/task/types"
)

// v1Stores are the stores of the V1 protocol audit draw (C1). All of them are
// empty on a chain that never enabled the V1 protocol.
type v1Stores struct {
	// AuditMeta is the per-task audit record, created with the dispatch record.
	AuditMeta collections.Map[types.TaskKey, types.TaskAuditMetaState]
	// OutageClock is the single global outage clock. Its presence marks a chain
	// on which the V1 protocol has been active; every V1 block hook starts by
	// reading it and does nothing while it is absent.
	OutageClock      collections.Item[types.OutagePauseClockState]
	BuilderHeartbeat collections.Map[types.AddrKey, uint64]
	PoolLedger       collections.Item[types.AuditPoolLedgerState]
	Arrears          collections.Map[uint64, types.VerifierArrearsState]
	// SlowReceiptDue and BillingHoldDue are (due_height, task_id) indexes.
	SlowReceiptDue collections.KeySet[types.DeadlineIndexKey]
	BillingHoldDue collections.KeySet[types.DeadlineIndexKey]
	// DrawHeight is the shared seed state of one anchor height; CollectingHeights
	// lists the heights still waiting for beacons; PendingDraw is the draw queue
	// in (anchor_height, task_id) order.
	DrawHeight        collections.Map[uint64, types.DrawHeightSeedState]
	CollectingHeights collections.KeySet[uint64]
	PendingDraw       collections.KeySet[types.DeadlineIndexKey]
	// Per (actor, settlement period) counters.
	WorkerSeq     collections.Map[collections.Pair[types.AddrKey, uint64], uint64]
	WorkerFloor   collections.Map[collections.Pair[types.AddrKey, uint64], uint64]
	WorkerSlowCnt collections.Map[collections.Pair[types.AddrKey, uint64], uint32]
	BuilderOpsCnt collections.Map[collections.Pair[types.AddrKey, uint64], uint64]
	// Fenwick is the binary indexed tree over the Worker's dispatch sequence of
	// one period: (worker, period, tree_index) -> (receipt_count, gross_revenue).
	Fenwick  collections.Map[collections.Triple[types.AddrKey, uint64, uint32], types.WorkerPeriodFenwickNodeState]
	PruneDue collections.KeySet[collections.Triple[uint64, types.AddrKey, uint64]]
	// PeriodBase is the append-only settlement period schedule.
	PeriodBase collections.Item[types.SettlementPeriodBaseState]
	// Quarantine lists the tasks moved out of a block queue after failing too
	// often, by (retry height, queue kind, task_id); ArrearsQuarantine holds
	// the arrears rows moved out of the arrears queue and ArrearsRetryDue
	// indexes them by (retry height, seq).
	Quarantine        collections.KeySet[collections.Triple[uint64, uint32, types.TaskKey]]
	ArrearsQuarantine collections.Map[uint64, types.VerifierArrearsState]
	ArrearsRetryDue   collections.KeySet[collections.Pair[uint64, uint64]]
}

func newV1Stores(sb *collections.SchemaBuilder, cdc codec.Codec) v1Stores {
	actorPeriod := collections.PairKeyCodec(types.AddrKeyCodec, collections.Uint64Key)
	heightTask := collections.PairKeyCodec(collections.Uint64Key, types.Hash32KeyCodec)
	return v1Stores{
		AuditMeta:         collections.NewMap(sb, types.V1TaskAuditMetaKey, "v1_task_audit_meta", types.Hash32KeyCodec, codec.CollValue[types.TaskAuditMetaState](cdc)),
		OutageClock:       collections.NewItem(sb, types.V1OutageClockKey, "v1_outage_clock", codec.CollValue[types.OutagePauseClockState](cdc)),
		BuilderHeartbeat:  collections.NewMap(sb, types.V1BuilderHeartbeatKey, "v1_builder_heartbeat", types.AddrKeyCodec, collections.Uint64Value),
		PoolLedger:        collections.NewItem(sb, types.V1AuditPoolLedgerKey, "v1_audit_pool_ledger", codec.CollValue[types.AuditPoolLedgerState](cdc)),
		Arrears:           collections.NewMap(sb, types.V1VerifierArrearsKey, "v1_verifier_arrears", collections.Uint64Key, codec.CollValue[types.VerifierArrearsState](cdc)),
		SlowReceiptDue:    collections.NewKeySet(sb, types.V1SlowReceiptDueKey, "v1_slow_receipt_due", heightTask),
		BillingHoldDue:    collections.NewKeySet(sb, types.V1BillingHoldDueKey, "v1_billing_hold_due", heightTask),
		DrawHeight:        collections.NewMap(sb, types.V1DrawHeightStateKey, "v1_draw_height_state", collections.Uint64Key, codec.CollValue[types.DrawHeightSeedState](cdc)),
		CollectingHeights: collections.NewKeySet(sb, types.V1CollectingDrawHeightsKey, "v1_collecting_draw_heights", collections.Uint64Key),
		PendingDraw:       collections.NewKeySet(sb, types.V1PendingDrawByHeightKey, "v1_pending_draw_by_height", heightTask),
		WorkerSeq:         collections.NewMap(sb, types.V1WorkerPeriodSeqKey, "v1_worker_period_dispatch_seq", actorPeriod, collections.Uint64Value),
		WorkerFloor:       collections.NewMap(sb, types.V1WorkerPeriodFloorKey, "v1_worker_period_floor", actorPeriod, collections.Uint64Value),
		WorkerSlowCnt:     collections.NewMap(sb, types.V1WorkerPeriodSlowCntKey, "v1_worker_period_slow_cnt", actorPeriod, collections.Uint32Value),
		BuilderOpsCnt:     collections.NewMap(sb, types.V1BuilderPeriodOpsCntKey, "v1_builder_period_ops_cnt", actorPeriod, collections.Uint64Value),
		Fenwick:           collections.NewMap(sb, types.V1WorkerPeriodFenwickKey, "v1_worker_period_fenwick", collections.TripleKeyCodec(types.AddrKeyCodec, collections.Uint64Key, collections.Uint32Key), codec.CollValue[types.WorkerPeriodFenwickNodeState](cdc)),
		PeriodBase:        collections.NewItem(sb, types.V1SettlementPeriodBaseKey, "v1_settlement_period_base", codec.CollValue[types.SettlementPeriodBaseState](cdc)),
		Quarantine:        collections.NewKeySet(sb, types.V1QuarantineKey, "v1_quarantine", collections.TripleKeyCodec(collections.Uint64Key, collections.Uint32Key, types.Hash32KeyCodec)),
		ArrearsQuarantine: collections.NewMap(sb, types.V1ArrearsQuarantineKey, "v1_verifier_arrears_quarantine", collections.Uint64Key, codec.CollValue[types.VerifierArrearsState](cdc)),
		ArrearsRetryDue:   collections.NewKeySet(sb, types.V1ArrearsQuarantineDueKey, "v1_verifier_arrears_quarantine_due", collections.PairKeyCodec(collections.Uint64Key, collections.Uint64Key)),
		PruneDue:          collections.NewKeySet(sb, types.V1WorkerPeriodPruneDueKey, "v1_worker_period_prune_due", collections.TripleKeyCodec(collections.Uint64Key, types.AddrKeyCodec, collections.Uint64Key)),
	}
}
