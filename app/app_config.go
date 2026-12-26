package app

import (
	runtimev1alpha1 "cosmossdk.io/api/cosmos/app/runtime/v1alpha1"
	appv1alpha1 "cosmossdk.io/api/cosmos/app/v1alpha1"
	authmodulev1 "cosmossdk.io/api/cosmos/auth/module/v1"
	bankmodulev1 "cosmossdk.io/api/cosmos/bank/module/v1"
	consensusmodulev1 "cosmossdk.io/api/cosmos/consensus/module/v1"
	distrmodulev1 "cosmossdk.io/api/cosmos/distribution/module/v1"
	evidencemodulev1 "cosmossdk.io/api/cosmos/evidence/module/v1"
	genutilmodulev1 "cosmossdk.io/api/cosmos/genutil/module/v1"
	govmodulev1 "cosmossdk.io/api/cosmos/gov/module/v1"
	slashingmodulev1 "cosmossdk.io/api/cosmos/slashing/module/v1"
	stakingmodulev1 "cosmossdk.io/api/cosmos/staking/module/v1"
	txconfigv1 "cosmossdk.io/api/cosmos/tx/config/v1"
	upgrademodulev1 "cosmossdk.io/api/cosmos/upgrade/module/v1"
	"cosmossdk.io/depinject/appconfig"
	_ "cosmossdk.io/x/evidence" // import for side-effects
	evidencetypes "cosmossdk.io/x/evidence/types"
	_ "cosmossdk.io/x/upgrade" // import for side-effects
	upgradetypes "cosmossdk.io/x/upgrade/types"
	_ "github.com/TrueOpen/node/x/hub/module"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	_ "github.com/TrueOpen/node/x/shield/module"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	_ "github.com/TrueOpen/node/x/task/module"
	tasktypes "github.com/TrueOpen/node/x/task/types"
	_ "github.com/cosmos/cosmos-sdk/x/bank" // import for side-effects
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	_ "github.com/cosmos/cosmos-sdk/x/consensus" // import for side-effects
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	_ "github.com/cosmos/cosmos-sdk/x/distribution" // import for side-effects
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	_ "github.com/cosmos/cosmos-sdk/x/gov" // import for side-effects
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	_ "github.com/cosmos/cosmos-sdk/x/slashing" // import for side-effects
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	_ "github.com/cosmos/cosmos-sdk/x/staking" // import for side-effects
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/cosmos/cosmos-sdk/runtime"
	_ "github.com/cosmos/cosmos-sdk/x/auth"           // import for side-effects
	_ "github.com/cosmos/cosmos-sdk/x/auth/tx/config" // import for side-effects
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"

	// Blank imports register the upstream depinject providers; the modules are
	// mounted by config below, not constructed here.
	_ "github.com/bcp-innovations/hyperlane-cosmos/x/core"
	_ "github.com/bcp-innovations/hyperlane-cosmos/x/warp"

	hlcoremodulev1 "github.com/bcp-innovations/hyperlane-cosmos/api/core/module/v1"
	hlwarpmodulev1 "github.com/bcp-innovations/hyperlane-cosmos/api/warp/module/v1"
	hlcoretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	hlwarptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"
)

// BeginBlockOrder is the ordered list of BeginBlocker module names.
// Frozen:
//
//	distribution -> slashing -> evidence -> staking -> trueopen
//
// Changes are consensus-breaking and must be coordinated across the Node and
// the keeper modules.
var BeginBlockOrder = []string{
	distrtypes.ModuleName,
	slashingtypes.ModuleName,
	evidencetypes.ModuleName,
	stakingtypes.ModuleName,
	hubtypes.ModuleName,
	tasktypes.ModuleName,
}

// EndBlockOrder is the ordered list of EndBlocker module names.
// Frozen:
//
//	gov -> staking -> hub -> task -> shield
//
// gov runs first (SDK convention): a passed proposal that mutates hub or task
// params is applied before those modules' EndBlockers read them in the same
// block.
var EndBlockOrder = []string{
	govtypes.ModuleName,
	stakingtypes.ModuleName,
	hubtypes.ModuleName,
	tasktypes.ModuleName,
	shieldtypes.ModuleName,
}

var (
	moduleAccPerms = []*authmodulev1.ModuleAccountPermission{
		{Account: authtypes.FeeCollectorName},
		{Account: distrtypes.ModuleName},
		{Account: govtypes.ModuleName},
		{Account: minttypes.ModuleName, Permissions: []string{authtypes.Minter}},
		{Account: stakingtypes.BondedPoolName, Permissions: []string{authtypes.Burner, stakingtypes.ModuleName}},
		{Account: stakingtypes.NotBondedPoolName, Permissions: []string{authtypes.Burner, stakingtypes.ModuleName}},
		// hub-owned accounts
		{Account: hubtypes.ModuleName},
		{Account: hubtypes.RewardsModuleName},
		{Account: hubtypes.BuilderCompensationModuleName},
		{Account: hubtypes.EmissionModuleName},
		{Account: hubtypes.TreasuryModuleName},
		{Account: hubtypes.ServiceBondModuleName},
		// The warp module account is the single legal mint/burn authority for
		// business_denom. Cosmos
		// permissions are not denom-scoped, so app/bridge.GuardedBankKeeper is
		// what actually closes the set; this grant only makes the one legal
		// path possible.
		{Account: hlwarptypes.ModuleName, Permissions: []string{authtypes.Minter, authtypes.Burner}},
		// task-owned accounts
		{Account: tasktypes.ModuleName},
		{Account: tasktypes.EscrowModuleName},
		{Account: tasktypes.ChallengeEffectModuleName},
		// V1 protocol (C1): the verification fee pass-through account and the
		// security fund. Neither mints nor burns.
		{Account: tasktypes.AuditPoolModuleName},
		{Account: hubtypes.SecurityFundModuleName},
		// shield-owned accounts
		{Account: shieldtypes.ModuleName},
		{Account: shieldtypes.PoolModuleName},
	}

	// blocked account addresses
	blockAccAddrs = []string{
		authtypes.FeeCollectorName,
		distrtypes.ModuleName,
		stakingtypes.BondedPoolName,
		stakingtypes.NotBondedPoolName,
		// TrueOpen business accounts must only move through keeper-controlled module
		// transfers; ordinary MsgSend into these accounts would break balance
		// invariants such as escrow == sum(reserved).
		hubtypes.ModuleName,
		hubtypes.RewardsModuleName,
		hubtypes.BuilderCompensationModuleName,
		hubtypes.EmissionModuleName,
		hubtypes.TreasuryModuleName,
		hubtypes.ServiceBondModuleName,
		tasktypes.ModuleName,
		tasktypes.EscrowModuleName,
		tasktypes.ChallengeEffectModuleName,
		tasktypes.AuditPoolModuleName,
		hubtypes.SecurityFundModuleName,
		shieldtypes.ModuleName,
		shieldtypes.PoolModuleName,
		// The warp account must be blocked: an ordinary MsgSend into
		// it would add business_denom the conservation identity cannot account
		// for.
		hlwarptypes.ModuleName,
		// We allow the following module accounts to receive funds:
		// govtypes.ModuleName — it must be able to receive proposal deposits
		// from ordinary accounts, so it must not be blocked.
	}

	// application configuration (used by depinject)
	appConfig = appconfig.Compose(&appv1alpha1.Config{
		Modules: []*appv1alpha1.ModuleConfig{
			{
				Name: runtime.ModuleName,
				Config: appconfig.WrapAny(&runtimev1alpha1.Module{
					AppName: Name,
					// The upgrade module must run first: at an upgrade height it halts
					// the old binary or runs the migrations before any other module
					// touches state.
					PreBlockers: []string{
						upgradetypes.ModuleName,
						authtypes.ModuleName,
					},
					// During begin block slashing happens after distr.BeginBlocker so that
					// there is nothing left over in the validator fee pool, so as to keep the
					// CanWithdrawInvariant invariant.
					// NOTE: staking module is required if HistoricalEntries param > 0
					// Hook order is frozen in BeginBlockOrder / EndBlockOrder above;
					// changing the order is consensus-breaking and must be coordinated
					// across the Node and the keeper modules.
					BeginBlockers: BeginBlockOrder,
					EndBlockers:   EndBlockOrder,
					// The following is mostly only needed when ModuleName != StoreKey name.
					OverrideStoreKeys: []*runtimev1alpha1.StoreKeyConfig{
						{
							ModuleName: authtypes.ModuleName,
							KvStoreKey: "acc",
						},
					},
					// NOTE: The genutils module must occur after staking so that pools are
					// properly initialized with tokens from genesis accounts.
					// NOTE: The genutils module must also occur after auth so that it can access the params from auth.
					InitGenesis: []string{
						// x/upgrade has no genesis state; it is listed because the
						// module manager requires every module to be ordered.
						upgradetypes.ModuleName,
						consensustypes.ModuleName,
						authtypes.ModuleName,
						banktypes.ModuleName,
						distrtypes.ModuleName,
						stakingtypes.ModuleName,
						slashingtypes.ModuleName,
						evidencetypes.ModuleName,
						govtypes.ModuleName,
						genutiltypes.ModuleName,
						// The canonical USDC path: core owns the Mailbox and ISM,
						// warp owns the Synthetic token that references it, and the
						// TrueOpen bridge rows are validated against both.
						hlcoretypes.ModuleName,
						hlwarptypes.ModuleName,
						// chain modules
						hubtypes.ModuleName,
						tasktypes.ModuleName,
						shieldtypes.ModuleName},
				}),
			},
			{
				Name: authtypes.ModuleName,
				Config: appconfig.WrapAny(&authmodulev1.Module{
					Bech32Prefix:                AccountAddressPrefix,
					ModuleAccountPermissions:    moduleAccPerms,
					EnableUnorderedTransactions: false,
					// By default modules authority is the governance module. This is configurable with the following:
					// Authority: "group", // A custom module authority can be set using a module name
					// Authority: "cosmos1cwwv22j5ca08ggdv9c2uky355k908694z577tv", // or a specific address
				}),
			},
			{
				Name: banktypes.ModuleName,
				Config: appconfig.WrapAny(&bankmodulev1.Module{
					BlockedModuleAccountsOverride: blockAccAddrs,
				}),
			},
			{
				Name: stakingtypes.ModuleName,
				Config: appconfig.WrapAny(&stakingmodulev1.Module{
					// NOTE: specifying a prefix is only necessary when using bech32 addresses
					// If not specfied, the auth Bech32Prefix appended with "valoper" and "valcons" is used by default
					Bech32PrefixValidator: AccountAddressPrefix + "valoper",
					Bech32PrefixConsensus: AccountAddressPrefix + "valcons",
				}),
			},
			{
				Name:   slashingtypes.ModuleName,
				Config: appconfig.WrapAny(&slashingmodulev1.Module{}),
			},
			{
				// Punishes a double sign reported by CometBFT. Evidence arrives
				// with the block; MsgSubmitEvidence is closed.
				Name:   evidencetypes.ModuleName,
				Config: appconfig.WrapAny(&evidencemodulev1.Module{}),
			},
			{
				Name:   govtypes.ModuleName,
				Config: appconfig.WrapAny(&govmodulev1.Module{}),
			},
			{
				// Authority defaults to the x/gov module account, so only a passed
				// governance proposal can schedule or cancel an upgrade.
				Name:   upgradetypes.ModuleName,
				Config: appconfig.WrapAny(&upgrademodulev1.Module{}),
			},
			{
				Name:   "tx",
				Config: appconfig.WrapAny(&txconfigv1.Config{}),
			},
			{
				Name:   genutiltypes.ModuleName,
				Config: appconfig.WrapAny(&genutilmodulev1.Module{}),
			},
			{
				Name:   distrtypes.ModuleName,
				Config: appconfig.WrapAny(&distrmodulev1.Module{}),
			},
			{
				Name:   consensustypes.ModuleName,
				Config: appconfig.WrapAny(&consensusmodulev1.Module{}),
			},
			{
				Name:   hubtypes.ModuleName,
				Config: appconfig.WrapAny(&hubtypes.Module{}),
			},
			{
				Name:   tasktypes.ModuleName,
				Config: appconfig.WrapAny(&tasktypes.Module{}),
			},
			{
				Name:   shieldtypes.ModuleName,
				Config: appconfig.WrapAny(&shieldtypes.Module{}),
			},
			// The pinned upstream Hyperlane modules are mounted as-is: Node does
			// not fork their proto, state or handlers. Their public Msg
			// surface is narrowed by app/bridge.MsgClosedSet and their ledger
			// access by app/bridge.GuardedBankKeeper.
			{
				Name:   hlcoretypes.ModuleName,
				Config: appconfig.WrapAny(&hlcoremodulev1.Module{}),
			},
			{
				Name: hlwarptypes.ModuleName,
				// TrueOpen holds the Synthetic side only. A Collateral token here
				// would put collateral on both sides of the same asset and break the
				// bridge conservation identity, so it is excluded at the module config.
				Config: appconfig.WrapAny(&hlwarpmodulev1.Module{
					EnabledTokens: []int32{int32(hlwarptypes.HYP_TOKEN_TYPE_SYNTHETIC)},
				}),
			}},
	})
)
