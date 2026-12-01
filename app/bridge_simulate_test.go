package app

// Bridge transactions under simulation.
//
// Relayers and wallets size bridge transactions with the SDK Simulate path,
// which runs the ante handler and then executes every Msg handler on a
// throwaway branch of the check state. The ledger guard demands a recorded
// transfer intent for every warp mint and burn, so simulation has to record
// intents exactly as delivery does or every bridge simulation fails at the
// guard and gas estimation is impossible.

import (
	"bytes"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	"github.com/stretchr/testify/require"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	hlwarptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"

	appbridge "github.com/TrueOpen/node/app/bridge"
	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

const simulateBridgeOriginDomain uint32 = 1

// installSimulateBridgeRoute writes just enough canonical route and upstream
// warp state into the check state for an outbound MsgRemoteTransfer to reach
// the ledger guard. The bridge is deliberately left without control state, so
// the guard's first step after consuming the intent — the operability check —
// fails with a known error that delivery would hit at the same point.
func installSimulateBridgeRoute(t *testing.T, app *App, ctx sdk.Context) (hubtypes.BridgeRouteState, util.HexAddress) {
	t.Helper()
	denom := app.HubKeeper.GetHubParams(ctx).BusinessDenom
	require.NotEmpty(t, denom)
	tokenID := util.CreateMockHexAddress("router_app", 1)
	mailboxID := util.CreateMockHexAddress("mailbox", 1)
	route := hubtypes.BridgeRouteState{
		HyperlaneLocalDomain: 424243, OriginDomain: simulateBridgeOriginDomain,
		OriginWarpRouterAddress: bytes.Repeat([]byte{0x02}, 20),
		BusinessDenom:           denom,
		LocalMailboxId:          mailboxID.Bytes(),
		LocalWarpTokenId:        tokenID.Bytes(),
		LocalOriginDenom:        denom,
	}
	require.NoError(t, app.HubKeeper.BridgeRoute.Set(ctx, route))

	warp := app.ModuleManager.Modules[hlwarptypes.ModuleName].(bridgeWarpModule).keeper
	require.NoError(t, warp.HypTokens.Set(ctx, tokenID.GetInternalId(), hlwarptypes.HypToken{
		Id: tokenID, Owner: authtypes.NewModuleAddress(hubtypes.GovModuleName).String(),
		TokenType: hlwarptypes.HYP_TOKEN_TYPE_SYNTHETIC, OriginMailbox: mailboxID, OriginDenom: denom,
	}))
	return route, tokenID
}

// fundedEthAccount creates an eth_secp256k1 account holding business_denom, so
// the warp handler's escrow transfer succeeds and the burn is what is tested.
func fundedEthAccount(t *testing.T, app *App, ctx sdk.Context, denom string, amount int64) (sdk.AccAddress, *ethsecp256k1.PubKey) {
	t.Helper()
	key, err := ethsecp256k1.GenerateKey()
	require.NoError(t, err)
	pub := key.PubKey().(*ethsecp256k1.PubKey)
	addr := sdk.AccAddress(pub.Address())
	app.AuthKeeper.SetAccount(ctx, app.AuthKeeper.NewAccountWithAddress(ctx, addr))
	coins := sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewInt(amount)))
	require.NoError(t, app.BankKeeper.MintCoins(ctx, minttypes.ModuleName, coins))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, addr, coins))
	return addr, pub
}

func outboundTransferMsg(sender sdk.AccAddress, tokenID util.HexAddress, amount int64) *hlwarptypes.MsgRemoteTransfer {
	recipient := make([]byte, 32)
	copy(recipient[12:], bytes.Repeat([]byte{0x0e}, 20))
	return &hlwarptypes.MsgRemoteTransfer{
		Sender: sender.String(), TokenId: tokenID,
		DestinationDomain: simulateBridgeOriginDomain,
		Recipient:         util.HexAddress(recipient),
		Amount:            sdkmath.NewInt(amount),
		GasLimit:          sdkmath.ZeroInt(),
		MaxFee:            sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.ZeroInt()),
	}
}

// simulationTxBytes encodes the transaction the way a client does before it
// knows the gas: public key present, signature empty.
func simulationTxBytes(t *testing.T, app *App, pub *ethsecp256k1.PubKey, msg sdk.Msg) []byte {
	t.Helper()
	builder := app.TxConfig().NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msg))
	builder.SetGasLimit(2_000_000)
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{
		PubKey:   pub,
		Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
		Sequence: 0,
	}))
	bz, err := app.TxConfig().TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return bz
}

// TestSimulatedOutboundTransferReachesTheGuardWithItsIntent drives a real
// MsgRemoteTransfer through BaseApp.Simulate: the installed ante chain, the
// decorated warp handler and the guarded bank keeper. Simulation must hand the
// burn the same intent delivery would, so the guard gets past intent lookup and
// stops only where delivery would (here: the bridge has no control state).
func TestSimulatedOutboundTransferReachesTheGuardWithItsIntent(t *testing.T) {
	app := bootAppMinimal(t)
	ctx := app.NewContext(true)
	route, tokenID := installSimulateBridgeRoute(t, app, ctx)
	sender, pub := fundedEthAccount(t, app, ctx, route.BusinessDenom, 1_000)

	_, _, err := app.Simulate(simulationTxBytes(t, app, pub, outboundTransferMsg(sender, tokenID, 250)))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "outside a decorated bridge message",
		"simulation recorded no intent, so the guard refused the burn before any delivery check ran")
	require.Contains(t, err.Error(), "bridge control state is unavailable",
		"the guard must stop at the same check delivery reaches")

	// Simulation runs on a discarded branch: nothing it recorded may be left in
	// the check state for a later CheckTx or simulation to observe.
	_, ok := app.HubKeeper.TakeBridgeTransferIntent(app.NewContext(true))
	require.False(t, ok, "a simulated intent leaked into the check state")
}

// TestBridgeDecoratorRecordsIntentsOnlyWhereMsgsExecute pins the mode matrix.
// Delivery and simulation execute Msg handlers, so both need intents; CheckTx
// and ReCheckTx stop after the ante handler, so they must record nothing.
// BaseApp builds the simulation context from the check state, so it reports
// IsCheckTx() too — only the simulate flag tells the two apart.
func TestBridgeDecoratorRecordsIntentsOnlyWhereMsgsExecute(t *testing.T) {
	app := bootAppMinimal(t)
	setup := app.NewContext(true)
	route, tokenID := installSimulateBridgeRoute(t, app, setup)
	sender, _ := fundedEthAccount(t, app, setup, route.BusinessDenom, 1_000)
	msg := outboundTransferMsg(sender, tokenID, 250)

	builder := app.TxConfig().NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msg))
	tx := builder.GetTx()
	decorator := appbridge.NewBridgeDecorator(app.HubKeeper)
	terminal := func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) { return ctx, nil }

	for _, tc := range []struct {
		name     string
		ctx      sdk.Context
		simulate bool
		records  bool
	}{
		// The setup lives in the check state, so delivery is modelled over the
		// same store with the CheckTx flag cleared.
		{"deliver", app.NewContext(true).WithIsCheckTx(false).WithExecMode(sdk.ExecModeFinalize), false, true},
		{"simulate", app.NewContext(true).WithExecMode(sdk.ExecModeSimulate), true, true},
		{"checktx", app.NewContext(true), false, false},
		{"rechecktx", app.NewContext(true).WithIsReCheckTx(true), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := tc.ctx.CacheContext()
			_, err := decorator.AnteHandle(ctx, tx, tc.simulate, terminal)
			require.NoError(t, err)
			intent, ok := app.HubKeeper.TakeBridgeTransferIntent(ctx)
			require.Equal(t, tc.records, ok)
			if tc.records {
				require.Equal(t, hubkeeper.BridgeOutbound, intent.Direction)
				require.Equal(t, sender.String(), intent.Counterpart)
			}
		})
	}
}
