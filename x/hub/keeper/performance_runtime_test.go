package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func TestWorkerQuotaUsedUp(t *testing.T) {
	quota := types.WorkerPeriodQuota(7*testServiceBondMinInitial, types.RecommendedWorkerQuotaPeriodValueBpsOfBond)
	cases := []struct {
		name     string
		enabled  bool
		reserved uint64
		value    uint64
		usedUp   bool
	}{
		{"no quota configured is never used up", false, 1 << 40, 1 << 40, false},
		{"value fits the rest", true, quota - 10, 10, false},
		{"value exceeds the rest", true, quota - 10, 11, true},
		{"empty period fits the whole quota", true, 0, quota, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mutate func(*types.ServiceParamsV1)
			if tc.enabled {
				mutate = func(p *types.ServiceParamsV1) {
					p.WorkerQuotaPeriodValueBpsOfBond = types.RecommendedWorkerQuotaPeriodValueBpsOfBond
				}
			}
			f, operator := quotaFixture(t, mutate)
			if tc.reserved != 0 {
				require.NoError(t, f.keeper.RecordWorkerQuotaUsage(f.ctx, operator, 4, tc.reserved, quotaTestHeight))
			}
			usedUp, err := f.keeper.WorkerQuotaUsedUp(f.ctx, operator, 4, tc.value, quotaTestHeight)
			require.NoError(t, err)
			require.Equal(t, tc.usedUp, usedUp)
		})
	}
}

// perfOperator maps a short test name to a stable operator address.
func perfOperator(t *testing.T, name string) string {
	t.Helper()
	sum := 0
	for _, c := range []byte(name) {
		sum += int(c)
	}
	return hubIdentity(t, byte(150+sum%60)).Address
}

func performanceWindow(t *testing.T, f *fixture, name string, bucket []byte, duty shared.Duty, height uint64) types.PerformanceWindow {
	t.Helper()
	operator := perfOperator(t, name)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	today, err := f.keeper.PerformanceToday(f.ctx, params, height)
	require.NoError(t, err)
	row, err := f.keeper.PerformanceCounter.Get(f.ctx, types.NewPerformanceCounterKey(operator, bucket, duty))
	if err != nil {
		return types.PerformanceWindow{}
	}
	require.NoError(t, row.Validate(today))
	return row.Window(today)
}

func TestRecordDispatchAttempts(t *testing.T) {
	bucket := bytes.Repeat([]byte{9}, 32)
	attempt := func(operator string, count types.DispatchAttemptCount) types.DispatchAttemptFact {
		return types.DispatchAttemptFact{Operator: perfOperator(t, operator), Count: count}
	}
	type record struct {
		height   uint64
		attempts []types.DispatchAttemptFact
	}
	cases := []struct {
		name    string
		records []record
		want    map[string]types.PerformanceWindow
	}{
		{
			name: "each outcome counts once",
			records: []record{{100, []types.DispatchAttemptFact{
				attempt("a", types.DispatchAttemptRejected), attempt("b", types.DispatchAttemptNoCapacity),
				attempt("c", types.DispatchAttemptUncounted), attempt("d", types.DispatchAttemptAccepted),
			}}},
			want: map[string]types.PerformanceWindow{
				"a": {Dispatched: 1, Rejected: 1}, "b": {Dispatched: 1, Rejected: 1}, "c": {}, "d": {Dispatched: 1},
			},
		},
		{
			name: "an accept revokes a recent no-capacity reject and its dispatch",
			records: []record{
				{100, []types.DispatchAttemptFact{attempt("b", types.DispatchAttemptNoCapacity)}},
				{105, []types.DispatchAttemptFact{attempt("b", types.DispatchAttemptAccepted)}},
			},
			want: map[string]types.PerformanceWindow{"b": {Dispatched: 1}},
		},
		{
			name: "an accept exempts one later no-capacity reject from both counts",
			records: []record{
				{100, []types.DispatchAttemptFact{attempt("b", types.DispatchAttemptAccepted)}},
				{102, []types.DispatchAttemptFact{attempt("b", types.DispatchAttemptNoCapacity)}},
				{103, []types.DispatchAttemptFact{attempt("b", types.DispatchAttemptNoCapacity)}},
			},
			want: map[string]types.PerformanceWindow{"b": {Dispatched: 2, Rejected: 1}},
		},
		{
			name:    "liability exhaustion of an unknown node counts as a reject",
			records: []record{{100, []types.DispatchAttemptFact{attempt("e", types.DispatchAttemptLiabilityExhausted)}}},
			want:    map[string]types.PerformanceWindow{"e": {Dispatched: 1, Rejected: 1}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
			var last uint64
			for _, r := range tc.records {
				require.NoError(t, f.keeper.RecordDispatchAttempts(f.ctx, types.DispatchAttemptsFact{BucketID: bucket, OrderValue: 1, Height: r.height, Attempts: r.attempts}))
				last = r.height
			}
			for operator, want := range tc.want {
				require.Equal(t, want, performanceWindow(t, f, operator, bucket, shared.Duty_DUTY_WORKER, last), operator)
			}
		})
	}
}

func TestRecordWorkerRejects(t *testing.T) {
	bucket := bytes.Repeat([]byte{4}, 32)
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	w := perfOperator(t, "w")
	require.NoError(t, f.keeper.RecordDispatchIneligible(f.ctx, w, bucket, 50))
	require.NoError(t, f.keeper.RecordInferTimeoutReject(f.ctx, w, bucket, 51))
	require.Equal(t, types.PerformanceWindow{Dispatched: 1, Rejected: 2}, performanceWindow(t, f, "w", bucket, shared.Duty_DUTY_WORKER, 51))
	require.Error(t, f.keeper.RecordInferTimeoutReject(f.ctx, w, bucket[:31], 51))
}

func TestRecordVerifierWindow(t *testing.T) {
	bucket := bytes.Repeat([]byte{6}, 32)
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	require.NoError(t, f.keeper.RecordVerifierWindow(f.ctx, types.VerifierWindowFact{BucketID: bucket, Height: 70, Window: []string{perfOperator(t, "v1"), perfOperator(t, "v2")}, Handraised: []bool{true, false}}))
	require.Equal(t, types.PerformanceWindow{Windowed: 1, Handraised: 1}, performanceWindow(t, f, "v1", bucket, shared.Duty_DUTY_VERIFIER, 70))
	require.Equal(t, types.PerformanceWindow{Windowed: 1}, performanceWindow(t, f, "v2", bucket, shared.Duty_DUTY_VERIFIER, 70))
	require.Error(t, f.keeper.RecordVerifierWindow(f.ctx, types.VerifierWindowFact{BucketID: bucket, Height: 70, Window: []string{perfOperator(t, "v1")}}))
}

func TestRecordSettlementPerformance(t *testing.T) {
	bucket := bytes.Repeat([]byte{8}, 32)
	cases := []struct {
		name         string
		fact         types.SettlementPerformanceFact
		prep         [2]uint64
		worker       types.PerformanceWindow
		verifiers    map[string]types.PerformanceWindow
		bucketSettle uint64
	}{
		{
			name: "paid worker with speed and verifier seats",
			fact: types.SettlementPerformanceFact{Worker: "w", WorkerPaid: true, RecordHeight: 100, ReceiptHeight: 110, GeneratedTokens: 20,
				Verifiers: []types.VerifierSelectionFact{{Operator: "v1", Paid: true, Reliable: true}, {Operator: "v2"}}},
			worker:       types.PerformanceWindow{Settled: 1, SpeedSum: 500_000, SpeedCount: 1},
			verifiers:    map[string]types.PerformanceWindow{"v1": {Settled: 1, Selected: 1, Reliable: 1}, "v2": {Selected: 1}},
			bucketSettle: 1,
		},
		{
			name:   "unpaid worker counts nothing",
			fact:   types.SettlementPerformanceFact{Worker: "w", RecordHeight: 100, ReceiptHeight: 110, GeneratedTokens: 20},
			worker: types.PerformanceWindow{},
		},
		{
			name:         "order recorded while preparing anchor material has no speed",
			fact:         types.SettlementPerformanceFact{Worker: "w", WorkerPaid: true, RecordHeight: 100, ReceiptHeight: 110, GeneratedTokens: 20},
			prep:         [2]uint64{90, 100},
			worker:       types.PerformanceWindow{Settled: 1},
			bucketSettle: 1,
		},
		{
			name:         "no output tokens has no speed",
			fact:         types.SettlementPerformanceFact{Worker: "w", WorkerPaid: true, RecordHeight: 100, ReceiptHeight: 110},
			worker:       types.PerformanceWindow{Settled: 1},
			bucketSettle: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
			if tc.prep[1] != 0 {
				require.NoError(t, f.keeper.NoteAnchorPrep(f.ctx, perfOperator(t, "w"), tc.prep[0], tc.prep[1]))
			}
			fact := tc.fact
			fact.BucketID, fact.Height = bucket, 120
			fact.Worker = perfOperator(t, fact.Worker)
			fact.Verifiers = append([]types.VerifierSelectionFact(nil), fact.Verifiers...)
			for i := range fact.Verifiers {
				fact.Verifiers[i].Operator = perfOperator(t, fact.Verifiers[i].Operator)
			}
			require.NoError(t, f.keeper.RecordSettlementPerformance(f.ctx, fact))
			require.Equal(t, tc.worker, performanceWindow(t, f, "w", bucket, shared.Duty_DUTY_WORKER, 120))
			for operator, want := range tc.verifiers {
				require.Equal(t, want, performanceWindow(t, f, operator, bucket, shared.Duty_DUTY_VERIFIER, 120), operator)
			}
			totals, err := f.keeper.PerformanceBucketTotals.Get(f.ctx, types.NewPerformanceBucketKey(bucket, shared.Duty_DUTY_WORKER))
			if tc.bucketSettle == 0 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			settled, _, _ := totals.Window(0)
			require.Equal(t, tc.bucketSettle, settled)
		})
	}
}

// A ring slot is cleared only when it is written again, so once the window
// has moved past a day an idle member's slot and its bucket's slot hold
// different old days. Export and import compare only the days inside the
// window: a member that settled on day 0 and another that settled in the same
// bucket on day 7 export and import.
func TestPerformanceTotalsInvariantComparesTheWindowOnly(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	dayBlocks := params.DispatchWeight.PerformanceDayBlocks
	bucket := bytes.Repeat([]byte{9}, 32)
	record := func(worker string, height uint64) {
		require.NoError(t, f.keeper.RecordSettlementPerformance(f.ctx, types.SettlementPerformanceFact{
			BucketID: bucket, Height: height, Worker: perfOperator(t, worker), WorkerPaid: true,
			RecordHeight: height - 10, ReceiptHeight: height - 5, GeneratedTokens: 20,
		}))
	}
	record("a", 120)
	seventhDay := 7*dayBlocks + 120
	record("b", seventhDay)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(seventhDay)))
	today, err := f.keeper.PerformanceToday(f.ctx, params, seventhDay)
	require.NoError(t, err)
	require.Equal(t, uint64(7), today)
	require.NoError(t, f.keeper.EnsurePerformanceBucketTotalsInvariant(f.ctx, today))

	exported, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err, "day 0 has left the window")
	require.NoError(t, exported.Validate())
	restarted := initFixture(t)
	restarted.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(restarted.ctx).WithBlockHeight(int64(seventhDay + 1)))
	require.NoError(t, restarted.keeper.InitGenesis(restarted.ctx, *exported))

	// Inside the window a disagreement is still caught.
	totals, err := f.keeper.PerformanceBucketTotals.Get(f.ctx, types.NewPerformanceBucketKey(bucket, shared.Duty_DUTY_WORKER))
	require.NoError(t, err)
	totals.Days[0].Settled++
	require.NoError(t, f.keeper.PerformanceBucketTotals.Set(f.ctx, types.NewPerformanceBucketKey(bucket, shared.Duty_DUTY_WORKER), totals))
	require.ErrorContains(t, f.keeper.EnsurePerformanceBucketTotalsInvariant(f.ctx, today), "disagree")
}
