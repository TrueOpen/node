package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	storetypes "cosmossdk.io/store/types"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/spf13/cast"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shieldkeeper "github.com/TrueOpen/node/x/shield/keeper"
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
		// Local devnet plan: no migration. The devnet already ran the plan
		// above; this one only runs the stage duty recount every upgrade does.
		{name: "devnet-stage-duty-recount"},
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
		{
			name: ShieldedPoolUpgradeName,
			storeUpgrades: &storetypes.StoreUpgrades{
				Added: []string{shieldtypes.StoreKey},
			},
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
		},
		// Speech generation: a diffusion-class profile may declare
		// SPEECH_GENERATION and an order may name it. No module version, store
		// key or parameter changes; the plan only fixes the height at which
		// every node switches to the binary that admits the task type.
		{name: SpeechGenerationUpgradeName},
		// Worker bond against the order: hub 5 -> 6 writes Service field 29,
		// worker_bond_order_value_multiple = 400, recommits the Hub
		// parameters and starts the jail episode of every jailed operator at
		// the upgrade height. The same binary limits jail escalation to one
		// per overload, lets a first panel round wait for its panel, and pays
		// an unjudged delivery. No store key changes (one new Hub prefix
		// inside the existing store).
		{name: WorkerBondMultipleUpgradeName},
		// Third audit fixes: hub 6 -> 7 fills in the miss episode start of
		// every operator with jails that has none (UNBONDING ones included).
		// The same binary refuses an under-bonded winner without a fault,
		// pays a Worker only on a revealed PASS (a lone PASS is published for
		// a re-audit, silence and abstentions refund), starts a miss episode
		// at the missed deadline, counts a panel window once and excludes a
		// member that fails its own reservation from the redraw. No parameter
		// or store key changes (one new Task prefix inside the existing
		// store).
		{name: Audit3UpgradeName},
		// Shielded pool V2: installs the universal 2-in/2-out BN254 Groth16
		// JoinSplit circuit (circuit_version = 5) with mainnet dev-VK protection
		// and verifies all x/shield invariants fail-closed.
		{
			name:            ShieldedPoolV2UpgradeName,
			afterMigrations: app.runShieldedPoolV2Upgrade,
		},
		// First-task settlement fix: a Worker's first task on a model settles
		// after its epoch has closed (the P30 cutoff is read from the retained
		// competition history when the pointer has moved on). No module
		// version, store key or parameter changes; the plan only fixes the
		// height at which every node switches to the binary with the fix,
		// because a MsgSettle the old binary fails succeeds on the new one.
		{name: FirstTaskSettlementUpgradeName},
		// Unified devnet cutover (v0.6.11-unified-devnet): mounts x/shield on a
		// chain upgrading from v0.6.10-audit3 (hub 7, task 6 -> 7, shield -> 1),
		// initializes x/shield genesis and installs JoinSplit V2 circuit 5, and
		// on non-mainnet chains unpauses x/shield with V2 fine denominations and
		// upgrades TaskParams in place to enable isolated sessions for both
		// ACCOUNT and SHIELD_POOL funders.
		{
			name: UnifiedDevnetV0611UpgradeName,
			storeUpgrades: &storetypes.StoreUpgrades{
				Added: []string{shieldtypes.StoreKey},
			},
			afterMigrations: app.runUnifiedDevnetV0611Upgrade,
		},
	}
}

// UnifiedDevnetV0611UpgradeName is the plan name for the unified devnet upgrade
// bringing a chain from devnet v0.6.10-audit3 (hub 7, task 6, no x/shield store)
// to unified v0.6.11 (hub 7, task 7, shield 1 + JoinSplit V2 circuit 5 +
// isolated sessions enabled on non-mainnet chains).
const UnifiedDevnetV0611UpgradeName = "v0.6.11-unified-devnet"

// FirstTaskSettlementUpgradeName is the governance plan name of the upgrade
// to the binary that settles a Worker's first task on a model after its
// epoch has closed. It runs no migration of its own.
const FirstTaskSettlementUpgradeName = "v0.6.11-first-task-settlement"

// Audit3UpgradeName is the governance plan name of the upgrade with the
// fixes of the third audit of the devnet chain (2026-12-08).
const Audit3UpgradeName = "v0.6.10-audit3"

// WorkerBondMultipleUpgradeName is the governance plan name of the upgrade
// that turns on the rule that a Worker's bond in force is at least
// worker_bond_order_value_multiple times the order_value of an order it
// serves (hub ServiceParamsV1 field 29, written as 400).
const WorkerBondMultipleUpgradeName = "v0.6.9-worker-bond-multiple"

// SpeechGenerationUpgradeName is the governance plan name of the upgrade that
// admits task type SPEECH_GENERATION for profiles of runtime class
// DIFFUSION_STEP_SAMPLE_V1 (wire docs/ANCHOR_SPEECH_GENERATION_V1.md). It runs
// no migration of its own.
const SpeechGenerationUpgradeName = "v0.6.8-speech-generation"

// ShieldedPoolV2UpgradeName is the governance plan name for the consensus
// upgrade that installs the universal JoinSplit V2 BN254 Groth16 circuit
// (shield_joinsplit_v2_bn254, circuit_version = 5).
const ShieldedPoolV2UpgradeName = "v0.6.10-shield-v2"

const (
	// ShieldV2VKPathOption configures the filesystem path to an audited gnark
	// shield_joinsplit_v2.vk.bin file for the v0.6.10-shield-v2 upgrade.
	ShieldV2VKPathOption = "shield.v2-vk-path"
	// ShieldV2VKHexOption configures raw hex-encoded gnark V2 verifying key
	// bytes in AppOptions for the v0.6.10-shield-v2 upgrade.
	ShieldV2VKHexOption = "shield.v2-vk-hex"
)

// KnownDevShieldVKHashes exposes the deterministic development shield Groth16
// verifying key SHA-256 blocklist enforced on mainnet chain IDs.
var KnownDevShieldVKHashes = shieldtypes.KnownDevShieldVKHashes

// IsMainnetChainID reports whether chainID identifies a TrueOpen mainnet chain.
func IsMainnetChainID(chainID string) bool {
	return shieldtypes.IsMainnetChainID(chainID)
}

// ShieldV2VKFromAppOptions loads an optional configured V2 gnark verifying key
// from app.toml / AppOptions (either shield.v2-vk-path or shield.v2-vk-hex).
func ShieldV2VKFromAppOptions(opts servertypes.AppOptions) ([]byte, error) {
	if opts == nil {
		return nil, nil
	}
	if rawHex := opts.Get(ShieldV2VKHexOption); rawHex != nil {
		s := strings.TrimSpace(cast.ToString(rawHex))
		s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		if s != "" {
			bz, err := hex.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("decode %s: %w", ShieldV2VKHexOption, err)
			}
			return bz, nil
		}
	}
	if rawPath := opts.Get(ShieldV2VKPathOption); rawPath != nil {
		p := strings.TrimSpace(cast.ToString(rawPath))
		if p != "" {
			bz, err := os.ReadFile(p)
			if err != nil {
				return nil, fmt.Errorf("read %s (%q): %w", ShieldV2VKPathOption, p, err)
			}
			return bz, nil
		}
	}
	return nil, nil
}

// SetShieldV2UpgradeVK overrides the V2 verifying key bytes used by the
// v0.6.10-shield-v2 consensus upgrade handler on this App instance.
func (app *App) SetShieldV2UpgradeVK(vkBytes []byte) {
	app.shieldV2UpgradeVK = bytes.Clone(vkBytes)
}

func (app *App) resolveShieldV2UpgradeVK(chainID string) ([]byte, error) {
	if len(app.shieldV2UpgradeVK) > 0 {
		return bytes.Clone(app.shieldV2UpgradeVK), nil
	}
	if IsMainnetChainID(chainID) {
		return nil, shieldtypes.ErrInvalidVerifyingKey.Wrapf(
			"upgrade %q on mainnet chain %q requires an audited V2 verifying key via %s (embedded dev/testnet fallback is forbidden on mainnet)",
			ShieldedPoolV2UpgradeName, chainID, ShieldV2VKPathOption,
		)
	}
	return shieldtypes.DevShieldJoinSplitV2VKBytes(), nil
}

// InstallShieldV2Circuit validates and registers the universal 2-in/2-out
// shield_joinsplit_v2_bn254 circuit (circuit_version = 5) in x/shield,
// enforcing the Mainnet Dev-VK Guard, gnark curve/subgroup deserialization,
// and fail-closed x/shield invariants.
func InstallShieldV2Circuit(sdkCtx sdk.Context, sk shieldkeeper.Keeper, vkBytes []byte) error {
	if sdkCtx.BlockHeight() < 0 {
		return shieldtypes.ErrInvariantBroken.Wrap("negative block height during shield V2 circuit install")
	}
	if err := shieldtypes.ValidateShieldVKForChain(sdkCtx.ChainID(), vkBytes); err != nil {
		return err
	}
	rec, err := shieldtypes.BuildShieldV2CircuitRecord(uint64(sdkCtx.BlockHeight()), vkBytes)
	if err != nil {
		return err
	}
	vk, err := shieldtypes.ValidateCircuitRecordForChain(sdkCtx.ChainID(), rec)
	if err != nil {
		return err
	}
	if err := vk.Precompute(); err != nil {
		return shieldtypes.ErrInvalidVerifyingKey.Wrapf("precompute V2 verifying key: %v", err)
	}
	if err := sk.RegisterCircuit(sdkCtx, rec); err != nil {
		return err
	}
	if msg, broken := shieldkeeper.AllInvariants(sk)(sdkCtx); broken {
		return shieldtypes.ErrInvariantBroken.Wrap(msg)
	}
	return nil
}

func (app *App) runShieldedPoolV2Upgrade(ctx sdk.Context) error {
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
	vkBytes, err := app.resolveShieldV2UpgradeVK(ctx.ChainID())
	if err != nil {
		return err
	}
	if err := InstallShieldV2Circuit(ctx, app.ShieldKeeper, vkBytes); err != nil {
		return err
	}
	if msg, broken := shieldkeeper.AllInvariants(app.ShieldKeeper)(ctx); broken {
		return shieldtypes.ErrInvariantBroken.Wrap(msg)
	}
	return app.EnsureCrossModuleReferences(ctx)
}

func (app *App) runUnifiedDevnetV0611Upgrade(ctx sdk.Context) error {
	isMainnet := IsMainnetChainID(ctx.ChainID())
	if has, err := app.ShieldKeeper.Params.Has(ctx); err != nil {
		return err
	} else if !has {
		gs := shieldtypes.DefaultGenesis()
		gs.Params.ShieldPaused = isMainnet
		if err := app.ShieldKeeper.InitGenesis(ctx, *gs); err != nil {
			return err
		}
	}
	vkBytes, err := app.resolveShieldV2UpgradeVK(ctx.ChainID())
	if err != nil {
		return err
	}
	if err := InstallShieldV2Circuit(ctx, app.ShieldKeeper, vkBytes); err != nil {
		return err
	}
	if !isMainnet {
		shieldParams, err := app.ShieldKeeper.Params.Get(ctx)
		if err != nil {
			return err
		}
		if shieldParams.ShieldPaused || !shieldParams.HasDenomination(100_000) {
			shieldMeta, err := app.ShieldKeeper.ParamsMeta.Get(ctx)
			if err != nil {
				return err
			}
			shieldParams.ShieldPaused = false
			if !shieldParams.HasDenomination(100_000) {
				shieldParams.ShieldDenominations = shieldtypes.DefaultParams().ShieldDenominations
			}
			shieldMS := shieldkeeper.NewMsgServerImpl(app.ShieldKeeper)
			if _, err := shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
				Authority:       app.ShieldKeeper.GetAuthority(),
				ExpectedVersion: shieldMeta.ParamsVersion,
				Params:          shieldParams,
			}); err != nil {
				return err
			}
		}
		if err := app.TaskKeeper.EnableDevnetIsolatedSessions(ctx); err != nil {
			return err
		}
	}
	if msg, broken := shieldkeeper.AllInvariants(app.ShieldKeeper)(ctx); broken {
		return shieldtypes.ErrInvariantBroken.Wrap(msg)
	}
	if err := app.TaskKeeper.EnsureParamsVersionInvariant(ctx); err != nil {
		return err
	}
	return app.EnsureCrossModuleReferences(ctx)
}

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
	if _, due, err := app.upgradeDueAtNextBlock(ctx); err != nil || !due {
		return false, err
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
		var scheduled bool
		if plan, scheduled, err = app.scheduledUpgradeAtNextBlock(ctx); err != nil || !scheduled {
			return upgradetypes.Plan{}, false, err
		}
	} else if err != nil {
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
	// handler can run, so the loader is chosen from that file, or from
	// TRUEOPEN_SCHEDULE_UPGRADE when the old binary was stopped at H-1 without
	// writing upgrade-info.json.
	info, err := app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
	if err != nil {
		return fmt.Errorf("read upgrade info: %w", err)
	}
	planName := info.Name
	planHeight := info.Height
	if planName == "" && app.scheduledUpgrade != nil {
		planName = app.scheduledUpgrade.name
		planHeight = app.scheduledUpgrade.height
	}
	if planName == "" || app.UpgradeKeeper.IsSkipHeight(planHeight) {
		return nil
	}
	for _, u := range upgrades {
		if u.name == planName && u.storeUpgrades != nil {
			app.SetStoreLoader(upgradetypes.UpgradeStoreLoader(planHeight, u.storeUpgrades))
		}
	}
	return nil
}

func (app *App) upgradeHandler(u upgrade) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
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
