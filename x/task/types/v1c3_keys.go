package types

import (
	"crypto/sha256"

	"cosmossdk.io/errors"
)

// V1 protocol, C3 store prefixes. Every store below stays empty on a chain
// that never enabled the V1 protocol (the three registries are written only
// by their own messages, which the V1 switch gates).
var (
	V1C3PanelKey              = MustVersionedStorePrefix("v1_panel_assign", CurrentStoreSchemaVersion)
	V1C3PanelDueKey           = MustVersionedStorePrefix("v1_panel_due", CurrentStoreSchemaVersion)
	V1C3AssignQueueKey        = MustVersionedStorePrefix("v1_panel_assign_queue", CurrentStoreSchemaVersion)
	V1C3VoteKey               = MustVersionedStorePrefix("v1_panel_vote", CurrentStoreSchemaVersion)
	V1C3InflightKey           = MustVersionedStorePrefix("verifier_inflight_cnt", CurrentStoreSchemaVersion)
	V1C3VerifierTaskIdxKey    = MustVersionedStorePrefix("v1_verifier_task_idx", CurrentStoreSchemaVersion)
	V1C3BacklogKey            = MustVersionedStorePrefix("model_env_backlog", CurrentStoreSchemaVersion)
	V1C3StandingKey           = MustVersionedStorePrefix("v1_verifier_standing", CurrentStoreSchemaVersion)
	V1C3PenaltyKey            = MustVersionedStorePrefix("v1_verifier_pending_penalty", CurrentStoreSchemaVersion)
	V1C3PenaltyDueKey         = MustVersionedStorePrefix("v1_verifier_pending_penalty_due", CurrentStoreSchemaVersion)
	V1C3VerifierPenaltyIdxKey = MustVersionedStorePrefix("v1_verifier_penalty_idx", CurrentStoreSchemaVersion)
	V1C3SeqKey                = MustVersionedStorePrefix("v1_panel_seq", CurrentStoreSchemaVersion)
	V1C3ReferenceKey          = MustVersionedStorePrefix("reference_verifier", CurrentStoreSchemaVersion)
	V1C3ExemptValidatorKey    = MustVersionedStorePrefix("exempt_validator", CurrentStoreSchemaVersion)
	V1C3EnvClassKey           = MustVersionedStorePrefix("v1_operator_env_class", CurrentStoreSchemaVersion)
	V1C3EnvPoolKey            = MustVersionedStorePrefix("v1_env_verifier_pool", CurrentStoreSchemaVersion)
	V1C3TaskEnvKey            = MustVersionedStorePrefix("v1_task_env_class", CurrentStoreSchemaVersion)
	V1C3PoolSnapshotKey       = MustVersionedStorePrefix("v1_pool_snapshot", CurrentStoreSchemaVersion)
)

// Plain SHA-256 draw prefixes (not framed digests; see the note of
// TRUEOPEN_V1_PANEL_RESULT_V1 in the domain registry).
const (
	V1EntityDrawPrefix    = "TRUEOPEN_V1_ENTITY_DRAW_V1"
	V1EntityNodePrefix    = "TRUEOPEN_V1_ENTITY_NODE_V1"
	V1ReferenceDrawPrefix = "TRUEOPEN_V1_REFERENCE_DRAW_V1"
	V1EntityIDPrefix      = "TRUEOPEN_V1_ENTITY_V1"
	// V1PanelResultDomain binds a V1 panel reveal into verifier_value_root.
	V1PanelResultDomain = "TRUEOPEN_V1_PANEL_RESULT_V1"
	// V1VerifierPenaltySourceDomain names the slash summary source of a
	// Verifier penalty: SHA-256(domain || chain_id || uint64_be(penalty_id)).
	V1VerifierPenaltySourceDomain = "TRUEOPEN_V1_VERIFIER_PENALTY_SOURCE_V1"
	// ResultReceiptSchemaVersionV1Panel is the ResultReceiptV3 schema of a
	// V1 panel reveal.
	ResultReceiptSchemaVersionV1Panel = uint32(4)
)

// V1EnvClassHash is the store key of an environment class.
func V1EnvClassHash(envClassID string) []byte {
	sum := sha256.Sum256([]byte(envClassID))
	return sum[:]
}

var (
	ErrInvalidV1PanelVote        = errors.Register(ModuleName, 1210, "ERR_INVALID_V1_PANEL_VOTE")
	ErrInvalidReferenceVerdict   = errors.Register(ModuleName, 1211, "ERR_INVALID_REFERENCE_VERDICT")
	ErrInvalidV1PanelRegistry    = errors.Register(ModuleName, 1212, "ERR_INVALID_V1_PANEL_REGISTRY")
	ErrV1VerifierHandraiseClosed = errors.Register(ModuleName, 1213, "ERR_V1_VERIFIER_HANDRAISE_CLOSED")
)
