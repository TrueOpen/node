package types

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// speed_smoothing_orders is bounded, and the speed item saturates instead of
// failing: it is computed while a candidate pool is built in EndBlock.
func TestSpeedSmoothingIsBoundedAndSaturates(t *testing.T) {
	p := DefaultDispatchWeightParams()
	p.SpeedSmoothingOrders = MaxSpeedSmoothingOrders
	require.NoError(t, validateDispatchWeightParams(p))
	p.SpeedSmoothingOrders = MaxSpeedSmoothingOrders + 1
	require.ErrorContains(t, validateDispatchWeightParams(p), "speed_smoothing_orders")

	for _, tc := range []struct {
		name                                          string
		sum, count, bucketSum, bucketCount, smoothing uint64
	}{
		{"prior overflows", 1, 1, math.MaxUint64, 1, math.MaxUint32},
		{"sum overflows", math.MaxUint64, 1, math.MaxUint64 / 2, 1, 2},
		{"count overflows", 1, math.MaxUint64, 10, 1, 2},
	} {
		ratio := speedRatio(tc.sum, tc.count, tc.bucketSum, tc.bucketCount, tc.smoothing)
		require.LessOrEqual(t, uint64(ratio), CandidateWeightScale, tc.name)
	}
	require.Equal(t, uint32(CandidateWeightScale), speedRatio(5, 1, 0, 0, 100), "an empty bucket scores full")
}
