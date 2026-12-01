package app

import (
	"cosmossdk.io/depinject"
	storetypes "cosmossdk.io/store/types"

	hlcorekeeper "github.com/bcp-innovations/hyperlane-cosmos/x/core/keeper"
	hlcoretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	hlwarp "github.com/bcp-innovations/hyperlane-cosmos/x/warp"
	hlwarpkeeper "github.com/bcp-innovations/hyperlane-cosmos/x/warp/keeper"
	hlwarptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/types/module"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	nodeante "github.com/TrueOpen/node/app/ante"
	appbridge "github.com/TrueOpen/node/app/bridge"
	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
)

// HyperlaneBankKeepers is what the two upstream Hyperlane modules receive
// instead of the raw bank keeper.
//
// The warp module is the only legal mint/burn authority for business_denom,
// and a Cosmos Minter grant is not scoped to a denom. Interposing here is what
// turns that open grant into the required closed set, and it is also where the bridge guard and the conservation
// identity run — inside the upstream handler's own context, so a refusal leaves
// no mint, no usage and no supply movement behind.
// ProvideGuardedBankKeeper returns the concrete guard. The two upstream
// ModuleInputs ask for their own BankKeeper interfaces, and AppConfig binds both
// of those interface names to this type — an interface-typed output would
// instead collide with the bank module's own BaseKeeper, which already satisfies
// them.
func ProvideGuardedBankKeeper(bank bankkeeper.Keeper, hub hubkeeper.Keeper) appbridge.GuardedBankKeeper {
	return appbridge.NewGuardedBankKeeper(bank, hub)
}

// HyperlaneBankKeeperBindings names the upstream interface that must resolve
// to the guard rather than to the plain bank keeper. See bindGuardedInterface
// for why the name is derived rather than written. warp is not built by
// depinject; registerBridgeWarpModule hands it the guard directly.
var HyperlaneBankKeeperBindings = []depinject.Config{
	bindGuardedInterface[hlcoretypes.BankKeeper, appbridge.GuardedBankKeeper](),
}

var StakingBankKeeperBinding = bindGuardedInterface[stakingtypes.BankKeeper, GovernedStakingBankKeeper]()

// registerBridgeWarpModule mounts the upstream warp module outside the app
// config.
//
// The bridge protocol requires the outbound message_id to be read from the
// upstream MsgRemoteTransfer response, inside the same message. The SDK offers
// no hook after a Msg handler returns, and a depinject module registers its
// services during Build, before app code can decorate them. Building warp here
// and registering it through RegisterModules is the one point where its Msg
// server can be wrapped while its keeper, state, Genesis, Query service and
// store key stay exactly the upstream ones.
//
// It also installs the Hub's read-only projection of the Hyperlane objects,
// which needs this keeper; supplying it here is what keeps x/hub free of any
// Hyperlane import.
func (app *App) registerBridgeWarpModule(core *hlcorekeeper.Keeper, bank appbridge.GuardedBankKeeper) error {
	key := storetypes.NewKVStoreKey(hlwarptypes.ModuleName)
	if err := app.RegisterStores(key); err != nil {
		return err
	}
	warp := hlwarpkeeper.NewKeeper(
		app.appCodec,
		app.AuthKeeper.AddressCodec(),
		runtime.NewKVStoreService(key),
		authtypes.NewModuleAddress(govtypes.ModuleName).String(),
		bank,
		core,
		// TrueOpen holds the Synthetic side only. A Collateral token here would
		// put collateral on both sides of the same asset and break the bridge
		// conservation identity.
		[]int32{int32(hlwarptypes.HYP_TOKEN_TYPE_SYNTHETIC)},
	)
	app.bridgeUpstream = appbridge.NewUpstreamAdapter(core, warp)
	app.HubKeeper = app.HubKeeper.WithBridgeUpstream(app.bridgeUpstream)
	if err := app.RegisterModules(bridgeWarpModule{
		AppModule: hlwarp.NewAppModule(app.appCodec, warp),
		keeper:    warp,
		hub:       app.HubKeeper,
	}); err != nil {
		return err
	}
	// x/upgrade took its initial version map from the depinject modules, which
	// do not include warp. Left as is, InitChain would record no warp version,
	// and the first upgrade's RunMigrations would treat warp as a new module
	// and run its default InitGenesis over the live bridge state.
	app.UpgradeKeeper.SetInitVersionMap(app.ModuleManager.GetVersionMap())
	return nil
}

// bridgeWarpModule is the upstream warp AppModule with one change: its Msg
// server is wrapped by appbridge.OutboundMsgServer. Everything else is
// promoted from the embedded module.
type bridgeWarpModule struct {
	hlwarp.AppModule
	keeper hlwarpkeeper.Keeper
	hub    appbridge.OutboundSettler
}

// RegisterServices mirrors the upstream v1.1.0 method, which registers the Msg
// and Query servers and no migrations. Moving the hyperlane-cosmos pin must
// re-check that body, or a new upstream registration is silently dropped.
func (m bridgeWarpModule) RegisterServices(cfg module.Configurator) {
	hlwarptypes.RegisterMsgServer(cfg.MsgServer(),
		appbridge.NewOutboundMsgServer(hlwarpkeeper.NewMsgServerImpl(m.keeper), m.hub))
	hlwarptypes.RegisterQueryServer(cfg.QueryServer(), hlwarpkeeper.NewQueryServerImpl(m.keeper))
}

// ManualModuleBasics returns the modules app.New registers outside the app
// config. The CLI builds its basic manager and autocli options from the app
// config alone, so it has to add these back for their Genesis section,
// interfaces and commands.
func ManualModuleBasics() map[string]module.AppModuleBasic {
	return map[string]module.AppModuleBasic{
		hlwarptypes.ModuleName: hlwarp.AppModule{},
	}
}

// ProvideVrfPoPVerifier supplies the ECVRF key possession check to the Hub
// module, mirroring how the beacon path receives its verifier: the curve suite
// lives in app/ante and the keeper only holds the interface. Without this
// provider RegisterVrfKey is permanently FailedPrecondition, which is exactly
// what "verifier is not installed" is there to report — but on a real chain it
// would mean no validator could ever register a VRF key.
func ProvideVrfPoPVerifier() hubkeeper.VrfPoPVerifier {
	return nodeante.NewVRFPoPVerifier()
}

// keep the upstream interface names honest: if either moves, this stops
// compiling instead of silently leaving the plain bank keeper in place.
var (
	_ hlcoretypes.BankKeeper = appbridge.GuardedBankKeeper{}
	_ hlwarptypes.BankKeeper = appbridge.GuardedBankKeeper{}
)
