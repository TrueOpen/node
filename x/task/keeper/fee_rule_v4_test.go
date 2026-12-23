package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math/rand"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// feeRule4Inputs rewrites settlement inputs as fee rule 4 admission would have
// written their budget: the recommended rates, the given royalty, no verify
// share on top, both maxima from the split of worker_max and both payees.
func feeRule4Inputs(t *testing.T, in settlementInputs, price, maxTokens uint64, royaltyBps uint32, builder, royaltyPayee string) settlementInputs {
	t.Helper()
	workerMax, ok := mulDivFloorRound(maxTokens, price, 1_000_000)
	require.True(t, ok)
	fee := types.TaskFeeParamsV1{
		TreasuryBps: types.RecommendedTreasuryBpsV4, BuilderBps: types.RecommendedBuilderBpsV4,
		ValidatorBps: types.RecommendedValidatorBpsV4, VerifyShareBps: types.RecommendedVerifyShareBpsV4,
	}
	builderMax, royaltyMax, err := types.FeeRuleV4Maxima(workerMax, fee, royaltyBps)
	require.NoError(t, err)
	budget := in.Budget
	budget.FeeRuleVersion = types.TaskFeeRuleVersionV4
	budget.PriceBid = shared.NewAmount(price)
	budget.MaxOutputTokens = maxTokens
	budget.WorkerMax, budget.VerifyMax = shared.NewAmount(workerMax), shared.NewAmount(0)
	budget.MaintenanceRateBpsSnapshot = 0
	budget.VerifyRatioBpsSnapshot = fee.VerifyShareBps
	budget.TreasuryBpsSnapshot, budget.ValidatorBpsSnapshot = fee.TreasuryBps, fee.ValidatorBps
	budget.RoutingFeeBpsSnapshot, budget.ModelRevenueBpsSnapshot = fee.BuilderBps, royaltyBps
	budget.RoutingFeeMax, budget.ModelRevenueMax = shared.NewAmount(builderMax), shared.NewAmount(royaltyMax)
	budget.RoutingFeePayee, budget.ModelRevenuePayee = builder, royaltyPayee
	reserved := workerMax + 1_000
	budget.OriginalReservedAmount, budget.ReservedAmount = shared.NewAmount(reserved), shared.NewAmount(reserved)
	require.NoError(t, types.ValidateTaskBudgetFeeRule(budget))
	in.Budget = budget
	return in
}

func mustAmount(t *testing.T, amount shared.Amount) uint64 {
	t.Helper()
	value, err := shared.ParseAmount(amount)
	require.NoError(t, err)
	return value
}

// The worked example of the design: a $100 order (100_000_000 uusdc) splits
// into treasury 5.50, Builder 0.25, Validator 0.25 and a pool of 94; the
// verify share of a verified task is floor(94 x 9.09%) and the Worker keeps the
// rest, while a task nobody verifies leaves all 94 to the Worker. The P1 image
// order of 0.041250 USDC splits the same way with every share floored.
func TestFeeRuleV4SplitWorkedExamples(t *testing.T) {
	split, err := types.FeeRuleV4Split(100_000_000, 550, 25, 25, 0, 909)
	require.NoError(t, err)
	require.Equal(t, types.FeeRuleV4SplitV1{
		Gross: 100_000_000, Treasury: 5_500_000, Builder: 250_000, Validator: 250_000,
		Pool: 94_000_000, Royalty: 0, Compute: 94_000_000, Verify: 8_544_600,
	}, split)

	withRoyalty, err := types.FeeRuleV4Split(100_000_000, 550, 25, 25, 2_000, 909)
	require.NoError(t, err)
	require.Equal(t, uint64(18_800_000), withRoyalty.Royalty, "20% of the 94 pool")
	require.Equal(t, uint64(75_200_000), withRoyalty.Compute)

	image, err := types.FeeRuleV4Split(41_250, 550, 25, 25, 0, 909)
	require.NoError(t, err)
	require.Equal(t, types.FeeRuleV4SplitV1{
		Gross: 41_250, Treasury: 2_268, Builder: 103, Validator: 103,
		Pool: 38_776, Royalty: 0, Compute: 38_776, Verify: 3_524,
	}, image)

	_, err = types.FeeRuleV4Split(1, 9_000, 1_000, 1, 0, 0)
	require.Error(t, err, "protocol shares above 100% are refused")
}

// Conservation of the split itself over random T and rates.
func TestFeeRuleV4SplitConservesRandomly(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	for i := 0; i < 20_000; i++ {
		gross := r.Uint64() >> uint(r.Intn(64))
		treasury, builder := uint32(r.Intn(5_001)), uint32(r.Intn(2_501))
		validator := uint32(r.Intn(int(types.BasisPointsMaximum-treasury-builder) + 1))
		royalty, verify := uint32(r.Intn(10_001)), uint32(r.Intn(10_001))
		split, err := types.FeeRuleV4Split(gross, treasury, builder, validator, royalty, verify)
		require.NoError(t, err)
		sum, overflow := shared.CheckedSumUint64(split.Treasury, split.Builder, split.Validator, split.Royalty, split.Compute)
		require.False(t, overflow)
		require.Equal(t, gross, sum, "case %d", i)
		require.LessOrEqual(t, split.Verify, split.Compute)
	}
}

// Every fee rule 4 settlement plan conserves what the user pays: for a PASS
// task the treasury, Builder, Validator, royalty, Verifier seats, audit pool
// share and Worker add up to T exactly, whatever T, royalty, cluster size and
// absent seats; everything else of the reservation is refunded; and the items
// the settled event lists add up to the reservation.
func TestFeeRuleV4PlanConservesRandomly(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	f.zeroAuditRate(t)
	f.submitReceipt(t)
	f.sampleRound(t)
	height := f.window.SelectionRandomnessHeight + 2
	ctx := f.at(int64(height))
	base, err := f.keeper.loadSettlementInputs(ctx, f.taskKey, height)
	require.NoError(t, err)
	base.FaultSummaryHash = make([]byte, types.Hash32Len)
	builder := f.operators[1]
	royaltyPayee := feeRule3ModelRegistrant(t, f.keeper)
	verifiers := make([]string, 3)
	for i := range verifiers {
		verifiers[i], err = f.keeper.addressCodec.BytesToString(bytes.Repeat([]byte{byte(0x71 + i)}, 20))
		require.NoError(t, err)
	}
	r := rand.New(rand.NewSource(44))
	sampled, unsampled := 0, 0
	for i := 0; i < 400; i++ {
		price := uint64(1 + r.Intn(5_000_000_000))
		maxTokens := uint64(1 + r.Intn(100_000))
		in := feeRule4Inputs(t, base, price, maxTokens, uint32(r.Intn(2_001)), builder, royaltyPayee)
		in.EffectiveResult.GeneratedTokenCount = uint64(r.Int63n(int64(maxTokens) + 1))
		in.Round1Cluster, in.round1SelectedVerifierCount = nil, 0
		in.AnchorOnly, in.V1Draw = true, false
		switch r.Intn(3) {
		case 0:
			// A round-1 cluster of three selected seats, some absent.
			in.AnchorOnly, in.round1SelectedVerifierCount = false, 3
			for index, verifier := range verifiers {
				if r.Intn(3) == 0 {
					continue
				}
				in.Round1Cluster = append(in.Round1Cluster, types.ConsensusClusterMemberV1{
					SelectedVerifierIndex: uint32(index), VerifierOperatorAddress: verifier,
				})
			}
			sampled++
		case 1:
			// A V1 protocol task: the verify share goes to the audit pool.
			in.V1Draw = true
			sampled++
		default:
			unsampled++
		}
		facts, id, err := f.keeper.BuildSettlementFacts(ctx, in, height)
		require.NoError(t, err)
		plan, _, err := f.keeper.BuildSettlementPlan(ctx, in, facts, id, nil)
		require.NoError(t, err, "case %d", i)
		require.Equal(t, types.TaskFeeRuleVersionV4, plan.FeeRuleVersion)

		gross, ok := mulDivFloorRound(in.EffectiveResult.GeneratedTokenCount, price, 1_000_000)
		require.True(t, ok)
		split, err := types.BudgetFeeRuleV4Split(in.Budget, gross)
		require.NoError(t, err)
		seats := uint64(0)
		for _, payout := range plan.VerifierPayouts {
			seats += mustAmount(t, payout.Net)
		}
		unpaid := mustAmount(t, plan.UnpaidSeatTotal)
		charged, overflow := shared.CheckedSumUint64(
			mustAmount(t, plan.TreasuryFee), mustAmount(t, plan.RoutingFee), mustAmount(t, plan.ValidatorFee),
			mustAmount(t, plan.ModelRevenue), mustAmount(t, plan.WorkerNet), seats, unpaid,
		)
		require.False(t, overflow)
		require.Equal(t, gross, charged, "case %d: the shares add up to T", i)
		require.Equal(t, mustAmount(t, plan.WorkerGross), mustAmount(t, plan.WorkerNet), "no maintenance under fee rule 4")
		require.Equal(t, mustAmount(t, plan.TreasuryFee)+unpaid, mustAmount(t, plan.MaintenanceFee))
		require.Equal(t, mustAmount(t, in.Budget.ReservedAmount)-gross, mustAmount(t, plan.RefundAmount))
		switch {
		case in.V1Draw:
			require.Equal(t, split.Verify, unpaid)
			require.Equal(t, split.Compute-split.Verify, mustAmount(t, plan.WorkerNet))
		case len(in.Round1Cluster) > 0 || in.round1SelectedVerifierCount > 0:
			slot := split.Verify / 3
			require.Equal(t, slot*uint64(len(in.Round1Cluster)), seats)
			require.Equal(t, split.Compute-seats, mustAmount(t, plan.WorkerNet), "absent seats stay with the Worker")
		default:
			require.Equal(t, split.Compute, mustAmount(t, plan.WorkerNet), "an unverified task leaves all of C to the Worker")
		}

		hash, err := types.SettlementPlanHash(sdkChainID(ctx), plan)
		require.NoError(t, err)
		require.NotEqual(t, [32]byte{}, hash)
		items, err := types.SettlementItems(plan, f.worker, mustCore(t, f).UserAddress, false)
		require.NoError(t, err)
		total := uint64(0)
		for _, item := range items {
			total += mustAmount(t, item.Amount)
		}
		require.Equal(t, mustAmount(t, in.Budget.ReservedAmount), total, "case %d: the items add up to the reservation", i)
	}
	require.Positive(t, sampled)
	require.Positive(t, unsampled)
}

// A task that does not pay the Worker charges no protocol share and no
// royalty: only the Verifier seats are paid, and the rest is refunded.
func TestFeeRuleV4FailedTaskChargesOnlyTheSeats(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	f.zeroAuditRate(t)
	f.submitReceipt(t)
	f.sampleRound(t)
	height := f.window.SelectionRandomnessHeight + 2
	ctx := f.at(int64(height))
	in, err := f.keeper.loadSettlementInputs(ctx, f.taskKey, height)
	require.NoError(t, err)
	in.FaultSummaryHash = make([]byte, types.Hash32Len)
	in = feeRule4Inputs(t, in, 10_000_000_000, 10, 1_000, f.operators[1], feeRule3ModelRegistrant(t, f.keeper))
	in.EffectiveResult.GeneratedTokenCount = 10
	verifier, err := f.keeper.addressCodec.BytesToString(bytes.Repeat([]byte{0x7a}, 20))
	require.NoError(t, err)
	in.AnchorOnly, in.round1SelectedVerifierCount = false, 3
	in.Round1Cluster = []types.ConsensusClusterMemberV1{{SelectedVerifierIndex: 0, VerifierOperatorAddress: verifier}}
	in.EffectiveResult.Verdict = types.TaskVerdict_TASK_VERDICT_FAIL
	facts, id, err := f.keeper.BuildSettlementFacts(ctx, in, height)
	require.NoError(t, err)
	plan, _, err := f.keeper.BuildSettlementPlan(ctx, in, facts, id, nil)
	require.NoError(t, err)
	split, err := types.BudgetFeeRuleV4Split(in.Budget, 100_000)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(0), plan.TreasuryFee)
	require.Equal(t, shared.NewAmount(0), plan.RoutingFee)
	require.Equal(t, shared.NewAmount(0), plan.ValidatorFee)
	require.Equal(t, shared.NewAmount(0), plan.ModelRevenue)
	require.Equal(t, shared.NewAmount(0), plan.WorkerNet)
	require.Len(t, plan.VerifierPayouts, 1)
	require.Equal(t, shared.NewAmount(split.Verify/3), plan.VerifierPayouts[0].Net)
	require.Equal(t, mustAmount(t, in.Budget.ReservedAmount)-split.Verify/3, mustAmount(t, plan.RefundAmount))
}

// useFeeRuleV4 puts a fee rule 4 body in force on a fixture whose genesis
// body is fee rule 3, with the given notice.
func useFeeRuleV4(t *testing.T, ctx context.Context, k Keeper, notice uint64) types.TaskParamsV1 {
	t.Helper()
	params, err := k.Params.Get(ctx)
	require.NoError(t, err)
	params.Fee.FeeRuleVersion = types.TaskFeeRuleVersionV3
	params = params.WithFeeRuleV4()
	params.Fee.FeeChangeNoticeBlocks = notice
	require.NoError(t, params.Validate())
	require.NoError(t, k.Params.Set(ctx, params))
	return params
}

// A governance change of a fee rule 4 share waits out the notice in force: the
// update puts every other field in force at once, records the share change
// with its effective height, and EndBlock puts it in force at that height as a
// new params version. Admission reads the params in force only.
func TestFeeRuleV4ChangeWaitsOutTheNotice(t *testing.T) {
	f := initInternalFixture(t)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(100))
	before := useFeeRuleV4(t, f.ctx, f.keeper, 40)
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	server := NewMsgServerImpl(f.keeper)

	next := before
	next.Fee.TreasuryBps = 600
	next.Generation.TopKMax++
	response, err := server.UpdateTaskParams(f.ctx, &types.MsgUpdateTaskParams{ExpectedVersion: 0, Params: next, Authority: authority})
	require.NoError(t, err)
	require.Equal(t, uint64(1), response.NewVersion)
	inForce, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, before.Fee.TreasuryBps, inForce.Fee.TreasuryBps, "the share waits")
	require.Equal(t, next.Generation.TopKMax, inForce.Generation.TopKMax, "the rest applies now")
	pending, err := NewQueryServerImpl(f.keeper).PendingFeeChange(f.ctx, &types.QueryPendingFeeChangeRequest{})
	require.NoError(t, err)
	require.NotNil(t, pending.Pending)
	require.Equal(t, uint64(140), pending.Pending.EffectiveHeight)
	require.Equal(t, uint32(600), pending.Pending.Fee.TreasuryBps)

	// One block short of the notice nothing changes.
	require.NoError(t, f.keeper.applyDueFeeChange(f.ctx, 139))
	inForce, err = f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, before.Fee.TreasuryBps, inForce.Fee.TreasuryBps)

	// At the effective height EndBlock puts it in force as version 2.
	at := sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(140))
	require.NoError(t, f.keeper.applyDueFeeChange(at, 140))
	inForce, err = f.keeper.Params.Get(at)
	require.NoError(t, err)
	require.Equal(t, uint32(600), inForce.Fee.TreasuryBps)
	require.Equal(t, next.Generation.TopKMax, inForce.Generation.TopKMax)
	meta, err := f.keeper.GetTaskParamsMeta(at)
	require.NoError(t, err)
	require.Equal(t, uint64(2), meta.ParamsVersion)
	pending, err = NewQueryServerImpl(f.keeper).PendingFeeChange(at, &types.QueryPendingFeeChangeRequest{})
	require.NoError(t, err)
	require.Nil(t, pending.Pending)
	archived, err := f.keeper.paramsAtVersion(at, 1)
	require.NoError(t, err)
	require.Equal(t, before.Fee.TreasuryBps, archived.Fee.TreasuryBps, "version 1 keeps the old share for its tasks")

	// With no notice a change applies at once.
	zero := inForce
	zero.Fee.FeeChangeNoticeBlocks = 0
	_, err = server.UpdateTaskParams(at, &types.MsgUpdateTaskParams{ExpectedVersion: 2, Params: zero, Authority: authority})
	require.NoError(t, err)
	inForce, err = f.keeper.Params.Get(at)
	require.NoError(t, err)
	require.Equal(t, uint64(40), inForce.Fee.FeeChangeNoticeBlocks, "shortening the notice waits out the old notice too")
}

// RecordBuilderTee enforces max_tee_attestation_bytes, refuses chains that are
// not fee rule 4, rejects non-NONE hardware TEE declarations when no on-chain
// hardware attestation verifier is active on Keeper, and verifies, deduplicates,
// rotates, serves, and exports records once a verifier is configured.
func TestRecordBuilderTeeStoresAndServesOnly(t *testing.T) {
	f := newDispatchFixture(t)
	builder := f.hub.builders[0]
	server := NewMsgServerImpl(f.keeper)
	record := func(teeType types.TeeTypeV1, attestation []byte) (*types.MsgRecordBuilderTeeResponse, error) {
		return server.RecordBuilderTee(f.ctx, &types.MsgRecordBuilderTee{BuilderAddress: builder, TeeType: teeType, TeeAttestation: attestation})
	}
	_, err := record(types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, []byte("quote"))
	require.Error(t, err, "fee rule 3 chains take no TEE record")

	params := useFeeRuleV4(t, f.ctx, f.keeper, 0)
	require.Equal(t, uint32(16_384), params.Fee.MaxTeeAttestationBytes)
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_UNSPECIFIED, nil)
	require.Error(t, err)
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, nil)
	require.Error(t, err, "a TEE type needs its attestation")
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, bytes.Repeat([]byte{1}, 16_385))
	require.Error(t, err, "16 KiB at most")

	// Default Keeper has no hardware attestation verifier active: non-NONE
	// hardware TEE types are rejected with FailedPrecondition, while NONE is allowed.
	for _, hwType := range []types.TeeTypeV1{
		types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX,
		types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP,
		types.TeeTypeV1_TEE_TYPE_V1_OTHER,
	} {
		_, err = record(hwType, []byte("unverified-quote"))
		require.Equal(t, codes.FailedPrecondition, status.Code(err), "type %v", hwType)
		require.ErrorContains(t, err, "on-chain hardware attestation verification is not active")
	}

	noneResp, err := record(types.TeeTypeV1_TEE_TYPE_V1_NONE, nil)
	require.NoError(t, err)
	emptyDigest := sha256.Sum256(nil)
	require.Equal(t, emptyDigest[:], noneResp.TeeAttestationHash)
	servedNone, err := NewQueryServerImpl(f.keeper).BuilderTee(f.ctx, &types.QueryBuilderTeeRequest{BuilderAddress: builder})
	require.NoError(t, err)
	require.Equal(t, types.TeeTypeV1_TEE_TYPE_V1_NONE, servedNone.Record.TeeType)
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_NONE, nil)
	require.Equal(t, codes.AlreadyExists, status.Code(err))

	// Configure an on-chain hardware attestation verifier to exercise both
	// verification failure and verified storage/deduplication/rotation/genesis.
	f.keeper.SetBuilderTeeVerifier(func(_ context.Context, operatorAddress string, _ types.TeeTypeV1, quote []byte) error {
		if operatorAddress != builder {
			return errors.New("unexpected operator binding")
		}
		if bytes.Equal(quote, []byte("bad-quote")) {
			return errors.New("invalid hardware quote signature")
		}
		return nil
	})

	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, []byte("bad-quote"))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	servedStillNone, err := NewQueryServerImpl(f.keeper).BuilderTee(f.ctx, &types.QueryBuilderTeeRequest{BuilderAddress: builder})
	require.NoError(t, err)
	require.Equal(t, types.TeeTypeV1_TEE_TYPE_V1_NONE, servedStillNone.Record.TeeType)

	attestation := bytes.Repeat([]byte{7}, 16_384)
	response, err := record(types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP, attestation)
	require.NoError(t, err)
	digest := sha256.Sum256(attestation)
	require.Equal(t, digest[:], response.TeeAttestationHash)
	served, err := NewQueryServerImpl(f.keeper).BuilderTee(f.ctx, &types.QueryBuilderTeeRequest{BuilderAddress: builder})
	require.NoError(t, err)
	require.Equal(t, types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP, served.Record.TeeType)
	require.Equal(t, attestation, served.Record.TeeAttestation)
	require.Equal(t, digest[:], served.Record.TeeAttestationHash)

	// Re-submitting an unchanged (tee_type, attestation_sha256) record is rejected,
	// while a distinct attestation or tee_type transition updates the stored record.
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP, attestation)
	require.Equal(t, codes.AlreadyExists, status.Code(err), "unchanged Builder TEE record must be rejected")

	rotatedAttestation := bytes.Repeat([]byte{8}, 512)
	rotatedResp, err := record(types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, rotatedAttestation)
	require.NoError(t, err)
	rotatedDigest := sha256.Sum256(rotatedAttestation)
	require.Equal(t, rotatedDigest[:], rotatedResp.TeeAttestationHash)
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, rotatedAttestation)
	require.Equal(t, codes.AlreadyExists, status.Code(err), "duplicate rotated Builder TEE record must be rejected")

	// Restore original record for the genesis export assertion below.
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP, attestation)
	require.NoError(t, err)

	// Disabling the verifier restores the default rejection of non-NONE records.
	f.keeper.SetBuilderTeeVerifier(nil)
	_, err = record(types.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, rotatedAttestation)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Genesis carries the record and refuses a tampered one.
	exported, err := f.keeper.exportFeeRuleV4Genesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, exported.BuilderTeeAttestations, 1)
	tampered := *exported
	tampered.BuilderTeeAttestations = []types.BuilderTeeAttestationState{exported.BuilderTeeAttestations[0]}
	tampered.BuilderTeeAttestations[0].TeeAttestationHash = make([]byte, 32)
	require.Error(t, f.keeper.initFeeRuleV4Genesis(f.ctx, &tampered, params))

	// Not a Builder of the set: refused.
	_, err = server.RecordBuilderTee(f.ctx, &types.MsgRecordBuilderTee{BuilderAddress: f.worker, TeeType: types.TeeTypeV1_TEE_TYPE_V1_NONE})
	require.Error(t, err)
}

// TEE_TYPE_V1_NONE carries no hardware attestation payload: both
// RecordBuilderTee and genesis initialization reject non-empty tee_attestation
// bytes when tee_type is TEE_TYPE_V1_NONE.
func TestRecordBuilderTeeRejectsNonEmptyAttestationForNoneType(t *testing.T) {
	f := newDispatchFixture(t)
	builder := f.hub.builders[0]
	useFeeRuleV4(t, f.ctx, f.keeper, 0)
	server := NewMsgServerImpl(f.keeper)

	// Rejected when no hardware verifier is configured.
	_, err := server.RecordBuilderTee(f.ctx, &types.MsgRecordBuilderTee{
		BuilderAddress: builder,
		TeeType:        types.TeeTypeV1_TEE_TYPE_V1_NONE,
		TeeAttestation: []byte("unexpected-bytes"),
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "tee_attestation must be empty when tee_type is TEE_TYPE_V1_NONE")

	// Still rejected when a hardware verifier is active on Keeper, and a rejected
	// transition back to TEE_TYPE_V1_NONE with non-empty bytes leaves the prior
	// verified record intact.
	f.keeper.SetBuilderTeeVerifier(func(_ context.Context, _ string, _ types.TeeTypeV1, _ []byte) error {
		return nil
	})
	validQuote := []byte("verified-hardware-quote")
	_, err = server.RecordBuilderTee(f.ctx, &types.MsgRecordBuilderTee{
		BuilderAddress: builder,
		TeeType:        types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP,
		TeeAttestation: validQuote,
	})
	require.NoError(t, err)

	_, err = server.RecordBuilderTee(f.ctx, &types.MsgRecordBuilderTee{
		BuilderAddress: builder,
		TeeType:        types.TeeTypeV1_TEE_TYPE_V1_NONE,
		TeeAttestation: []byte("residual-bytes"),
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "tee_attestation must be empty when tee_type is TEE_TYPE_V1_NONE")

	served, err := NewQueryServerImpl(f.keeper).BuilderTee(f.ctx, &types.QueryBuilderTeeRequest{BuilderAddress: builder})
	require.NoError(t, err)
	require.Equal(t, types.TeeTypeV1_TEE_TYPE_V1_AMD_SEV_SNP, served.Record.TeeType)
	require.Equal(t, validQuote, served.Record.TeeAttestation)

	// Clearing back to TEE_TYPE_V1_NONE with empty attestation succeeds.
	_, err = server.RecordBuilderTee(f.ctx, &types.MsgRecordBuilderTee{
		BuilderAddress: builder,
		TeeType:        types.TeeTypeV1_TEE_TYPE_V1_NONE,
		TeeAttestation: nil,
	})
	require.NoError(t, err)
	servedCleared, err := NewQueryServerImpl(f.keeper).BuilderTee(f.ctx, &types.QueryBuilderTeeRequest{BuilderAddress: builder})
	require.NoError(t, err)
	require.Equal(t, types.TeeTypeV1_TEE_TYPE_V1_NONE, servedCleared.Record.TeeType)
	require.Empty(t, servedCleared.Record.TeeAttestation)

	// Genesis initialization also rejects TEE_TYPE_V1_NONE with non-empty attestation bytes
	// even if tee_attestation_hash matches sha256(tee_attestation).
	nonEmptyPayload := []byte("non-empty-none-genesis")
	nonEmptyDigest := sha256.Sum256(nonEmptyPayload)
	invalidGenesis := &types.FeeRuleV4GenesisState{
		BuilderTeeAttestations: []types.BuilderTeeAttestationState{
			{
				BuilderAddress:     builder,
				TeeType:            types.TeeTypeV1_TEE_TYPE_V1_NONE,
				TeeAttestation:     nonEmptyPayload,
				TeeAttestationHash: nonEmptyDigest[:],
				RecordedHeight:     1,
			},
		},
	}
	f2 := newDispatchFixture(t)
	params2 := useFeeRuleV4(t, f2.ctx, f2.keeper, 0)
	require.Error(t, f2.keeper.initFeeRuleV4Genesis(f2.ctx, invalidGenesis, params2))
}

type royaltyProfileHub struct {
	types.HubKeeper
	profiles map[uint32]hubtypes.ProfileStateSnapshot
}

func (h royaltyProfileHub) GetProfileState(_ sdk.Context, _ []byte, version uint32) (hubtypes.ProfileStateSnapshot, bool) {
	profile, ok := h.profiles[version]
	return profile, ok
}

// A new profile version's royalty is held to the notice too: a raise waits
// out fee_change_notice_blocks from the version's registration (the previous
// version's royalty is charged until then), a cut applies at once, and every
// royalty is capped by royalty_cap_bps.
func TestFeeRuleV4RoyaltyOfANewProfileVersionWaitsOutTheNotice(t *testing.T) {
	f := initInternalFixture(t)
	fee := types.TaskFeeParamsV1{RoyaltyCapBps: 2_000, FeeChangeNoticeBlocks: 100}
	profile := func(version, previous uint32, royalty uint32, created uint64) hubtypes.ProfileStateSnapshot {
		return hubtypes.ProfileStateSnapshot{ProfileVersion: version, PreviousProfileVersion: previous, CreatedHeight: created,
			PricingProfile: shared.PricingProfile{RoyaltyBps: royalty}}
	}
	f.keeper.hubKeeper = royaltyProfileHub{profiles: map[uint32]hubtypes.ProfileStateSnapshot{1: profile(1, 0, 500, 10)}}
	ctx := sdk.UnwrapSDKContext(f.ctx)
	for _, tc := range []struct {
		name    string
		profile hubtypes.ProfileStateSnapshot
		height  uint64
		want    uint32
	}{
		{"first version", profile(1, 0, 500, 10), 11, 500},
		{"capped", profile(1, 0, 5_000, 10), 11, 2_000},
		{"raise inside the notice", profile(2, 1, 1_500, 1_000), 1_099, 500},
		{"raise after the notice", profile(2, 1, 1_500, 1_000), 1_100, 1_500},
		{"cut applies at once", profile(2, 1, 100, 1_000), 1_001, 100},
		{"missing predecessor", profile(3, 9, 1_500, 1_000), 1_001, 0},
	} {
		got, err := f.keeper.feeRuleV4RoyaltyBps(ctx, fee, tc.profile, tc.height)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, got, tc.name)
	}
}
