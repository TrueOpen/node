package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/keeper"
	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// runOutboundBridgeTransfer follows the production order of one
// MsgRemoteTransfer: the ledger guard authorises and records the burn, the
// upstream handler returns, and the decorated handler settles the burn under
// the message_id from that response.
func runOutboundBridgeTransfer(t *testing.T, f *fixture, amount uint64, messageID []byte) error {
	t.Helper()
	transfer := keeper.BridgeTransferContext{
		Direction: keeper.BridgeOutbound, Denom: bridgeTestDenom, Amount: amount,
		Counterpart: "trueopen1sender", DestinationRecipient: bytes.Repeat([]byte{0x09}, 32),
	}
	route, err := f.keeper.PrepareBridgeTransfer(f.ctx, transfer)
	if err != nil {
		return err
	}
	before := f.keeper.BusinessDenomSupply(f.ctx, route.BusinessDenom)
	f.bank.burn(bridgeHolder, transfer.Denom, transfer.Amount)
	if err := f.keeper.RecordPendingOutboundBridgeTransfer(f.ctx, route, transfer, before); err != nil {
		return err
	}
	return f.keeper.SettleOutboundBridgeTransfer(f.ctx, messageID)
}

func bridgeBurned(t *testing.T, f *fixture) uint64 {
	t.Helper()
	supply, err := f.keeper.BridgeSupply.Get(f.ctx)
	require.NoError(t, err)
	burned, err := shared.ParseAmount(supply.CumulativeBridgeBurned)
	require.NoError(t, err)
	return burned
}

// The event carries the ID the upstream response returned, byte for byte.
func TestBridgeOutboundSettlesUnderTheResponseMessageID(t *testing.T) {
	f := initFixture(t)
	installBridge(t, f, 1_000, 1_000)
	require.NoError(t, runBridgeTransfer(t, f, bridgeTransfer(keeper.BridgeInbound, 100, 0x11)))

	id := bytes.Repeat([]byte{0x7e}, 32)
	require.NoError(t, runOutboundBridgeTransfer(t, f, 40, id))
	require.Equal(t, uint64(40), bridgeBurned(t, f))
	require.NoError(t, f.keeper.EnsureBridgeSupplyInvariant(f.ctx))

	events := hubEventsOfType(t, sdk.UnwrapSDKContext(f.ctx), &types.EventBridgeOutboundDispatched{})
	require.Len(t, events, 1)
	require.Equal(t, id, events[0].(*types.EventBridgeOutboundDispatched).MessageId)
}

// An outbound and then an inbound in one transaction: the inbound's supply
// check must see the outbound already accounted. When the outbound was only
// settled after every message had run, the burned-but-unaccrued amount made
// I-BRIDGE-2 fail for the inbound.
func TestBridgeInboundAfterOutboundInOneTransaction(t *testing.T) {
	f := initFixture(t)
	installBridge(t, f, 1_000, 1_000)
	require.NoError(t, runBridgeTransfer(t, f, bridgeTransfer(keeper.BridgeInbound, 100, 0x11)))

	require.NoError(t, runOutboundBridgeTransfer(t, f, 30, bytes.Repeat([]byte{0x21}, 32)))
	require.NoError(t, runBridgeTransfer(t, f, bridgeTransfer(keeper.BridgeInbound, 50, 0x22)))
	require.NoError(t, f.keeper.EnsureBridgeSupplyInvariant(f.ctx))
}

// Two outbounds in one transaction: the second is measured against the usage
// the first already charged, so the limit refuses it before it burns.
func TestBridgeSecondOutboundSeesTheFirstOnesUsage(t *testing.T) {
	f := initFixture(t)
	installBridge(t, f, 1_000, 50)
	require.NoError(t, runBridgeTransfer(t, f, bridgeTransfer(keeper.BridgeInbound, 100, 0x11)))

	require.NoError(t, runOutboundBridgeTransfer(t, f, 30, bytes.Repeat([]byte{0x31}, 32)))
	supplyBefore := f.keeper.BusinessDenomSupply(f.ctx, bridgeTestDenom)
	require.ErrorContains(t, runOutboundBridgeTransfer(t, f, 30, bytes.Repeat([]byte{0x32}, 32)), "rejected whole")
	require.Equal(t, supplyBefore, f.keeper.BusinessDenomSupply(f.ctx, bridgeTestDenom), "a refused outbound must not burn")
	require.NoError(t, runOutboundBridgeTransfer(t, f, 20, bytes.Repeat([]byte{0x33}, 32)))
	require.Equal(t, uint64(50), bridgeBurned(t, f))
}

func TestBridgeOutboundSettleRefusesABadResponseOrNoBurn(t *testing.T) {
	f := initFixture(t)
	installBridge(t, f, 1_000, 1_000)
	require.NoError(t, runBridgeTransfer(t, f, bridgeTransfer(keeper.BridgeInbound, 100, 0x11)))

	require.ErrorContains(t, f.keeper.SettleOutboundBridgeTransfer(f.ctx, bytes.Repeat([]byte{0x41}, 32)),
		"exactly one guarded burn, found 0")
	require.ErrorContains(t, runOutboundBridgeTransfer(t, f, 10, make([]byte, 32)), "invalid outbound message_id")
	require.NoError(t, f.keeper.ResetBridgeTransferIntents(f.ctx))
	require.ErrorContains(t, runOutboundBridgeTransfer(t, f, 10, bytes.Repeat([]byte{0x42}, 20)), "invalid outbound message_id")
}
