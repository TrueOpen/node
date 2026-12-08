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

// merkleCheckpointMinDepth is the minimum subtree depth persisted in MerkleNodes
// (2^8 = 256-leaf aligned subtrees), cutting MerkleNodes IAVL KV writes by 99.975%.
const merkleCheckpointMinDepth uint32 = 8

const merkleCheckpointChunkSize = uint64(1) << merkleCheckpointMinDepth

type leafInsertItem struct {
	commitment    []byte
	encryptedMemo []byte
	provenance    *types.ShieldRefundProvenanceV1
}

type merkleLevelNode struct {
	idx  uint64
	hash []byte
}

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
// incremental Poseidon Merkle tree via insertLeavesBatch.
func (k Keeper) insertLeaf(
	ctx context.Context,
	params types.ShieldParamsV1,
	commitment []byte,
	encryptedMemo []byte,
	provenance *types.ShieldRefundProvenanceV1,
) (uint64, []byte, error) {
	indices, newRoot, err := k.insertLeavesBatch(ctx, params, []leafInsertItem{{
		commitment:    commitment,
		encryptedMemo: encryptedMemo,
		provenance:    provenance,
	}})
	if err != nil {
		return 0, nil, err
	}
	return indices[0], newRoot, nil
}

// insertLeavesBatch appends one or more nonzero canonical BN254 Fr commitments
// to the depth-32 incremental Poseidon Merkle tree in a single level-merged pass:
//   - loads and stores ShieldTreeState once per batch;
//   - deduplicates shared ancestor Poseidon(2) computations across the batch;
//   - persists sparse MerkleNodes checkpoints ONLY when d >= merkleCheckpointMinDepth (8)
//     and the 2^d-aligned subtree [nodeIdx<<d, (nodeIdx+1)<<d) just became completely full.
func (k Keeper) insertLeavesBatch(
	ctx context.Context,
	params types.ShieldParamsV1,
	items []leafInsertItem,
) ([]uint64, []byte, error) {
	if len(items) == 0 {
		tree, err := k.Tree.Get(ctx)
		if err != nil {
			return nil, nil, err
		}
		return nil, bytes.Clone(tree.CurrentRoot), nil
	}

	for _, item := range items {
		if _, err := types.ValidateCanonicalFrBytes(item.commitment); err != nil {
			return nil, nil, types.ErrInvalidCommitment.Wrap(err.Error())
		}
		if types.IsZero32(item.commitment) {
			return nil, nil, types.ErrInvalidCommitment.Wrap("zero commitment cannot be inserted as a tree leaf")
		}
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if params.TreeInsertGasCost > 0 && sdkCtx.GasMeter() != nil {
		for range items {
			sdkCtx.GasMeter().ConsumeGas(params.TreeInsertGasCost, "shield_tree_insert")
		}
	}

	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, nil, err
	}
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return nil, nil, err
	}
	if tree.Depth != types.MerkleTreeDepth || len(tree.FilledSubtrees) != int(types.MerkleTreeDepth) {
		return nil, nil, types.ErrInvariantBroken.Wrap("corrupt Merkle tree frontier")
	}

	startIdx := tree.NextLeafIndex
	newLeafCount, overflow := shared.CheckedAddUint64(startIdx, uint64(len(items)))
	if overflow || newLeafCount > types.MaxTreeLeaves {
		return nil, nil, types.ErrTreeFull.Wrap("Merkle tree is full")
	}

	indices := make([]uint64, len(items))
	nodes := make([]merkleLevelNode, len(items))
	for i, item := range items {
		leafIndex := startIdx + uint64(i)
		indices[i] = leafIndex
		cmCopy := append([]byte(nil), item.commitment...)
		nodes[i] = merkleLevelNode{idx: leafIndex, hash: cmCopy}

		leaf := types.ShieldNoteLeafV1{
			LeafIndex:      leafIndex,
			NoteCommitment: cmCopy,
			InsertedHeight: height,
			EncryptedMemo:  bytes.Clone(item.encryptedMemo),
		}
		if item.provenance != nil {
			leaf.XRefundProvenance = &types.ShieldNoteLeafV1_RefundProvenance{RefundProvenance: item.provenance}
		}
		if err := k.Notes.Set(ctx, leafIndex, leaf); err != nil {
			return nil, nil, err
		}
	}

	zeros := types.ZeroHashes()
	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		nextNodes := make([]merkleLevelNode, 0, (len(nodes)>>1)+2)
		parentDepth := d + 1
		for i := 0; i < len(nodes); {
			curNode := nodes[i]
			parentIdx := curNode.idx >> 1
			var (
				parentHash []byte
				hashErr    error
			)
			if curNode.idx&1 == 1 {
				parentHash, hashErr = types.Poseidon2Bytes(tree.FilledSubtrees[d], curNode.hash)
				i++
			} else if i+1 < len(nodes) && nodes[i+1].idx == curNode.idx+1 {
				tree.FilledSubtrees[d] = append([]byte(nil), curNode.hash...)
				parentHash, hashErr = types.Poseidon2Bytes(curNode.hash, nodes[i+1].hash)
				i += 2
			} else {
				tree.FilledSubtrees[d] = append([]byte(nil), curNode.hash...)
				parentHash, hashErr = types.Poseidon2Bytes(curNode.hash, zeros[d][:])
				i++
			}
			if hashErr != nil {
				return nil, nil, hashErr
			}
			if parentDepth >= merkleCheckpointMinDepth && ((parentIdx+1)<<parentDepth) <= newLeafCount {
				if err := k.MerkleNodes.Set(ctx, collections.Join(parentDepth, parentIdx), parentHash); err != nil {
					return nil, nil, err
				}
			}
			nextNodes = append(nextNodes, merkleLevelNode{idx: parentIdx, hash: parentHash})
		}
		nodes = nextNodes
	}

	newRoot := nodes[0].hash
	tree.CurrentRoot = newRoot
	tree.NextLeafIndex = newLeafCount
	if err := k.Tree.Set(ctx, tree); err != nil {
		return nil, nil, err
	}

	// Record immutable first_committed_height: never overwrite an existing entry.
	exists, err := k.RootHistory.Has(ctx, newRoot)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		entry := types.ShieldRootHistoryEntryV1{
			Root:      append([]byte(nil), newRoot...),
			Height:    height,
			LeafCount: newLeafCount,
		}
		if err := k.RootHistory.Set(ctx, newRoot, entry); err != nil {
			return nil, nil, err
		}
	}
	return indices, newRoot, nil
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

// buildChunkLevels reconstructs depths 0..merkleCheckpointMinDepth (0..8) for the
// 256-leaf chunk [chunkIdx<<8, min((chunkIdx+1)<<8, targetCount)) using a single
// bounded range scan over k.Notes.
func (k Keeper) buildChunkLevels(
	ctx context.Context,
	chunkIdx uint64,
	targetCount uint64,
) ([merkleCheckpointMinDepth + 1][][]byte, error) {
	var levels [merkleCheckpointMinDepth + 1][][]byte
	zeros := types.ZeroHashes()

	chunkStart := chunkIdx << merkleCheckpointMinDepth
	chunkEnd := chunkStart + merkleCheckpointChunkSize
	if chunkEnd > targetCount {
		chunkEnd = targetCount
	}
	nonEmpty := 0
	if chunkEnd > chunkStart {
		nonEmpty = int(chunkEnd - chunkStart)
	}

	level0 := make([][]byte, merkleCheckpointChunkSize)
	for i := range level0 {
		level0[i] = zeros[0][:]
	}

	if nonEmpty > 0 {
		r := new(collections.Range[uint64]).StartInclusive(chunkStart).EndExclusive(chunkEnd)
		iter, err := k.Notes.Iterate(ctx, r)
		if err != nil {
			return levels, err
		}
		expectedIdx := chunkStart
		for ; iter.Valid(); iter.Next() {
			kv, kvErr := iter.KeyValue()
			if kvErr != nil {
				_ = iter.Close()
				return levels, kvErr
			}
			if kv.Key != expectedIdx {
				_ = iter.Close()
				return levels, collections.ErrNotFound
			}
			level0[int(kv.Key-chunkStart)] = kv.Value.NoteCommitment
			expectedIdx++
		}
		if closeErr := iter.Close(); closeErr != nil {
			return levels, closeErr
		}
		if expectedIdx != chunkEnd {
			return levels, collections.ErrNotFound
		}
	}

	levels[0] = level0
	active := nonEmpty
	for d := uint32(0); d < merkleCheckpointMinDepth; d++ {
		prev := levels[d]
		nextLen := len(prev) >> 1
		next := make([][]byte, nextLen)
		for j := 0; j < nextLen; j++ {
			if 2*j >= active {
				next[j] = zeros[d+1][:]
				continue
			}
			h, err := types.Poseidon2Bytes(prev[2*j], prev[2*j+1])
			if err != nil {
				return levels, err
			}
			next[j] = h
		}
		levels[d+1] = next
		active = (active + 1) >> 1
	}
	return levels, nil
}

// ComputeMerkleProof computes the depth-32 Poseidon sibling path for leafIndex
// against either the current tree or a historical prefix tree of at_leaf_count
// leaves, combining cached d >= 8 subtree checkpoints in MerkleNodes with bounded
// <= 256-leaf range scans over Notes for sub-checkpoint or partial prefix chunks.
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

	leafChunk := leafIndex >> merkleCheckpointMinDepth
	leafLevels, err := k.buildChunkLevels(ctx, leafChunk, targetCount)
	if err != nil {
		return nil, err
	}
	localLeafOffset := leafIndex & (merkleCheckpointChunkSize - 1)
	targetCommitment := leafLevels[0][localLeafOffset]

	chunkRootCache := map[uint64][]byte{
		leafChunk: leafLevels[merkleCheckpointMinDepth][0],
	}

	zeros := types.ZeroHashes()
	edge := make([][]byte, types.MerkleTreeDepth+1)

	var nodeAt func(d uint32, idx uint64) ([]byte, error)
	nodeAt = func(d uint32, idx uint64) ([]byte, error) {
		if (idx+1)<<d <= targetCount {
			if d == merkleCheckpointMinDepth {
				if cached, ok := chunkRootCache[idx]; ok {
					return cached, nil
				}
			}
			node, err := k.MerkleNodes.Get(ctx, collections.Join(d, idx))
			if err == nil {
				return node, nil
			}
			if !errors.Is(err, collections.ErrNotFound) {
				return nil, err
			}
			if d <= merkleCheckpointMinDepth {
				levels, buildErr := k.buildChunkLevels(ctx, idx, targetCount)
				if buildErr != nil {
					return nil, buildErr
				}
				chunkRootCache[idx] = levels[merkleCheckpointMinDepth][0]
				return levels[merkleCheckpointMinDepth][0], nil
			}
			left, lErr := nodeAt(d-1, 2*idx)
			if lErr != nil {
				return nil, lErr
			}
			right, rErr := nodeAt(d-1, 2*idx+1)
			if rErr != nil {
				return nil, rErr
			}
			return types.Poseidon2Bytes(left, right)
		}
		if idx<<d >= targetCount {
			return zeros[d][:], nil
		}
		return edge[d], nil
	}

	tailChunk := (targetCount - 1) >> merkleCheckpointMinDepth
	if cached, ok := chunkRootCache[tailChunk]; ok {
		edge[merkleCheckpointMinDepth] = cached
	} else if ((tailChunk + 1) << merkleCheckpointMinDepth) <= targetCount {
		node, err := nodeAt(merkleCheckpointMinDepth, tailChunk)
		if err != nil {
			return nil, err
		}
		edge[merkleCheckpointMinDepth] = node
	} else {
		tailLevels, err := k.buildChunkLevels(ctx, tailChunk, targetCount)
		if err != nil {
			return nil, err
		}
		chunkRootCache[tailChunk] = tailLevels[merkleCheckpointMinDepth][0]
		edge[merkleCheckpointMinDepth] = tailLevels[merkleCheckpointMinDepth][0]
	}

	for d := merkleCheckpointMinDepth + 1; d <= types.MerkleTreeDepth; d++ {
		i := (targetCount - 1) >> d
		if (i+1)<<d <= targetCount {
			node, err := nodeAt(d, i)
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
	for d := uint32(0); d < merkleCheckpointMinDepth; d++ {
		sibIdx := (localLeafOffset >> d) ^ 1
		pathElements[d] = bytes.Clone(leafLevels[d][sibIdx])
	}
	for d := merkleCheckpointMinDepth; d < types.MerkleTreeDepth; d++ {
		sib, err := nodeAt(d, (leafIndex>>d)^1)
		if err != nil {
			return nil, err
		}
		pathElements[d] = bytes.Clone(sib)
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
		NoteCommitment: bytes.Clone(targetCommitment),
		Root:           root,
		RootHeight:     rootHeight,
		PathElements:   pathElements,
		LeafCount:      targetCount,
	}, nil
}
