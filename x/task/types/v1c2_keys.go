package types

import (
	"cosmossdk.io/errors"
)

// V1 protocol, C2 store prefixes. Every store below stays empty on a chain
// that never enabled the V1 protocol.
var (
	V1C2MaterialLockKey        = MustVersionedStorePrefix("material_lock", CurrentStoreSchemaVersion)
	V1C2MaterialDueKey         = MustVersionedStorePrefix("material_window_due", CurrentStoreSchemaVersion)
	V1C2LifecycleCapDueKey     = MustVersionedStorePrefix("audit_lifecycle_cap_due", CurrentStoreSchemaVersion)
	V1C2WorkerLateIdxKey       = MustVersionedStorePrefix("v1_worker_late_idx", CurrentStoreSchemaVersion)
	V1C2RecentLateKey          = MustVersionedStorePrefix("recent_late_trigger", CurrentStoreSchemaVersion)
	V1C2EscalationKey          = MustVersionedStorePrefix("miner_escalation", CurrentStoreSchemaVersion)
	V1C2EscalationDueKey       = MustVersionedStorePrefix("miner_escalation_due", CurrentStoreSchemaVersion)
	V1C2SporadicHitKey         = MustVersionedStorePrefix("miner_sporadic_hit", CurrentStoreSchemaVersion)
	V1C2CheatHistoryKey        = MustVersionedStorePrefix("miner_cheat_history", CurrentStoreSchemaVersion)
	V1C2LateLedgerKey          = MustVersionedStorePrefix("worker_v1_late_ledger", CurrentStoreSchemaVersion)
	V1C2FaultLedgerPruneDueKey = MustVersionedStorePrefix("v1_fault_ledger_prune_due", CurrentStoreSchemaVersion)
	V1C2GrayWindowKey          = MustVersionedStorePrefix("miner_model_gray_win", CurrentStoreSchemaVersion)
	V1C2GrayReviewKey          = MustVersionedStorePrefix("miner_gray_review", CurrentStoreSchemaVersion)
	V1C2GrayReviewDueKey       = MustVersionedStorePrefix("miner_gray_review_due", CurrentStoreSchemaVersion)
	V1C2GrayWatchKey           = MustVersionedStorePrefix("miner_gray_watch", CurrentStoreSchemaVersion)
	V1C2GrayWatchDueKey        = MustVersionedStorePrefix("miner_gray_watch_due", CurrentStoreSchemaVersion)
	V1C2PendingEffectKey       = MustVersionedStorePrefix("pending_cheat_effect", CurrentStoreSchemaVersion)
	V1C2PendingEffectDueKey    = MustVersionedStorePrefix("pending_cheat_effect_due", CurrentStoreSchemaVersion)
	V1C2WorkerPendingIdxKey    = MustVersionedStorePrefix("worker_pending_cheat_idx", CurrentStoreSchemaVersion)
	V1C2PendingByBrakeKey      = MustVersionedStorePrefix("pending_cheat_by_brake", CurrentStoreSchemaVersion)
	V1C2PendingByTriggerKey    = MustVersionedStorePrefix("pending_cheat_by_trigger", CurrentStoreSchemaVersion)
	V1C2JailKey                = MustVersionedStorePrefix("miner_v1_jail", CurrentStoreSchemaVersion)
	V1C2JailDueKey             = MustVersionedStorePrefix("miner_v1_jail_due", CurrentStoreSchemaVersion)
	V1C2SeqKey                 = MustVersionedStorePrefix("v1_consequence_seq", CurrentStoreSchemaVersion)
	V1C2ProbeRootKey           = MustVersionedStorePrefix("probe_batch_root", CurrentStoreSchemaVersion)
	V1C2ProbeRootPruneDueKey   = MustVersionedStorePrefix("probe_root_prune_due", CurrentStoreSchemaVersion)
	V1C2ProbeUsedSaltKey       = MustVersionedStorePrefix("probe_used_salt", CurrentStoreSchemaVersion)
	V1C2BatchPubDueKey         = MustVersionedStorePrefix("worker_batch_pub_due", CurrentStoreSchemaVersion)
	V1C2AuditSubsidyKey        = MustVersionedStorePrefix("worker_period_audit_subsidy", CurrentStoreSchemaVersion)
	V1C2DisputeCountKey        = MustVersionedStorePrefix("material_dispute_count", CurrentStoreSchemaVersion)
	V1C2OpenAuditKey           = MustVersionedStorePrefix("worker_open_v1_audit", CurrentStoreSchemaVersion)
	V1C2PenaltyPruneDueKey     = MustVersionedStorePrefix("v1_penalty_summary_prune_due", CurrentStoreSchemaVersion)
	V1C2DeadlineRetryKey       = MustVersionedStorePrefix("v1_deadline_retry", CurrentStoreSchemaVersion)
	V1C2BatchPruneDueKey       = MustVersionedStorePrefix("v1_batch_prune_due", CurrentStoreSchemaVersion)
	V1C2GateKey                = MustVersionedStorePrefix("miner_v1_gate", CurrentStoreSchemaVersion)
	V1C2GateDueKey             = MustVersionedStorePrefix("miner_v1_gate_due", CurrentStoreSchemaVersion)
)

// Probe commitment domains.
const (
	// V1ProbeLeafDomain is the leaf of a probe commitment: H_FIELDS_V1 over
	// chain_id, the leaf salt, the task's input hash, the target Worker, the
	// model and the probe kind (TRUEOPEN_PROBE_LEAF_V2, §6.3).
	V1ProbeLeafDomain = "TRUEOPEN_PROBE_LEAF_V2"
	// V1ProbeNodeDomain hashes two child nodes of a probe Merkle tree.
	V1ProbeNodeDomain = "TRUEOPEN_PROBE_NODE_V1"
)

var (
	ErrInvalidMaterialReceipt  = errors.Register(ModuleName, 1200, "ERR_INVALID_MATERIAL_RECEIPT")
	ErrInvalidMaterialDispute  = errors.Register(ModuleName, 1201, "ERR_INVALID_MATERIAL_DISPUTE")
	ErrInvalidProbeReveal      = errors.Register(ModuleName, 1202, "ERR_INVALID_PROBE_REVEAL")
	ErrInvalidProbeDeclaration = errors.Register(ModuleName, 1203, "ERR_INVALID_PROBE_DECLARATION")
	ErrInvalidPendingCheatAct  = errors.Register(ModuleName, 1204, "ERR_INVALID_PENDING_CHEAT_ACTION")
	ErrInvalidProbeRoot        = errors.Register(ModuleName, 1205, "ERR_INVALID_PROBE_ROOT")
)
