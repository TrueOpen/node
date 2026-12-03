package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// capturePerformanceFacts writes the weight rule 2 facts into captured inputs:
// the stake class, both penalty factors and, per profile, the bucket and the
// newbie-adjusted score of each duty the node can serve. They are written from
// the shadow period on; only a rule 2 snapshot reads them.
func (k Keeper) capturePerformanceFacts(ctx context.Context, params types.HubParamsV2, operator string, epoch uint64, inputs *types.CandidateWeightInputsV1, capabilities map[string]types.ModelCapabilityState) error {
	active, err := shared.ParseAmount(inputs.ActiveBond)
	if err != nil {
		return err
	}
	inputs.Staked = active > 0
	if inputs.WorkerPenaltyFactorPpm, err = k.penaltyFactor(ctx, params, operator, shared.DutyWorker); err != nil {
		return err
	}
	if inputs.VerifierPenaltyFactorPpm, err = k.penaltyFactor(ctx, params, operator, shared.DutyVerifier); err != nil {
		return err
	}
	today, err := k.PerformanceToday(ctx, params, candidatePoolContextHeight(ctx))
	if err != nil {
		return err
	}
	for _, input := range inputs.Profiles {
		profile, err := k.GetProfile(ctx, input.ModelId, input.ProfileVersion)
		if err != nil {
			return err
		}
		bucket, mode, err := types.ProfilePerformanceBucket(profile)
		if err != nil {
			return err
		}
		input.BucketId = bucket
		capability := capabilities[string(input.ModelId)]
		anchor := mode == types.VerificationModeAnchor
		if input.InferenceCapable {
			if input.WorkerPerformancePpm, err = k.capturedScore(ctx, params, operator, bucket, shared.DutyWorker, anchor, epoch, today); err != nil {
				return err
			}
		}
		if servesVerifierDuty(capability, anchor) {
			if input.VerifierPerformancePpm, err = k.capturedScore(ctx, params, operator, bucket, shared.DutyVerifier, anchor, epoch, today); err != nil {
				return err
			}
		}
	}
	return nil
}

// servesVerifierDuty reports whether a node can be drawn for the Verifier duty
// of a bucket. The duty follows the bucket's verification mode: a logprob
// bucket draws Verifiers with the verification capability, and an anchor-audit
// bucket draws only panel members, who need the audit capability. Scoring the
// other capability would count members the bucket never draws.
func servesVerifierDuty(capability types.ModelCapabilityState, anchor bool) bool {
	if anchor {
		return capability.AuditCapability
	}
	return capability.VerificationCapability
}

func (k Keeper) capturedScore(ctx context.Context, params types.HubParamsV2, operator string, bucket []byte, duty shared.Duty, anchor bool, epoch, today uint64) (uint32, error) {
	reference, err := k.buildBucketReference(ctx, epoch, bucket, duty, today)
	if err != nil {
		return 0, err
	}
	counter, err := k.loadPerformanceCounter(ctx, operator, bucket, duty)
	if err != nil {
		return 0, err
	}
	scores, err := types.ComputePerformanceScores(types.PerformanceScoreInputs{
		Params: params.DispatchWeight, AnchorBucket: anchor, Today: today, Reference: reference, Counter: counter,
	})
	if err != nil {
		return 0, err
	}
	return scores.AdjustedPPM, nil
}

// buildBucketReference freezes a bucket's 7-day totals the first time a build
// touches it, so every member of one snapshot scores against the same totals,
// and reads the previous build's member count as the per-member reference.
func (k Keeper) buildBucketReference(ctx context.Context, epoch uint64, bucket []byte, duty shared.Duty, today uint64) (types.BucketReference, error) {
	key := types.NewPerformanceBuildBucketKey(epoch, bucket, duty)
	row, err := k.PerformanceBuildBucket.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		totals, err := k.loadBucketTotals(ctx, bucket, duty)
		if err != nil {
			return types.BucketReference{}, err
		}
		settled, speedSum, speedCount := totals.Window(today)
		row = types.PerformanceBuildBucketState{
			TargetEpoch: epoch, BucketId: append([]byte(nil), bucket...), Duty: duty,
			Settled_7D: settled, SpeedSum_7D: speedSum, SpeedCount_7D: speedCount,
		}
		if err := k.PerformanceBuildBucket.Set(ctx, key, row); err != nil {
			return types.BucketReference{}, err
		}
	} else if err != nil {
		return types.BucketReference{}, err
	}
	previous := uint64(0)
	if epoch > 0 {
		prior, err := k.PerformanceBuildBucket.Get(ctx, types.NewPerformanceBuildBucketKey(epoch-1, bucket, duty))
		if err == nil {
			previous = uint64(prior.MembersCurrent)
		} else if !errors.Is(err, collections.ErrNotFound) {
			return types.BucketReference{}, err
		}
	}
	return types.BucketReference{Settled: row.Settled_7D, SpeedSum: row.SpeedSum_7D, SpeedCount: row.SpeedCount_7D, PreviousMembers: previous}, nil
}

// memberBuckets is the set of (bucket, duty) a member serves: a duty counts
// when its frozen score is set, which capture does only for a capable duty.
func memberBuckets(inputs *types.CandidateWeightInputsV1) []types.PerformanceBucketKeyPair {
	if inputs == nil {
		return nil
	}
	var out []types.PerformanceBucketKeyPair
	add := func(bucket []byte, duty shared.Duty) {
		for _, existing := range out {
			if bytes.Equal(existing.K1(), bucket) && existing.K2() == int32(duty) {
				return
			}
		}
		out = append(out, types.NewPerformanceBucketKey(bucket, duty))
	}
	for _, profile := range inputs.Profiles {
		if profile == nil || len(profile.BucketId) == 0 {
			continue
		}
		if profile.WorkerPerformancePpm > 0 {
			add(profile.BucketId, shared.DutyWorker)
		}
		if profile.VerifierPerformancePpm > 0 {
			add(profile.BucketId, shared.DutyVerifier)
		}
	}
	return out
}

// replaceBuildMember writes or removes a member row of the epoch being built
// and moves the per-bucket member counts from the old row to the new one, so
// a segment rebuilt twice or a member refreshed by a bond change is counted
// once.
func (k Keeper) replaceBuildMember(ctx context.Context, key types.CandidatePoolMemberKeyPair, epoch uint64, next *types.CandidatePoolMemberState) error {
	var previous *types.CandidateWeightInputsV1
	row, err := k.ReadCandidatePoolMember(ctx, key)
	if err == nil {
		previous = row.WeightInputs
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.shiftBuildBucketMembers(ctx, epoch, memberBuckets(previous), false); err != nil {
		return err
	}
	if next == nil {
		if err := k.CandidatePoolMember.Remove(ctx, key); err != nil && !errors.Is(err, collections.ErrNotFound) {
			return err
		}
		return nil
	}
	if err := k.shiftBuildBucketMembers(ctx, epoch, memberBuckets(next.WeightInputs), true); err != nil {
		return err
	}
	return k.WriteCandidatePoolMember(ctx, key, *next)
}

func (k Keeper) shiftBuildBucketMembers(ctx context.Context, epoch uint64, buckets []types.PerformanceBucketKeyPair, add bool) error {
	for _, bucket := range buckets {
		key := types.NewPerformanceBuildBucketKey(epoch, bucket.K1(), shared.Duty(bucket.K2()))
		row, err := k.PerformanceBuildBucket.Get(ctx, key)
		if errors.Is(err, collections.ErrNotFound) {
			if !add {
				continue
			}
			row = types.PerformanceBuildBucketState{TargetEpoch: epoch, BucketId: append([]byte(nil), bucket.K1()...), Duty: shared.Duty(bucket.K2())}
		} else if err != nil {
			return err
		}
		switch {
		case add:
			row.MembersCurrent = saturatingIncUint32(row.MembersCurrent)
		case row.MembersCurrent > 0:
			row.MembersCurrent--
		}
		if err := k.PerformanceBuildBucket.Set(ctx, key, row); err != nil {
			return err
		}
	}
	return nil
}

func saturatingIncUint32(v uint32) uint32 {
	if v == ^uint32(0) {
		return v
	}
	return v + 1
}

// PrunePerformanceBuildBuckets keeps the rows of the current epoch, which the
// next build reads as its previous member count, and of the epoch being built.
func (k Keeper) PrunePerformanceBuildBuckets(ctx context.Context, currentEpoch, limit uint64) (uint64, error) {
	iter, err := k.PerformanceBuildBucket.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	var keys []types.PerformanceBuildBucketKeyTriple
	for ; iter.Valid() && uint64(len(keys)) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			iter.Close()
			return 0, err
		}
		if key.K1() >= currentEpoch {
			break
		}
		keys = append(keys, key)
	}
	iter.Close()
	for _, key := range keys {
		if err := k.PerformanceBuildBucket.Remove(ctx, key); err != nil {
			return 0, err
		}
	}
	return uint64(len(keys)), nil
}
