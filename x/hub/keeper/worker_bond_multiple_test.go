package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// A LIABILITY_EXHAUSTED reject holds, and is not counted, when the Worker's
// bond in force is below worker_bond_order_value_multiple x order_value; a
// Worker without a bond row has a bond of zero. At or above the multiple the
// claim falls back to the reservation rule, which a well-bonded Worker meets,
// so the reject counts. With the multiple at zero nothing changes.
func TestLiabilityExhaustionHoldsBelowOrderValueMultiple(t *testing.T) {
	const k = types.RecommendedWorkerBondOrderValueMultiple
	bucket := bytes.Repeat([]byte{8}, 32)
	for _, tc := range []struct {
		name     string
		multiple uint32
		// value returns the order value from the operator's bond in force.
		value   func(bond uint64) uint64
		counted bool
	}{
		{name: "bond one unit short of the multiple", multiple: k, value: func(bond uint64) uint64 { return bond/uint64(k) + 1 }, counted: false},
		{name: "bond at the multiple", multiple: k, value: func(bond uint64) uint64 { return bond / uint64(k) }, counted: true},
		{name: "rule off", multiple: 0, value: func(bond uint64) uint64 { return bond/uint64(k) + 1 }, counted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, operator := quotaFixture(t, func(p *types.ServiceParamsV1) { p.WorkerBondOrderValueMultiple = tc.multiple })
			facts := f.keeper.GetServiceBondFacts(sdk.UnwrapSDKContext(f.ctx), operator)
			require.True(t, facts.Found)
			require.NotZero(t, facts.EffectiveBond)
			value := tc.value(facts.EffectiveBond)
			require.NoError(t, f.keeper.RecordDispatchAttempts(f.ctx, types.DispatchAttemptsFact{BucketID: bucket, OrderValue: value, Height: quotaTestHeight,
				Attempts: []types.DispatchAttemptFact{{Operator: operator, Count: types.DispatchAttemptLiabilityExhausted}}}))
			params, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			today, err := f.keeper.PerformanceToday(f.ctx, params, quotaTestHeight)
			require.NoError(t, err)
			row, err := f.keeper.PerformanceCounter.Get(f.ctx, types.NewPerformanceCounterKey(operator, bucket, shared.Duty_DUTY_WORKER))
			if !tc.counted {
				if err == nil {
					require.Equal(t, types.PerformanceWindow{}, row.Window(today))
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, types.PerformanceWindow{Dispatched: 1, Rejected: 1}, row.Window(today))
		})
	}

	t.Run("no bond row", func(t *testing.T) {
		f, _ := quotaFixture(t, func(p *types.ServiceParamsV1) { p.WorkerBondOrderValueMultiple = k })
		ghost := perfOperator(t, "ghost")
		require.NoError(t, f.keeper.RecordDispatchAttempts(f.ctx, types.DispatchAttemptsFact{BucketID: bucket, OrderValue: 1, Height: quotaTestHeight,
			Attempts: []types.DispatchAttemptFact{{Operator: ghost, Count: types.DispatchAttemptLiabilityExhausted}}}))
		require.Equal(t, types.PerformanceWindow{}, performanceWindow(t, f, "ghost", bucket, shared.Duty_DUTY_WORKER, quotaTestHeight))
	})
}

// worker_bond_order_value_multiple is bounded, framed in the Hub parameter
// commitment, zero in DefaultParams, and the 5 -> 6 migration writes the
// recommended 400 and commits the body again as a new params version.
func TestWorkerBondOrderValueMultipleParamsAndMigration(t *testing.T) {
	params := types.DefaultHubParams()
	require.Zero(t, params.Service.WorkerBondOrderValueMultiple, "the default is a historical commitment and stays zero")
	params.Service.WorkerBondOrderValueMultiple = types.MaxWorkerBondOrderValueMultiple
	require.NoError(t, params.Validate())
	params.Service.WorkerBondOrderValueMultiple++
	require.ErrorContains(t, params.Validate(), "worker_bond_order_value_multiple")

	zero, err := types.HubParamsHash("c", 1, types.DefaultHubParams())
	require.NoError(t, err)
	set := types.DefaultHubParams()
	set.Service.WorkerBondOrderValueMultiple = 400
	framed, err := types.HubParamsHash("c", 1, set)
	require.NoError(t, err)
	require.NotEqual(t, zero, framed, "the field is part of the commitment")

	// A chain whose parameters carry a recorded commitment, as after any
	// governance update.
	f := initFixture(t)
	genesis := *types.DefaultGenesis()
	recorded, err := types.HubParamsHash(sdk.UnwrapSDKContext(f.ctx).ChainID(), 3, genesis.Params)
	require.NoError(t, err)
	genesis.ParamsMeta = types.HubParamsMetaState{ParamsVersion: 3, ParamsHash: recorded, UpdatedHeight: 1}
	require.NoError(t, f.keeper.InitGenesis(f.ctx, genesis))
	before, err := f.keeper.GetHubParamsMeta(f.ctx)
	require.NoError(t, err)
	require.NotZero(t, before.ParamsVersion)
	require.NoError(t, f.keeper.MigrateWorkerBondOrderValueMultiple(f.ctx))
	after, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, types.RecommendedWorkerBondOrderValueMultiple, after.Service.WorkerBondOrderValueMultiple)
	meta, err := f.keeper.GetHubParamsMeta(f.ctx)
	require.NoError(t, err)
	require.Equal(t, before.ParamsVersion+1, meta.ParamsVersion)
	want, err := types.HubParamsHash(sdk.UnwrapSDKContext(f.ctx).ChainID(), meta.ParamsVersion, after)
	require.NoError(t, err)
	require.Equal(t, want, meta.ParamsHash)

	// A value governance already set is kept.
	after.Service.WorkerBondOrderValueMultiple = 50
	require.NoError(t, f.keeper.Params.Set(f.ctx, after))
	require.NoError(t, f.keeper.MigrateWorkerBondOrderValueMultiple(f.ctx))
	kept, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(50), kept.Service.WorkerBondOrderValueMultiple)
}
