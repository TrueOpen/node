package keeper

import (
	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/codec"

	"github.com/TrueOpen/node/x/task/types"
)

// v1PBStores are the stores of the V1 off-chain wiring, package B (chain
// part). All of them are empty on a chain that never enabled the V1 protocol.
type v1PBStores struct {
	// DataUnavailable is one MsgReportDataUnavailable on a V1 task, keyed by
	// (task, reporter operator, stage). The rows of a task are deleted when
	// its audit closes (at most V1MaxDataUnavailableReportsPerTask).
	DataUnavailable collections.Map[collections.Triple[types.Hash32Key, types.AddrKey, uint32], types.V1DataUnavailableReportState]
	// OutageDecl is one declarer's manual outage; OutageDeclDue indexes
	// (expires_height, declarer). The rows never outnumber the active
	// BuilderSet at the last declaration plus x/gov.
	OutageDecl    collections.Map[types.AddrKey, types.V1ManualOutageDeclarationState]
	OutageDeclDue collections.KeySet[collections.Pair[uint64, types.AddrKey]]
	// HolderStats counts a holding Task Builder's false-report rulings and
	// the reports it left unruled (one row per Task Builder that held a
	// disputed material).
	HolderStats collections.Map[types.AddrKey, types.V1HolderDisputeStatsState]
}

func newV1PBStores(sb *collections.SchemaBuilder, cdc codec.Codec) v1PBStores {
	return v1PBStores{
		DataUnavailable: collections.NewMap(sb, types.V1PBDataUnavailableKey, "v1_data_unavailable_report",
			collections.TripleKeyCodec(types.Hash32KeyCodec, types.AddrKeyCodec, collections.Uint32Key),
			codec.CollValue[types.V1DataUnavailableReportState](cdc)),
		OutageDecl: collections.NewMap(sb, types.V1PBOutageDeclarationKey, "v1_manual_outage_decl", types.AddrKeyCodec,
			codec.CollValue[types.V1ManualOutageDeclarationState](cdc)),
		OutageDeclDue: collections.NewKeySet(sb, types.V1PBOutageDeclarationDueKey, "v1_manual_outage_decl_due",
			collections.PairKeyCodec(collections.Uint64Key, types.AddrKeyCodec)),
		HolderStats: collections.NewMap(sb, types.V1PBHolderStatsKey, "v1_material_holder_stats", types.AddrKeyCodec,
			codec.CollValue[types.V1HolderDisputeStatsState](cdc)),
	}
}
