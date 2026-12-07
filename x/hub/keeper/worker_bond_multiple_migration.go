package keeper

import (
	"context"

	"github.com/TrueOpen/node/x/hub/types"
)

// MigrateWorkerBondOrderValueMultiple is hub 5 -> 6 (plan
// v0.6.9-worker-bond-multiple): it writes ServiceParamsV1 field 29,
// worker_bond_order_value_multiple, with RecommendedWorkerBondOrderValueMultiple
// and commits the parameter body again, since the commitment now frames the
// field. DefaultParams keeps the field at zero: the value is the upgrade's, not
// a genesis default. A chain whose governance already set a value keeps it.
func (k Keeper) MigrateWorkerBondOrderValueMultiple(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if params.Service.WorkerBondOrderValueMultiple == 0 {
		params.Service.WorkerBondOrderValueMultiple = types.RecommendedWorkerBondOrderValueMultiple
	}
	if err := params.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, params); err != nil {
		return err
	}
	return k.RecommitParams(ctx)
}
