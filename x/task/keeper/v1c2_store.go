package keeper

import (
	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/codec"

	"github.com/TrueOpen/node/x/task/types"
)

// v1C2Stores are the stores of C2: the consequences of a V1 audit conclusion
// and the Worker-side state machine. All of them are empty on a chain that
// never enabled the V1 protocol.
type v1C2Stores struct {
	// MaterialLock is the audit material record of a sampled task;
	// MaterialDue is the (window deadline, task) index of the Worker-side
	// material windows; LifecycleCapDue is the (draw height + cap, task) index
	// of the audit life cap; WorkerLateIdx lists a Worker's tasks waiting for
	// a late submission.
	MaterialLock    collections.Map[types.TaskKey, types.MaterialLockState]
	MaterialDue     collections.KeySet[types.DeadlineIndexKey]
	LifecycleCapDue collections.KeySet[types.DeadlineIndexKey]
	WorkerLateIdx   collections.KeySet[collections.Pair[types.AddrKey, types.Hash32Key]]
	// RecentLate lists the late windows opened by a window expiry in the last
	// V1OutageRetroactiveMaxBlocks blocks, for a back-dated outage.
	RecentLate collections.KeySet[types.DeadlineIndexKey]

	Escalation    collections.Map[types.AddrKey, types.MinerEscalationState]
	EscalationDue collections.KeySet[collections.Pair[uint64, types.AddrKey]]
	SporadicHits  collections.Map[types.AddrKey, types.MinerSporadicHitState]
	CheatHistory  collections.Map[types.AddrKey, types.MinerCheatHistoryState]
	LateLedger    collections.Map[types.AddrKey, types.WorkerV1LateLedgerState]
	// FaultLedgerPruneDue schedules the pruning of a Worker's three fault
	// ledgers once their oldest entry leaves its window.
	FaultLedgerPruneDue collections.KeySet[collections.Pair[uint64, types.AddrKey]]

	GrayWindow    collections.Map[collections.Pair[types.AddrKey, types.Hash32Key], types.MinerModelGrayWindowState]
	GrayReview    collections.Map[collections.Pair[types.AddrKey, types.Hash32Key], types.MinerGrayReviewState]
	GrayReviewDue collections.KeySet[collections.Triple[uint64, types.AddrKey, types.Hash32Key]]
	GrayWatch     collections.Map[collections.Pair[types.AddrKey, types.Hash32Key], types.MinerGrayWatchState]
	GrayWatchDue  collections.KeySet[collections.Triple[uint64, types.AddrKey, types.Hash32Key]]

	PendingEffect    collections.Map[uint64, types.PendingCheatEffectState]
	PendingEffectDue collections.KeySet[collections.Pair[uint64, uint64]]
	WorkerPendingIdx collections.KeySet[collections.Pair[types.AddrKey, uint64]]
	// PendingByBrake lists the CHEAT effects of one model and brake period.
	PendingByBrake collections.KeySet[collections.Triple[types.Hash32Key, uint64, uint64]]
	// PendingByTrigger maps a trigger task to its pending effect.
	PendingByTrigger collections.Map[types.TaskKey, uint64]
	Jail             collections.Map[types.AddrKey, uint64]
	JailDue          collections.KeySet[collections.Pair[uint64, types.AddrKey]]
	Seq              collections.Item[types.V1ConsequenceSeqState]

	ProbeRoot         collections.Map[uint64, types.ProbeBatchRootState]
	ProbeRootPruneDue collections.KeySet[collections.Pair[uint64, uint64]]
	ProbeUsedSalt     collections.Map[collections.Pair[uint64, types.Hash32Key], []byte]

	BatchPubDue   collections.KeySet[collections.Triple[uint64, types.AddrKey, uint64]]
	AuditSubsidy  collections.Map[collections.Pair[types.AddrKey, uint64], types.WorkerPeriodAuditSubsidyState]
	DisputeCounts collections.Map[collections.Pair[types.AddrKey, uint64], types.V1MaterialDisputeCountState]
	// OpenAudit lists, per Worker, the V1 audits not concluded yet: from the
	// dispatch record to the conclusion (or the force close, or the cleanup).
	// Derived; rebuilt from the audit records at genesis.
	OpenAudit collections.KeySet[collections.Pair[types.AddrKey, types.Hash32Key]]
	// PenaltyPruneDue schedules the removal of Hub V1 penalty summaries.
	PenaltyPruneDue collections.KeySet[collections.Pair[uint64, types.Hash32Key]]
	// DeadlineRetry counts the failed turns of one C2 deadline item, by
	// (kind, item key).
	DeadlineRetry collections.Map[collections.Pair[uint32, []byte], uint32]
	// BatchPruneDue schedules the removal of an ended V1 batch with its
	// subsidy and dispute rows.
	BatchPruneDue collections.KeySet[collections.Triple[uint64, types.AddrKey, uint64]]
	// Gate is the last V1 dispatch height of a Worker; GateDue is the
	// (last + probe_root_ttl + max_audit_lifecycle, worker) index at which the
	// chain judges the Worker's reviews and watches and stops gating its bond.
	Gate    collections.Map[types.AddrKey, uint64]
	GateDue collections.KeySet[collections.Pair[uint64, types.AddrKey]]
}

func newV1C2Stores(sb *collections.SchemaBuilder, cdc codec.Codec) v1C2Stores {
	heightTask := collections.PairKeyCodec(collections.Uint64Key, types.Hash32KeyCodec)
	heightAddr := collections.PairKeyCodec(collections.Uint64Key, types.AddrKeyCodec)
	addrModel := collections.PairKeyCodec(types.AddrKeyCodec, types.Hash32KeyCodec)
	heightAddrModel := collections.TripleKeyCodec(collections.Uint64Key, types.AddrKeyCodec, types.Hash32KeyCodec)
	addrPeriod := collections.PairKeyCodec(types.AddrKeyCodec, collections.Uint64Key)
	return v1C2Stores{
		MaterialLock:        collections.NewMap(sb, types.V1C2MaterialLockKey, "v1_material_lock", types.Hash32KeyCodec, codec.CollValue[types.MaterialLockState](cdc)),
		MaterialDue:         collections.NewKeySet(sb, types.V1C2MaterialDueKey, "v1_material_window_due", heightTask),
		LifecycleCapDue:     collections.NewKeySet(sb, types.V1C2LifecycleCapDueKey, "v1_audit_lifecycle_cap_due", heightTask),
		WorkerLateIdx:       collections.NewKeySet(sb, types.V1C2WorkerLateIdxKey, "v1_worker_late_idx", collections.PairKeyCodec(types.AddrKeyCodec, types.Hash32KeyCodec)),
		RecentLate:          collections.NewKeySet(sb, types.V1C2RecentLateKey, "v1_recent_late_trigger", heightTask),
		Escalation:          collections.NewMap(sb, types.V1C2EscalationKey, "v1_miner_escalation", types.AddrKeyCodec, codec.CollValue[types.MinerEscalationState](cdc)),
		EscalationDue:       collections.NewKeySet(sb, types.V1C2EscalationDueKey, "v1_miner_escalation_due", heightAddr),
		SporadicHits:        collections.NewMap(sb, types.V1C2SporadicHitKey, "v1_miner_sporadic_hit", types.AddrKeyCodec, codec.CollValue[types.MinerSporadicHitState](cdc)),
		CheatHistory:        collections.NewMap(sb, types.V1C2CheatHistoryKey, "v1_miner_cheat_history", types.AddrKeyCodec, codec.CollValue[types.MinerCheatHistoryState](cdc)),
		LateLedger:          collections.NewMap(sb, types.V1C2LateLedgerKey, "v1_worker_late_ledger", types.AddrKeyCodec, codec.CollValue[types.WorkerV1LateLedgerState](cdc)),
		FaultLedgerPruneDue: collections.NewKeySet(sb, types.V1C2FaultLedgerPruneDueKey, "v1_fault_ledger_prune_due", heightAddr),
		GrayWindow:          collections.NewMap(sb, types.V1C2GrayWindowKey, "v1_miner_model_gray_win", addrModel, codec.CollValue[types.MinerModelGrayWindowState](cdc)),
		GrayReview:          collections.NewMap(sb, types.V1C2GrayReviewKey, "v1_miner_gray_review", addrModel, codec.CollValue[types.MinerGrayReviewState](cdc)),
		GrayReviewDue:       collections.NewKeySet(sb, types.V1C2GrayReviewDueKey, "v1_miner_gray_review_due", heightAddrModel),
		GrayWatch:           collections.NewMap(sb, types.V1C2GrayWatchKey, "v1_miner_gray_watch", addrModel, codec.CollValue[types.MinerGrayWatchState](cdc)),
		GrayWatchDue:        collections.NewKeySet(sb, types.V1C2GrayWatchDueKey, "v1_miner_gray_watch_due", heightAddrModel),
		PendingEffect:       collections.NewMap(sb, types.V1C2PendingEffectKey, "v1_pending_cheat_effect", collections.Uint64Key, codec.CollValue[types.PendingCheatEffectState](cdc)),
		PendingEffectDue:    collections.NewKeySet(sb, types.V1C2PendingEffectDueKey, "v1_pending_cheat_effect_due", collections.PairKeyCodec(collections.Uint64Key, collections.Uint64Key)),
		WorkerPendingIdx:    collections.NewKeySet(sb, types.V1C2WorkerPendingIdxKey, "v1_worker_pending_cheat_idx", collections.PairKeyCodec(types.AddrKeyCodec, collections.Uint64Key)),
		PendingByBrake:      collections.NewKeySet(sb, types.V1C2PendingByBrakeKey, "v1_pending_cheat_by_brake", collections.TripleKeyCodec(types.Hash32KeyCodec, collections.Uint64Key, collections.Uint64Key)),
		PendingByTrigger:    collections.NewMap(sb, types.V1C2PendingByTriggerKey, "v1_pending_cheat_by_trigger", types.Hash32KeyCodec, collections.Uint64Value),
		Jail:                collections.NewMap(sb, types.V1C2JailKey, "v1_miner_jail", types.AddrKeyCodec, collections.Uint64Value),
		JailDue:             collections.NewKeySet(sb, types.V1C2JailDueKey, "v1_miner_jail_due", heightAddr),
		Seq:                 collections.NewItem(sb, types.V1C2SeqKey, "v1_consequence_seq", codec.CollValue[types.V1ConsequenceSeqState](cdc)),
		ProbeRoot:           collections.NewMap(sb, types.V1C2ProbeRootKey, "v1_probe_batch_root", collections.Uint64Key, codec.CollValue[types.ProbeBatchRootState](cdc)),
		ProbeRootPruneDue:   collections.NewKeySet(sb, types.V1C2ProbeRootPruneDueKey, "v1_probe_root_prune_due", collections.PairKeyCodec(collections.Uint64Key, collections.Uint64Key)),
		ProbeUsedSalt:       collections.NewMap(sb, types.V1C2ProbeUsedSaltKey, "v1_probe_used_salt", collections.PairKeyCodec(collections.Uint64Key, types.Hash32KeyCodec), collections.BytesValue),
		BatchPubDue:         collections.NewKeySet(sb, types.V1C2BatchPubDueKey, "v1_worker_batch_pub_due", collections.TripleKeyCodec(collections.Uint64Key, types.AddrKeyCodec, collections.Uint64Key)),
		AuditSubsidy:        collections.NewMap(sb, types.V1C2AuditSubsidyKey, "v1_worker_period_audit_subsidy", addrPeriod, codec.CollValue[types.WorkerPeriodAuditSubsidyState](cdc)),
		DisputeCounts:       collections.NewMap(sb, types.V1C2DisputeCountKey, "v1_material_dispute_count", addrPeriod, codec.CollValue[types.V1MaterialDisputeCountState](cdc)),
		OpenAudit:           collections.NewKeySet(sb, types.V1C2OpenAuditKey, "v1_worker_open_audit", addrModel),
		PenaltyPruneDue:     collections.NewKeySet(sb, types.V1C2PenaltyPruneDueKey, "v1_penalty_summary_prune_due", heightTask),
		DeadlineRetry:       collections.NewMap(sb, types.V1C2DeadlineRetryKey, "v1_deadline_retry", collections.PairKeyCodec(collections.Uint32Key, collections.BytesKey), collections.Uint32Value),
		Gate:                collections.NewMap(sb, types.V1C2GateKey, "v1_miner_gate", types.AddrKeyCodec, collections.Uint64Value),
		GateDue:             collections.NewKeySet(sb, types.V1C2GateDueKey, "v1_miner_gate_due", heightAddr),
		BatchPruneDue:       collections.NewKeySet(sb, types.V1C2BatchPruneDueKey, "v1_batch_prune_due", collections.TripleKeyCodec(collections.Uint64Key, types.AddrKeyCodec, collections.Uint64Key)),
	}
}
