package module

import (
	"fmt"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"sort"

	"github.com/cosmos/cosmos-sdk/types/module"

	"github.com/TrueOpen/node/x/hub/keeper"
	"github.com/TrueOpen/node/x/hub/types"
)

// genesisConsensusVersion is the ConsensusVersion the module shipped with at
// genesis. A state-breaking change must bump ConsensusVersion and add the
// matching entry to migrations(): the entry keyed N moves state from version N
// to N+1, and runs at the upgrade height when x/upgrade calls RunMigrations.
const genesisConsensusVersion uint64 = 2

// migrationRegistrar is the part of module.Configurator the module needs. The
// Configurator reaches RegisterServices as its grpc.ServiceRegistrar.
type migrationRegistrar interface {
	RegisterMigration(moduleName string, fromVersion uint64, handler module.MigrationHandler) error
}

// The SDK Configurator reaches RegisterServices as its grpc.ServiceRegistrar,
// so it must keep satisfying migrationRegistrar or migrations silently stop
// being registered.
var _ migrationRegistrar = module.Configurator(nil)

// migrations lists every in-place state migration of this module, keyed by the
// version it migrates from. It is empty until the first post-genesis change.
func migrations(k keeper.Keeper) map[uint64]module.MigrationHandler {
	return map[uint64]module.MigrationHandler{
		// 2 -> 3 (ADR-0040 anchor audit): anchor_reject / anchor_timeout role
		// faults and absolute anchor slashes are new behavior with no stored
		// state to rewrite.
		2: func(sdk.Context) error { return nil },
		// 3 -> 4 (Verifier-panel audit): the service parameter commitment
		// frames the new fields, so the unchanged body is committed again as
		// a new params version.
		3: func(ctx sdk.Context) error { return k.RecommitParams(ctx) },
		// 4 -> 5 (dispatch weight): the parameter group gets its defaults with
		// both switches off and is recommitted; legacy jail counts become
		// penalty tiers; slot indexes, activity clocks and the rule of
		// already activated snapshot headers are written.
		4: func(ctx sdk.Context) error { return k.MigrateDispatchWeight(ctx) },
		// 5 -> 6 (plan v0.6.9-worker-bond-multiple): Service field 29,
		// worker_bond_order_value_multiple, is written with the recommended
		// 400 and the parameter body is recommitted; every operator jailed at
		// the upgrade starts its jail episode at the upgrade height, so the
		// duties it already held cannot jail it again (one overload, one
		// jail).
		5: func(ctx sdk.Context) error {
			if err := k.MigrateWorkerBondOrderValueMultiple(ctx); err != nil {
				return err
			}
			return k.SeedJailEscalationHeights(ctx)
		},
		// 6 -> 7 (plan v0.6.10-audit3): every operator with a jail count that
		// is not tombstoned and has no miss episode start gets one, from the
		// last jailing duty miss among its surviving fault rows, or the
		// upgrade height when none of its jails survives (an UNBONDING
		// operator was skipped by 5 -> 6 as first shipped). Existing starts
		// are kept.
		6: func(ctx sdk.Context) error {
			height := ctx.BlockHeight()
			if height <= 0 {
				return nil
			}
			return k.FillJailEscalationHeights(ctx, uint64(height))
		},
		// 7 -> 8 (plan v0.6.14-validator-change): a chain without a bridge
		// may add or remove a Validator without a bridge cutover. The rule
		// reads this version; there is no stored state to rewrite.
		7: func(sdk.Context) error { return nil },
		// 8 -> 9 (plan v0.6.18-validator-exit-evidence): a standalone
		// BurnBondV1 releases a stake of any size, and a MintBondV1 may not
		// reuse a tombstoned consensus key. The rules read this version; there is
		// no stored state to rewrite.
		8: func(sdk.Context) error { return nil },
	}
}

func registerMigrations(registrar migrationRegistrar, handlers map[uint64]module.MigrationHandler) error {
	from := make([]uint64, 0, len(handlers))
	for version := range handlers {
		from = append(from, version)
	}
	sort.Slice(from, func(i, j int) bool { return from[i] < from[j] })
	for _, version := range from {
		if err := registrar.RegisterMigration(types.ModuleName, version, handlers[version]); err != nil {
			return fmt.Errorf("register %s migration from version %d: %w", types.ModuleName, version, err)
		}
	}
	return nil
}
