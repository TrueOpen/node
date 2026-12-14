package types

import (
	"cosmossdk.io/errors"
)

// V1 protocol, C5 store prefixes. Every store below stays empty on a chain
// that never enabled the V1 protocol.
var (
	V1C5ProbeRefusalKey     = MustVersionedStorePrefix("miner_probe_refusal", CurrentStoreSchemaVersion)
	V1C5ProbeRootHoldKey    = MustVersionedStorePrefix("probe_root_hold", CurrentStoreSchemaVersion)
	V1C5ProbeRootHoldDueKey = MustVersionedStorePrefix("probe_root_hold_due", CurrentStoreSchemaVersion)
	// V1C5ProbeRootRetentionFloorKey is the smallest retention a probe root
	// was committed with.
	V1C5ProbeRootRetentionFloorKey = MustVersionedStorePrefix("probe_root_retention_floor", CurrentStoreSchemaVersion)
)

const (
	// V1ProbeBatchSetDomain is the leaf_set_root of MsgDeclareProbeBatch. The
	// chain stores the digest and never recomputes it; the name is here for
	// the cross-language vector test.
	V1ProbeBatchSetDomain = "TRUEOPEN_PROBE_BATCH_SET_V1"
	// V1EmptyProbeRootTag prefixes the blinded empty root of a slot with no
	// probe: SHA-256(tag || chain_id || uint64_be(slot) || nonce_32).
	V1EmptyProbeRootTag = "TRUEOPEN_EMPTY_PROBE_ROOT_V1"

	// V1ProbeRefusalEntriesMax bounds one Worker's refusal ledger. Beyond it
	// the oldest entry is dropped (it can only make the Worker's count lower).
	V1ProbeRefusalEntriesMax = 64
	// V1ProbeRefusalSlashesPerWindow caps the refusal slashes of one Worker
	// inside probe_refusal_window_blocks (3 x anchor_timeout_slash_bps, 15% at
	// the recommended 5%); later refusals in the window pause its dispatch
	// instead (C5 code audit round 2, N2).
	V1ProbeRefusalSlashesPerWindow = uint32(3)
	// V1ProbeRootHoldBucketBlocks is the issue-height bucket of a probe root
	// hold. A root covering [committed, valid_until] looks at
	// (valid_until - committed) / bucket + 2 buckets at most.
	V1ProbeRootHoldBucketBlocks = uint64(4096)
)

var (
	ErrInvalidProbeRefusal = errors.Register(ModuleName, 1220, "ERR_INVALID_PROBE_REFUSAL")
)
