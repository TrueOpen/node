package app

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/store/rootmulti"
	storetypes "cosmossdk.io/store/types"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// upgrade describes one in-place chain upgrade. It is activated by a passed
// governance proposal whose plan carries the same name; at the plan height the
// old binary halts and the new binary runs the handler before any other module
// touches state.
type upgrade struct {
	name string
	// storeUpgrades lists store keys added, renamed or deleted by this upgrade,
	// and is nil when no store key changes. A new key prefix inside an existing
	// module store does not need an entry.
	storeUpgrades *storetypes.StoreUpgrades
	// afterMigrations runs once the module migrations have succeeded, for work
	// that is not a per-module migration (for example writing the default of a
	// parameter added by this upgrade). It may be nil.
	afterMigrations func(ctx sdk.Context) error
	// initializedAfterMigrations lists modules whose store this upgrade adds
	// and whose state afterMigrations writes. A module absent from the version
	// map is otherwise initialized by RunMigrations from its DefaultGenesis,
	// which would run before, and pre-empt, the state afterMigrations sets.
	initializedAfterMigrations []string
}

// plannedUpgrades is the upgrade registry of this binary. It is empty until the
// first post-genesis change: a state-breaking change must add its entry here,
// bump the ConsensusVersion of every module it touches and register the
// matching module migration.
func (app *App) plannedUpgrades() []upgrade {
	return []upgrade{
		// ADR-0040 anchor audit: task 3 -> 4 (anchor params initialized),
		// hub 2 -> 3. New task store prefixes live inside the existing store.
		{name: AnchorAuditUpgradeName},
		// Verifier-panel audit and two-step anchor sampling, one upgrade:
		// task 4 -> 5 and hub 3 -> 4. Both migrations commit the parameter
		// bodies again, because the commitments frame the new fields. New
		// store prefixes live inside the existing stores.
		{name: TwoStepSamplingUpgradeName, afterMigrations: func(ctx sdk.Context) error {
			return app.TaskKeeper.EnsureParamsVersionInvariant(ctx)
		}},
		// Fee rule 3 and dispatch weight, one upgrade: task 5 -> 6 and hub
		// 4 -> 5. A chain still at task 4 and hub 3 runs task 4 -> 5 -> 6 and
		// hub 3 -> 4 -> 5 in the same handler; loadedTaskParamsCheck reads its
		// loaded state with the previous format. A fee rule 2 parameter body
		// keeps its commitment under the new framing, so a chain at task 5
		// needs no previous-format check. Both dispatch weight switches start
		// off.
		{name: RevenueSplitUpgradeName, afterMigrations: func(ctx sdk.Context) error {
			return app.TaskKeeper.EnsureParamsVersionInvariant(ctx)
		}},
		// Isolated session base: task 6 -> 7 backfills the derived
		// GasReimbursementByFeePayerIndex from retained reimbursement rows.
		// Isolated sessions remain disabled until governance upgrades task
		// params to schema_version 2 and enables isolated_session_enabled.
		{name: IsolatedSessionBaseUpgradeName, afterMigrations: func(ctx sdk.Context) error {
			if err := app.TaskKeeper.EnsureParamsVersionInvariant(ctx); err != nil {
				return err
			}
			return app.EnsureCrossModuleReferences(ctx)
		}},
		// Shielded pool: mounts the new x/shield store key and initializes default
		// x/shield genesis state paused (shield_paused=true) until audited circuits
		// are registered and governance explicitly unpauses deposits.
		app.shieldedPoolUpgrade(ShieldedPoolUpgradeName),
		// Speech generation: a diffusion-class profile may declare
		// SPEECH_GENERATION and an order may name it. The plan itself changes
		// no module version, store key or parameter, but it is cumulative: a
		// chain that never applied v0.6.7-shielded-pool (or an earlier plan)
		// gets every step it skipped in the same handler. The x/shield store
		// is added only when the last commit lacks it, x/shield starts paused
		// exactly as under v0.6.7, and pending task and hub migrations run
		// through RunMigrations. On a chain that applied v0.6.7 the handler
		// only re-runs the post-upgrade checks.
		app.shieldedPoolUpgrade(SpeechGenerationUpgradeName),
		// Worker bond against the order: hub 5 -> 6 writes Service field 29,
		// worker_bond_order_value_multiple = 400, recommits the Hub
		// parameters and starts the jail episode of every jailed operator at
		// the plan height. Cumulative like v0.6.8: a chain that skipped
		// v0.6.7-shielded-pool or v0.6.8-speech-generation gets x/shield and
		// every pending task and hub migration in the same handler. Because
		// RunMigrations runs every pending step, an earlier plan name executed
		// by this binary also runs hub 5 -> 6; this plan then only re-runs the
		// post-upgrade checks.
		app.shieldedPoolUpgrade(WorkerBondMultipleUpgradeName),
		// Third audit fixes: hub 6 -> 7 fills in the miss episode start of
		// every operator with jails that has none (UNBONDING ones included).
		// The same binary refuses an under-bonded winner without a fault,
		// pays a Worker only on a revealed PASS (a lone PASS is published for
		// a re-audit, silence and abstentions refund), starts a miss episode
		// at the missed deadline, counts a panel window once and excludes a
		// member that fails its own reservation from the redraw. No parameter
		// change (one new Task prefix inside the existing store). Cumulative
		// like v0.6.8 and v0.6.9.
		app.shieldedPoolUpgrade(Audit3UpgradeName),
	}
}

// Audit3UpgradeName is the governance plan name of the upgrade with the
// fixes of the third audit of the devnet chain (2026-12-08).
const Audit3UpgradeName = "v0.6.10-audit3"

// WorkerBondMultipleUpgradeName is the governance plan name of the upgrade
// that turns on the rule that a Worker's bond in force is at least
// worker_bond_order_value_multiple times the order_value of an order it
// serves (hub ServiceParamsV1 field 29, written as 400).
const WorkerBondMultipleUpgradeName = "v0.6.9-worker-bond-multiple"

// shieldedPoolUpgrade returns the v0.6.7-shielded-pool upgrade under the plan
// name given. Every later plan of this binary is built from it, so a chain
// still without x/shield can take any of them: the store loader adds the
// x/shield store only when the last commit does not hold it, and
// afterMigrations initializes x/shield paused only when it has no Params.
func (app *App) shieldedPoolUpgrade(name string) upgrade {
	return upgrade{
		name: name,
		storeUpgrades: &storetypes.StoreUpgrades{
			Added: []string{shieldtypes.StoreKey},
		},
		initializedAfterMigrations: []string{shieldtypes.ModuleName},
		afterMigrations: func(ctx sdk.Context) error {
			if err := app.TaskKeeper.EnsureParamsVersionInvariant(ctx); err != nil {
				return err
			}
			if has, err := app.ShieldKeeper.Params.Has(ctx); err != nil {
				return err
			} else if !has {
				gs := shieldtypes.DefaultGenesis()
				gs.Params.ShieldPaused = true
				if err := app.ShieldKeeper.InitGenesis(ctx, *gs); err != nil {
					return err
				}
			}
			return app.EnsureCrossModuleReferences(ctx)
		},
	}
}

// SpeechGenerationUpgradeName is the governance plan name of the upgrade that
// admits task type SPEECH_GENERATION for profiles of runtime class
// DIFFUSION_STEP_SAMPLE_V1 (wire docs/ANCHOR_SPEECH_GENERATION_V1.md). It runs
// no migration of its own, but it carries the v0.6.7-shielded-pool store
// upgrade and initialization for a chain that has not applied v0.6.7.
const SpeechGenerationUpgradeName = "v0.6.8-speech-generation"

// ShieldedPoolUpgradeName is the governance plan name for the in-place upgrade
// that mounts the x/shield store key and initializes x/shield state.
const ShieldedPoolUpgradeName = "v0.6.7-shielded-pool"

// pendingShieldStoreUpgrade reports whether startup is loading the exact
// pre-upgrade block (plan.Height - 1) before a scheduled upgrade mounts and
// initializes the x/shield store.
func (app *App) pendingShieldStoreUpgrade(ctx sdk.Context) (bool, error) {
	if ctx.BlockHeight() <= 0 {
		return false, nil
	}
	if _, due, err := app.upgradeDueAtNextBlock(ctx); err != nil || !due {
		return false, err
	}
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	if err != nil {
		return false, err
	}
	return versions[shieldtypes.ModuleName] == 0, nil
}

// IsolatedSessionBaseUpgradeName is the governance plan name for the in-place
// upgrade that introduces isolated session base and backfills the gas
// reimbursement fee-payer index.
const IsolatedSessionBaseUpgradeName = "v0.6.6-isolated-session-base"

// pendingGasReimbursementIndexBackfill reports whether startup is loading the
// exact pre-upgrade block (plan.Height - 1) where the task module is still
// below consensus version 7 and the scheduled in-place migration has not yet
// run to backfill GasReimbursementByFeePayerIndex.
func (app *App) pendingGasReimbursementIndexBackfill(ctx sdk.Context) (bool, error) {
	if ctx.BlockHeight() <= 0 {
		return false, nil
	}
	plan, err := app.UpgradeKeeper.GetUpgradePlan(ctx)
	if errors.Is(err, upgradetypes.ErrNoUpgradePlanFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if plan.Height <= 0 || ctx.BlockHeight() != plan.Height-1 ||
		app.UpgradeKeeper.IsSkipHeight(plan.Height) || !app.UpgradeKeeper.HasHandler(plan.Name) {
		return false, nil
	}
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	if err != nil {
		return false, err
	}
	v, ok := versions[tasktypes.ModuleName]
	return ok && v < 7, nil
}

// RevenueSplitUpgradeName is the governance plan name of the upgrade to the
// binary that carries fee rule 3 and the dispatch weight contract. Both new
// rates start at zero and both weight switches start off, so no amount, weight
// or admission rule changes until governance sets them.
const RevenueSplitUpgradeName = "v0.6.5-revenue-split"

// TwoStepSamplingUpgradeName is the governance plan name of the upgrade to the
// binary that carries the Verifier-panel audit and two-step anchor sampling.
// Nothing switches on at the upgrade: every new parameter stays zero until
// governance sets it, and two-step sampling starts only when its two
// parameters are set, the VRF beacon is required and a version-2 Profile is
// registered.
const TwoStepSamplingUpgradeName = "v0.6.4-two-step-sampling"

// upgradeDueAtNextBlock returns the plan this binary runs in the next block:
// the stored plan for that height, when the height is not skipped and this
// binary has the handler.
func (app *App) upgradeDueAtNextBlock(ctx sdk.Context) (upgradetypes.Plan, bool, error) {
	plan, err := app.UpgradeKeeper.GetUpgradePlan(ctx)
	if errors.Is(err, upgradetypes.ErrNoUpgradePlanFound) {
		return upgradetypes.Plan{}, false, nil
	}
	if err != nil {
		return upgradetypes.Plan{}, false, err
	}
	if plan.Height <= 0 || ctx.BlockHeight() != plan.Height-1 ||
		app.UpgradeKeeper.IsSkipHeight(plan.Height) || !app.UpgradeKeeper.HasHandler(plan.Name) {
		return upgradetypes.Plan{}, false, nil
	}
	return plan, true, nil
}

// loadedTaskParamsCheck selects the version-4 commitment check only at the
// state boundary where a scheduled migration has yet to run on a chain still
// at task 4 and hub 3. The module versions decide, not the plan name: such a
// chain may be upgraded by any plan of this binary that migrates past them,
// and its loaded commitments are in the previous format until it does.
func (app *App) loadedTaskParamsCheck(ctx sdk.Context) (func(context.Context) error, error) {
	if _, due, err := app.upgradeDueAtNextBlock(ctx); err != nil || !due {
		return nil, err
	}
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	if err != nil {
		return nil, err
	}
	if versions[tasktypes.ModuleName] == 4 && versions[hubtypes.ModuleName] == 3 {
		return app.TaskKeeper.EnsurePrePanelParamsVersionInvariant, nil
	}
	return nil, nil
}

// AnchorAuditUpgradeName is the governance plan name that activates the
// ADR-0040 anchor audit. Nodes replaying earlier blocks run the previous binary
// up to the plan height.
const AnchorAuditUpgradeName = "v0.6.0-anchor-audit"

// validateUpgrades rejects registry entries that would make two plans
// indistinguishable or leave a plan name that governance cannot propose.
func validateUpgrades(upgrades []upgrade) error {
	seen := make(map[string]struct{}, len(upgrades))
	for _, u := range upgrades {
		if u.name == "" {
			return fmt.Errorf("upgrade name must not be empty")
		}
		if _, dup := seen[u.name]; dup {
			return fmt.Errorf("duplicate upgrade name %q", u.name)
		}
		seen[u.name] = struct{}{}
	}
	return nil
}

// registerUpgrades installs the handler and, when the upgrade adds store keys,
// the store loader for every entry of upgrades. It must run before the latest
// version is loaded, because the store loader is consulted by that load.
func (app *App) registerUpgrades(upgrades []upgrade) error {
	if err := validateUpgrades(upgrades); err != nil {
		return err
	}
	for _, u := range upgrades {
		app.UpgradeKeeper.SetUpgradeHandler(u.name, app.upgradeHandler(u))
	}

	// The old binary writes the plan to disk when it halts. The store key set
	// has to change while the store is opened, which is earlier than any
	// handler can run, so the loader is chosen from that file.
	info, err := app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
	if err != nil {
		return fmt.Errorf("read upgrade info: %w", err)
	}
	if info.Name == "" || app.UpgradeKeeper.IsSkipHeight(info.Height) {
		return nil
	}
	for _, u := range upgrades {
		if u.name == info.Name && u.storeUpgrades != nil {
			app.SetStoreLoader(missingStoresLoader(info.Height, u.storeUpgrades))
		}
	}
	return nil
}

// missingStoresLoader is upgradetypes.UpgradeStoreLoader with the added store
// keys narrowed to those the last commit does not hold. An upgrade can then
// carry the store additions of an earlier plan, for a chain that skipped it,
// without re-adding a store that a chain which applied it already has:
// re-adding sets an initial version above the store's existing versions, and
// the store then fails to load.
func missingStoresLoader(upgradeHeight int64, storeUpgrades *storetypes.StoreUpgrades) baseapp.StoreLoader {
	return func(ms storetypes.CommitMultiStore) error {
		last := ms.LastCommitID().Version
		if upgradeHeight != last+1 {
			return baseapp.DefaultStoreLoader(ms)
		}
		committed := map[string]struct{}{}
		if rs, ok := ms.(*rootmulti.Store); ok && last > 0 {
			info, err := rs.GetCommitInfo(last)
			if err != nil {
				return fmt.Errorf("read commit info at height %d: %w", last, err)
			}
			for _, store := range info.StoreInfos {
				committed[store.Name] = struct{}{}
			}
		}
		narrowed := &storetypes.StoreUpgrades{
			Renamed: storeUpgrades.Renamed,
			Deleted: storeUpgrades.Deleted,
		}
		for _, name := range storeUpgrades.Added {
			if _, ok := committed[name]; !ok {
				narrowed.Added = append(narrowed.Added, name)
			}
		}
		return upgradetypes.UpgradeStoreLoader(upgradeHeight, narrowed)(ms)
	}
}

func (app *App) upgradeHandler(u upgrade) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		if len(u.initializedAfterMigrations) > 0 {
			vm := make(module.VersionMap, len(fromVM)+len(u.initializedAfterMigrations))
			for name, version := range fromVM {
				vm[name] = version
			}
			for _, name := range u.initializedAfterMigrations {
				if _, ok := vm[name]; ok {
					continue
				}
				m, ok := app.ModuleManager.Modules[name].(module.HasConsensusVersion)
				if !ok {
					return nil, fmt.Errorf("upgrade %q: module %q has no consensus version", u.name, name)
				}
				vm[name] = m.ConsensusVersion()
			}
			fromVM = vm
		}
		toVM, err := app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
		if err != nil {
			return nil, fmt.Errorf("upgrade %q: run module migrations: %w", u.name, err)
		}
		if u.afterMigrations != nil {
			if err := u.afterMigrations(sdk.UnwrapSDKContext(ctx)); err != nil {
				return nil, fmt.Errorf("upgrade %q: post-migration step: %w", u.name, err)
			}
		}
		// Earlier binaries never released the stage duties of hand-raises
		// whose stage ended without an assignment, and this binary refuses to
		// start on counts that disagree with Task. Every upgrade into it
		// recounts them.
		if err := app.reconcilePendingStageDuties(sdk.UnwrapSDKContext(ctx), "upgrade "+u.name); err != nil {
			return nil, fmt.Errorf("upgrade %q: recount pending stage duties: %w", u.name, err)
		}
		return toVM, nil
	}
}
