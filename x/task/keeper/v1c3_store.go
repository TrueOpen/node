package keeper

import (
	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/codec"

	"github.com/TrueOpen/node/x/task/types"
)

// v1C3Stores are the stores of C3: the Verifier panel of a sampled task, the
// reference group and the Verifier faults. All of them are empty on a chain
// that never enabled the V1 protocol.
type v1C3Stores struct {
	// Panel is the panel of a sampled task; PanelDue indexes its
	// next_due_height; AssignQueue holds the sampled tasks whose panel is
	// drawn in a later block (sampled_height, task).
	Panel       collections.Map[types.TaskKey, types.V1PanelAssignmentState]
	PanelDue    collections.KeySet[types.DeadlineIndexKey]
	AssignQueue collections.KeySet[types.DeadlineIndexKey]
	// Vote is one seat (task, verifier). Inflight counts a Verifier's seats
	// that hold an in-flight slot; VerifierTaskIdx lists a Verifier's seats on
	// panels not concluded, and (CHAINFIX1) the panels on which it stands as a
	// substitute not yet woken or passed over. Both are rebuilt from Vote and
	// Panel at genesis.
	Vote            collections.Map[collections.Pair[types.Hash32Key, types.AddrKey], types.V1PanelVoteState]
	Inflight        collections.Map[types.AddrKey, uint64]
	VerifierTaskIdx collections.KeySet[collections.Pair[types.AddrKey, types.Hash32Key]]
	// Backlog is the reference backlog and dispatch pause of (model, SHA-256
	// of the environment class).
	Backlog collections.Map[collections.Pair[types.Hash32Key, types.Hash32Key], types.ModelEnvVerifyBacklogState]
	// Standing is a Verifier's fault ledger.
	Standing collections.Map[types.AddrKey, types.V1VerifierStandingState]
	// Penalty is a Verifier slash waiting out the publication window;
	// PenaltyDue indexes (execute_at_height, penalty_id) and
	// VerifierPenaltyIdx (verifier, penalty_id).
	Penalty            collections.Map[uint64, types.V1VerifierPendingPenaltyState]
	PenaltyDue         collections.KeySet[collections.Pair[uint64, uint64]]
	VerifierPenaltyIdx collections.KeySet[collections.Pair[types.AddrKey, uint64]]
	Seq                collections.Item[types.V1PanelSeqState]
	// Reference is the reference Verifier registry; ExemptValidator the
	// operator's own validators; EnvClass the environment class an operator
	// declared, and EnvPool its (SHA-256(env), operator) index.
	Reference       collections.Map[types.AddrKey, types.ReferenceVerifierState]
	ExemptValidator collections.Map[string, types.ExemptValidatorState]
	EnvClass        collections.Map[types.AddrKey, types.OperatorEnvClassState]
	EnvPool         collections.KeySet[collections.Pair[types.Hash32Key, types.AddrKey]]
	// TaskEnv is what a V1 task's panel draw uses of its Worker, frozen when
	// the dispatch record was admitted (S1, H2).
	TaskEnv collections.Map[types.TaskKey, types.V1TaskEnvClassState]
	// PoolSnapshot is the independent Verifier pool of (model, SHA-256 of the
	// environment class) at a height (H2).
	PoolSnapshot collections.Map[collections.Triple[types.Hash32Key, types.Hash32Key, uint64], types.V1PoolSnapshotState]
}

func newV1C3Stores(sb *collections.SchemaBuilder, cdc codec.Codec) v1C3Stores {
	heightTask := collections.PairKeyCodec(collections.Uint64Key, types.Hash32KeyCodec)
	return v1C3Stores{
		Panel:              collections.NewMap(sb, types.V1C3PanelKey, "v1_panel_assign", types.Hash32KeyCodec, codec.CollValue[types.V1PanelAssignmentState](cdc)),
		PanelDue:           collections.NewKeySet(sb, types.V1C3PanelDueKey, "v1_panel_due", heightTask),
		AssignQueue:        collections.NewKeySet(sb, types.V1C3AssignQueueKey, "v1_panel_assign_queue", heightTask),
		Vote:               collections.NewMap(sb, types.V1C3VoteKey, "v1_panel_vote", collections.PairKeyCodec(types.Hash32KeyCodec, types.AddrKeyCodec), codec.CollValue[types.V1PanelVoteState](cdc)),
		Inflight:           collections.NewMap(sb, types.V1C3InflightKey, "verifier_inflight_cnt", types.AddrKeyCodec, collections.Uint64Value),
		VerifierTaskIdx:    collections.NewKeySet(sb, types.V1C3VerifierTaskIdxKey, "v1_verifier_task_idx", collections.PairKeyCodec(types.AddrKeyCodec, types.Hash32KeyCodec)),
		Backlog:            collections.NewMap(sb, types.V1C3BacklogKey, "model_env_backlog", collections.PairKeyCodec(types.Hash32KeyCodec, types.Hash32KeyCodec), codec.CollValue[types.ModelEnvVerifyBacklogState](cdc)),
		Standing:           collections.NewMap(sb, types.V1C3StandingKey, "v1_verifier_standing", types.AddrKeyCodec, codec.CollValue[types.V1VerifierStandingState](cdc)),
		Penalty:            collections.NewMap(sb, types.V1C3PenaltyKey, "v1_verifier_pending_penalty", collections.Uint64Key, codec.CollValue[types.V1VerifierPendingPenaltyState](cdc)),
		PenaltyDue:         collections.NewKeySet(sb, types.V1C3PenaltyDueKey, "v1_verifier_pending_penalty_due", collections.PairKeyCodec(collections.Uint64Key, collections.Uint64Key)),
		VerifierPenaltyIdx: collections.NewKeySet(sb, types.V1C3VerifierPenaltyIdxKey, "v1_verifier_penalty_idx", collections.PairKeyCodec(types.AddrKeyCodec, collections.Uint64Key)),
		Seq:                collections.NewItem(sb, types.V1C3SeqKey, "v1_panel_seq", codec.CollValue[types.V1PanelSeqState](cdc)),
		Reference:          collections.NewMap(sb, types.V1C3ReferenceKey, "reference_verifier", types.AddrKeyCodec, codec.CollValue[types.ReferenceVerifierState](cdc)),
		ExemptValidator:    collections.NewMap(sb, types.V1C3ExemptValidatorKey, "exempt_validator", collections.StringKey, codec.CollValue[types.ExemptValidatorState](cdc)),
		EnvClass:           collections.NewMap(sb, types.V1C3EnvClassKey, "v1_operator_env_class", types.AddrKeyCodec, codec.CollValue[types.OperatorEnvClassState](cdc)),
		EnvPool:            collections.NewKeySet(sb, types.V1C3EnvPoolKey, "v1_env_verifier_pool", collections.PairKeyCodec(types.Hash32KeyCodec, types.AddrKeyCodec)),
		TaskEnv:            collections.NewMap(sb, types.V1C3TaskEnvKey, "v1_task_env_class", types.Hash32KeyCodec, codec.CollValue[types.V1TaskEnvClassState](cdc)),
		PoolSnapshot: collections.NewMap(sb, types.V1C3PoolSnapshotKey, "v1_pool_snapshot",
			collections.TripleKeyCodec(types.Hash32KeyCodec, types.Hash32KeyCodec, collections.Uint64Key), codec.CollValue[types.V1PoolSnapshotState](cdc)),
	}
}
