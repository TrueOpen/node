package types_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/emission/types"
)

func TestMintLimitsAddUp(t *testing.T) {
	// 18% at genesis, 64% supply side, 18% builder side.
	require.Equal(t, uint64(21_000_000_000_000_000), types.MaxSupply)
	require.Equal(t, types.MaxSupply/100*64, types.MaxSupplySideMint)
	require.Equal(t, types.MaxSupply/100*18, types.MaxBuilderSideMint)
}

func TestMintTotalsAdd(t *testing.T) {
	genesis := types.MaxSupply - types.MaxSupplySideMint - types.MaxBuilderSideMint
	full, err := types.MintTotals{Genesis: genesis}.Add(types.MaxSupplySideMint, types.MaxBuilderSideMint)
	require.NoError(t, err)
	require.Equal(t, types.MintTotals{Genesis: genesis, SupplySide: types.MaxSupplySideMint, BuilderSide: types.MaxBuilderSideMint}, full)

	for name, tc := range map[string]struct {
		from            types.MintTotals
		supply, builder uint64
	}{
		"supply side one over":  {full, 1, 0},
		"builder side one over": {full, 0, 1},
		"supply side wraps":     {full, math.MaxUint64, 0},
		"builder side wraps":    {full, 0, math.MaxUint64},
		"hard cap one over":     {types.MintTotals{Genesis: genesis + 1, SupplySide: types.MaxSupplySideMint}, 0, types.MaxBuilderSideMint},
		"genesis wraps the sum": {types.MintTotals{Genesis: math.MaxUint64}, 1, 0},
	} {
		got, err := tc.from.Add(tc.supply, tc.builder)
		require.Error(t, err, name)
		require.Zero(t, got, name)
	}
}
