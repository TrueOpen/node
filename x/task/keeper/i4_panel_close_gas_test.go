package keeper

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

// I4 item 4 (I3 new finding 4): the reveal that completes a V1 panel, and a
// reference verdict, conclude the audit and pay the seats. That conclusion is
// bounded and now runs under an infinite gas meter scoped to it, so the
// closing message pays only for its own part and Verifiers need no 1.2M gas
// reserve on every reveal.

// metered is f.at(height) with a fresh finite gas meter.
func metered(f *v1C3Fixture, height int64) sdk.Context {
	return sdk.UnwrapSDKContext(f.at(height)).WithGasMeter(storetypes.NewGasMeter(500_000_000))
}

func TestI4RunUnmeteredExemptsOnlyTheClosure(t *testing.T) {
	f := newV1C3Fixture(t)
	ctx := metered(f, 30)
	meter := ctx.GasMeter()
	key := bytes32(0x99)
	store := collections.NewSchemaBuilder(f.keeper.storeService)
	scratch := collections.NewMap(store, collections.NewPrefix("i4_scratch_test"), "i4_scratch", collections.BytesKey, collections.Uint64Value)
	_, err := store.Build()
	require.NoError(t, err)

	require.NoError(t, scratch.Set(ctx, key, 1))
	before := meter.GasConsumed()
	require.NotZero(t, before, "the caller's own writes are metered")
	var inner uint64
	require.NoError(t, v1RunUnmetered(ctx, func(ctx context.Context) error {
		for i := uint64(0); i < 50; i++ {
			if err := scratch.Set(ctx, key, i); err != nil {
				return err
			}
		}
		inner = sdk.UnwrapSDKContext(ctx).GasMeter().GasConsumed()
		return emitTypedEvent(ctx, &types.EventV1PanelConcluded{TaskId: bytes32(0x99)})
	}))
	require.NotZero(t, inner, "the closure's work is counted on its own (infinite) meter")
	require.Equal(t, before, meter.GasConsumed(), "and none of it reaches the caller's meter")
	got, err := scratch.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, uint64(49), got, "the closure's writes are the caller's")
	found := false
	for _, ev := range ctx.EventManager().Events() {
		found = found || ev.Type == "task.v1.EventV1PanelConcluded"
	}
	require.True(t, found, "and so are its events")
	require.NoError(t, scratch.Set(ctx, key, 2))
	require.Greater(t, meter.GasConsumed(), before, "after the closure the caller is metered again")
	require.Same(t, meter, ctx.GasMeter())
}

func TestI4ClosingRevealPaysLikeAnyOtherReveal(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := threePanel(t, f, [3]c3Result{c3Pass(), c3Pass(), c3Pass()})
	gas := make([]uint64, len(primaries))
	for i, verifier := range primaries {
		ctx := metered(f, int64(30+i))
		_, err := f.server.BatchSubmitVerifyResult(ctx, &types.MsgBatchSubmitVerifyResult{
			SubmitterAddress: f.builders[0], Receipts: []types.ResultReceiptV3{f.receipt(t, verifier, c3Pass(), uint64(30+i))},
		})
		require.NoError(t, err)
		gas[i] = ctx.GasMeter().GasConsumed()
	}
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion, "the third reveal closed the panel")
	t.Logf("reveal gas: %v (the last one closes the panel)", gas)
	open := max(gas[0], gas[1])
	require.LessOrEqual(t, gas[2], open+open/4, "the closing reveal does not pay for the conclusion")
	f.requireC2Conserved(t)
}

func TestI4ReferenceVerdictDoesNotPayForTheConclusion(t *testing.T) {
	outlier := c3Pass()
	outlier.mean = 400_000
	results := [3]c3Result{c3Pass(), c3Pass(), outlier}
	setup := func() (*v1C3Fixture, *types.MsgSubmitReferenceVerdict) {
		f := newV1C3Fixture(t)
		primaries := threePanel(t, f, results)
		for i, verifier := range primaries {
			require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
		}
		require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)
		ref := c3Pass()
		return f, &types.MsgSubmitReferenceVerdict{TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: ref.summary(),
			BillingCheckVerdict: ref.billing, VerifiedBillingUnits: ref.units}
	}

	// The verdict as a transaction.
	f, req := setup()
	ctx := metered(f, 40)
	_, err := f.server.SubmitReferenceVerdict(ctx, req)
	require.NoError(t, err)
	verdictGas := ctx.GasMeter().GasConsumed()
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	require.Len(t, f.penalties(t), 1, "the wrong voter is still judged")

	// The same conclusion on a metered context (what the verdict paid before).
	g, req := setup()
	cctx := metered(g, 40)
	panel := g.panel(t)
	meta := g.meta(t)
	cfg, err := g.keeper.v1PanelJudgeConfig(cctx, panel)
	require.NoError(t, err)
	sample := types.V1Sample{MetricSummary: req.MetricSummary, PrimaryMetrics: req.StepPrimaryMetricsFp_1E6,
		BillingCheckVerdict: req.BillingCheckVerdict, VerifiedBillingUnits: req.VerifiedBillingUnits, IsReference: true}
	verdict, err := cfg.JudgeV1Sample(sample)
	require.NoError(t, err)
	require.NoError(t, g.keeper.v1ReferenceConclude(cctx, panel, meta, cfg, sample, req, c3Addr(0xe1), types.V1ConclusionOf(verdict), 40))
	concludeGas := cctx.GasMeter().GasConsumed()
	t.Logf("reference verdict gas %d; its conclusion alone, metered, %d", verdictGas, concludeGas)
	require.NotZero(t, concludeGas)
	require.Less(t, verdictGas, concludeGas, "the verdict pays for its validation only, not for the conclusion")
}
