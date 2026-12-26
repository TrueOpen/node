package types_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/emission/types"
)

func unix(t *testing.T, value string) int64 {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return parsed.Unix()
}

func TestVestedAmountGenesisGrants(t *testing.T) {
	start := unix(t, "2027-01-15T08:00:00Z")
	team := types.VestingTerms{Total: 840_000_000 * to1, StartUnix: start, CliffMonths: 12, LinearMonths: 24}
	investor := types.VestingTerms{Total: 630_000_000 * to1, StartUnix: start, CliffMonths: 6, LinearMonths: 24}
	for _, tc := range []struct {
		terms types.VestingTerms
		now   string
		want  uint64
	}{
		{team, "2026-01-15T08:00:00Z", 0},
		{team, "2027-01-15T08:00:00Z", 0},
		{team, "2028-01-15T08:00:00Z", 0}, // the cliff itself releases nothing
		{team, "2028-02-15T07:59:59Z", 0},
		{team, "2028-02-15T08:00:00Z", 35_000_000 * to1},
		{team, "2028-03-15T08:00:00Z", 70_000_000 * to1},
		{team, "2030-01-15T07:59:59Z", 805_000_000 * to1},
		{team, "2030-01-15T08:00:00Z", 840_000_000 * to1},
		{team, "9999-12-31T23:59:59Z", 840_000_000 * to1},
		{investor, "2027-07-15T08:00:00Z", 0},
		{investor, "2027-08-15T08:00:00Z", 26_250_000 * to1},
		{investor, "2029-07-15T08:00:00Z", 630_000_000 * to1},
	} {
		got, err := tc.terms.VestedAmount(unix(t, tc.now))
		require.NoError(t, err)
		require.Equal(t, tc.want, got, tc.now)
	}
}

func TestVestedAmountMonthEnds(t *testing.T) {
	for _, tc := range []struct {
		start, now string
		want       uint64 // months elapsed
	}{
		{"2027-01-31T00:00:00Z", "2027-02-27T23:59:59Z", 0},
		{"2027-01-31T00:00:00Z", "2027-02-28T00:00:00Z", 1},
		{"2027-01-31T00:00:00Z", "2027-03-30T23:59:59Z", 1}, // February does not shift March
		{"2027-01-31T00:00:00Z", "2027-03-31T00:00:00Z", 2},
		{"2027-01-31T00:00:00Z", "2027-04-30T00:00:00Z", 3},
		{"2028-01-30T00:00:00Z", "2028-02-28T23:59:59Z", 0}, // leap year
		{"2028-01-30T00:00:00Z", "2028-02-29T00:00:00Z", 1},
		{"2027-11-30T12:00:00Z", "2027-12-30T11:59:59Z", 0},
		{"2027-11-30T12:00:00Z", "2027-12-30T12:00:00Z", 1},
		{"2027-11-30T12:00:00Z", "2028-01-01T00:00:00Z", 1},
	} {
		terms := types.VestingTerms{Total: 1_000, StartUnix: unix(t, tc.start), LinearMonths: 1_000}
		got, err := terms.VestedAmount(unix(t, tc.now))
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "%s to %s", tc.start, tc.now)
	}
}

// Claiming at any rhythm pays out exactly Total and never runs ahead.
func TestVestingClaimsAddUp(t *testing.T) {
	start := unix(t, "2027-08-31T17:30:00Z")
	for _, total := range []uint64{0, 1, 23, 24, 25, 1_000_003, types.MaxSupply, math.MaxUint64} {
		terms := types.VestingTerms{Total: total, StartUnix: start, CliffMonths: 6, LinearMonths: 24}
		var released, previous uint64
		for day := int64(0); day < 1_000; day++ {
			now := start + day*86_400
			vested, err := terms.VestedAmount(now)
			require.NoError(t, err)
			require.GreaterOrEqual(t, vested, previous)
			previous = vested
			if day%17 == 0 {
				claim, err := terms.Claimable(released, now)
				require.NoError(t, err)
				released += claim
				require.Equal(t, vested, released)
			}
		}
		require.Equal(t, total, previous)
		last, err := terms.Claimable(released, start+1_000*86_400)
		require.NoError(t, err)
		require.Equal(t, total, released+last)
	}
}

func TestVestingRefusals(t *testing.T) {
	terms := types.VestingTerms{Total: 24, StartUnix: 0, LinearMonths: 24}
	_, err := terms.Claimable(1, 0)
	require.ErrorContains(t, err, "exceeds the vested")
	for _, now := range []int64{-1, math.MinInt64, math.MaxInt64} {
		_, err := terms.VestedAmount(now)
		require.Error(t, err)
		_, err = terms.Claimable(0, now)
		require.Error(t, err)
	}
	terms.LinearMonths = 0
	_, err = terms.VestedAmount(0)
	require.Error(t, err)
	got, err := types.VestingTerms{Total: 24, CliffMonths: math.MaxUint32, LinearMonths: math.MaxUint32}.VestedAmount(253_402_300_799)
	require.NoError(t, err)
	require.Zero(t, got)
}
