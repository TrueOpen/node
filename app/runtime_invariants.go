package app

import (
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkmodule "github.com/cosmos/cosmos-sdk/types/module"

	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

type runtimeInvariantRoute struct {
	moduleName string
	name       string
	check      sdk.Invariant
}

type invariantScope uint8

const (
	invariantBlockChecks invariantScope = iota
	invariantStartupChecks
	invariantDiagnosticChecks
)

// runtimeInvariantRegistry is the production consumer for the legacy SDK
// invariant registration surface. Cosmos SDK v0.53 keeps
// module.Manager.RegisterInvariants as a no-op, so the application must own the
// concrete registry if module routes are expected to halt FinalizeBlock.
type runtimeInvariantRegistry struct {
	routes []runtimeInvariantRoute
	seen   map[string]struct{}
}

var _ sdk.InvariantRegistry = (*runtimeInvariantRegistry)(nil)

func newRuntimeInvariantRegistry() *runtimeInvariantRegistry {
	return &runtimeInvariantRegistry{seen: make(map[string]struct{})}
}

func (r *runtimeInvariantRegistry) RegisterRoute(moduleName, route string, check sdk.Invariant) {
	if moduleName == "" || route == "" || check == nil {
		panic("runtime invariant route must have a module, name, and check")
	}
	key := moduleName + "\x00" + route
	if _, duplicate := r.seen[key]; duplicate {
		panic(fmt.Sprintf("duplicate runtime invariant route %s/%s", moduleName, route))
	}
	r.seen[key] = struct{}{}
	r.routes = append(r.routes, runtimeInvariantRoute{moduleName: moduleName, name: route, check: check})
}

func (r *runtimeInvariantRegistry) countModule(moduleName string) int {
	count := 0
	for _, route := range r.routes {
		if route.moduleName == moduleName {
			count++
		}
	}
	return count
}

func (r *runtimeInvariantRegistry) runChecks(ctx sdk.Context, scope invariantScope) error {
	return r.runChecksWithOptions(ctx, scope, nil, false)
}

func isBlockCustodyRoute(moduleName, routeName string) bool {
	switch moduleName {
	case tasktypes.ModuleName:
		return routeName == taskkeeper.InvariantEscrowReserved
	case hubtypes.ModuleName:
		switch routeName {
		case hubkeeper.InvariantBuilderCompensation,
			hubkeeper.InvariantRewardsEarnings,
			hubkeeper.InvariantServiceBond,
			hubkeeper.InvariantBridgeSupply,
			hubkeeper.InvariantTreasurySpendReceipt:
			return true
		}
	case shieldtypes.ModuleName:
		return routeName == "pool-balance-conservation"
	}
	return false
}

func isStartupHistoryRoute(moduleName, routeName string) bool {
	return moduleName == tasktypes.ModuleName &&
		(routeName == taskkeeper.InvariantParameterVersions || routeName == taskkeeper.InvariantValueEvidence || routeName == taskkeeper.InvariantDispatchIndexes) ||
		moduleName == hubtypes.ModuleName &&
			(routeName == hubkeeper.InvariantServiceKeyRotations || routeName == hubkeeper.InvariantBuilderCompensationLedger || routeName == hubkeeper.InvariantDispatchFaultPrune)
}

func (r *runtimeInvariantRegistry) runChecksWithOptions(ctx sdk.Context, scope invariantScope, taskParamsCheck func(context.Context) error, skipShield bool) error {
	for _, route := range r.routes {
		if skipShield && route.moduleName == shieldtypes.ModuleName {
			continue
		}
		// Per-block EndBlock checks run ONLY O(1) custody and supply balance
		// equations against incrementally maintained running totals (P-01).
		// All O(N) full-table Iterate structural, index, and ledger recount
		// diagnostics run at import, export, and diagnostic audits, while
		// node startup (EnsureLoadedStoreSchemas) runs the retained history
		// schema checks alongside EnsureCrossModuleReferences.
		isCustody := isBlockCustodyRoute(route.moduleName, route.name)
		switch scope {
		case invariantBlockChecks:
			if !isCustody {
				continue
			}
		case invariantStartupChecks:
			if !isStartupHistoryRoute(route.moduleName, route.name) {
				continue
			}
		case invariantDiagnosticChecks:
			if isCustody {
				continue
			}
		}
		if taskParamsCheck != nil && route.moduleName == tasktypes.ModuleName && route.name == taskkeeper.InvariantParameterVersions {
			if err := taskParamsCheck(ctx); err != nil {
				return fmt.Errorf("runtime invariant %s/%s failed: %w", route.moduleName, route.name, err)
			}
			continue
		}
		message, broken := route.check(ctx)
		if broken {
			return fmt.Errorf("runtime invariant %s/%s failed: %s", route.moduleName, route.name, message)
		}
	}
	return nil
}

func (app *App) installRuntimeInvariants() {
	registry := newRuntimeInvariantRegistry()
	expectedRoutes := map[string]int{
		hubtypes.ModuleName:    len(app.HubKeeper.InvariantChecks()),
		tasktypes.ModuleName:   len(app.TaskKeeper.InvariantChecks()),
		shieldtypes.ModuleName: len(app.ShieldKeeper.InvariantChecks()),
	}
	for _, moduleName := range []string{hubtypes.ModuleName, tasktypes.ModuleName, shieldtypes.ModuleName} {
		appModule, exists := app.ModuleManager.Modules[moduleName]
		if !exists {
			panic(fmt.Sprintf("runtime invariant module %s is not wired", moduleName))
		}
		withInvariants, ok := appModule.(sdkmodule.HasInvariants)
		if !ok {
			panic(fmt.Sprintf("runtime invariant module %s does not register invariants", moduleName))
		}
		withInvariants.RegisterInvariants(registry)
		if got, want := registry.countModule(moduleName), expectedRoutes[moduleName]; got != want {
			panic(fmt.Sprintf("runtime invariant route count for %s is %d, want %d", moduleName, got, want))
		}
	}
	app.trueopenInvariants = registry

	// The runtime App's EndBlocker invokes all module EndBlockers. Run the
	// registered checks afterwards so a broken invariant aborts FinalizeBlock
	// before any of that block's state can be committed.
	app.SetEndBlocker(func(ctx sdk.Context) (sdk.EndBlock, error) {
		response, err := app.App.EndBlocker(ctx)
		if err != nil {
			return response, err
		}
		if err := app.HubKeeper.FinalizeProfilePriceSamples(sdk.WrapSDKContext(ctx)); err != nil {
			return response, err
		}
		if err := registry.runChecks(ctx, invariantBlockChecks); err != nil {
			return response, err
		}
		return response, nil
	})
}
