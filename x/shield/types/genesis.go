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

// IsActiveWithdrawalCircuit reports whether rec is an ACTIVE circuit capable of
// verifying shielded pool withdrawals (WITHDRAW or UNIVERSAL_JOIN_SPLIT),
// optionally requiring currentHeight >= rec.ActivatedHeight.
func IsActiveWithdrawalCircuit(rec ShieldCircuitRecordV1, currentHeight uint64, enforceHeight bool) bool {
	if rec.Status != ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE {
		return false
	}
	if rec.Kind != ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW &&
		rec.Kind != ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT {
		return false
	}
	if enforceHeight && currentHeight < rec.ActivatedHeight {
		return false
	}
	return true
}

// ValidateGenesisOperationalSafety checks that an unpaused x/shield genesis
// state includes at least one active withdrawal-capable circuit. Genesis
// tooling can run this helper without modifying DefaultParams() or historical
// InitGenesis behavior.
func ValidateGenesisOperationalSafety(gs GenesisState) error {
	if gs.Params.ShieldPaused {
		return nil
	}
	for _, rec := range gs.Circuits {
		if IsActiveWithdrawalCircuit(rec, 0, false) {
			return nil
		}
	}
	return ErrCircuitNotActive.Wrap("unpaused shield genesis requires at least one active withdrawal-capable circuit; set shield_paused=true or register an active circuit")
}
