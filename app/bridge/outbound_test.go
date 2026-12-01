package bridge

import (
	"context"
	"errors"
	"testing"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"
	"github.com/stretchr/testify/require"
)

type fakeWarpMsgServer struct {
	warptypes.MsgServer
	response *warptypes.MsgRemoteTransferResponse
	err      error
}

func (f fakeWarpMsgServer) RemoteTransfer(context.Context, *warptypes.MsgRemoteTransfer) (*warptypes.MsgRemoteTransferResponse, error) {
	return f.response, f.err
}

type recordingSettler struct {
	settled [][]byte
	err     error
}

func (r *recordingSettler) SettleOutboundBridgeTransfer(_ context.Context, messageID []byte) error {
	r.settled = append(r.settled, messageID)
	return r.err
}

func TestOutboundMsgServerSettlesUnderTheUpstreamResponseID(t *testing.T) {
	id := util.CreateMockHexAddress("dispatch", 9)
	settler := &recordingSettler{}
	server := NewOutboundMsgServer(fakeWarpMsgServer{response: &warptypes.MsgRemoteTransferResponse{MessageId: id}}, settler)

	response, err := server.RemoteTransfer(context.Background(), &warptypes.MsgRemoteTransfer{})
	require.NoError(t, err)
	require.Equal(t, id, response.MessageId)
	require.Equal(t, [][]byte{id.Bytes()}, settler.settled)
}

func TestOutboundMsgServerFailsWithTheUpstreamOrTheSettlement(t *testing.T) {
	upstreamErr := errors.New("upstream refused")
	settler := &recordingSettler{}
	_, err := NewOutboundMsgServer(fakeWarpMsgServer{err: upstreamErr}, settler).
		RemoteTransfer(context.Background(), &warptypes.MsgRemoteTransfer{})
	require.ErrorIs(t, err, upstreamErr)
	require.Empty(t, settler.settled, "nothing is settled when upstream fails")

	_, err = NewOutboundMsgServer(fakeWarpMsgServer{}, settler).
		RemoteTransfer(context.Background(), &warptypes.MsgRemoteTransfer{})
	require.ErrorContains(t, err, "no response")

	settler.err = errors.New("limit")
	response, err := NewOutboundMsgServer(fakeWarpMsgServer{response: &warptypes.MsgRemoteTransferResponse{}}, settler).
		RemoteTransfer(context.Background(), &warptypes.MsgRemoteTransfer{})
	require.ErrorIs(t, err, settler.err)
	require.Nil(t, response)
}
