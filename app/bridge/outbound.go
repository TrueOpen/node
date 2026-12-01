package bridge

import (
	"context"
	"fmt"

	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"
)

// OutboundSettler is the part of the Hub keeper the outbound boundary needs.
type OutboundSettler interface {
	SettleOutboundBridgeTransfer(ctx context.Context, messageID []byte) error
}

// OutboundMsgServer is the decorated MsgRemoteTransfer boundary. It calls the
// pinned upstream handler unchanged, then settles the burn the ledger guard
// recorded under the message_id taken byte-for-byte from that handler's
// response. Node never derives or predicts an outbound ID of its own, and
// because the settlement runs inside the same message, a refusal here rolls
// back the burn and the dispatch with it.
//
// Every other warp Msg goes straight to the embedded upstream server.
type OutboundMsgServer struct {
	warptypes.MsgServer
	hub OutboundSettler
}

func NewOutboundMsgServer(upstream warptypes.MsgServer, hub OutboundSettler) OutboundMsgServer {
	return OutboundMsgServer{MsgServer: upstream, hub: hub}
}

func (s OutboundMsgServer) RemoteTransfer(ctx context.Context, msg *warptypes.MsgRemoteTransfer) (*warptypes.MsgRemoteTransferResponse, error) {
	response, err := s.MsgServer.RemoteTransfer(ctx, msg)
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, fmt.Errorf("upstream remote transfer returned no response")
	}
	if err := s.hub.SettleOutboundBridgeTransfer(ctx, response.MessageId.Bytes()); err != nil {
		return nil, fmt.Errorf("settle outbound bridge transfer: %w", err)
	}
	return response, nil
}
