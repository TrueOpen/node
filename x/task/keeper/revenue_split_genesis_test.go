package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

// A genesis written under fee rule 2 starts on fee rule 3: InitGenesis moves
// the body before any task can be admitted, as a new params version, and the
// state it leaves exports as a fee rule 3 genesis.
func TestFeeRule2GenesisStartsOnFeeRule3(t *testing.T) {
	for name, body := range map[string]types.TaskParamsV1{
		"fee rule 2":                types.DefaultGenesis().Params,
		"pre-anchor and fee rule 2": preAnchorParams(),
	} {
		t.Run(name, func(t *testing.T) {
			f := initFixtureWithHub(t, epochHubKeeper{})
			genesis := types.DefaultGenesis()
			genesis.Params = body
			genesis.Params.Fee.FeeRuleVersion = types.TaskFeeRuleVersionV2
			require.NoError(t, genesis.Validate())
			require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))

			params, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			require.Equal(t, types.TaskFeeRuleVersionV3, params.Fee.FeeRuleVersion)
			require.Zero(t, params.Fee.RoutingFeeBps)
			require.Zero(t, params.Fee.ModelRevenueBps)
			require.True(t, params.HasAnchorParams())
			require.NoError(t, f.keeper.EnsureParamsVersionInvariant(f.ctx))

			exported, err := f.keeper.ExportGenesis(f.ctx)
			require.NoError(t, err)
			require.Equal(t, types.TaskFeeRuleVersionV3, exported.Params.Fee.FeeRuleVersion)
			require.NoError(t, exported.Validate())
		})
	}
}

// A genesis that sets a fee field its rule does not have is refused.
func TestGenesisRefusesFeeFieldsOutsideTheirRule(t *testing.T) {
	genesis := types.DefaultGenesis()
	genesis.Params.Fee.FeeRuleVersion = types.TaskFeeRuleVersionV2
	genesis.Params.Fee.RoutingFeeBps = 30
	require.Error(t, genesis.Validate(), "the migration would drop a rate a fee rule 2 body cannot carry")

	genesis = types.DefaultGenesis()
	genesis.Params.Fee.ModelRevenueBps = types.BasisPointsMaximum + 1
	require.Error(t, genesis.Validate())
}
