package keeper

import (
	"bytes"
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/node/x/task/types"
)

// V1AuditMaterial is the material view of one task's V1 audit (C4 §2.4 第 3
// 项). It is a projection of C1's TaskAuditMetaState and C2's
// MaterialLockState; the trigger kind and audit rate are deliberately left out
// (C4-C7 third-round ruling 3). A task without a core is NotFound; a task
// without a V1 audit answers audit_known false.
func (q *queryServer) V1AuditMaterial(ctx context.Context, req *types.QueryV1AuditMaterialRequest) (*types.QueryV1AuditMaterialResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	taskKey, err := requireQueryHash32("task_id", req.TaskId)
	if err != nil {
		return nil, err
	}
	if _, err := q.k.TaskCore.Get(ctx, taskKey); err != nil {
		if errIsNotFound(err) {
			return nil, status.Error(codes.NotFound, "task is unknown")
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	view := &types.V1AuditMaterialViewV1{TaskId: append([]byte(nil), req.TaskId...)}
	meta, err := q.k.V1.AuditMeta.Get(ctx, taskKey)
	switch {
	case err == nil:
		view.AuditKnown, view.Sampled, view.Conclusion = true, meta.Sampled, meta.Conclusion
		view.DrawHeight, view.AnchorHeight, view.Worker = meta.DrawHeight, meta.AnchorHeight, meta.Worker
	case !errIsNotFound(err):
		return nil, status.Error(codes.Internal, err.Error())
	}
	lock, err := q.k.V1C2.MaterialLock.Get(ctx, taskKey)
	switch {
	case err == nil:
		view.MaterialKnown, view.Material = true, &lock
	case !errIsNotFound(err):
		return nil, status.Error(codes.Internal, err.Error())
	}
	panel, err := q.k.V1C3.Panel.Get(ctx, taskKey)
	switch {
	case err == nil:
		view.Panel = &panel
		refs, err := q.k.v1C4ReferenceVerifiersFor(ctx, panel.ModelId, panel.RequiredEnvClassId, v1C4MaxReferenceVerifiersInView)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		view.ReferenceVerifiers = refs
	case !errIsNotFound(err):
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryV1AuditMaterialResponse{View: view}, nil
}

// v1C4MaxReferenceVerifiersInView bounds the reference Verifiers one material
// view lists.
const v1C4MaxReferenceVerifiersInView = 64

// v1C4ReferenceVerifiersFor lists, in key order and at most limit, the active
// reference Verifiers registered for a model and environment class. The
// registry is governance-maintained and small; the walk stops at limit
// matches (query only, never in a transaction).
func (k Keeper) v1C4ReferenceVerifiersFor(ctx context.Context, modelID []byte, envClass string, limit int) ([]string, error) {
	iter, err := k.V1C3.Reference.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []string
	for ; iter.Valid() && len(out) < limit; iter.Next() {
		ref, err := iter.Value()
		if err != nil {
			return nil, err
		}
		if !ref.Active || !containsBytes(ref.ModelIds, modelID) || !containsString(ref.EnvClassIds, envClass) {
			continue
		}
		out = append(out, ref.OperatorAddress)
	}
	return out, nil
}

func containsBytes(list [][]byte, want []byte) bool {
	for _, item := range list {
		if bytes.Equal(item, want) {
			return true
		}
	}
	return false
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// V1DrawHeightSeed returns the V1 audit draw seed of one anchor height (C4 §2.4
// 第 3 项), so that a Worker or Task Builder can recompute the draw.
func (q *queryServer) V1DrawHeightSeed(ctx context.Context, req *types.QueryV1DrawHeightSeedRequest) (*types.QueryV1DrawHeightSeedResponse, error) {
	if req == nil || req.AnchorHeight == 0 {
		return nil, status.Error(codes.InvalidArgument, "anchor_height must be positive")
	}
	seed, err := q.k.V1.DrawHeight.Get(ctx, req.AnchorHeight)
	if err != nil {
		if errIsNotFound(err) {
			return nil, status.Error(codes.NotFound, "no draw seed row at this anchor height")
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryV1DrawHeightSeedResponse{Seed: &seed}, nil
}

// V1OutageClock returns the global V1 outage clock (C4 code audit round 2 N2):
// a Task Builder in a self-declared outage polls it to notice that another
// Builder lifted the single manual outage switch.
func (q *queryServer) V1OutageClock(ctx context.Context, req *types.QueryV1OutageClockRequest) (*types.QueryV1OutageClockResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	clock, found, err := q.k.v1Clock(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return &types.QueryV1OutageClockResponse{Height: height}, nil
	}
	// Package B (第 10 项): the per-declarer rows; a Task Builder checks its
	// own. At most the active BuilderSet plus x/gov.
	declarations, _, err := q.k.v1Declarations(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryV1OutageClockResponse{
		Known: true, Clock: &clock, Height: height,
		ManualOutageInForce: clock.ManualOutageActive && height < clock.ManualOutageExpiresHeight,
		Declarations:        declarations,
	}, nil
}

// V1MaterialHolderStats returns a holding Task Builder's false-report rulings
// and the material reports it left unruled (package B, audit round 1 问题 4).
func (q *queryServer) V1MaterialHolderStats(ctx context.Context, req *types.QueryV1MaterialHolderStatsRequest) (*types.QueryV1MaterialHolderStatsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	raw, holder, err := q.k.canonicalAddress("holder_builder", req.HolderBuilder)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	stats, err := q.k.V1PB.HolderStats.Get(ctx, raw)
	if errIsNotFound(err) {
		return &types.QueryV1MaterialHolderStatsResponse{Stats: types.V1HolderDisputeStatsState{HolderBuilder: holder}}, nil
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &types.QueryV1MaterialHolderStatsResponse{Stats: stats}, nil
}
