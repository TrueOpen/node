package keeper

import (
	"context"
	"encoding/binary"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
)

type queryServer struct {
	k Keeper
}

// NewQueryServerImpl returns an implementation of the shield QueryServer interface.
func NewQueryServerImpl(keeper Keeper) types.QueryServer {
	return &queryServer{k: keeper}
}

var _ types.QueryServer = (*queryServer)(nil)

func (q *queryServer) Params(ctx context.Context, req *types.QueryShieldParamsRequest) (*types.QueryShieldParamsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	meta, err := q.k.ParamsMeta.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryShieldParamsResponse{
		Params: params,
		Meta:   meta,
	}, nil
}

func (q *queryServer) PoolStatus(ctx context.Context, req *types.QueryShieldPoolStatusRequest) (*types.QueryShieldPoolStatusResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	tree, err := q.k.Tree.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	poolBal, err := q.k.PoolBalanceTotal.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		poolBal = shared.NewAmount(0)
	} else if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	pendingCount, err := q.k.getPendingRefundCount(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryShieldPoolStatusResponse{
		TreeDepth:          tree.Depth,
		NextLeafIndex:      tree.NextLeafIndex,
		CurrentRoot:        tree.CurrentRoot,
		PoolBalanceTotal:   poolBal,
		PendingRefundCount: pendingCount,
		ShieldPaused:       params.ShieldPaused,
	}, nil
}

func (q *queryServer) Note(ctx context.Context, req *types.QueryShieldNoteRequest) (*types.QueryShieldNoteResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	note, err := q.k.Notes.Get(ctx, req.LeafIndex)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "shield note leaf %d not found", req.LeafIndex)
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryShieldNoteResponse{Note: note}, nil
}

func normalizeShieldPage(page shared.QueryPageRequestV1) (uint32, []byte, error) {
	limit := page.Limit
	if limit == 0 {
		limit = types.DefaultQueryPageLimit
	}
	if limit > types.MaxQueryPageLimit {
		return 0, nil, status.Errorf(codes.InvalidArgument, "pagination limit must be <= %d", types.MaxQueryPageLimit)
	}
	if uint32(len(page.PageToken)) > types.MaxQueryPageTokenBytes {
		return 0, nil, status.Errorf(codes.InvalidArgument, "page_token must be <= %d bytes", types.MaxQueryPageTokenBytes)
	}
	return limit, page.PageToken, nil
}

func (q *queryServer) Notes(ctx context.Context, req *types.QueryShieldNotesRequest) (*types.QueryShieldNotesResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	limit, pageToken, err := normalizeShieldPage(req.Page)
	if err != nil {
		return nil, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	queryHeight, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	rpcDigest, selectorDigest, err := shared.QueryPageDigestsV1(sdkCtx.ChainID(), shared.QueryRPCShieldNotesV1, shared.Uint64BE(req.FromLeafIndex))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	var ranger collections.Ranger[uint64]
	if len(pageToken) == 0 {
		r := new(collections.Range[uint64]).StartInclusive(req.FromLeafIndex)
		ranger = r
	} else {
		lastKey, err := shared.DecodePageTokenV1(pageToken, rpcDigest, selectorDigest, queryHeight)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if len(lastKey) != 8 {
			return nil, status.Error(codes.InvalidArgument, "page_token primary key must be 8-byte uint64")
		}
		lastIdx := binary.BigEndian.Uint64(lastKey)
		if lastIdx < req.FromLeafIndex {
			return nil, status.Error(codes.InvalidArgument, "page_token cursor precedes from_leaf_index")
		}
		r := new(collections.Range[uint64]).StartExclusive(lastIdx)
		ranger = r
	}

	iter, err := q.k.Notes.Iterate(ctx, ranger)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer iter.Close()

	notes := make([]types.ShieldNoteLeafV1, 0, limit)
	var lastLeaf uint64
	hasMore := false
	for ; iter.Valid(); iter.Next() {
		if uint32(len(notes)) == limit {
			hasMore = true
			break
		}
		kv, err := iter.KeyValue()
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		notes = append(notes, kv.Value)
		lastLeaf = kv.Key
	}

	var nextToken []byte
	if hasMore {
		nextToken, err = shared.EncodePageTokenV1(rpcDigest, selectorDigest, shared.Uint64BE(lastLeaf), queryHeight)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	return &types.QueryShieldNotesResponse{
		Notes: notes,
		Page: shared.QueryPageResponseV1{
			NextPageToken: nextToken,
		},
	}, nil
}

func (q *queryServer) MerkleProof(ctx context.Context, req *types.QueryShieldMerkleProofRequest) (*types.QueryShieldMerkleProofResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	var atLeafCount *uint64
	if branch, ok := req.XAtLeafCount.(*types.QueryShieldMerkleProofRequest_AtLeafCount); ok && branch != nil {
		v := branch.AtLeafCount
		atLeafCount = &v
	}
	resp, err := q.k.ComputeMerkleProof(ctx, req.LeafIndex, atLeafCount)
	if err != nil {
		if errors.Is(err, types.ErrInvalidRoot) || errors.Is(err, collections.ErrNotFound) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	return resp, nil
}

func (q *queryServer) Nullifier(ctx context.Context, req *types.QueryShieldNullifierRequest) (*types.QueryShieldNullifierResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if _, err := types.ValidateCanonicalFrBytes(req.Nullifier); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	entry, err := q.k.Nullifiers.Get(ctx, req.Nullifier)
	if errors.Is(err, collections.ErrNotFound) {
		return &types.QueryShieldNullifierResponse{Spent: false}, nil
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryShieldNullifierResponse{
		Spent:       true,
		SpentHeight: entry.SpentHeight,
	}, nil
}

func (q *queryServer) RootHistory(ctx context.Context, req *types.QueryShieldRootHistoryRequest) (*types.QueryShieldRootHistoryResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if _, err := types.ValidateCanonicalFrBytes(req.Root); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	known, entry, spendErr, err := q.k.inspectRootSpendability(ctx, params, req.Root)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !known {
		return &types.QueryShieldRootHistoryResponse{Known: false, Spendable: false}, nil
	}
	return &types.QueryShieldRootHistoryResponse{
		Known:     true,
		Height:    entry.Height,
		LeafCount: entry.LeafCount,
		Spendable: spendErr == nil,
	}, nil
}

func (q *queryServer) Circuit(ctx context.Context, req *types.QueryShieldCircuitRequest) (*types.QueryShieldCircuitResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	rec, err := q.k.Circuits.Get(ctx, req.CircuitVersion)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "shield circuit_version %d not found", req.CircuitVersion)
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryShieldCircuitResponse{Circuit: rec}, nil
}

func (q *queryServer) Circuits(ctx context.Context, req *types.QueryShieldCircuitsRequest) (*types.QueryShieldCircuitsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	limit, pageToken, err := normalizeShieldPage(req.Page)
	if err != nil {
		return nil, err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	queryHeight, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	rpcDigest, selectorDigest, err := shared.QueryPageDigestsV1(sdkCtx.ChainID(), shared.QueryRPCShieldCircuitsV1)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	var ranger collections.Ranger[uint32]
	if len(pageToken) > 0 {
		lastKey, err := shared.DecodePageTokenV1(pageToken, rpcDigest, selectorDigest, queryHeight)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if len(lastKey) != 4 {
			return nil, status.Error(codes.InvalidArgument, "page_token primary key must be 4-byte uint32")
		}
		lastVer := binary.BigEndian.Uint32(lastKey)
		ranger = new(collections.Range[uint32]).StartExclusive(lastVer)
	}

	iter, err := q.k.Circuits.Iterate(ctx, ranger)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer iter.Close()

	circuits := make([]types.ShieldCircuitRecordV1, 0, limit)
	var lastVer uint32
	hasMore := false
	for ; iter.Valid(); iter.Next() {
		if uint32(len(circuits)) == limit {
			hasMore = true
			break
		}
		kv, err := iter.KeyValue()
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		circuits = append(circuits, kv.Value)
		lastVer = kv.Key
	}

	var nextToken []byte
	if hasMore {
		nextToken, err = shared.EncodePageTokenV1(rpcDigest, selectorDigest, shared.Uint32BE(lastVer), queryHeight)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	return &types.QueryShieldCircuitsResponse{
		Circuits: circuits,
		Page: shared.QueryPageResponseV1{
			NextPageToken: nextToken,
		},
	}, nil
}

func (q *queryServer) DepositorTotal(ctx context.Context, req *types.QueryShieldDepositorTotalRequest) (*types.QueryShieldDepositorTotalResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	depBytes, _, err := q.k.canonicalAddress("depositor_address", req.DepositorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	rec, err := q.k.DepositorTotals.Get(ctx, depBytes)
	if errors.Is(err, collections.ErrNotFound) {
		return &types.QueryShieldDepositorTotalResponse{TotalDeposited: shared.NewAmount(0)}, nil
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryShieldDepositorTotalResponse{TotalDeposited: rec.TotalDeposited}, nil
}
