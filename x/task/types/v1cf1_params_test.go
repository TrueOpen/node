package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// CHAINFIX1 (V1CHAIN report 3, item 5): the range of gray_probe_orders is the
// one the trigger counts admit. At the Recommended triggers (watch 7) the
// floor is 8 and the range check says so; with smaller default triggers the
// fixed floor of 5 is reachable.
func TestCF1GrayProbeOrdersFloorFollowsTheDefaultTriggers(t *testing.T) {
	params := v1C2Recommended(t)
	require.Equal(t, uint32(8), params.Verification.v1GrayProbeOrdersFloor())
	for _, orders := range []uint32{5, 7} {
		p := params
		p.Verification.GrayProbeOrders = orders
		require.ErrorContains(t, p.Validate(), "verification.gray_probe_orders must be in [8, 200]")
	}
	p := params
	p.Verification.GrayProbeOrders = 8
	require.NoError(t, p.Validate())

	// Smaller default triggers reach the fixed floor of 5.
	p = params
	p.Verification.DefaultGrayProbeTriggerCount, p.Verification.DefaultGrayWatchTriggerCount = 2, 4
	require.Equal(t, uint32(5), p.Verification.v1GrayProbeOrdersFloor())
	p.Verification.GrayProbeOrders = 5
	require.NoError(t, p.Validate())
	p.Verification.GrayProbeOrders = 4
	require.ErrorContains(t, p.Validate(), "verification.gray_probe_orders must be in [5, 200]")

	// No gray_probe_orders fits a watch trigger at the maximum.
	p = params
	p.Verification.DefaultGrayWatchTriggerCount = v1GrayProbeOrdersMaximum
	require.Greater(t, p.Verification.v1GrayProbeOrdersFloor(), v1GrayProbeOrdersMaximum)
	require.ErrorContains(t, p.Validate(), "verification.gray_probe_orders must be in")
	// The defaults keep their values (no Default* changes).
	require.True(t, DefaultTaskParams().v1C2FieldsUnset())
}

// CHAINFIX1 (clue audit item 3): a digest clue is no billing reading.
func TestCF1RevealsDisagreeIgnoresTheClueBilling(t *testing.T) {
	cfg := V1JudgeConfig{Mode: V1JudgeLogprob, Deviation: hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: 50_000}}
	sample := func(verdict BillingCheckVerdictV1, mean uint32) V1Sample {
		return V1Sample{MetricSummary: MetricSummaryV1{FiniteCount: 10, MeanAbsLogprobDiffFp_1E6: mean}, BillingCheckVerdict: verdict, VerifiedBillingUnits: 10}
	}
	passed, mismatch := BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH
	clue := BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB
	require.False(t, cfg.RevealsDisagree([]V1Sample{sample(passed, 1_000), sample(clue, 1_000)}))
	require.False(t, cfg.RevealsDisagree([]V1Sample{sample(mismatch, 1_000), sample(clue, 1_000), sample(clue, 1_000)}))
	require.True(t, cfg.RevealsDisagree([]V1Sample{sample(passed, 1_000), sample(mismatch, 1_000), sample(clue, 1_000)}))
	require.True(t, cfg.RevealsDisagree([]V1Sample{sample(passed, 1_000), sample(clue, 400_000)}), "a clue's metrics still count")
}
