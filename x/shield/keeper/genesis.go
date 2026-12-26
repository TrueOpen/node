package keeper

import (
	"bytes"
	"context"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
)

// ValidateGenesis validates a GenesisState independently of store access.
func (k Keeper) ValidateGenesis(gs types.GenesisState) error {
	if err := types.ValidateShieldParams(gs.Params); err != nil {
		return fmt.Errorf("invalid shield genesis params: %w", err)
	}
	if gs.Tree.Depth != types.MerkleTreeDepth {
		return fmt.Errorf("shield genesis tree depth %d != %d", gs.Tree.Depth, types.MerkleTreeDepth)
	}
	if len(gs.Tree.FilledSubtrees) != int(types.MerkleTreeDepth) {
		return fmt.Errorf("shield genesis filled_subtrees length %d != %d", len(gs.Tree.FilledSubtrees), types.MerkleTreeDepth)
	}
	if _, err := types.ValidateCanonicalFrBytes(gs.Tree.CurrentRoot); err != nil {
		return fmt.Errorf("shield genesis current_root: %w", err)
	}
	if uint64(len(gs.Notes)) != gs.Tree.NextLeafIndex {
		return fmt.Errorf("shield genesis notes count %d != next_leaf_index %d", len(gs.Notes), gs.Tree.NextLeafIndex)
	}

	// Recompute depth-32 Merkle frontier & root from notes to verify exact integrity.
	zeros := types.ZeroHashes()
	filled := make([][]byte, types.MerkleTreeDepth)
	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		filled[d] = append([]byte(nil), zeros[d][:]...)
	}
	currentRoot := append([]byte(nil), zeros[types.MerkleTreeDepth][:]...)
	prefixRoots := make([][]byte, len(gs.Notes))
	for i, leaf := range gs.Notes {
		if leaf.LeafIndex != uint64(i) {
			return fmt.Errorf("shield genesis notes[%d] leaf_index %d out of order", i, leaf.LeafIndex)
		}
		if _, err := types.ValidateCanonicalFrBytes(leaf.NoteCommitment); err != nil || types.IsZero32(leaf.NoteCommitment) {
			return fmt.Errorf("shield genesis notes[%d] invalid commitment", i)
		}
		if prov := leaf.GetRefundProvenance(); prov != nil {
			if len(prov.SessionId) != types.Hash32Len || prov.PayoutSeq == 0 {
				return fmt.Errorf("shield genesis notes[%d] invalid refund_provenance", i)
			}
		}
		cur := append([]byte(nil), leaf.NoteCommitment...)
		curIdx := uint64(i)
		var err error
		for d := uint32(0); d < types.MerkleTreeDepth; d++ {
			if curIdx&1 == 0 {
				filled[d] = append([]byte(nil), cur...)
				cur, err = types.Poseidon2Bytes(cur, zeros[d][:])
			} else {
				cur, err = types.Poseidon2Bytes(filled[d], cur)
			}
			if err != nil {
				return fmt.Errorf("shield genesis merkle recompute leaf %d: %w", i, err)
			}
			curIdx >>= 1
		}
		currentRoot = cur
		prefixRoots[i] = cur
	}
	if !bytes.Equal(currentRoot, gs.Tree.CurrentRoot) {
		return fmt.Errorf("shield genesis current_root disagrees with recomputed tree root")
	}
	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		if !bytes.Equal(filled[d], gs.Tree.FilledSubtrees[d]) {
			return fmt.Errorf("shield genesis filled_subtrees[%d] disagrees with recomputed frontier", d)
		}
	}

	seenRoots := make(map[string]struct{}, len(gs.RootHistory))
	for i, entry := range gs.RootHistory {
		if _, err := types.ValidateCanonicalFrBytes(entry.Root); err != nil || types.IsZero32(entry.Root) {
			return fmt.Errorf("shield genesis root_history[%d]: invalid root", i)
		}
		if entry.LeafCount == 0 || entry.LeafCount > gs.Tree.NextLeafIndex {
			return fmt.Errorf("shield genesis root_history[%d] leaf_count %d out of range [1,%d]", i, entry.LeafCount, gs.Tree.NextLeafIndex)
		}
		if !bytes.Equal(entry.Root, prefixRoots[entry.LeafCount-1]) {
			return fmt.Errorf("shield genesis root_history[%d] root disagrees with recomputed prefix root at leaf_count %d", i, entry.LeafCount)
		}
		key := string(entry.Root)
		if _, dup := seenRoots[key]; dup {
			return fmt.Errorf("shield genesis duplicate root_history entry at %d", i)
		}
		seenRoots[key] = struct{}{}
	}
	if gs.Tree.NextLeafIndex > 0 {
		if _, ok := seenRoots[string(gs.Tree.CurrentRoot)]; !ok {
			return fmt.Errorf("shield genesis current_root missing from root_history")
		}
	}

	seenParamVersions := make(map[uint64]types.ShieldParamsHistoryState, len(gs.ParamsHistory))
	for i, h := range gs.ParamsHistory {
		if h.ParamsVersion == 0 {
			return fmt.Errorf("shield genesis params_history[%d] params_version must be positive", i)
		}
		if _, dup := seenParamVersions[h.ParamsVersion]; dup {
			return fmt.Errorf("shield genesis duplicate params_history version %d", h.ParamsVersion)
		}
		if err := types.ValidateShieldParams(h.Params); err != nil {
			return fmt.Errorf("shield genesis params_history[%d] invalid params: %w", i, err)
		}
		if len(h.ParamsHash) != types.Hash32Len {
			return fmt.Errorf("shield genesis params_history[%d] invalid params_hash length", i)
		}
		seenParamVersions[h.ParamsVersion] = h
	}
	if gs.ParamsMeta.ParamsVersion > 0 && len(gs.ParamsHistory) > 0 {
		curHist, ok := seenParamVersions[gs.ParamsMeta.ParamsVersion]
		if !ok {
			return fmt.Errorf("shield genesis params_history missing active version %d", gs.ParamsMeta.ParamsVersion)
		}
		if !curHist.Params.Equal(gs.Params) || !bytes.Equal(curHist.ParamsHash, gs.ParamsMeta.ParamsHash) {
			return fmt.Errorf("shield genesis params_history[%d] disagrees with active params or params_meta", gs.ParamsMeta.ParamsVersion)
		}
	}

	seenNfs := make(map[string]struct{}, len(gs.Nullifiers))
	for i, nf := range gs.Nullifiers {
		if _, err := types.ValidateCanonicalFrBytes(nf.Nullifier); err != nil {
			return fmt.Errorf("shield genesis nullifiers[%d]: %w", i, err)
		}
		key := string(nf.Nullifier)
		if _, dup := seenNfs[key]; dup {
			return fmt.Errorf("shield genesis duplicate nullifier at %d", i)
		}
		seenNfs[key] = struct{}{}
	}

	seenCircuits := make(map[uint32]struct{}, len(gs.Circuits))
	for i, rec := range gs.Circuits {
		if _, err := types.ValidateCircuitRecord(rec); err != nil {
			return fmt.Errorf("shield genesis circuits[%d]: %w", i, err)
		}
		if _, dup := seenCircuits[rec.CircuitVersion]; dup {
			return fmt.Errorf("shield genesis duplicate circuit_version %d", rec.CircuitVersion)
		}
		seenCircuits[rec.CircuitVersion] = struct{}{}
	}

	seenDeps := make(map[string]struct{}, len(gs.DepositorTotals))
	for i, dep := range gs.DepositorTotals {
		bz, _, err := k.canonicalAddress("depositor_totals.depositor_address", dep.DepositorAddress)
		if err != nil {
			return fmt.Errorf("shield genesis depositor_totals[%d]: %w", i, err)
		}
		if _, err := shared.ParseAmount(dep.TotalDeposited); err != nil {
			return fmt.Errorf("shield genesis depositor_totals[%d] total_deposited: %w", i, err)
		}
		key := string(bz)
		if _, dup := seenDeps[key]; dup {
			return fmt.Errorf("shield genesis duplicate depositor_totals entry at %d", i)
		}
		seenDeps[key] = struct{}{}
	}

	if len(gs.PendingRefunds) > 0 && gs.NextPendingRefundId == 0 {
		return fmt.Errorf("shield genesis next_pending_refund_id must be positive when pending_refunds is non-empty")
	}
	seenPending := make(map[uint64]struct{}, len(gs.PendingRefunds))
	var pendingSum uint64
	for i, pr := range gs.PendingRefunds {
		if pr.QueueId == 0 {
			return fmt.Errorf("shield genesis pending_refunds[%d] queue_id must be positive", i)
		}
		if pr.QueueId >= gs.NextPendingRefundId {
			return fmt.Errorf("shield genesis pending_refunds[%d] queue_id %d >= next_pending_refund_id %d", i, pr.QueueId, gs.NextPendingRefundId)
		}
		if len(pr.SessionId) != types.Hash32Len || pr.PayoutSeq == 0 {
			return fmt.Errorf("shield genesis pending_refunds[%d] invalid session_id or payout_seq", i)
		}
		if _, err := types.ValidateCanonicalFrBytes(pr.RefundOwnerBinding); err != nil || types.IsZero32(pr.RefundOwnerBinding) {
			return fmt.Errorf("shield genesis pending_refunds[%d] invalid refund_owner_binding", i)
		}
		amt, err := shared.ParseAmount(pr.Amount)
		if err != nil || amt == 0 {
			return fmt.Errorf("shield genesis pending_refunds[%d] amount must be positive", i)
		}
		if _, dup := seenPending[pr.QueueId]; dup {
			return fmt.Errorf("shield genesis duplicate pending refund queue_id %d", pr.QueueId)
		}
		seenPending[pr.QueueId] = struct{}{}
		var overflow bool
		pendingSum, overflow = shared.CheckedAddUint64(pendingSum, amt)
		if overflow {
			return fmt.Errorf("shield genesis pending refunds amount sum overflow")
		}
	}

	poolTotal, err := shared.ParseAmount(gs.PoolBalanceTotal)
	if err != nil {
		return fmt.Errorf("shield genesis pool_balance_total: %w", err)
	}
	if poolTotal < pendingSum {
		return fmt.Errorf("shield genesis pool_balance_total %d < sum(pending_refunds) %d", poolTotal, pendingSum)
	}

	used, overflow := shared.CheckedAddUint64(gs.Tree.NextLeafIndex, uint64(len(gs.PendingRefunds)))
	if overflow {
		return fmt.Errorf("shield genesis tree occupancy overflow")
	}
	used, overflow = shared.CheckedAddUint64(used, gs.Tree.ReservedCloseLeafSlots)
	if overflow || used > types.MaxTreeLeaves {
		return fmt.Errorf("shield genesis tree occupancy %d exceeds 2^32", used)
	}

	seenSessions := make(map[string]struct{}, len(gs.SessionRefundStates))
	for i, st := range gs.SessionRefundStates {
		if len(st.SessionId) != types.Hash32Len {
			return fmt.Errorf("shield genesis session_refund_states[%d] invalid session_id", i)
		}
		if st.NextPayoutSeq == 0 {
			return fmt.Errorf("shield genesis session_refund_states[%d] next_payout_seq must be >= 1", i)
		}
		key := string(st.SessionId)
		if _, dup := seenSessions[key]; dup {
			return fmt.Errorf("shield genesis duplicate session_refund_states[%d]", i)
		}
		seenSessions[key] = struct{}{}
	}
	return nil
}

// InitGenesis initializes x/shield state from GenesisState.
func (k Keeper) InitGenesis(ctx context.Context, gs types.GenesisState) error {
	if err := k.ValidateGenesis(gs); err != nil {
		return err
	}
	// Ensure module accounts are instantiated in x/auth.
	_ = k.authKeeper.GetModuleAccount(ctx, types.ModuleName)
	_ = k.authKeeper.GetModuleAccount(ctx, types.PoolModuleName)

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if err := types.ValidateGenesisOperationalSafety(gs); err != nil {
		sdkCtx.Logger().Warn("x/shield initialized unpaused without an active withdrawal-capable circuit; deposits will be rejected until an active circuit is registered", "detail", err.Error())
	}
	chainID := sdkCtx.ChainID()
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}

	meta := gs.ParamsMeta
	if meta.ParamsVersion == 0 {
		hash, err := types.ShieldParamsHashV1(chainID, 1, gs.Params)
		if err != nil {
			return err
		}
		meta = types.ShieldParamsMetaState{
			ParamsVersion: 1,
			ParamsHash:    hash,
			UpdatedHeight: height,
		}
	} else {
		expectedHash, err := types.ShieldParamsHashV1(chainID, meta.ParamsVersion, gs.Params)
		if err != nil {
			return err
		}
		if !bytes.Equal(meta.ParamsHash, expectedHash) {
			return fmt.Errorf("shield genesis params_meta.params_hash mismatch")
		}
	}

	if err := k.Params.Set(ctx, gs.Params); err != nil {
		return err
	}
	if err := k.ParamsMeta.Set(ctx, meta); err != nil {
		return err
	}
	if len(gs.ParamsHistory) == 0 {
		if err := k.ParamsHistory.Set(ctx, meta.ParamsVersion, types.ShieldParamsHistoryState{
			ParamsVersion: meta.ParamsVersion,
			Params:        gs.Params,
			ParamsHash:    bytes.Clone(meta.ParamsHash),
			UpdatedHeight: meta.UpdatedHeight,
		}); err != nil {
			return err
		}
	} else {
		for _, h := range gs.ParamsHistory {
			if err := k.ParamsHistory.Set(ctx, h.ParamsVersion, h); err != nil {
				return err
			}
		}
	}

	if err := k.Tree.Set(ctx, gs.Tree); err != nil {
		return err
	}
	zeros := types.ZeroHashes()
	filled := make([][]byte, types.MerkleTreeDepth)
	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		filled[d] = append([]byte(nil), zeros[d][:]...)
	}
	for _, leaf := range gs.Notes {
		if err := k.Notes.Set(ctx, leaf.LeafIndex, leaf); err != nil {
			return err
		}
		cur := append([]byte(nil), leaf.NoteCommitment...)
		curIdx := leaf.LeafIndex
		for d := uint32(0); d < types.MerkleTreeDepth; d++ {
			var hashErr error
			if curIdx&1 == 0 {
				filled[d] = append([]byte(nil), cur...)
				cur, hashErr = types.Poseidon2Bytes(cur, zeros[d][:])
			} else {
				cur, hashErr = types.Poseidon2Bytes(filled[d], cur)
			}
			if hashErr != nil {
				return hashErr
			}
			curIdx >>= 1
			parentDepth := d + 1
			if parentDepth >= merkleCheckpointMinDepth && ((leaf.LeafIndex+1)&((uint64(1)<<parentDepth)-1)) == 0 {
				if err := k.MerkleNodes.Set(ctx, collections.Join(parentDepth, curIdx), cur); err != nil {
					return err
				}
			}
		}
	}
	if err := k.ReservedPartialWithdrawSlots.Set(ctx, 0); err != nil {
		return err
	}
	for _, entry := range gs.RootHistory {
		if err := k.RootHistory.Set(ctx, entry.Root, entry); err != nil {
			return err
		}
	}
	for _, nf := range gs.Nullifiers {
		if err := k.Nullifiers.Set(ctx, nf.Nullifier, nf); err != nil {
			return err
		}
	}
	for i, rec := range gs.Circuits {
		if _, err := types.ValidateCircuitRecordForChain(chainID, rec); err != nil {
			return fmt.Errorf("shield genesis circuits[%d]: %w", i, err)
		}
		if err := k.Circuits.Set(ctx, rec.CircuitVersion, rec); err != nil {
			return err
		}
	}
	for _, dep := range gs.DepositorTotals {
		bz, _, err := k.canonicalAddress("depositor_address", dep.DepositorAddress)
		if err != nil {
			return err
		}
		if err := k.DepositorTotals.Set(ctx, bz, dep); err != nil {
			return err
		}
	}
	for _, pr := range gs.PendingRefunds {
		if err := k.PendingRefunds.Set(ctx, pr.QueueId, pr); err != nil {
			return err
		}
	}
	nextID := gs.NextPendingRefundId
	if nextID == 0 {
		nextID = 1
	}
	if err := k.NextPendingRefundID.Set(ctx, nextID); err != nil {
		return err
	}
	if err := k.PendingRefundCount.Set(ctx, uint64(len(gs.PendingRefunds))); err != nil {
		return err
	}
	if err := k.PoolBalanceTotal.Set(ctx, gs.PoolBalanceTotal); err != nil {
		return err
	}
	for _, st := range gs.SessionRefundStates {
		if err := k.SessionRefundStates.Set(ctx, st.SessionId, st); err != nil {
			return err
		}
	}
	return nil
}

// ExportGenesis exports the complete x/shield state for exact round-trip genesis import.
func (k Keeper) ExportGenesis(ctx context.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	meta, err := k.ParamsMeta.Get(ctx)
	if err != nil {
		return nil, err
	}
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	nextPendingID, err := k.NextPendingRefundID.Get(ctx)
	if err != nil {
		return nil, err
	}
	poolBal, err := k.PoolBalanceTotal.Get(ctx)
	if err != nil {
		return nil, err
	}

	gs := &types.GenesisState{
		Params:              params,
		ParamsMeta:          meta,
		Tree:                tree,
		Notes:               []types.ShieldNoteLeafV1{},
		RootHistory:         []types.ShieldRootHistoryEntryV1{},
		Nullifiers:          []types.ShieldNullifierEntryV1{},
		Circuits:            []types.ShieldCircuitRecordV1{},
		DepositorTotals:     []types.ShieldDepositorTotalV1{},
		PendingRefunds:      []types.ShieldPendingRefundV1{},
		NextPendingRefundId: nextPendingID,
		PoolBalanceTotal:    poolBal,
		ParamsHistory:       []types.ShieldParamsHistoryState{},
		SessionRefundStates: []types.ShieldSessionRefundStateV1{},
	}

	if iter, err := k.ParamsHistory.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.ParamsHistory = append(gs.ParamsHistory, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	if iter, err := k.Notes.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.Notes = append(gs.Notes, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	if iter, err := k.RootHistory.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.RootHistory = append(gs.RootHistory, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	if iter, err := k.Nullifiers.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.Nullifiers = append(gs.Nullifiers, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	if iter, err := k.Circuits.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.Circuits = append(gs.Circuits, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	if iter, err := k.DepositorTotals.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.DepositorTotals = append(gs.DepositorTotals, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	if iter, err := k.PendingRefunds.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.PendingRefunds = append(gs.PendingRefunds, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	if iter, err := k.SessionRefundStates.Iterate(ctx, nil); err != nil {
		return nil, err
	} else {
		for ; iter.Valid(); iter.Next() {
			v, err := iter.Value()
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			gs.SessionRefundStates = append(gs.SessionRefundStates, v)
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	return gs, nil
}
