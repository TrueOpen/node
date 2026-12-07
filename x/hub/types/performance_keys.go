package types

import (
	"cosmossdk.io/collections"

	shared "github.com/TrueOpen/node/x/shared/types"
)

var (
	PerformanceCounterKey      = MustVersionedStorePrefix("performance_counter", CurrentStoreSchemaVersion)
	PerformanceOperatorKey     = MustVersionedStorePrefix("performance_operator", CurrentStoreSchemaVersion)
	PerformanceBucketTotalsKey = MustVersionedStorePrefix("performance_bucket_totals", CurrentStoreSchemaVersion)
	PerformanceBuildBucketKey  = MustVersionedStorePrefix("performance_build_bucket", CurrentStoreSchemaVersion)
	PerformanceDayBaseKey      = MustVersionedStorePrefix("performance_day_base", CurrentStoreSchemaVersion)
	PenaltyStateKey            = MustVersionedStorePrefix("penalty_state", CurrentStoreSchemaVersion)
	JailMigrationCursorKey     = MustVersionedStorePrefix("jail_migration_cursor", CurrentStoreSchemaVersion)
	// JailEscalationHeightKey holds, per operator, the height of the last fault
	// that raised its jail (fault_runtime.go, jailEpisodeCovers).
	JailEscalationHeightKey = MustVersionedStorePrefix("jail_escalation_height", CurrentStoreSchemaVersion)

	CandidateSlotUnstakedCountKey      = MustVersionedStorePrefix("candidate_slot_unstaked_count", CurrentStoreSchemaVersion)
	CandidateSlotStakedByBondKey       = MustVersionedStorePrefix("candidate_slot_staked_by_bond", CurrentStoreSchemaVersion)
	CandidateSlotUnstakedBySeqKey      = MustVersionedStorePrefix("candidate_slot_unstaked_by_seq", CurrentStoreSchemaVersion)
	CandidateSlotWaitlistKey           = MustVersionedStorePrefix("candidate_slot_waitlist", CurrentStoreSchemaVersion)
	CandidateSlotWaitlistByOperatorKey = MustVersionedStorePrefix("candidate_slot_waitlist_by_operator", CurrentStoreSchemaVersion)
	CandidateSlotSeqKey                = MustVersionedStorePrefix("candidate_slot_seq", CurrentStoreSchemaVersion)
	UnstakedIdleIndexKey               = MustVersionedStorePrefix("unstaked_idle_index", CurrentStoreSchemaVersion)
	CandidateSlotUnstakedSeqKey        = MustVersionedStorePrefix("candidate_slot_unstaked_seq_by_operator", CurrentStoreSchemaVersion)
	CandidateSlotFreeIndexKey          = MustVersionedStorePrefix("candidate_slot_free", CurrentStoreSchemaVersion)
	CandidateSlotIdleCursorKey         = MustVersionedStorePrefix("candidate_slot_idle_cursor", CurrentStoreSchemaVersion)
)

// PerformanceCounterKeyTriple is (operator_address, bucket_id, duty).
type PerformanceCounterKeyTriple = collections.Triple[string, shared.Hash32Key, int32]

func NewPerformanceCounterKey(operator string, bucketID []byte, duty shared.Duty) PerformanceCounterKeyTriple {
	return collections.Join3(operator, shared.Hash32Key(bucketID), int32(duty))
}

// PerformanceBucketKeyPair is (bucket_id, duty).
type PerformanceBucketKeyPair = collections.Pair[shared.Hash32Key, int32]

func NewPerformanceBucketKey(bucketID []byte, duty shared.Duty) PerformanceBucketKeyPair {
	return collections.Join(shared.Hash32Key(bucketID), int32(duty))
}

// PerformanceBuildBucketKeyTriple is (target_epoch, bucket_id, duty).
type PerformanceBuildBucketKeyTriple = collections.Triple[uint64, shared.Hash32Key, int32]

func NewPerformanceBuildBucketKey(epoch uint64, bucketID []byte, duty shared.Duty) PerformanceBuildBucketKeyTriple {
	return collections.Join3(epoch, shared.Hash32Key(bucketID), int32(duty))
}

// PenaltyStateKeyPair is (operator_address, duty).
type PenaltyStateKeyPair = collections.Pair[string, int32]

func NewPenaltyStateKey(operator string, duty shared.Duty) PenaltyStateKeyPair {
	return collections.Join(operator, int32(duty))
}

// CandidateSlotRankKeyPair orders a slot index by a big-endian rank and then
// the operator: bond for StakedByBond, allocation sequence for UnstakedBySeq,
// last active height for UnstakedIdle.
type CandidateSlotRankKeyPair = collections.Pair[uint64, string]

// CandidateSlotWaitlistKeyTriple is (class, rank_key, operator_address).
type CandidateSlotWaitlistKeyTriple = collections.Triple[uint32, uint64, string]

func NewCandidateSlotWaitlistKey(entry CandidateSlotWaitlistState) CandidateSlotWaitlistKeyTriple {
	return collections.Join3(entry.Class, entry.RankKey, entry.OperatorAddress)
}

const (
	// CandidateSlotClassBonded ranks waiting nodes by bond, highest first.
	CandidateSlotClassBonded = uint32(0)
	// CandidateSlotClassUnbonded ranks waiting nodes by enqueue order.
	CandidateSlotClassUnbonded = uint32(1)
)
