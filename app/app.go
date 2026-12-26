package app

import (
	"fmt"
	"io"
	"sync"

	clienthelpers "cosmossdk.io/client/v2/helpers"
	"cosmossdk.io/core/appmodule"
	"cosmossdk.io/depinject"
	"cosmossdk.io/log"
	storetypes "cosmossdk.io/store/types"
	evidencekeeper "cosmossdk.io/x/evidence/keeper"
	upgradekeeper "cosmossdk.io/x/upgrade/keeper"

	hlcorekeeper "github.com/bcp-innovations/hyperlane-cosmos/x/core/keeper"
	hlwarpkeeper "github.com/bcp-innovations/hyperlane-cosmos/x/warp/keeper"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/codec"
	sdklegacy "github.com/cosmos/cosmos-sdk/codec/legacy"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/server"
	"github.com/cosmos/cosmos-sdk/server/api"
	"github.com/cosmos/cosmos-sdk/server/config"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	authkeeper "github.com/cosmos/cosmos-sdk/x/auth/keeper"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	"github.com/cosmos/cosmos-sdk/x/genutil"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	govkeeper "github.com/cosmos/cosmos-sdk/x/gov/keeper"
	slashingkeeper "github.com/cosmos/cosmos-sdk/x/slashing/keeper"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	evmcryptocodec "github.com/cosmos/evm/crypto/codec"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	"github.com/cosmos/evm/ethereum/eip712"

	appbridge "github.com/TrueOpen/node/app/bridge"
	"github.com/TrueOpen/node/app/interblockcache"
	"github.com/TrueOpen/node/app/querysnapshot"
	"github.com/TrueOpen/node/app/taskevents"
	"github.com/TrueOpen/node/docs"
	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	shieldkeeper "github.com/TrueOpen/node/x/shield/keeper"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

const (
	// Name is the name of the application.
	Name = "node"
	// AccountAddressPrefix is the prefix for accounts addresses.
	AccountAddressPrefix = "trueopen"
	// ChainCoinType is the coin type of the chain.
	ChainCoinType = 60
)

// DefaultNodeHome default home directories for the application daemon
var DefaultNodeHome string

var (
	_ runtime.AppI            = (*App)(nil)
	_ servertypes.Application = (*App)(nil)
)

// App extends an ABCI application, but with most of its parameters exported.
// They are exported for convenience in creating helper functions, as object
// capabilities aren't needed for testing.
type App struct {
	*runtime.App
	legacyAmino       *codec.LegacyAmino
	appCodec          codec.Codec
	txConfig          client.TxConfig
	interfaceRegistry codectypes.InterfaceRegistry

	// keepers
	AuthKeeper     authkeeper.AccountKeeper
	BankKeeper     bankkeeper.Keeper
	StakingKeeper  *stakingkeeper.Keeper
	DistrKeeper    distrkeeper.Keeper
	GovKeeper      *govkeeper.Keeper
	SlashingKeeper slashingkeeper.Keeper
	EvidenceKeeper evidencekeeper.Keeper
	UpgradeKeeper  *upgradekeeper.Keeper

	// simulation manager
	sm                 *module.SimulationManager
	HubKeeper          hubkeeper.Keeper
	TaskKeeper         taskkeeper.Keeper
	ShieldKeeper       shieldkeeper.Keeper
	shieldV2UpgradeVK  []byte
	trueopenInvariants *runtimeInvariantRegistry
	taskEventServer    *taskevents.Server
	bridgeUpstream     appbridge.UpstreamAdapter
	// v1FeeExemption is the V1 protocol fee exemption of the ante handler; it
	// keeps this node's per-block mempool admission counters.
	v1FeeExemption *v1FeeExemptionDecorator
	closeOnce      sync.Once
	closeErr       error
	// scheduledUpgrade is the upgrade ScheduleUpgradeEnv starts at one height.
	scheduledUpgrade *scheduledUpgrade
}

func init() {
	var err error
	clienthelpers.EnvPrefix = Name
	DefaultNodeHome, err = clienthelpers.GetNodeHomeDirectory("." + Name)
	if err != nil {
		panic(err)
	}
}

// AppConfig returns the default app config.
func AppConfig() depinject.Config {
	return depinject.Configs(
		appConfig,
		// The app-side staking adapter for the hub's historical validator
		// snapshot dependency. The hub<->task keeper bindings are done
		// module-to-module in the module depinject providers.
		depinject.Provide(ProvideValidatorSnapshotProvider),
		// The Hyperlane modules receive the guarded bank keeper rather than the
		// raw one; see app/bridge.GuardedBankKeeper.
		depinject.Provide(ProvideGuardedBankKeeper),
		depinject.Provide(ProvideGovernedStakingBankKeeper),
		depinject.Provide(ProvideEvidenceStakingKeeper),
		depinject.Provide(ProvideGovernedGovBankKeeper),
		depinject.Provide(ProvideBridgeUpstream),
		depinject.Provide(ProvideGovernanceActionReplayChecker),
		depinject.Provide(ProvideGovernanceContentRuntime),
		depinject.Provide(ProvideDistributionWithdrawAddrChecker),
		depinject.Provide(ProvideVrfPoPVerifier),
		// NOTE: no CalculateVoteResultsAndVotingPowerFn is supplied on purpose.
		// x/gov's default tally is the only permitted one; this is a hard
		// boundary of the governance parameters. See app/gov_domain.go.
		depinject.Configs(HyperlaneBankKeeperBindings...),
		StakingBankKeeperBinding,
		EvidenceStakingKeeperBinding,
		GovernanceBankKeeperBinding,
		depinject.Supply(
			// supply custom module basics
			map[string]module.AppModuleBasic{
				genutiltypes.ModuleName: genutil.NewAppModuleBasic(genutiltypes.DefaultMessageValidator),
			},
		),
	)
}

// New returns a reference to an initialized App.
func New(
	logger log.Logger,
	db dbm.DB,
	traceStore io.Writer,
	loadLatest bool,
	appOpts servertypes.AppOptions,
	baseAppOptions ...func(*baseapp.BaseApp),
) *App {
	var (
		app        = &App{}
		appBuilder *runtime.AppBuilder
		bridgeCore *hlcorekeeper.Keeper
		bridgeWarp hlwarpkeeper.Keeper

		// merge the AppConfig and other configuration in one config
		appConfig = depinject.Configs(
			AppConfig(),
			depinject.Supply(
				appOpts, // supply app options
				logger,  // supply logger
				// here alternative options can be supplied to the DI container.
				// those options can be used f.e to override the default behavior of some modules.
				// for instance supplying a custom address codec for not using bech32 addresses.
				// read the depinject documentation and depinject module wiring for more information
				// on available options and how to use them.
			),
		)
	)
	taskEventConfig, err := taskevents.ConfigFromAppOptions(appOpts)
	if err != nil {
		panic(err)
	}
	beaconNodeConfig, err := BeaconNodeConfigFromAppOptions(appOpts)
	if err != nil {
		panic(err)
	}
	shieldUpgradeVK, err := ShieldV2VKFromAppOptions(appOpts)
	if err != nil {
		panic(err)
	}
	app.shieldV2UpgradeVK = shieldUpgradeVK

	var appModules map[string]appmodule.AppModule
	if err := depinject.Inject(appConfig,
		&appBuilder,
		&appModules,
		&app.appCodec,
		&app.legacyAmino,
		&app.txConfig,
		&app.interfaceRegistry,
		&app.AuthKeeper,
		&app.BankKeeper,
		&app.StakingKeeper,
		&app.DistrKeeper,
		&app.GovKeeper,
		&app.SlashingKeeper,
		&app.EvidenceKeeper,
		&app.UpgradeKeeper,
		&app.HubKeeper,
		&app.TaskKeeper,
		&app.ShieldKeeper,
		&bridgeCore,
		&bridgeWarp,
	); err != nil {
		panic(err)
	}
	app.TaskKeeper.SetShieldRefundHook(app.ShieldKeeper)
	RegisterEthereumAccountEncoding(app.legacyAmino, app.interfaceRegistry)
	app.installIsolatedOwnerBankRestriction()
	app.bridgeUpstream = appbridge.NewUpstreamAdapter(bridgeCore, bridgeWarp)

	// add to default baseapp options
	// enable optimistic execution
	baseAppOptions = append(baseAppOptions, baseapp.SetOptimisticExecution())
	// The SDK inter-block cache is shared by FinalizeBlock and the gRPC/REST
	// Simulate service, which runs outside the ABCI lock; its fill can race a
	// block's write and leave a stale value (an AppHash fork, testnet t04 at
	// 462353). app.toml inter-block-cache now selects interblockcache, which
	// orders fills against writes, instead of the SDK cache; this option runs
	// after the server's, so the SDK cache is never installed.
	var interBlockCache storetypes.MultiStorePersistentCache
	if appOptBool(appOpts, server.FlagInterBlockCache) {
		interBlockCache = interblockcache.NewManager(interblockcache.DefaultSize)
	}
	baseAppOptions = append(baseAppOptions, baseapp.SetInterBlockCache(interBlockCache))

	// build app
	app.App = appBuilder.Build(db, traceStore, baseAppOptions...)
	// Only MsgProcessMessage and MsgRemoteTransfer are callable Hyperlane messages. The circuit
	// breaker is consulted by the router for every message before its handler
	// runs, so a closed message has no reachable route even though the upstream
	// modules are mounted whole for their state, Genesis and Query services.
	app.MsgServiceRouter().SetCircuit(appbridge.NewMsgClosedSet(distributionWithdrawClosedCircuit{}))
	if err := app.installBridgeAnteHandler(); err != nil {
		panic(err)
	}
	app.SetPostHandler(app.taskGasPostHandler)
	if taskEventConfig.Enabled {
		app.taskEventServer = taskevents.NewServer(logger, taskEventConfig)
	}

	/****  Module Options ****/

	// create the simulation manager and define the order of the modules for deterministic simulations
	app.sm = module.NewSimulationManagerFromAppModules(app.ModuleManager.Modules, make(map[string]module.AppModuleSimulation))
	app.sm.RegisterStoreDecoders()

	// Let runtime.App install the configured module orders and lifecycle
	// handlers before composing any application-owned wrappers. Loading the
	// latest store is deferred until every wrapper is installed, because that
	// operation seals BaseApp.
	if err := app.Load(false); err != nil {
		panic(err)
	}
	// Queries at the same height share the opened store snapshot. It is on
	// unless app.toml sets query-snapshot-reuse = false.
	if appOpts.Get(flagQuerySnapshotReuse) == nil || appOptBool(appOpts, flagQuerySnapshotReuse) {
		app.SetQueryMultiStore(querysnapshot.New(app.CommitMultiStore()))
	}

	scheduledUpgrade, scheduledUpgradeErr := scheduledUpgradeFromEnv()
	if scheduledUpgradeErr != nil {
		panic(scheduledUpgradeErr)
	}
	app.scheduledUpgrade = scheduledUpgrade

	if err := app.registerUpgrades(app.plannedUpgrades()); err != nil {
		panic(err)
	}

	// Module-local Genesis validation cannot prove Hub/Task references agree.
	// Run the cross-module check after both modules have initialized, while the
	// InitChain transaction can still reject the complete document atomically.
	app.SetInitChainer(func(ctx sdk.Context, req *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
		response, err := app.App.InitChainer(ctx, req)
		if err != nil {
			return nil, err
		}
		// Task does not export the working row of an open panel round: the
		// imported round closes without it, ending its hand-raises, while the
		// Hub count exported with them stays. Rebuild the count from the
		// imported Task state before anything checks or uses it.
		if err := app.reconcilePendingStageDuties(ctx, "genesis"); err != nil {
			return nil, fmt.Errorf("invalid TrueOpen genesis stage duties: %w", err)
		}
		if err := app.reconcileShieldReservedPartialWithdrawSlots(ctx); err != nil {
			return nil, fmt.Errorf("invalid TrueOpen shield partial withdraw slots: %w", err)
		}
		if err := app.EnsureCrossModuleReferences(ctx); err != nil {
			return nil, fmt.Errorf("invalid TrueOpen cross-module genesis: %w", err)
		}
		if err := app.trueopenInvariants.runChecks(ctx, invariantDiagnosticChecks); err != nil {
			return nil, fmt.Errorf("invalid TrueOpen genesis invariants: %w", err)
		}
		if IsMainnetChainID(req.ChainId) && req.ConsensusParams != nil {
			unbonding, err := app.StakingKeeper.UnbondingTime(ctx)
			if err != nil {
				return nil, err
			}
			if err := validateEvidenceAge(req.ConsensusParams.Evidence, unbonding); err != nil {
				return nil, fmt.Errorf("invalid genesis evidence params: %w", err)
			}
		}
		// Fresh bootstrap fixes every validator key at epoch 0. A normal state
		// export re-import also enters InitChain, but preserves a later
		// initial_height and may legitimately contain a rotated active key or one
		// pending rotation; do not reinterpret that state as fresh genesis.
		if requiresFreshGenesisVrfKeyCoverage(req) {
			if err := app.EnsureGenesisValidatorVrfKeyCoverage(ctx); err != nil {
				return nil, fmt.Errorf("invalid genesis validator VRF keys: %w", err)
			}
		}
		// The frozen route must describe the Hyperlane objects that were actually
		// imported. Neither module can check this alone, and it has to hold
		// before the first block rather than at the first transfer.
		if err := app.HubKeeper.ValidateBridgeUpstream(ctx); err != nil {
			return nil, fmt.Errorf("invalid bridge genesis: %w", err)
		}
		return response, nil
	})
	// Reject proposals that mix builder-domain and standard-domain messages, so
	// what a proposal does is unambiguous from what it contains. This is the
	// only place the domain classification is enforced — the tally is x/gov's
	// default and knows nothing about domains.
	// See docs/governance_dualmode_design.md §6 and §12.
	if existingAnte := app.App.BaseApp.AnteHandler(); existingAnte != nil {
		proposalDomainGuard := NewProposalDomainDecorator()
		app.App.BaseApp.SetAnteHandler(func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
			return proposalDomainGuard.AnteHandle(ctx, tx, simulate, existingAnte)
		})
	}

	// Install Beacon PrepareProposal / ProcessProposal / PreBlocker wiring —
	// the hooks that carry the ECVRF proof through the proposal pipeline.
	// ACCEPT/REJECT is decided solely by the committed
	// BeaconParamsV1.vrf_required_from_height and is identical across every
	// build artifact; the `mainnet` build tag only adds a local startup
	// assertion. A validator must have vrf_key.json by default; a
	// non-block-producing node may explicitly disable that assertion in
	// app.toml.
	nodeHome, _ := appOpts.Get(flags.FlagHome).(string)
	app.wireBeaconHooks(logger, nodeHome, beaconNodeConfig.VrfKeyRequired)

	app.wireScheduledUpgrade(scheduledUpgrade)

	app.installRuntimeInvariants()
	if loadLatest {
		if err := app.LoadLatestVersion(); err != nil {
			panic(err)
		}
	}
	if loadLatest && app.LastBlockHeight() > 0 {
		if err := app.EnsureLoadedStoreSchemas(); err != nil {
			panic(err)
		}
	}

	return app
}

func requiresFreshGenesisVrfKeyCoverage(req *abci.RequestInitChain) bool {
	return req == nil || req.InitialHeight <= 1
}

// RegisterEthereumAccountEncoding extends the runtime-generated SDK codecs with
// the account key and tx extension types used by Ethereum wallets. The SDK
// crypto registrations already exist at this point, so only the EVM additions
// are installed to avoid duplicate Amino registrations.
//
// codec/legacy.Cdc is a second, separate global amino codec the SDK keeps for
// itself (x/auth/ante.ConsumeTxSizeGasDecorator marshals the simulated
// signature through it, not through app.legacyAmino). Registering
// ethsecp256k1 only on app.legacyAmino left that global codec unable to
// encode this chain's only account pubkey type, so any tx whose gas is
// estimated via simulation (the CLI's --gas auto, or any client doing the
// same) panicked baseapp's runTx instead of failing cleanly.
func RegisterEthereumAccountEncoding(amino *codec.LegacyAmino, interfaces codectypes.InterfaceRegistry) {
	evmcryptocodec.RegisterInterfaces(interfaces)
	eip712.RegisterInterfaces(interfaces)
	amino.RegisterConcrete(&ethsecp256k1.PubKey{}, ethsecp256k1.PubKeyName, nil)
	amino.RegisterConcrete(&ethsecp256k1.PrivKey{}, ethsecp256k1.PrivKeyName, nil)
	registerEthereumAccountEncodingOnSDKGlobalCodec()
}

// registerEthereumAccountEncodingOnSDKGlobalCodec runs the same two
// registrations against codec/legacy.Cdc exactly once per process: it is a
// package-level global the SDK owns, and every App construction after the
// first (every test in this module boots one) would otherwise re-register
// the same concrete type and panic.
var registerEthereumAccountEncodingOnSDKGlobalCodec = sync.OnceFunc(func() {
	sdklegacy.Cdc.RegisterConcrete(&ethsecp256k1.PubKey{}, ethsecp256k1.PubKeyName, nil)
	sdklegacy.Cdc.RegisterConcrete(&ethsecp256k1.PrivKey{}, ethsecp256k1.PrivKeyName, nil)
})

// EnsureLoadedStoreSchemas rejects Task stores that do not match the exact
// schema supported by this binary. Hub has no store-schema marker to check;
// its layout changes are carried by module migrations instead.
func (app *App) EnsureLoadedStoreSchemas() error {
	// The chain-id is load-bearing, not decoration: cross-module invariants
	// recompute frozen commitments whose preimage covers it (Builder duty
	// selection is one), so a header without it does not under-check them, it
	// makes them underivable and reports consistent state as broken. baseapp
	// takes the value from --chain-id or the genesis file (see
	// server.DefaultBaseappOptions), which is set before this runs; InitChain
	// gets it from the request, which is why the genesis path never saw this.
	chainID := app.BaseApp.ChainID()
	if chainID == "" {
		return fmt.Errorf("refusing to verify TrueOpen state without a chain-id; pass --chain-id or restore the genesis file")
	}
	ctx := sdk.WrapSDKContext(app.NewContextLegacy(true, cmtproto.Header{
		Height:  app.LastBlockHeight(),
		ChainID: chainID,
	}))
	if err := app.TaskKeeper.EnsureCurrentStoreSchema(ctx); err != nil {
		return fmt.Errorf("refusing to load incompatible task store; delete/reset the node database and initialize from fresh genesis: %w", err)
	}
	if err := app.EnsureCrossModuleReferences(ctx); err != nil {
		return fmt.Errorf("refusing to load inconsistent TrueOpen cross-module state: %w", err)
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if err := app.validateScheduledUpgradeState(sdkCtx); err != nil {
		return fmt.Errorf("invalid %s configuration: %w", ScheduleUpgradeEnv, err)
	}
	// Every upgrade recounts the stage duties before its block uses them, so
	// at the height before one the counts may still be those an earlier
	// binary leaked.
	if duePlan, due, err := app.upgradeDueAtNextBlock(sdkCtx); err != nil {
		return fmt.Errorf("read the pending upgrade for startup checks: %w", err)
	} else if !due {
		if err := app.ensurePendingStageDutyCounts(sdkCtx); err != nil {
			return fmt.Errorf("refusing to load inconsistent TrueOpen stage duties: %w", err)
		}
	} else if (duePlan.Name == ShieldedPoolV2UpgradeName || duePlan.Name == UnifiedDevnetV0611UpgradeName) &&
		(IsMainnetChainID(chainID) || len(app.shieldV2UpgradeVK) > 0) {
		if _, _, vkErr := app.resolveShieldV2UpgradeVK(chainID, duePlan.Info); vkErr != nil {
			return fmt.Errorf("pending upgrade %q V2 verifying key check failed at startup: %w", duePlan.Name, vkErr)
		}
	}
	taskParamsCheck, err := app.loadedTaskParamsCheck(sdkCtx)
	if err != nil {
		return fmt.Errorf("read the pending upgrade for startup checks: %w", err)
	}
	pendingShieldUpgrade, err := app.pendingShieldStoreUpgrade(sdkCtx)
	if err != nil {
		return fmt.Errorf("read the pending shield store upgrade for startup checks: %w", err)
	}
	if err := app.trueopenInvariants.runChecksWithOptions(sdkCtx, invariantStartupChecks, taskParamsCheck, pendingShieldUpgrade); err != nil {
		return fmt.Errorf("refusing to load inconsistent TrueOpen state: %w", err)
	}
	return nil
}

// LegacyAmino returns App's amino codec.
func (app *App) LegacyAmino() *codec.LegacyAmino {
	return app.legacyAmino
}

// AppCodec returns App's app codec.
//
// NOTE: This is solely to be used for testing purposes as it may be desirable
// for modules to register their own custom testing types.
func (app *App) AppCodec() codec.Codec {
	return app.appCodec
}

// InterfaceRegistry returns App's InterfaceRegistry.
func (app *App) InterfaceRegistry() codectypes.InterfaceRegistry {
	return app.interfaceRegistry
}

// TxConfig returns App's TxConfig
func (app *App) TxConfig() client.TxConfig {
	return app.txConfig
}

// GetKey returns the KVStoreKey for the provided store key.
func (app *App) GetKey(storeKey string) *storetypes.KVStoreKey {
	kvStoreKey, ok := app.UnsafeFindStoreKey(storeKey).(*storetypes.KVStoreKey)
	if !ok {
		return nil
	}
	return kvStoreKey
}

// SimulationManager implements the SimulationApp interface
func (app *App) SimulationManager() *module.SimulationManager {
	return app.sm
}

// RegisterAPIRoutes registers all application module routes with the provided
// API server.
func (app *App) RegisterAPIRoutes(apiSvr *api.Server, apiConfig config.APIConfig) {
	app.App.RegisterAPIRoutes(apiSvr, apiConfig)
	// The protobuf binary and Store representation of Hash32 stays raw bytes.
	// Human-facing TrueOpen REST routes use canonical 0x-prefixed lowercase 64-hex while all
	// explicitly classified non-Hash32 bytes retain protobuf JSON base64.
	apiSvr.Router.PathPrefix("/TrueOpen/").Handler(newHash32RESTHandler(apiSvr.GRPCGatewayRouter))
	// register swagger API in app.go so that other applications can override easily
	if err := server.RegisterSwaggerAPI(apiSvr.ClientCtx, apiSvr.Router, apiConfig.Swagger); err != nil {
		panic(err)
	}

	// register app's OpenAPI routes.
	docs.RegisterOpenAPIService(Name, apiSvr.Router)
}

// GetMaccPerms returns a copy of the module account permissions
//
// NOTE: This is solely to be used for testing purposes.
func GetMaccPerms() map[string][]string {
	dup := make(map[string][]string)
	for _, perms := range moduleAccPerms {
		dup[perms.GetAccount()] = perms.GetPermissions()
	}

	return dup
}

// BlockedAddresses returns all the app's blocked account addresses.
func BlockedAddresses() map[string]bool {
	result := make(map[string]bool)

	if len(blockAccAddrs) > 0 {
		for _, addr := range blockAccAddrs {
			result[addr] = true
		}
	} else {
		for addr := range GetMaccPerms() {
			result[addr] = true
		}
	}

	return result
}

// flagQuerySnapshotReuse is the app.toml key that turns app/querysnapshot off.
const flagQuerySnapshotReuse = "query-snapshot-reuse"

// appOptBool reads a boolean app option that may arrive as a bool (app.toml,
// typed flag) or a string (environment). Anything else reads as false.
func appOptBool(appOpts servertypes.AppOptions, key string) bool {
	switch v := appOpts.Get(key).(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	default:
		return false
	}
}
