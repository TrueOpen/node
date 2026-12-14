package keeper

import (
	"context"

	"cosmossdk.io/collections"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/node/x/task/types"
)

// v1DispatchPausesScanMax bounds the backlog rows one V1DispatchPauses call
// reads. A row exists only for a (model, environment class) a V1 task ever
// reached, at most MaxModelEnvClassesV1 per model; a model-restricted call
// reads at most that model's rows.
const v1DispatchPausesScanMax = 4096

// OperatorEnvClass returns the environment class an operator declared
// (CHAINFIX1). The chain keeps one class per operator; with model_id the
// answer also says whether that model's audit configuration allows it, which
// is the environment class half of the V1 dispatch admission.
func (q *queryServer) OperatorEnvClass(ctx context.Context, req *types.QueryOperatorEnvClassRequest) (*types.QueryOperatorEnvClassResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	raw, _, err := q.k.canonicalAddress("operator_address", req.OperatorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(req.ModelId) != 0 && len(req.ModelId) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "model_id must be empty or Hash32")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	state, err := q.k.V1C3.EnvClass.Get(ctx, raw)
	if errIsNotFound(err) {
		return &types.QueryOperatorEnvClassResponse{Height: height}, nil
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	response := &types.QueryOperatorEnvClassResponse{Declared: true, State: state, Height: height}
	if len(req.ModelId) == 0 {
		return response, nil
	}
	audit, ok := q.k.v1Hub()
	if !ok {
		return nil, status.Error(codes.Internal, "the Hub keeper does not support the V1 audit")
	}
	config, found, err := audit.GetModelAuditConfig(ctx, req.ModelId)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if found {
		for _, id := range config.AllowedEnvClassIds {
			if id == state.EnvClassId {
				response.AllowedForModel = true
				break
			}
		}
	}
	return response, nil
}

// V1DispatchPauses lists the V1 dispatch pauses in force (CHAINFIX1): a
// (model, environment class) paused for its reference backlog (reason 1)
// and one that lost its reference coverage (reason 2), each with the height
// it started. A pair paused for both appears twice.
func (q *queryServer) V1DispatchPauses(ctx context.Context, req *types.QueryV1DispatchPausesRequest) (*types.QueryV1DispatchPausesResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if len(req.ModelId) != 0 && len(req.ModelId) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "model_id must be empty or Hash32")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	var ranger collections.Ranger[collections.Pair[types.Hash32Key, types.Hash32Key]]
	if len(req.ModelId) != 0 {
		ranger = collections.NewPrefixedPairRange[types.Hash32Key, types.Hash32Key](types.Hash32Key(req.ModelId))
	}
	iter, err := q.k.V1C3.Backlog.Iterate(ctx, ranger)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer iter.Close()
	response := &types.QueryV1DispatchPausesResponse{Pauses: []types.V1DispatchPauseEntryV1{}, Height: height}
	scanned := 0
	for ; iter.Valid(); iter.Next() {
		if scanned == v1DispatchPausesScanMax {
			response.Truncated = true
			break
		}
		scanned++
		backlog, err := iter.Value()
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if backlog.PausedNewDispatch {
			response.Pauses = append(response.Pauses, types.V1DispatchPauseEntryV1{
				ModelId: v1CloneBytes(backlog.ModelId), EnvClassId: backlog.EnvClassId,
				Reason: types.V1BacklogPauseReasonReference, SinceHeight: backlog.PausedAtHeight, PauseSeq: backlog.PauseSeq,
			})
		}
		if backlog.UncoveredSinceHeight != 0 {
			response.Pauses = append(response.Pauses, types.V1DispatchPauseEntryV1{
				ModelId: v1CloneBytes(backlog.ModelId), EnvClassId: backlog.EnvClassId,
				Reason: types.V1BacklogPauseReasonUncovered, SinceHeight: backlog.UncoveredSinceHeight, PauseSeq: backlog.PauseSeq,
			})
		}
	}
	return response, nil
}

// v1VerifierTasksScanMax bounds the rows one V1VerifierTasks call reads in
// each of its two scans.
const v1VerifierTasksScanMax = 1024

// V1VerifierTasks lists the V1 tasks not concluded a Verifier is bound to
// (CHAINFIX1, package C G2): its seats and standing substitutions
// (VerifierTaskIdx), then, for an active reference Verifier, the covered
// tasks with the reference group. The second scan reads at most
// v1VerifierTasksScanMax panels and hands back a cursor.
func (q *queryServer) V1VerifierTasks(ctx context.Context, req *types.QueryV1VerifierTasksRequest) (*types.QueryV1VerifierTasksResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	raw, operator, err := q.k.canonicalAddress("verifier", req.Verifier)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(req.ReferenceScanAfter) != 0 && len(req.ReferenceScanAfter) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "reference_scan_after must be empty or Hash32")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	response := &types.QueryV1VerifierTasksResponse{Tasks: []types.V1VerifierTaskEntryV1{}, Height: height}
	// listed maps a task id to its entry, for lookups only.
	listed := map[string]int{}
	if len(req.ReferenceScanAfter) == 0 {
		iter, err := q.k.V1C3.VerifierTaskIdx.Iterate(ctx, collections.NewPrefixedPairRange[types.AddrKey, types.Hash32Key](types.AddrKey(raw)))
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		for scanned := 0; iter.Valid(); iter.Next() {
			if scanned == v1VerifierTasksScanMax {
				// Rows left past the bound (round 1 L1): say so.
				response.SeatsTruncated = true
				break
			}
			scanned++
			key, err := iter.Key()
			if err != nil {
				_ = iter.Close()
				return nil, status.Error(codes.Internal, err.Error())
			}
			taskID := []byte(key.K2())
			panel, err := q.k.V1C3.Panel.Get(ctx, types.NewTaskKey(taskID))
			if err != nil {
				continue
			}
			entry := types.V1VerifierTaskEntryV1{TaskId: v1CloneBytes(taskID)}
			vote, found, err := q.k.v1GetVote(ctx, taskID, operator)
			if err != nil {
				_ = iter.Close()
				return nil, status.Error(codes.Internal, err.Error())
			}
			if found {
				entry.IsReference, entry.Seated = vote.IsReference, v1IsOccupant(panel, vote)
			} else {
				entry.IsReference = panel.BackupReferenceVerifier == operator
			}
			listed[string(taskID)] = len(response.Tasks)
			response.Tasks = append(response.Tasks, entry)
		}
		if err := iter.Close(); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	ref, err := q.k.V1C3.Reference.Get(ctx, raw)
	if errIsNotFound(err) || (err == nil && !ref.Active) {
		return response, nil
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	var ranger collections.Ranger[types.TaskKey]
	if len(req.ReferenceScanAfter) != 0 {
		ranger = new(collections.Range[types.TaskKey]).StartExclusive(types.TaskKey(req.ReferenceScanAfter))
	}
	iter, err := q.k.V1C3.Panel.Iterate(ctx, ranger)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer iter.Close()
	var last []byte
	for scanned := 0; iter.Valid(); iter.Next() {
		if scanned == v1VerifierTasksScanMax {
			// Bound reached with panels left: continue after the last one read.
			response.ReferenceScanNext = v1CloneBytes(last)
			break
		}
		scanned++
		key, err := iter.Key()
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		last = key
		panel, err := iter.Value()
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE || !v1ReferenceCovers(ref, panel.ModelId, panel.RequiredEnvClassId) {
			continue
		}
		if index, seen := listed[string(panel.TaskId)]; seen {
			// A reference seat or substitute of the task: also with the group.
			response.Tasks[index].IsReference, response.Tasks[index].ReferenceStage = true, true
			continue
		}
		response.Tasks = append(response.Tasks, types.V1VerifierTaskEntryV1{
			TaskId: v1CloneBytes(panel.TaskId), IsReference: true, ReferenceStage: true,
		})
	}
	return response, nil
}

// V1PanelVote returns one V1 panel seat row (CHAINFIX1, package C G3).
func (q *queryServer) V1PanelVote(ctx context.Context, req *types.QueryV1PanelVoteRequest) (*types.QueryV1PanelVoteResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if _, err := requireQueryHash32("task_id", req.TaskId); err != nil {
		return nil, err
	}
	_, operator, err := q.k.canonicalAddress("verifier", req.Verifier)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	vote, found, err := q.k.v1GetVote(ctx, req.TaskId, operator)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return &types.QueryV1PanelVoteResponse{}, nil
	}
	return &types.QueryV1PanelVoteResponse{Found: true, Vote: vote}, nil
}

// V1TaskBillingInputs returns what a Verifier's billing check needs of the
// order (CHAINFIX1, package C G5/G6): the user's attested input token count
// when the input-token rule kept one, and the order's work units W.
func (q *queryServer) V1TaskBillingInputs(ctx context.Context, req *types.QueryV1TaskBillingInputsRequest) (*types.QueryV1TaskBillingInputsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	taskKey, err := requireQueryHash32("task_id", req.TaskId)
	if err != nil {
		return nil, err
	}
	core, err := q.k.TaskCore.Get(ctx, taskKey)
	if errIsNotFound(err) {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	budget, err := q.k.TaskBudget.Get(ctx, taskKey)
	if err != nil {
		return nil, status.Error(codes.Internal, "task has no budget")
	}
	response := &types.QueryV1TaskBillingInputsResponse{WorkUnits: budget.MaxOutputTokens, TaskType: core.TaskType}
	count, err := q.k.TaskInputTokenStatement.Get(ctx, taskKey)
	switch {
	case err == nil:
		response.InputTokenCountKnown, response.InputTokenCount = true, count
	case !errIsNotFound(err):
		return nil, status.Error(codes.Internal, err.Error())
	}
	return response, nil
}
