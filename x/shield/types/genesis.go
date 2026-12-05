package types

import shared "github.com/TrueOpen/node/x/shared/types"

// DefaultTreeState returns an initialized empty depth-32 Poseidon Merkle tree frontier.
func DefaultTreeState() ShieldTreeState {
	zeros := ZeroHashes()
	filled := make([][]byte, MerkleTreeDepth)
	for d := uint32(0); d < MerkleTreeDepth; d++ {
		filled[d] = append([]byte(nil), zeros[d][:]...)
	}
	return ShieldTreeState{
		Depth:                  MerkleTreeDepth,
		NextLeafIndex:          0,
		CurrentRoot:            append([]byte(nil), zeros[MerkleTreeDepth][:]...),
		FilledSubtrees:         filled,
		ReservedCloseLeafSlots: 0,
	}
}

// DefaultGenesis returns a valid fresh genesis state for x/shield.
func DefaultGenesis() *GenesisState {
	return &GenesisState{
		Params:              DefaultParams(),
		ParamsMeta:          ShieldParamsMetaState{},
		Tree:                DefaultTreeState(),
		Notes:               []ShieldNoteLeafV1{},
		RootHistory:         []ShieldRootHistoryEntryV1{},
		Nullifiers:          []ShieldNullifierEntryV1{},
		Circuits:            []ShieldCircuitRecordV1{},
		DepositorTotals:     []ShieldDepositorTotalV1{},
		PendingRefunds:      []ShieldPendingRefundV1{},
		NextPendingRefundId: 1,
		PoolBalanceTotal:    shared.NewAmount(0),
		ParamsHistory:       []ShieldParamsHistoryState{},
		SessionRefundStates: []ShieldSessionRefundStateV1{},
	}
}
