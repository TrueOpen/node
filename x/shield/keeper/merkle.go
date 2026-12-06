package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
)

func (k Keeper) checkTreeCapacity(ctx context.Context, tree types.ShieldTreeState, immediateLeaves, newSessions uint64) error {
	pendingCount, err := k.getPendingRefundCount(ctx)
	if err != nil {
		return err
	}
	reservedPartial, err := k.getReservedPartialWithdrawSlots(ctx)
	if err != nil {
		return err
	}
	total, overflow := shared.CheckedAddUint64(tree.NextLeafIndex, pendingCount)
	if overflow {
		return types.ErrTreeFull.Wrap("tree leaf capacity overflow")
	}
	total, overflow = shared.CheckedAddUint64(total, tree.ReservedCloseLeafSlots)
	if overflow {
		return types.ErrTreeFull.Wrap("tree leaf capacity overflow")
	}
	total, overflow = shared.CheckedAddUint64(total, reservedPartial)
	if overflow {
		return types.ErrTreeFull.Wrap("tree leaf capacity overflow")
	}
	total, overflow = shared.CheckedAddUint64(total, immediateLeaves)
	if overflow {
		return types.ErrTreeFull.Wrap("tree leaf capacity overflow")
	}
	total, overflow = shared.CheckedAddUint64(total, newSessions)
	if overflow || total > types.MaxTreeLeaves {
		return types.ErrTreeFull.Wrapf("tree occupancy %d exceeds 2^32 capacity", total)
	}
	return nil
}

// insertLeaf appends one nonzero canonical BN254 Fr commitment to the depth-32
// incremental Poseidon Merkle tree, persists ShieldNoteLeafV1, and records the
// resulting root with an immutable first_committed_height.
func (k Keeper) insertLeaf(
	ctx context.Context,
	params types.ShieldParamsV1,
	commitment []byte,
	encryptedMemo []byte,
	provenance *types.ShieldRefundProvenanceV1,
) (uint64, []byte, error) {
	if _, err := types.ValidateCanonicalFrBytes(commitment); err != nil {
		return 0, nil, types.ErrInvalidCommitment.Wrap(err.Error())
	}
	if types.IsZero32(commitment) {
		return 0, nil, types.ErrInvalidCommitment.Wrap("zero commitment cannot be inserted as a tree leaf")
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if params.TreeInsertGasCost > 0 && sdkCtx.GasMeter() != nil {
		sdkCtx.GasMeter().ConsumeGas(params.TreeInsertGasCost, "shield_tree_insert")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, nil, err
	}
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return 0, nil, err
	}
	if tree.Depth != types.MerkleTreeDepth || len(tree.FilledSubtrees) != int(types.MerkleTreeDepth) {
		return 0, nil, types.ErrInvariantBroken.Wrap("corrupt Merkle tree frontier")
	}
	if tree.NextLeafIndex >= types.MaxTreeLeaves {
		return 0, nil, types.ErrTreeFull.Wrap("Merkle tree is full")
	}

	zeros := types.ZeroHashes()
	leafIndex := tree.NextLeafIndex
	cur := append([]byte(nil), commitment...)
	if err := k.MerkleNodes.Set(ctx, collections.Join(uint32(0), leafIndex), cur); err != nil {
		return 0, nil, err
	}
	curIdx := leafIndex
	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		if curIdx&1 == 0 {
			tree.FilledSubtrees[d] = append([]byte(nil), cur...)
			cur, err = types.Poseidon2Bytes(cur, zeros[d][:])
		} else {
			cur, err = types.Poseidon2Bytes(tree.FilledSubtrees[d], cur)
		}
		if err != nil {
			return 0, nil, err
		}
		curIdx >>= 1
		if err := k.MerkleNodes.Set(ctx, collections.Join(d+1, curIdx), cur); err != nil {
			return 0, nil, err
		}
	}

	tree.CurrentRoot = cur
	tree.NextLeafIndex = leafIndex + 1

	leaf := types.ShieldNoteLeafV1{
		LeafIndex:      leafIndex,
		NoteCommitment: append([]byte(nil), commitment...),
		InsertedHeight: height,
		EncryptedMemo:  bytes.Clone(encryptedMemo),
	}
	if provenance != nil {
		leaf.XRefundProvenance = &types.ShieldNoteLeafV1_RefundProvenance{RefundProvenance: provenance}
	}
	if err := k.Notes.Set(ctx, leafIndex, leaf); err != nil {
		return 0, nil, err
	}
	if err := k.Tree.Set(ctx, tree); err != nil {
		return 0, nil, err
	}

	// Record immutable first_committed_height: never overwrite an existing entry.
	exists, err := k.RootHistory.Has(ctx, cur)
	if err != nil {
		return 0, nil, err
	}
	if !exists {
		entry := types.ShieldRootHistoryEntryV1{
			Root:      append([]byte(nil), cur...),
			Height:    height,
			LeafCount: tree.NextLeafIndex,
		}
		if err := k.RootHistory.Set(ctx, cur, entry); err != nil {
			return 0, nil, err
		}
	}
	return leafIndex, cur, nil
}

// inspectRootSpendability evaluates root membership and spendability under current params.
func (k Keeper) inspectRootSpendability(ctx context.Context, params types.ShieldParamsV1, root []byte) (known bool, entry types.ShieldRootHistoryEntryV1, spendErr error, err error) {
	if _, frErr := types.ValidateCanonicalFrBytes(root); frErr != nil {
		return false, entry, types.ErrInvalidRoot.Wrap(frErr.Error()), nil
	}
	entry, getErr := k.RootHistory.Get(ctx, root)
	if errors.Is(getErr, collections.ErrNotFound) {
		return false, entry, types.ErrInvalidRoot.Wrap("Merkle root is not in root history"), nil
	}
	if getErr != nil {
		return false, entry, nil, getErr
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return true, entry, nil, err
	}
	if entry.Height > height {
		return true, entry, types.ErrInvalidRoot.Wrap("Merkle root height exceeds current block height"), nil
	}
	minSpendHeight, overflow := shared.CheckedHeightAddV1(entry.Height, params.ShieldMinNoteAgeBlocks)
	if overflow || height < minSpendHeight {
		return true, entry, types.ErrRootTooYoung.Wrapf("root committed at %d requires height >= %d (current %d)", entry.Height, minSpendHeight, height), nil
	}
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return true, entry, nil, err
	}
	if !bytes.Equal(root, tree.CurrentRoot) {
		age := height - entry.Height
		if age > params.ShieldRootHistoryBlocks {
			return true, entry, types.ErrRootExpired.Wrapf("historical root age %d exceeds shield_root_history_blocks %d", age, params.ShieldRootHistoryBlocks), nil
		}
	}
	return true, entry, nil, nil
}

func (k Keeper) checkRootSpendable(ctx context.Context, params types.ShieldParamsV1, root []byte) error {
	_, _, spendErr, err := k.inspectRootSpendability(ctx, params, root)
	if err != nil {
		return err
	}
	return spendErr
}

// ComputeMerkleProof computes the depth-32 Poseidon sibling path for leafIndex
// against either the current tree or a historical prefix tree of at_leaf_count
// leaves in O(depth) store reads and O(depth) Poseidon hashes.
func (k Keeper) ComputeMerkleProof(ctx context.Context, leafIndex uint64, atLeafCount *uint64) (*types.QueryShieldMerkleProofResponse, error) {
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return nil, err
	}
	targetCount := tree.NextLeafIndex
	if atLeafCount != nil {
		if *atLeafCount == 0 || *atLeafCount > tree.NextLeafIndex {
			return nil, types.ErrInvalidRoot.Wrapf("at_leaf_count %d out of range [1,%d]", *atLeafCount, tree.NextLeafIndex)
		}
		targetCount = *atLeafCount
	}
	if leafIndex >= targetCount {
		return nil, types.ErrInvalidRoot.Wrapf("leaf_index %d out of range for leaf_count %d", leafIndex, targetCount)
	}

	targetLeaf, err := k.Notes.Get(ctx, leafIndex)
	if err != nil {
		return nil, err
	}

	zeros := types.ZeroHashes()
	edge := make([][]byte, types.MerkleTreeDepth+1)
	nodeAt := func(d uint32, idx uint64) ([]byte, error) {
		if (idx+1)<<d <= targetCount {
			node, err := k.MerkleNodes.Get(ctx, collections.Join(d, idx))
			if err == nil {
				return node, nil
			}
			if d == 0 && errors.Is(err, collections.ErrNotFound) {
				leaf, leafErr := k.Notes.Get(ctx, idx)
				if leafErr != nil {
					return nil, leafErr
				}
				return leaf.NoteCommitment, nil
			}
			return nil, err
		}
		if idx<<d >= targetCount {
			return zeros[d][:], nil
		}
		return edge[d], nil
	}

	for d := uint32(1); d <= types.MerkleTreeDepth; d++ {
		i := (targetCount - 1) >> d
		if (i+1)<<d <= targetCount {
			node, err := k.MerkleNodes.Get(ctx, collections.Join(d, i))
			if err != nil {
				return nil, err
			}
			edge[d] = node
			continue
		}
		left, err := nodeAt(d-1, 2*i)
		if err != nil {
			return nil, err
		}
		right, err := nodeAt(d-1, 2*i+1)
		if err != nil {
			return nil, err
		}
		parent, err := types.Poseidon2Bytes(left, right)
		if err != nil {
			return nil, err
		}
		edge[d] = parent
	}

	pathElements := make([][]byte, types.MerkleTreeDepth)
	curIdx := leafIndex
	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		sib, err := nodeAt(d, curIdx^1)
		if err != nil {
			return nil, err
		}
		pathElements[d] = bytes.Clone(sib)
		curIdx >>= 1
	}

	root := bytes.Clone(edge[types.MerkleTreeDepth])
	var rootHeight uint64
	if entry, err := k.RootHistory.Get(ctx, root); err == nil {
		rootHeight = entry.Height
	} else if !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}

	return &types.QueryShieldMerkleProofResponse{
		LeafIndex:      leafIndex,
		NoteCommitment: bytes.Clone(targetLeaf.NoteCommitment),
		Root:           root,
		RootHeight:     rootHeight,
		PathElements:   pathElements,
		LeafCount:      targetCount,
	}, nil
}
