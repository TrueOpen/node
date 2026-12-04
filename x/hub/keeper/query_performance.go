package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func validQueryDuty(duty shared.Duty) bool {
	return duty == shared.Duty_DUTY_WORKER || duty == shared.Duty_DUTY_VERIFIER
}

// queryToday is the counting day at the query height, which readers of raw
// ring slots need because idle rows keep stale slots.
func (q queryServer) queryToday(ctx context.Context) (types.HubParamsV2, uint64, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return types.HubParamsV2{}, 0, status.Error(codes.Internal, "params unavailable")
	}
	today, err := q.k.PerformanceToday(ctx, params, sdkContextHeight(sdk.UnwrapSDKContext(ctx)))
	if err != nil {
		return types.HubParamsV2{}, 0, status.Error(codes.Internal, "performance day unavailable")
	}
	return params, today, nil
}

func (q queryServer) PerformanceCounter(ctx context.Context, req *types.QueryPerformanceCounterRequest) (*types.QueryPerformanceCounterResponse, error) {
	if req == nil || len(req.BucketId) != shared.Hash32KeySize || !validQueryDuty(req.Duty) {
		return nil, status.Error(codes.InvalidArgument, "operator_address, bucket_id and duty are required")
	}
	_, operator, err := q.k.requireCanonicalAddress("operator_address", req.OperatorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	row, err := q.k.PerformanceCounter.Get(ctx, types.NewPerformanceCounterKey(operator, req.BucketId, req.Duty))
	if errors.Is(err, collections.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "performance counter not found")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "performance counter unavailable")
	}
	_, today, err := q.queryToday(ctx)
	if err != nil {
		return nil, err
	}
	return &types.QueryPerformanceCounterResponse{Counter: row, CurrentDay: today}, nil
}

func (q queryServer) PerformanceBucketTotals(ctx context.Context, req *types.QueryPerformanceBucketTotalsRequest) (*types.QueryPerformanceBucketTotalsResponse, error) {
	if req == nil || len(req.BucketId) != shared.Hash32KeySize || !validQueryDuty(req.Duty) {
		return nil, status.Error(codes.InvalidArgument, "bucket_id and duty are required")
	}
	row, err := q.k.PerformanceBucketTotals.Get(ctx, types.NewPerformanceBucketKey(req.BucketId, req.Duty))
	if errors.Is(err, collections.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "performance bucket totals not found")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "performance bucket totals unavailable")
	}
	_, today, err := q.queryToday(ctx)
	if err != nil {
		return nil, err
	}
	return &types.QueryPerformanceBucketTotalsResponse{Totals: row, CurrentDay: today}, nil
}

func (q queryServer) PerformanceBucketID(ctx context.Context, req *types.QueryPerformanceBucketIDRequest) (*types.QueryPerformanceBucketIDResponse, error) {
	if req == nil || len(req.ModelId) != shared.Hash32KeySize || req.ProfileVersion == 0 {
		return nil, status.Error(codes.InvalidArgument, "model_id and profile_version are required")
	}
	profile, err := q.k.GetProfile(ctx, req.ModelId, req.ProfileVersion)
	if err != nil {
		return nil, status.Error(codes.NotFound, "profile not found")
	}
	bucket, mode, err := types.ProfilePerformanceBucket(profile)
	if err != nil {
		return nil, status.Error(codes.Internal, "performance bucket unavailable")
	}
	return &types.QueryPerformanceBucketIDResponse{BucketId: bucket, VerificationMode: mode}, nil
}

func (q queryServer) PenaltyState(ctx context.Context, req *types.QueryPenaltyStateRequest) (*types.QueryPenaltyStateResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	_, operator, err := q.k.requireCanonicalAddress("operator_address", req.OperatorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, "params unavailable")
	}
	response := &types.QueryPenaltyStateResponse{States: []types.PenaltyState{}}
	for _, duty := range []shared.Duty{shared.Duty_DUTY_WORKER, shared.Duty_DUTY_VERIFIER} {
		factor := uint32(types.CandidateWeightScale)
		state, err := q.k.PenaltyState.Get(ctx, types.NewPenaltyStateKey(operator, duty))
		if err == nil {
			response.States = append(response.States, state)
			factor = types.PenaltyFactorPPM(state, params.DispatchWeight)
		} else if !errors.Is(err, collections.ErrNotFound) {
			return nil, status.Error(codes.Internal, "penalty state unavailable")
		}
		if duty == shared.Duty_DUTY_WORKER {
			response.WorkerPenaltyFactorPpm = factor
		} else {
			response.VerifierPenaltyFactorPpm = factor
		}
	}
	return response, nil
}

// previewScores scores a counter row against the live bucket totals and the
// member count of the previous snapshot (the build that targeted the current
// epoch), as the next build will; the build in progress has no final count.
// For reference only: dispatch reads the scores frozen into snapshot members.
func (q queryServer) previewScores(ctx context.Context, params types.HubParamsV2, today uint64, row types.PerformanceCounterState, anchor bool) (types.PerformanceScores, error) {
	totals, err := q.k.loadBucketTotals(ctx, row.BucketId, row.Duty)
	if err != nil {
		return types.PerformanceScores{}, err
	}
	settled, speedSum, speedCount := totals.Window(today)
	epoch := epochForHeight(sdkContextHeight(sdk.UnwrapSDKContext(ctx)), normalizedEpochLengthBlocks(params))
	members := uint64(0)
	build, err := q.k.PerformanceBuildBucket.Get(ctx, types.NewPerformanceBuildBucketKey(epoch, row.BucketId, row.Duty))
	if err == nil {
		members = uint64(build.MembersCurrent)
	} else if !errors.Is(err, collections.ErrNotFound) {
		return types.PerformanceScores{}, err
	}
	return types.ComputePerformanceScores(types.PerformanceScoreInputs{
		Params: params.DispatchWeight, AnchorBucket: anchor, Today: today, Counter: row,
		Reference: types.BucketReference{Settled: settled, SpeedSum: speedSum, SpeedCount: speedCount, PreviousMembers: members},
	})
}

func (q queryServer) PerformanceScorePreview(ctx context.Context, req *types.QueryPerformanceScorePreviewRequest) (*types.QueryPerformanceScorePreviewResponse, error) {
	if req == nil || len(req.ModelId) != shared.Hash32KeySize || req.ProfileVersion == 0 || !validQueryDuty(req.Duty) {
		return nil, status.Error(codes.InvalidArgument, "operator_address, model_id, profile_version and duty are required")
	}
	_, operator, err := q.k.requireCanonicalAddress("operator_address", req.OperatorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	profile, err := q.k.GetProfile(ctx, req.ModelId, req.ProfileVersion)
	if err != nil {
		return nil, status.Error(codes.NotFound, "profile not found")
	}
	bucket, mode, err := types.ProfilePerformanceBucket(profile)
	if err != nil {
		return nil, status.Error(codes.Internal, "performance bucket unavailable")
	}
	params, today, err := q.queryToday(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.k.loadPerformanceCounter(ctx, operator, bucket, req.Duty)
	if err != nil {
		return nil, status.Error(codes.Internal, "performance counter unavailable")
	}
	scores, err := q.previewScores(ctx, params, today, row, mode == types.VerificationModeAnchor)
	if err != nil {
		return nil, status.Error(codes.Internal, "performance score unavailable")
	}
	return &types.QueryPerformanceScorePreviewResponse{
		BucketId: bucket, ItemScoresPpm: scores.ItemScoresPPM[:], PerformancePpm: scores.ScorePPM, NewbieAdjustedPpm: scores.AdjustedPPM,
	}, nil
}

// PerformanceScores pages every counter row in key order with its preview
// scores and the duty's current penalty factor.
func (q queryServer) PerformanceScores(ctx context.Context, req *types.QueryPerformanceScoresRequest) (*types.QueryPerformanceScoresResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	scope, err := newRegistryPageScope(q, ctx, shared.QueryRPCHubPerformanceScoresV1, req.Page, q.k.PerformanceCounter.KeyCodec(), func(key types.PerformanceCounterKeyTriple) error {
		if _, _, err := q.k.requireCanonicalAddress("operator_address", key.K1()); err != nil || len(key.K2()) != shared.Hash32KeySize || !validQueryDuty(shared.Duty(key.K3())) {
			return status.Error(codes.InvalidArgument, "non-canonical performance counter key")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	params, today, err := q.queryToday(ctx)
	if err != nil {
		return nil, err
	}
	iter, err := q.k.PerformanceCounter.Iterate(ctx, scope.walkRange())
	if err != nil {
		return nil, status.Error(codes.Internal, "performance counter store unavailable")
	}
	defer iter.Close()
	var anchorBuckets map[string]bool
	response := &types.QueryPerformanceScoresResponse{Entries: []types.PerformanceScoreEntryV1{}}
	var pageKeys [][]byte
	more := false
	for ; iter.Valid(); iter.Next() {
		if uint32(len(response.Entries)) >= scope.limit {
			more = true
			break
		}
		entry, err := iter.KeyValue()
		if err != nil {
			return nil, status.Error(codes.Internal, "performance counter row unavailable")
		}
		row := entry.Value
		// The mode only changes Verifier thresholds. A bucket id is a hash, so
		// the anchor buckets are found once per page from the profiles.
		if row.Duty == shared.Duty_DUTY_VERIFIER && anchorBuckets == nil {
			if anchorBuckets, err = q.anchorPerformanceBuckets(ctx); err != nil {
				return nil, status.Error(codes.Internal, "profile store unavailable")
			}
		}
		scores, err := q.previewScores(ctx, params, today, row, anchorBuckets[string(row.BucketId)])
		if err != nil {
			return nil, status.Error(codes.Internal, "performance score unavailable")
		}
		factor, err := q.k.penaltyFactor(ctx, params, row.OperatorAddress, row.Duty)
		if err != nil {
			return nil, status.Error(codes.Internal, "penalty state unavailable")
		}
		candidate := append(response.Entries, types.PerformanceScoreEntryV1{
			OperatorAddress: row.OperatorAddress, BucketId: row.BucketId, Duty: row.Duty,
			ItemScoresPpm: append([]uint32(nil), scores.ItemScoresPPM[:]...), PerformancePpm: scores.ScorePPM,
			NewbieAdjustedPpm: scores.AdjustedPPM, PenaltyFactorPpm: factor,
		})
		if (&types.QueryPerformanceScoresResponse{Entries: candidate}).Size() > scope.responseByteCap() {
			if len(response.Entries) == 0 {
				return nil, status.Error(codes.ResourceExhausted, "one entry exceeds the response byte cap")
			}
			more = true
			break
		}
		pageKey, err := encodeCollectionKey(q.k.PerformanceCounter.KeyCodec(), entry.Key)
		if err != nil {
			return nil, status.Error(codes.Internal, "could not encode performance page key")
		}
		response.Entries, pageKeys = candidate, append(pageKeys, pageKey)
	}
	if !more {
		return response, nil
	}
	rows, next, err := scope.fitRowsWithToken(len(response.Entries), pageKeysAt(pageKeys), func(rows int, token []byte) int {
		return (&types.QueryPerformanceScoresResponse{Entries: response.Entries[:rows], Page: shared.QueryPageResponseV1{NextPageToken: token}}).Size()
	})
	if err != nil {
		return nil, err
	}
	response.Entries = response.Entries[:rows]
	response.Page = shared.QueryPageResponseV1{NextPageToken: next}
	return response, nil
}

// CandidateSlotWaitlist pages the waitlist in key order: bonded nodes by bond,
// highest first, then nodes without a bond by arrival.
func (q queryServer) CandidateSlotWaitlist(ctx context.Context, req *types.QueryCandidateSlotWaitlistRequest) (*types.QueryCandidateSlotWaitlistResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	scope, err := newRegistryPageScope(q, ctx, shared.QueryRPCHubCandidateSlotWaitlistV1, req.Page, q.k.CandidateSlotWaitlist.KeyCodec(), func(key types.CandidateSlotWaitlistKeyTriple) error {
		if key.K1() > types.CandidateSlotClassUnbonded {
			return status.Error(codes.InvalidArgument, "non-canonical waitlist key")
		}
		if _, _, err := q.k.requireCanonicalAddress("operator_address", key.K3()); err != nil {
			return status.Error(codes.InvalidArgument, "non-canonical waitlist key")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	iter, err := q.k.CandidateSlotWaitlist.Iterate(ctx, scope.walkRange())
	if err != nil {
		return nil, status.Error(codes.Internal, "waitlist store unavailable")
	}
	defer iter.Close()
	response := &types.QueryCandidateSlotWaitlistResponse{Entries: []types.CandidateSlotWaitlistState{}}
	var pageKeys [][]byte
	more := false
	for ; iter.Valid(); iter.Next() {
		if uint32(len(response.Entries)) >= scope.limit {
			more = true
			break
		}
		entry, err := iter.KeyValue()
		if err != nil {
			return nil, status.Error(codes.Internal, "waitlist row unavailable")
		}
		candidate := append(response.Entries, entry.Value)
		if (&types.QueryCandidateSlotWaitlistResponse{Entries: candidate}).Size() > scope.responseByteCap() {
			if len(response.Entries) == 0 {
				return nil, status.Error(codes.ResourceExhausted, "one entry exceeds the response byte cap")
			}
			more = true
			break
		}
		pageKey, err := encodeCollectionKey(q.k.CandidateSlotWaitlist.KeyCodec(), entry.Key)
		if err != nil {
			return nil, status.Error(codes.Internal, "could not encode waitlist page key")
		}
		response.Entries, pageKeys = candidate, append(pageKeys, pageKey)
	}
	if !more {
		return response, nil
	}
	rows, next, err := scope.fitRowsWithToken(len(response.Entries), pageKeysAt(pageKeys), func(rows int, token []byte) int {
		return (&types.QueryCandidateSlotWaitlistResponse{Entries: response.Entries[:rows], Page: shared.QueryPageResponseV1{NextPageToken: token}}).Size()
	})
	if err != nil {
		return nil, err
	}
	response.Entries = response.Entries[:rows]
	response.Page = shared.QueryPageResponseV1{NextPageToken: next}
	return response, nil
}

// anchorPerformanceBuckets lists the buckets of profiles that require the
// anchor opening evidence.
func (q queryServer) anchorPerformanceBuckets(ctx context.Context) (map[string]bool, error) {
	iter, err := q.k.Profile.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	buckets := map[string]bool{}
	for ; iter.Valid(); iter.Next() {
		profile, err := iter.Value()
		if err != nil {
			return nil, err
		}
		bucket, mode, err := types.ProfilePerformanceBucket(profile)
		if err != nil {
			return nil, err
		}
		if mode == types.VerificationModeAnchor {
			buckets[string(bucket)] = true
		}
	}
	return buckets, nil
}
