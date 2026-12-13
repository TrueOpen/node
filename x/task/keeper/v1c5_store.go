package keeper

import (
	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/codec"

	"github.com/TrueOpen/node/x/task/types"
)

// v1C5Stores are the stores of C5: the probe refusal ledger and the probe
// root holds. All of them are empty on a chain that never enabled the V1
// protocol.
type v1C5Stores struct {
	// ProbeRefusal is a Worker's rolling ledger of refused probe orders.
	ProbeRefusal collections.Map[types.AddrKey, types.MinerProbeRefusalState]
	// ProbeRootHold keeps the probe roots covering one issue-height bucket
	// until its hold_until_height; ProbeRootHoldDue indexes
	// (hold_until_height, bucket).
	ProbeRootHold    collections.Map[uint64, types.ProbeRootHoldState]
	ProbeRootHoldDue collections.KeySet[collections.Pair[uint64, uint64]]
	// RootRetentionFloor is the smallest prune_height - valid_until_height a
	// probe root was committed with; it never rises.
	RootRetentionFloor collections.Item[uint64]
}

func newV1C5Stores(sb *collections.SchemaBuilder, cdc codec.Codec) v1C5Stores {
	return v1C5Stores{
		ProbeRefusal:       collections.NewMap(sb, types.V1C5ProbeRefusalKey, "v1_miner_probe_refusal", types.AddrKeyCodec, codec.CollValue[types.MinerProbeRefusalState](cdc)),
		ProbeRootHold:      collections.NewMap(sb, types.V1C5ProbeRootHoldKey, "v1_probe_root_hold", collections.Uint64Key, codec.CollValue[types.ProbeRootHoldState](cdc)),
		ProbeRootHoldDue:   collections.NewKeySet(sb, types.V1C5ProbeRootHoldDueKey, "v1_probe_root_hold_due", collections.PairKeyCodec(collections.Uint64Key, collections.Uint64Key)),
		RootRetentionFloor: collections.NewItem(sb, types.V1C5ProbeRootRetentionFloorKey, "v1_probe_root_retention_floor", collections.Uint64Value),
	}
}
