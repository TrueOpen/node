package module

import (
	"cosmossdk.io/core/address"
	"cosmossdk.io/core/appmodule"
	"cosmossdk.io/core/store"
	"cosmossdk.io/depinject"
	"cosmossdk.io/depinject/appconfig"
	"github.com/cosmos/cosmos-sdk/codec"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/TrueOpen/node/x/task/keeper"
	"github.com/TrueOpen/node/x/task/types"
)

func init() {
	appconfig.Register(
		&types.Module{},
		// Two providers: TaskKeeper is provided separately from TaskModule so
		// HubKeeper -> TaskKeeper -> ShieldKeeper -> TaskModule resolves
		// without a depinject cycle.
		appconfig.Provide(ProvideKeeper, ProvideModule),
	)
}

// KeeperInputs are the depinject inputs for the task keeper.
type KeeperInputs struct {
	depinject.In

	Config                *types.Module
	StoreService          store.KVStoreService
	TransientStoreService store.TransientStoreService
	Cdc                   codec.Codec
	AddressCodec          address.Codec

	AuthKeeper types.AuthKeeper
	BankKeeper types.BankKeeper
	HubKeeper  types.HubKeeper
	// StakingKeeper weighs anchor audit validator votes.
	StakingKeeper types.StakingKeeper
	// DistrWithdrawChecker is supplied by app wiring over x/distribution so
	// isolated session creation rejects existing distribution withdraw addresses.
	DistrWithdrawChecker types.DistributionWithdrawAddrChecker `optional:"true"`
}

// KeeperOutputs exposes the concrete task keeper.
type KeeperOutputs struct {
	depinject.Out

	TaskKeeper keeper.Keeper
}

func ProvideKeeper(in KeeperInputs) KeeperOutputs {
	authority := authtypes.NewModuleAddress(types.GovModuleName)
	if in.Config.Authority != "" {
		authority = authtypes.NewModuleAddressOrBech32Address(in.Config.Authority)
	}

	k := keeper.NewKeeper(
		in.StoreService,
		in.TransientStoreService,
		in.Cdc,
		in.AddressCodec,
		authority,
		in.AuthKeeper,
		in.BankKeeper,
		in.HubKeeper,
	).WithStakingKeeper(in.StakingKeeper).WithDistributionWithdrawAddrChecker(in.DistrWithdrawChecker)

	return KeeperOutputs{TaskKeeper: k}
}

// ModuleInputs are the depinject inputs for the task AppModule.
type ModuleInputs struct {
	depinject.In

	Cdc              codec.Codec
	TaskKeeper       keeper.Keeper
	ShieldRefundHook types.ShieldRefundHook `optional:"true"`
}

// ModuleOutputs exposes the task app module.
type ModuleOutputs struct {
	depinject.Out

	Module appmodule.AppModule
}

func ProvideModule(in ModuleInputs) ModuleOutputs {
	k := in.TaskKeeper
	if in.ShieldRefundHook != nil {
		k = k.WithShieldRefundHook(in.ShieldRefundHook)
	}
	return ModuleOutputs{Module: NewAppModule(in.Cdc, k)}
}
