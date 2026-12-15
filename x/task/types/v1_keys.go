package types

import (
	"crypto/sha256"

	"cosmossdk.io/errors"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C1 store prefixes. Every store below stays empty on a chain
// that never enabled the V1 protocol.
var (
	V1TaskAuditMetaKey         = MustVersionedStorePrefix("task_audit_meta", CurrentStoreSchemaVersion)
	V1OutageClockKey           = MustVersionedStorePrefix("outage_clock", CurrentStoreSchemaVersion)
	V1BuilderHeartbeatKey      = MustVersionedStorePrefix("builder_heartbeat", CurrentStoreSchemaVersion)
	V1AuditPoolLedgerKey       = MustVersionedStorePrefix("audit_pool_total", CurrentStoreSchemaVersion)
	V1VerifierArrearsKey       = MustVersionedStorePrefix("verifier_arrears", CurrentStoreSchemaVersion)
	V1SlowReceiptDueKey        = MustVersionedStorePrefix("slow_receipt_due", CurrentStoreSchemaVersion)
	V1BillingHoldDueKey        = MustVersionedStorePrefix("billing_hold_due", CurrentStoreSchemaVersion)
	V1DrawHeightStateKey       = MustVersionedStorePrefix("draw_height_state", CurrentStoreSchemaVersion)
	V1CollectingDrawHeightsKey = MustVersionedStorePrefix("collecting_draw_heights", CurrentStoreSchemaVersion)
	V1PendingDrawByHeightKey   = MustVersionedStorePrefix("pending_draw_by_height", CurrentStoreSchemaVersion)
	V1WorkerPeriodSeqKey       = MustVersionedStorePrefix("worker_period_dispatch_seq", CurrentStoreSchemaVersion)
	V1WorkerPeriodFloorKey     = MustVersionedStorePrefix("worker_period_floor", CurrentStoreSchemaVersion)
	V1WorkerPeriodSlowCntKey   = MustVersionedStorePrefix("worker_period_slow_cnt", CurrentStoreSchemaVersion)
	V1BuilderPeriodOpsCntKey   = MustVersionedStorePrefix("builder_period_ops_cnt", CurrentStoreSchemaVersion)
	V1WorkerPeriodFenwickKey   = MustVersionedStorePrefix("worker_period_fenwick", CurrentStoreSchemaVersion)
	V1SettlementPeriodBaseKey  = MustVersionedStorePrefix("settlement_period_base", CurrentStoreSchemaVersion)
	V1QuarantineKey            = MustVersionedStorePrefix("v1_quarantine", CurrentStoreSchemaVersion)
	V1ArrearsQuarantineKey     = MustVersionedStorePrefix("verifier_arrears_quarantine", CurrentStoreSchemaVersion)
	V1ArrearsQuarantineDueKey  = MustVersionedStorePrefix("verifier_arrears_quarantine_due", CurrentStoreSchemaVersion)
	V1WorkerPeriodPruneDueKey  = MustVersionedStorePrefix("worker_period_prune_due", CurrentStoreSchemaVersion)
)

// AuditPoolModuleName is the pass-through module account of the verification
// fee: settlements pay the user's verify share and a share of the network fee
// into it, and it pays the Verifiers of the audited tasks. It is blocked from
// receiving ordinary transfers.
const AuditPoolModuleName = "task_audit_pool"

// V1 draw domains. The seeds are H_FIELDS_V1 digests under domains registered
// in the Wire domain registry; the coin is a plain SHA-256 over its own
// literal and the task seed, as the registry note of the task seed records.
const (
	V1HeightSeedDualDomain     = shared.DomainV1HeightSeedDualV1
	V1HeightSeedSingleDomain   = shared.DomainV1HeightSeedSingleV1
	V1HeightSeedDegradedDomain = shared.DomainV1HeightSeedDegradedV1
	V1HeightSeedForcedDomain   = shared.DomainV1HeightSeedForcedV1
	V1TaskDrawSeedDomain       = shared.DomainV1TaskDrawSeedV1
	V1AuditCoinDomain          = "TRUEOPEN_V1_AUDIT_COIN_V1"

	V1BeaconDegradedSingle = "SINGLE_VERIFIED_BEACON"
	V1BeaconDegradedForced = "NO_VERIFIED_BEACON_FORCED_AUDIT"
)

// V1DrawRoundMarker fills verifier_legal_set_hash of the round-1 assignment a
// V1 draw writes. The assignment selects no Verifier, as an anchor-only one
// does; the marker tells the two apart without another store read. An
// anchor-only assignment carries zero32 there.
var V1DrawRoundMarker = func() []byte {
	sum := sha256.Sum256([]byte("TRUEOPEN_V1_AUDIT_DRAW_ROUND_V1"))
	return sum[:]
}()

var (
	ErrV1ProtocolDisabled       = errors.Register(ModuleName, 1163, "ERR_V1_PROTOCOL_DISABLED")
	ErrSlowChannelQuotaExceeded = errors.Register(ModuleName, 1164, "ERR_SLOW_CHANNEL_QUOTA_EXCEEDED")
	ErrConflictingInferReceipt  = errors.Register(ModuleName, 1165, "ERR_CONFLICTING_INFER_RECEIPT")
	ErrInvalidBuilderHeartbeat  = errors.Register(ModuleName, 1166, "ERR_INVALID_BUILDER_HEARTBEAT")
	ErrInvalidInfraOutage       = errors.Register(ModuleName, 1167, "ERR_INVALID_INFRA_OUTAGE")
	ErrInvalidAuditConclusion   = errors.Register(ModuleName, 1168, "ERR_INVALID_AUDIT_CONCLUSION")
	ErrInvalidBillingCheck      = errors.Register(ModuleName, 1169, "ERR_INVALID_BILLING_CHECK")
	ErrV1AuditNotWired          = errors.Register(ModuleName, 1170, "ERR_V1_AUDIT_NOT_WIRED")
	ErrInvalidQuarantineRetry   = errors.Register(ModuleName, 1171, "ERR_INVALID_QUARANTINE_RETRY")
)
