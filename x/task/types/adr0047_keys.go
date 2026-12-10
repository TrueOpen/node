package types

import "cosmossdk.io/collections"

var (
	// ADR-0047 v4.0 3,000-GPU scale-out state prefixes.
	SubLeaseAllocationKey        = MustVersionedStorePrefix("adr0047_sublease_alloc", CurrentStoreSchemaVersion)
	SubLeaseSeqCursorKey         = MustVersionedStorePrefix("adr0047_sublease_seq", CurrentStoreSchemaVersion)
	PreDispatchTicketClaimKey    = MustVersionedStorePrefix("adr0047_predispatch_claim", CurrentStoreSchemaVersion)
	PreDispatchTicketSeqKey      = MustVersionedStorePrefix("adr0047_predispatch_seq", CurrentStoreSchemaVersion)
	VoucherChannelCursorKey      = MustVersionedStorePrefix("adr0047_voucher_cursor", CurrentStoreSchemaVersion)
	WorkerEpochAuditKey          = MustVersionedStorePrefix("adr0047_worker_epoch_audit", CurrentStoreSchemaVersion)
	WorkerLateGraceUsedKey       = MustVersionedStorePrefix("adr0047_worker_late_grace", CurrentStoreSchemaVersion)
	ShardMicrobatchCursorKey     = MustVersionedStorePrefix("adr0047_shard_mb_cursor", CurrentStoreSchemaVersion)
	GlobalMicrobatchCursorKey    = MustVersionedStorePrefix("adr0047_global_mb_cursor", CurrentStoreSchemaVersion)
	PrevBlockTimestampMsKey      = MustVersionedStorePrefix("adr0047_prev_block_unix_ms", CurrentStoreSchemaVersion)
	BlockTimestampHorizonKey     = MustVersionedStorePrefix("adr0047_block_ts_horizon", CurrentStoreSchemaVersion)
	WorkerEpochAuditDueIndexKey  = MustVersionedStorePrefix("adr0047_worker_epoch_due", CurrentStoreSchemaVersion)
	FivePartySegmentAuditKey     = MustVersionedStorePrefix("adr0047_five_party_audit", CurrentStoreSchemaVersion)
)

type (
	// SubLeaseAllocKey = (session_id, cert_digest).
	SubLeaseAllocKey = collections.Pair[Hash32Key, Hash32Key]
	// PreDispatchSeqKey = (sub_lease_digest, worker_addr, ticket_seq).
	PreDispatchSeqKey = collections.Triple[Hash32Key, AddrKey, uint64]
	// VoucherChannelKey = (sub_lease_digest, worker_addr, epoch).
	VoucherChannelKey = collections.Triple[Hash32Key, AddrKey, uint64]
	// WorkerEpochKey = (worker_addr, epoch).
	WorkerEpochKey = collections.Pair[AddrKey, uint64]
	// WorkerEpochDueKey = (due_height, worker_addr, epoch).
	WorkerEpochDueKey = collections.Triple[uint64, AddrKey, uint64]
	// SegmentAuditKey = (task_id, segment_digest).
	SegmentAuditKey = collections.Pair[Hash32Key, Hash32Key]
)
