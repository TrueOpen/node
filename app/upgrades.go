package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"cosmossdk.io/collections"
	storetypes "cosmossdk.io/store/types"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/spf13/cast"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shieldkeeper "github.com/TrueOpen/node/x/shield/keeper"
	shieldmodule "github.com/TrueOpen/node/x/shield/module"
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
	// and is nil when no store key changes. Dynamic store inspection at startup
	// ensures Added keys are only applied when not already present on disk.
	storeUpgrades *storetypes.StoreUpgrades
	// afterMigrations runs once the module migrations have succeeded, for work
	// that is not a per-module migration (for example writing the default of a
	// parameter added by this upgrade). It may be nil.
	afterMigrations         func(ctx sdk.Context) error
	afterMigrationsWithPlan func(ctx sdk.Context, plan upgradetypes.Plan) error
}

// plannedUpgrades is the upgrade registry of this binary.
func (app *App) plannedUpgrades() []upgrade {
	return []upgrade{
		// ADR-0040 anchor audit: task 3 -> 4 (anchor params initialized),
		// hub 2 -> 3. New task store prefixes live inside the existing store.
		{name: AnchorAuditUpgradeName},
		// Verifier-panel audit and two-step anchor sampling, one upgrade:
		// task 4 -> 5 and hub 3 -> 4.
		{name: TwoStepSamplingUpgradeName, afterMigrations: func(ctx sdk.Context) error {
			return app.TaskKeeper.EnsureParamsVersionInvariant(ctx)
		}},
		// Fee rule 3 and dispatch weight, one upgrade: task 5 -> 6 and hub 4 -> 5.
		{name: RevenueSplitUpgradeName, afterMigrations: func(ctx sdk.Context) error {
			return app.TaskKeeper.EnsureParamsVersionInvariant(ctx)
		}},
		// Local devnet plan: no migration.
		{name: "devnet-stage-duty-recount"},
		// Isolated session base: task 6 -> 7 backfills GasReimbursementByFeePayerIndex.
		{name: IsolatedSessionBaseUpgradeName, afterMigrations: func(ctx sdk.Context) error {
			if err := app.TaskKeeper.EnsureParamsVersionInvariant(ctx); err != nil {
				return err
			}
			return app.EnsureCrossModuleReferences(ctx)
		}},
		// Shielded pool: mounts the new x/shield store key (if absent) and
		// initializes default x/shield genesis state paused (shield_paused=true)
		// until audited circuits are registered and governance explicitly unpauses.
		{
			name: ShieldedPoolUpgradeName,
			storeUpgrades: &storetypes.StoreUpgrades{
				Added: []string{shieldtypes.StoreKey},
			},
			afterMigrations: func(ctx sdk.Context) error {
				if err := app.TaskKeeper.EnsureParamsVersionInvariant(ctx); err != nil {
					return err
				}
				if err := app.ensureShieldInitializedAndPaused(ctx); err != nil {
					return err
				}
				return app.EnsureCrossModuleReferences(ctx)
			},
		},
		// Speech generation: a diffusion-class profile may declare
		// SPEECH_GENERATION and an order may name it. No module version, store
		// key or parameter changes of its own; cumulative store loader still
		// mounts x/shield automatically if jumping straight from pre-v0.6.7.
		{name: SpeechGenerationUpgradeName},
		// Worker bond against the order: hub 5 -> 6.
		{name: WorkerBondMultipleUpgradeName},
		// Third audit fixes: hub 6 -> 7.
		{name: Audit3UpgradeName},
		// Shielded pool V2: installs the universal 2-in/2-out BN254 Groth16
		// JoinSplit circuit (circuit_version = 5) idempotently with mainnet
		// dev-VK protection + canonical SHA-256 pinning and verifies all
		// x/shield invariants fail-closed.
		{
			name:                    ShieldedPoolV2UpgradeName,
			afterMigrationsWithPlan: app.runShieldedPoolV2Upgrade,
		},
		// First-task settlement fix.
		{name: FirstTaskSettlementUpgradeName},
		// Unified devnet cutover (v0.6.11-unified-devnet): cumulative and
		// idempotent whether x/shield or circuit 5 was already installed or not.
		{
			name: UnifiedDevnetV0611UpgradeName,
			storeUpgrades: &storetypes.StoreUpgrades{
				Added: []string{shieldtypes.StoreKey},
			},
			afterMigrationsWithPlan: app.runUnifiedDevnetV0611Upgrade,
		},
		// Multimodal ASR cutover (v0.6.12-multimodal-asr): fixes the coordinated
		// activation height for TASK_TYPE_SPEECH_TRANSCRIPTION (TaskType 10)
		// profile and order admission (F-05), cleans up any pre-disablement
		// ADR-0047 state/funds (R2-node-03), explicitly populates O(1) running
		// custody counters in PreBlock (R2-node-06), and aligns V2 7-tier shield
		// denominations when x/shield is present (F-11).
		//
		// IMPORTANT — COORDINATED VALIDATOR UPGRADE REQUIRED (NEVER ROLLING RESTART):
		// This binary includes consensus-visible state-machine updates (F-12 unbacked
		// re-audit REJECT downgrade in settlement view, F-13 bounded jail episode
		// lookback & recovery clear, P-01 O(1) running custody counter writes, P-02
		// backlog panel schedule rebasing & dedicated EndBlock budget, and S-4/R2-node-02
		// dust-sweep relay_fee bucket quantization). All validators MUST switch to
		// this binary simultaneously at the scheduled v0.6.12-multimodal-asr upgrade
		// height; see docs/UPGRADING_v0.6.12.md.
		{
			name:                    MultimodalASRUpgradeName,
			afterMigrationsWithPlan: app.runMultimodalASRV0612Upgrade,
		},
		// v0.6.13 task EndBlock cleanup, one plan for two fixes (no migration,
		// no store, module version or parameter change):
		//
		//   - A blocked cleanup row (task evidence, terminal summary) is
		//     re-filed cleanupBlockedRetryBlocksV1 blocks ahead instead of one.
		//     A row filed under the old rule is due in the first block of the
		//     new binary and is re-filed under the new rule there.
		//   - The shared task EndBlock schedule no longer ends when a queue
		//     cannot take its due head (that queue sits out the block), and
		//     EpochTaskSummary steps run under their own per-block byte budget
		//     ahead of the shared schedule, with a failing step deferred
		//     instead of halting the chain. Rows starved under the old rule
		//     are due and are visited from the first block of the new binary.
		//
		// COORDINATED VALIDATOR UPGRADE REQUIRED (NEVER ROLLING RESTART): the
		// retry height is written to state, and on a chain that holds a
		// starved row the two binaries write different state from the first
		// block on.
		{name: EndBlockCleanupUpgradeName},
		// Validator changes on a chain without a bridge: hub 7 -> 8.
		{name: ValidatorChangeUpgradeName},
		// v0.6.15, one plan for two rule changes. Neither rewrites stored
		// state, so there is no migration, store, module version or parameter
		// change; the plan fixes the height at which all nodes change rules:
		//
		//   - A reference verdict may be signed by the current service key of
		//     the registered reference Verifier, not only by its operator key,
		//     and the fee role lookup of that message reads (and charges gas
		//     for) the reference registry.
		//   - A shield deposit is refused while no active circuit can pay a
		//     withdrawal.
		//
		// COORDINATED VALIDATOR UPGRADE REQUIRED (NEVER ROLLING RESTART): the
		// rules are not gated by height. Old and new binaries disagree on
		// whether such a transaction succeeds and on the gas a reference
		// verdict signed by the operator uses, and both enter the block's
		// results hash. Schedule this plan only with a binary that carries
		// both changes; a change that misses it needs a plan of its own.
		{name: ServiceVerdictShieldGuardUpgradeName},
	}
}

// ServiceVerdictShieldGuardUpgradeName is the governance plan name of the
// upgrade to the binary that accepts reference verdicts signed by a service
// key and refuses shield deposits nobody could withdraw. It runs no migration
// of its own.
const ServiceVerdictShieldGuardUpgradeName = "v0.6.15-service-verdict-shield-guard"

// ValidatorChangeUpgradeName is the governance plan name of the upgrade that
// lets a chain without a bridge run MintBondV1 or BurnBondV1 without a paired
// BeginBridgeCutoverV1.
const ValidatorChangeUpgradeName = "v0.6.14-validator-change"

// EndBlockCleanupUpgradeName is the governance plan name of the upgrade to
// the binary that re-files a blocked cleanup row cleanupBlockedRetryBlocksV1
// blocks ahead instead of one, and whose task EndBlock schedule cannot be
// frozen by one queue that reports no progress. It runs no migration of its
// own.
const EndBlockCleanupUpgradeName = "v0.6.13-endblock-cleanup"

// MultimodalASRUpgradeName is the governance plan name fixing the coordinated
// consensus cutover height for multimodal speech transcription (TaskType 10).
const MultimodalASRUpgradeName = "v0.6.12-multimodal-asr"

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

// IsMainnetChainID reports whether chainID is treated as a production/mainnet
// chain (strictly everything outside the explicit devnet/localnet/test allowlist).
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

func (app *App) resolveShieldV2UpgradeVK(chainID, planInfo string) ([]byte, string, error) {
	expectedHashHex, err := shieldtypes.ParseShieldV2VKSHA256FromPlanInfo(planInfo)
	if err != nil {
		return nil, "", err
	}
	if len(app.shieldV2UpgradeVK) > 0 {
		vkBytes := bytes.Clone(app.shieldV2UpgradeVK)
		if err := shieldtypes.ValidateMainnetPinnedShieldV2VK(chainID, vkBytes, expectedHashHex); err != nil {
			return nil, "", err
		}
		return vkBytes, expectedHashHex, nil
	}
	if IsMainnetChainID(chainID) {
		return nil, "", shieldtypes.ErrInvalidVerifyingKey.Wrapf(
			"upgrade %q on mainnet chain %q requires an audited V2 verifying key via %s with a canonical SHA-256 pin (embedded dev/testnet fallback is forbidden on mainnet)",
			ShieldedPoolV2UpgradeName, chainID, ShieldV2VKPathOption,
		)
	}
	vkBytes := shieldtypes.DevShieldJoinSplitV2VKBytes()
	if err := shieldtypes.ValidateMainnetPinnedShieldV2VK(chainID, vkBytes, expectedHashHex); err != nil {
		return nil, "", err
	}
	return vkBytes, expectedHashHex, nil
}

// InstallShieldV2Circuit validates and registers the universal 2-in/2-out
// shield_joinsplit_v2_bn254 circuit (circuit_version = 5) in x/shield,
// enforcing the Mainnet Dev-VK Guard, canonical mainnet SHA-256 pinning,
// gnark curve/subgroup deserialization, idempotent circuit-5 registration,
// and fail-closed x/shield invariants.
func InstallShieldV2Circuit(sdkCtx sdk.Context, sk shieldkeeper.Keeper, vkBytes []byte) error {
	return InstallShieldV2CircuitWithExpectedSHA256(sdkCtx, sk, vkBytes, "")
}

// InstallShieldV2CircuitWithExpectedSHA256 installs circuit_version = 5
// idempotently while enforcing expectedSHA256Hex (and/or compiled-in
// PinnedMainnetShieldV2VKSHA256Hex) on mainnet chain IDs.
func InstallShieldV2CircuitWithExpectedSHA256(
	sdkCtx sdk.Context,
	sk shieldkeeper.Keeper,
	vkBytes []byte,
	expectedSHA256Hex string,
) error {
	if sdkCtx.BlockHeight() < 0 {
		return shieldtypes.ErrInvariantBroken.Wrap("negative block height during shield V2 circuit install")
	}
	if err := shieldtypes.ValidateMainnetPinnedShieldV2VK(sdkCtx.ChainID(), vkBytes, expectedSHA256Hex); err != nil {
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

	existing, getErr := sk.Circuits.Get(sdkCtx, shieldtypes.ShieldJoinSplitV2CircuitVersion)
	switch {
	case errors.Is(getErr, collections.ErrNotFound):
		if err := sk.RegisterCircuit(sdkCtx, rec); err != nil {
			return err
		}
	case getErr != nil:
		return getErr
	default:
		if _, err := shieldtypes.ValidateCircuitRecordForChain(sdkCtx.ChainID(), existing); err != nil {
			return err
		}
		if existing.Kind != rec.Kind ||
			existing.ProofSystem != rec.ProofSystem ||
			existing.InputCount != rec.InputCount ||
			existing.OutputCount != rec.OutputCount ||
			existing.PublicInputCount != rec.PublicInputCount ||
			!bytes.Equal(existing.VerifyingKey, rec.VerifyingKey) ||
			!bytes.Equal(existing.VerifyingKeyHash, rec.VerifyingKeyHash) {
			return shieldtypes.ErrInvalidCircuit.Wrapf(
				"circuit_version %d already registered with a conflicting verifying key or metadata",
				rec.CircuitVersion,
			)
		}
	}

	if msg, broken := shieldkeeper.AllInvariants(sk)(sdkCtx); broken {
		return shieldtypes.ErrInvariantBroken.Wrap(msg)
	}
	return nil
}

// ensureShieldInitializedAndPaused guarantees x/shield genesis state exists and
// enforces shield_paused = true after RunMigrations whenever x/shield was newly
// added or migrated from < ConsensusVersion() (F-08).
func (app *App) ensureShieldInitializedAndPaused(ctx sdk.Context) error {
	has, err := app.ShieldKeeper.Params.Has(ctx)
	if err != nil {
		return err
	}
	if !has {
		gs := shieldtypes.DefaultGenesis()
		gs.Params.ShieldPaused = true
		return app.ShieldKeeper.InitGenesis(ctx, *gs)
	}
	params, err := app.ShieldKeeper.Params.Get(ctx)
	if err != nil {
		return err
	}
	if params.ShieldPaused {
		return nil
	}
	meta, err := app.ShieldKeeper.ParamsMeta.Get(ctx)
	if err != nil {
		return err
	}
	params.ShieldPaused = true
	shieldMS := shieldkeeper.NewMsgServerImpl(app.ShieldKeeper)
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       app.ShieldKeeper.GetAuthority(),
		ExpectedVersion: meta.ParamsVersion,
		Params:          params,
	})
	return err
}

func (app *App) ensureRecommendedShieldV2Denominations(ctx sdk.Context) error {
	shieldParams, err := app.ShieldKeeper.Params.Get(ctx)
	if err != nil {
		return err
	}
	if shieldParams.HasDenomination(100_000) {
		return nil
	}
	shieldMeta, err := app.ShieldKeeper.ParamsMeta.Get(ctx)
	if err != nil {
		return err
	}
	shieldParams.ShieldDenominations = shieldtypes.DefaultParams().ShieldDenominations
	shieldMS := shieldkeeper.NewMsgServerImpl(app.ShieldKeeper)
	_, err = shieldMS.UpdateShieldParams(ctx, &shieldtypes.MsgUpdateShieldParams{
		Authority:       app.ShieldKeeper.GetAuthority(),
		ExpectedVersion: shieldMeta.ParamsVersion,
		Params:          shieldParams,
	})
	return err
}

func (app *App) rebuildAllTrackedCustodyBalances(ctx sdk.Context) error {
	if _, err := app.TaskKeeper.RebuildEscrowBalanceTotal(ctx); err != nil {
		return fmt.Errorf("rebuild task escrow balance total: %w", err)
	}
	if _, err := app.HubKeeper.RebuildRewardsEarningsBalance(ctx); err != nil {
		return fmt.Errorf("rebuild hub rewards earnings balance: %w", err)
	}
	if _, err := app.HubKeeper.RebuildServiceBondCustodyBalance(ctx); err != nil {
		return fmt.Errorf("rebuild hub service bond custody balance: %w", err)
	}
	return nil
}

func (app *App) ensureTrackedCustodyBalancesInitialized(ctx sdk.Context) error {
	if has, err := app.TaskKeeper.EscrowBalanceTotal.Has(ctx); err != nil {
		return err
	} else if !has {
		if _, err := app.TaskKeeper.RebuildEscrowBalanceTotal(ctx); err != nil {
			return err
		}
	}
	if has, err := app.HubKeeper.RewardsEarningsBalance.Has(ctx); err != nil {
		return err
	} else if !has {
		if _, err := app.HubKeeper.RebuildRewardsEarningsBalance(ctx); err != nil {
			return err
		}
	}
	if has, err := app.HubKeeper.ServiceBondCustodyBalance.Has(ctx); err != nil {
		return err
	} else if !has {
		if _, err := app.HubKeeper.RebuildServiceBondCustodyBalance(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (app *App) runMultimodalASRV0612Upgrade(ctx sdk.Context, _ upgradetypes.Plan) error {
	if err := app.TaskKeeper.CleanupDisabledADR0047State(ctx); err != nil {
		return fmt.Errorf("cleanup disabled ADR-0047 task state: %w", err)
	}
	if err := app.HubKeeper.ResetDisabledADR0047InFlightWorkUnits(ctx); err != nil {
		return fmt.Errorf("reset disabled ADR-0047 hub in-flight work units: %w", err)
	}
	if err := app.rebuildAllTrackedCustodyBalances(ctx); err != nil {
		return err
	}
	if has, err := app.ShieldKeeper.Params.Has(ctx); err != nil {
		return err
	} else if has {
		if err := app.ensureRecommendedShieldV2Denominations(ctx); err != nil {
			return fmt.Errorf("align shield V2 denominations: %w", err)
		}
	}
	return nil
}

func (app *App) runShieldedPoolV2Upgrade(ctx sdk.Context, plan upgradetypes.Plan) error {
	if err := app.TaskKeeper.EnsureParamsVersionInvariant(ctx); err != nil {
		return err
	}
	if has, err := app.ShieldKeeper.Params.Has(ctx); err != nil {
		return err
	} else if !has {
		if err := app.ensureShieldInitializedAndPaused(ctx); err != nil {
			return err
		}
	}
	if err := app.ensureRecommendedShieldV2Denominations(ctx); err != nil {
		return err
	}
	vkBytes, expectedHashHex, err := app.resolveShieldV2UpgradeVK(ctx.ChainID(), plan.Info)
	if err != nil {
		return err
	}
	if err := InstallShieldV2CircuitWithExpectedSHA256(ctx, app.ShieldKeeper, vkBytes, expectedHashHex); err != nil {
		return err
	}
	if msg, broken := shieldkeeper.AllInvariants(app.ShieldKeeper)(ctx); broken {
		return shieldtypes.ErrInvariantBroken.Wrap(msg)
	}
	return app.EnsureCrossModuleReferences(ctx)
}

func (app *App) runUnifiedDevnetV0611Upgrade(ctx sdk.Context, plan upgradetypes.Plan) error {
	isMainnet := IsMainnetChainID(ctx.ChainID())
	if has, err := app.ShieldKeeper.Params.Has(ctx); err != nil {
		return err
	} else if !has {
		if err := app.ensureShieldInitializedAndPaused(ctx); err != nil {
			return err
		}
	}
	vkBytes, expectedHashHex, err := app.resolveShieldV2UpgradeVK(ctx.ChainID(), plan.Info)
	if err != nil {
		return err
	}
	if err := InstallShieldV2CircuitWithExpectedSHA256(ctx, app.ShieldKeeper, vkBytes, expectedHashHex); err != nil {
		return err
	}
	if err := app.ensureRecommendedShieldV2Denominations(ctx); err != nil {
		return err
	}
	if !isMainnet {
		shieldParams, err := app.ShieldKeeper.Params.Get(ctx)
		if err != nil {
			return err
		}
		if shieldParams.ShieldPaused {
			shieldMeta, err := app.ShieldKeeper.ParamsMeta.Get(ctx)
			if err != nil {
				return err
			}
			shieldParams.ShieldPaused = false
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
// binary that carries fee rule 3 and the dispatch weight contract.
const RevenueSplitUpgradeName = "v0.6.5-revenue-split"

// TwoStepSamplingUpgradeName is the governance plan name of the upgrade to the
// binary that carries the Verifier-panel audit and two-step anchor sampling.
const TwoStepSamplingUpgradeName = "v0.6.4-two-step-sampling"

// upgradeDueAtNextBlock returns the plan this binary runs in the next block.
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
// at task 4 and hub 3.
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
// ADR-0040 anchor audit.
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

// cumulativeCandidateAddedStores returns the deduplicated list of store keys
// that may need to be added when upgrading into planName. Because x/shield is
// mounted in AppConfig of this binary, any chain jumping from pre-v0.6.7 into
// any plan at or after ShieldedPoolUpgradeName needs x/shield added if and only
// if x/shield does not yet exist in on-disk CommitInfo.
func cumulativeCandidateAddedStores(upgrades []upgrade, planName string) *storetypes.StoreUpgrades {
	var merged storetypes.StoreUpgrades
	seenAdded := make(map[string]struct{})
	addCandidate := func(key string) {
		if key == "" {
			return
		}
		if _, ok := seenAdded[key]; !ok {
			seenAdded[key] = struct{}{}
			merged.Added = append(merged.Added, key)
		}
	}

	reachedShieldEpoch := false
	matched := false
	for _, u := range upgrades {
		if u.name == ShieldedPoolUpgradeName {
			reachedShieldEpoch = true
		}
		if u.name == planName {
			matched = true
			if reachedShieldEpoch {
				addCandidate(shieldtypes.StoreKey)
			}
			if u.storeUpgrades != nil {
				for _, a := range u.storeUpgrades.Added {
					addCandidate(a)
				}
				merged.Renamed = append(merged.Renamed, u.storeUpgrades.Renamed...)
				merged.Deleted = append(merged.Deleted, u.storeUpgrades.Deleted...)
			}
			break
		}
	}
	if !matched || (len(merged.Added) == 0 && len(merged.Renamed) == 0 && len(merged.Deleted) == 0) {
		return nil
	}
	return &merged
}

type commitInfoReader interface {
	GetCommitInfo(ver int64) (*storetypes.CommitInfo, error)
}

// dynamicCumulativeStoreLoader filters candidate.Added against the stores
// already committed at height latest (planHeight - 1) on disk so that:
//   - if x/shield already exists on disk (e.g. v0.6.7 already ran), it is NOT
//     re-added (preventing double-add IAVL panics/resets);
//   - if x/shield does not yet exist on disk (e.g. jumping straight from v0.6.6
//     or pre-shield devnet to v0.6.8 / v0.6.10-shield-v2 / v0.6.11-unified /
//     v0.6.12-multimodal-asr), it IS added cleanly at planHeight.
func dynamicCumulativeStoreLoader(planHeight int64, candidate *storetypes.StoreUpgrades) baseapp.StoreLoader {
	return func(ms storetypes.CommitMultiStore) error {
		if candidate == nil {
			return baseapp.DefaultStoreLoader(ms)
		}
		latest := ms.LatestVersion()
		if planHeight != latest+1 {
			return baseapp.DefaultStoreLoader(ms)
		}
		existing := make(map[string]struct{})
		if latest > 0 {
			if reader, ok := ms.(commitInfoReader); ok {
				cInfo, err := reader.GetCommitInfo(latest)
				if err != nil {
					return fmt.Errorf("read commit info at height %d for cumulative store loader: %w", latest, err)
				}
				for _, si := range cInfo.StoreInfos {
					existing[si.Name] = struct{}{}
				}
			}
		}
		effective := storetypes.StoreUpgrades{
			Renamed: append([]storetypes.StoreRename(nil), candidate.Renamed...),
			Deleted: append([]string(nil), candidate.Deleted...),
		}
		for _, storeName := range candidate.Added {
			if _, exists := existing[storeName]; !exists {
				effective.Added = append(effective.Added, storeName)
			}
		}
		if len(effective.Added) == 0 && len(effective.Renamed) == 0 && len(effective.Deleted) == 0 {
			return baseapp.DefaultStoreLoader(ms)
		}
		return upgradetypes.UpgradeStoreLoader(planHeight, &effective)(ms)
	}
}

// registerUpgrades installs the handler and dynamic cumulative store loader for
// every entry of upgrades. It must run before the latest version is loaded.
func (app *App) registerUpgrades(upgrades []upgrade) error {
	if err := validateUpgrades(upgrades); err != nil {
		return err
	}
	for _, u := range upgrades {
		app.UpgradeKeeper.SetUpgradeHandler(u.name, app.upgradeHandler(u))
	}

	info, err := app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
	if err != nil {
		return fmt.Errorf("read upgrade info: %w", err)
	}
	if err := app.validateScheduledUpgradeStartup(app.BaseApp.ChainID(), info); err != nil {
		return err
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
	if candidate := cumulativeCandidateAddedStores(upgrades, planName); candidate != nil {
		app.SetStoreLoader(dynamicCumulativeStoreLoader(planHeight, candidate))
	}
	return nil
}

func (app *App) upgradeHandler(u upgrade) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, plan upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		shieldPrevVer, hadShield := fromVM[shieldtypes.ModuleName]
		shieldTargetVer := (shieldmodule.AppModule{}).ConsensusVersion()
		enforcePostMigrationPause := !hadShield || shieldPrevVer < shieldTargetVer

		toVM, err := app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
		if err != nil {
			return nil, fmt.Errorf("upgrade %q: run module migrations: %w", u.name, err)
		}
		sdkCtx := sdk.UnwrapSDKContext(ctx)
		if enforcePostMigrationPause {
			if err := app.ensureShieldInitializedAndPaused(sdkCtx); err != nil {
				return nil, fmt.Errorf("upgrade %q: enforce post-migration shield_paused: %w", u.name, err)
			}
		}
		if u.afterMigrations != nil {
			if err := u.afterMigrations(sdkCtx); err != nil {
				return nil, fmt.Errorf("upgrade %q: post-migration step: %w", u.name, err)
			}
		}
		if u.afterMigrationsWithPlan != nil {
			if err := u.afterMigrationsWithPlan(sdkCtx, plan); err != nil {
				return nil, fmt.Errorf("upgrade %q: post-migration step: %w", u.name, err)
			}
		}
		if err := app.ensureTrackedCustodyBalancesInitialized(sdkCtx); err != nil {
			return nil, fmt.Errorf("upgrade %q: initialize tracked custody totals: %w", u.name, err)
		}
		if err := app.reconcilePendingStageDuties(sdkCtx, "upgrade "+u.name); err != nil {
			return nil, fmt.Errorf("upgrade %q: recount pending stage duties: %w", u.name, err)
		}
		return toVM, nil
	}
}
