package bridge

import (
	"context"
	"fmt"
	"strings"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	corekeeper "github.com/bcp-innovations/hyperlane-cosmos/x/core/keeper"
	warpkeeper "github.com/bcp-innovations/hyperlane-cosmos/x/warp/keeper"
	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// UpstreamAdapter is the only place TrueOpen reads Hyperlane state. It projects the
// few frozen facts the route guard compares against and nothing else, so
// x/hub keeps no Hyperlane import and no copy of upstream state.
type UpstreamAdapter struct {
	core *corekeeper.Keeper
	warp warpkeeper.Keeper
}

func NewUpstreamAdapter(core *corekeeper.Keeper, warp warpkeeper.Keeper) UpstreamAdapter {
	return UpstreamAdapter{core: core, warp: warp}
}

var _ hubtypes.BridgeUpstream = UpstreamAdapter{}

func (a UpstreamAdapter) MailboxFacts(ctx context.Context, mailboxID []byte) (hubtypes.BridgeUpstreamMailbox, error) {
	id, err := hexAddressFromBytes(mailboxID)
	if err != nil {
		return hubtypes.BridgeUpstreamMailbox{}, err
	}
	mailbox, err := a.core.GetMailbox(sdk.UnwrapSDKContext(ctx), id)
	if err != nil {
		return hubtypes.BridgeUpstreamMailbox{}, err
	}
	return hubtypes.BridgeUpstreamMailbox{
		LocalDomain: mailbox.LocalDomain,
		DefaultIsm:  mailbox.DefaultIsm.Bytes(),
		Owner:       mailbox.Owner,
	}, nil
}

func (a UpstreamAdapter) TokenFacts(ctx context.Context, tokenID []byte) (hubtypes.BridgeUpstreamToken, error) {
	id, err := hexAddressFromBytes(tokenID)
	if err != nil {
		return hubtypes.BridgeUpstreamToken{}, err
	}
	token, err := a.warp.HypTokens.Get(ctx, id.GetInternalId())
	if err != nil {
		return hubtypes.BridgeUpstreamToken{}, err
	}
	return hubtypes.BridgeUpstreamToken{
		Synthetic:     token.TokenType == warptypes.HYP_TOKEN_TYPE_SYNTHETIC,
		OriginMailbox: token.OriginMailbox.Bytes(),
		OriginDenom:   token.OriginDenom,
		Owner:         token.Owner,
		HasIsmID:      token.IsmId != nil,
	}, nil
}

func (a UpstreamAdapter) RemoteRouters(ctx context.Context, tokenID []byte) ([]hubtypes.BridgeUpstreamRemoteRouter, error) {
	id, err := hexAddressFromBytes(tokenID)
	if err != nil {
		return nil, err
	}
	// The enrolled-router map is keyed (token internal id, destination domain);
	// ranging the token's own prefix is what lets the caller require exactly one
	// and reject a token that also speaks to a second domain.
	out := make([]hubtypes.BridgeUpstreamRemoteRouter, 0, 1)
	iter, err := a.warp.EnrolledRouters.Iterate(ctx,
		collections.NewPrefixedPairRange[uint64, uint32](id.GetInternalId()))
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		router, err := iter.Value()
		if err != nil {
			return nil, err
		}
		contract, err := evmRouterFromReceiverContract(router.ReceiverContract)
		if err != nil {
			return nil, fmt.Errorf("remote router contract %q: %w", router.ReceiverContract, err)
		}
		out = append(out, hubtypes.BridgeUpstreamRemoteRouter{
			DestinationDomain: router.ReceiverDomain,
			ReceiverContract:  contract,
		})
	}
	return out, nil
}

// evmRouterFromReceiverContract reads an enrolled router the way the warp
// handler does and projects it onto the raw20 the frozen route stores. Warp
// decodes ReceiverContract as a bytes32 outbound and, inbound, compares it
// lowercased against message.Sender.String(); only the 0x-prefixed 64-digit
// form passes both, so any other spelling is refused rather than accepted
// here and left to fail on the first real message.
func evmRouterFromReceiverContract(contract string) ([]byte, error) {
	id, err := util.DecodeHexAddress(contract)
	if err != nil {
		return nil, err
	}
	if strings.ToLower(contract) != id.String() {
		return nil, fmt.Errorf("must be the 0x-prefixed bytes32 form the warp handler matches senders against")
	}
	return evmAddressFromHyperlane(id)
}

// hexAddressFromBytes converts a stored raw upstream identifier back into the
// HexAddress the upstream keepers key on. The width is the upstream constant,
// not a hard-coded 20.
func hexAddressFromBytes(raw []byte) (util.HexAddress, error) {
	if len(raw) != util.HEX_ADDRESS_LENGTH {
		return util.HexAddress{}, fmt.Errorf("hyperlane identifier must be exactly %d bytes, got %d", util.HEX_ADDRESS_LENGTH, len(raw))
	}
	var id util.HexAddress
	copy(id[:], raw)
	return id, nil
}
