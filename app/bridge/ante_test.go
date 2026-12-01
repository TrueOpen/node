package bridge

import (
	"encoding/hex"
	"strings"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	coretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

func TestRequireCanonicalInboundRouteRejectsEveryAlternatePath(t *testing.T) {
	mailbox := util.CreateMockHexAddress("mailbox", 1)
	token := util.CreateMockHexAddress("token", 2)
	router := make([]byte, 20)
	for i := range router {
		router[i] = byte(i + 1)
	}
	var sender util.HexAddress
	copy(sender[len(sender)-len(router):], router)

	route := hubtypes.BridgeRouteState{
		HyperlaneLocalDomain:    1000,
		OriginDomain:            2000,
		OriginWarpRouterAddress: router,
		LocalMailboxId:          mailbox.Bytes(),
		LocalWarpTokenId:        token.Bytes(),
	}
	msg := coretypes.MsgProcessMessage{MailboxId: mailbox}
	parsed := util.HyperlaneMessage{
		Origin: 2000, Destination: 1000, Sender: sender, Recipient: token,
	}
	require.NoError(t, requireCanonicalInboundRoute(&msg, parsed, route))

	tests := map[string]func(*coretypes.MsgProcessMessage, *util.HyperlaneMessage, *hubtypes.BridgeRouteState){
		"mailbox": func(msg *coretypes.MsgProcessMessage, _ *util.HyperlaneMessage, _ *hubtypes.BridgeRouteState) {
			msg.MailboxId = util.CreateMockHexAddress("other-mailbox", 3)
		},
		"origin domain": func(_ *coretypes.MsgProcessMessage, parsed *util.HyperlaneMessage, _ *hubtypes.BridgeRouteState) {
			parsed.Origin++
		},
		"destination domain": func(_ *coretypes.MsgProcessMessage, parsed *util.HyperlaneMessage, _ *hubtypes.BridgeRouteState) {
			parsed.Destination++
		},
		"token": func(_ *coretypes.MsgProcessMessage, parsed *util.HyperlaneMessage, _ *hubtypes.BridgeRouteState) {
			parsed.Recipient = util.CreateMockHexAddress("other-token", 4)
		},
		"origin router": func(_ *coretypes.MsgProcessMessage, parsed *util.HyperlaneMessage, _ *hubtypes.BridgeRouteState) {
			parsed.Sender[len(parsed.Sender)-1]++
		},
		"origin router high bytes": func(_ *coretypes.MsgProcessMessage, parsed *util.HyperlaneMessage, _ *hubtypes.BridgeRouteState) {
			parsed.Sender[0] = 1
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			candidateMsg, candidateParsed, candidateRoute := msg, parsed, route
			mutate(&candidateMsg, &candidateParsed, &candidateRoute)
			require.Error(t, requireCanonicalInboundRoute(&candidateMsg, candidateParsed, candidateRoute))
		})
	}
}

func TestParseCanonicalOutboundTransfer(t *testing.T) {
	token := util.CreateMockHexAddress("token", 2)
	recipient := evmHexAddress(bytesOf(0x33, 20))
	sender := sdk.AccAddress(bytesOf(0x44, 20)).String()
	route := hubtypes.BridgeRouteState{LocalWarpTokenId: token.Bytes(), OriginDomain: 2000}
	msg := &warptypes.MsgRemoteTransfer{
		Sender: sender, TokenId: token, DestinationDomain: route.OriginDomain,
		Recipient: recipient, Amount: math.NewInt(7),
	}

	transfer, err := parseBridgeTransfer(msg, route)
	require.NoError(t, err)
	require.Equal(t, sender, transfer.Counterpart)
	require.Equal(t, recipient.Bytes(), transfer.DestinationRecipient)
	require.Empty(t, transfer.MessageID)

	msg.DestinationDomain++
	_, err = parseBridgeTransfer(msg, route)
	require.Error(t, err)
}

// The burn commits before the EVM side ever sees the recipient, so a bytes32
// that is not a padded EVM address must be refused here, not at the router.
func TestParseOutboundTransferRejectsNonEVMRecipient(t *testing.T) {
	token := util.CreateMockHexAddress("token", 2)
	route := hubtypes.BridgeRouteState{LocalWarpTokenId: token.Bytes(), OriginDomain: 2000}
	sender := sdk.AccAddress(bytesOf(0x44, 20)).String()

	dirtyHigh := evmHexAddress(bytesOf(0x33, 20))
	dirtyHigh[11] = 1
	for name, recipient := range map[string]util.HexAddress{
		"zero":             {},
		"high bytes":       dirtyHigh,
		"full bytes32":     util.CreateMockHexAddress("recipient", 3),
		"zero low 20 only": func() util.HexAddress { var id util.HexAddress; id[0] = 1; return id }(),
	} {
		t.Run(name, func(t *testing.T) {
			msg := &warptypes.MsgRemoteTransfer{
				Sender: sender, TokenId: token, DestinationDomain: route.OriginDomain,
				Recipient: recipient, Amount: math.NewInt(7),
			}
			_, err := parseBridgeTransfer(msg, route)
			require.ErrorContains(t, err, "remote transfer recipient")
		})
	}
}

func TestEVMAddressFromHyperlane(t *testing.T) {
	address := bytesOf(0x5a, 20)
	got, err := evmAddressFromHyperlane(evmHexAddress(address))
	require.NoError(t, err)
	require.Equal(t, address, got)

	for index := 0; index < 12; index++ {
		id := evmHexAddress(address)
		id[index] = 0xff
		_, err := evmAddressFromHyperlane(id)
		require.Error(t, err, "high byte %d", index)
	}
	_, err = evmAddressFromHyperlane(util.HexAddress{})
	require.Error(t, err)
}

// An enrolled router is only usable if the warp handler can match inbound
// senders against it, which it does by comparing message.Sender.String() with
// the lowercased ReceiverContract. Every accepted spelling must pass that
// comparison, and project to the raw20 the route freezes.
func TestEVMRouterFromReceiverContract(t *testing.T) {
	address := bytesOf(0xab, 20)
	sender := evmHexAddress(address)

	for _, contract := range []string{sender.String(), "0x" + strings.ToUpper(sender.String()[2:])} {
		got, err := evmRouterFromReceiverContract(contract)
		require.NoError(t, err, contract)
		require.Equal(t, address, got)
		require.Equal(t, sender.String(), strings.ToLower(contract))
	}

	dirty := evmHexAddress(address)
	dirty[0] = 1
	for name, contract := range map[string]string{
		"raw20":        "0x" + hex.EncodeToString(address),
		"no 0x prefix": sender.String()[2:],
		"high bytes":   dirty.String(),
		"zero address": util.HexAddress{}.String(),
		"not hex":      "0x" + strings.Repeat("zz", 32),
		"empty":        "",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := evmRouterFromReceiverContract(contract)
			require.Error(t, err)
		})
	}
}

func evmHexAddress(address []byte) util.HexAddress {
	var id util.HexAddress
	copy(id[len(id)-len(address):], address)
	return id
}

func bytesOf(value byte, count int) []byte {
	out := make([]byte, count)
	for index := range out {
		out[index] = value
	}
	return out
}
