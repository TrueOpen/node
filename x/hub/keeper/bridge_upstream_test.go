package keeper_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/TrueOpen/node/x/hub/keeper"
	"github.com/TrueOpen/node/x/hub/types"
)

// matchingBridgeUpstream is an in-memory stand-in for the Hyperlane adapter.
// isms is keyed by the raw32 ISM id, so a Mailbox that points at an id the
// fake does not hold reads as a missing upstream object.
type matchingBridgeUpstream struct {
	mailbox types.BridgeUpstreamMailbox
	token   types.BridgeUpstreamToken
	router  types.BridgeUpstreamRemoteRouter
	isms    map[string]types.BridgeUpstreamIsm
}

func (u *matchingBridgeUpstream) MailboxFacts(context.Context, []byte) (types.BridgeUpstreamMailbox, error) {
	return u.mailbox, nil
}

func (u *matchingBridgeUpstream) TokenFacts(context.Context, []byte) (types.BridgeUpstreamToken, error) {
	return u.token, nil
}

func (u *matchingBridgeUpstream) RemoteRouters(context.Context, []byte) ([]types.BridgeUpstreamRemoteRouter, error) {
	return []types.BridgeUpstreamRemoteRouter{u.router}, nil
}

func (u *matchingBridgeUpstream) IsmFacts(_ context.Context, ismID []byte) (types.BridgeUpstreamIsm, error) {
	ism, ok := u.isms[string(ismID)]
	if !ok {
		return types.BridgeUpstreamIsm{}, fmt.Errorf("ism %x not found", ismID)
	}
	return ism, nil
}

func TestBridgeUpstreamInjectionIsVisibleToEarlierKeeperCopies(t *testing.T) {
	f := initFixture(t)
	installBridge(t, f, 1_000, 1_000)
	original := f.keeper
	route, err := original.BridgeRoute.Get(f.ctx)
	require.NoError(t, err)
	signerSet, err := original.BridgeSignerSet.Get(f.ctx)
	require.NoError(t, err)
	gov := sdk.AccAddress(authtypes.NewModuleAddress(types.GovModuleName)).String()

	_ = f.keeper.WithBridgeUpstream(&matchingBridgeUpstream{
		mailbox: types.BridgeUpstreamMailbox{
			LocalDomain: route.HyperlaneLocalDomain, DefaultIsm: signerSet.LocalIsmId, Owner: gov,
		},
		token: types.BridgeUpstreamToken{
			Synthetic: true, OriginMailbox: route.LocalMailboxId, OriginDenom: route.BusinessDenom, Owner: gov,
		},
		router: types.BridgeUpstreamRemoteRouter{
			DestinationDomain: route.OriginDomain, ReceiverContract: route.OriginWarpRouterAddress,
		},
		isms: map[string]types.BridgeUpstreamIsm{string(signerSet.LocalIsmId): bridgeIsmFromSignerRows(t, f)},
	})

	require.NoError(t, original.ValidateBridgeUpstream(f.ctx))
}

// The Mailbox default ISM id matching the committed id is not enough: the ISM
// under that id must actually be a MessageIdMultisig ISM whose members and
// threshold hash to the committed signer set. Every drift below leaves every
// cached hash untouched, which is exactly the case a cached comparison misses.
func TestBridgeUpstreamRecomputesTheLiveIsmMembership(t *testing.T) {
	outsider := bridgeTestSigner(t, "unused", hubAddress(t, 0xd1), 0x61, 1).BridgeSignerAddressRaw20
	cases := map[string]struct {
		drift func(ism *types.BridgeUpstreamIsm)
		want  string
	}{
		"wrong ISM type": {
			drift: func(ism *types.BridgeUpstreamIsm) { *ism = types.BridgeUpstreamIsm{} },
			want:  "MessageIdMultisigISM",
		},
		"wrong owner": {
			drift: func(ism *types.BridgeUpstreamIsm) { ism.Owner = hubAddress(t, 0xd2) },
			want:  "local ISM owner",
		},
		"missing member": {
			drift: func(ism *types.BridgeUpstreamIsm) { ism.Validators = ism.Validators[:3] },
			want:  "validators",
		},
		"extra member": {
			drift: func(ism *types.BridgeUpstreamIsm) {
				ism.Validators = sortedRaw20(append(append([][]byte(nil), ism.Validators...), outsider))
			},
			want: "validators",
		},
		"wrong threshold": {
			drift: func(ism *types.BridgeUpstreamIsm) { ism.Threshold = 2 },
			want:  "threshold",
		},
		"swapped member": {
			drift: func(ism *types.BridgeUpstreamIsm) {
				members := append([][]byte(nil), ism.Validators...)
				members[0] = outsider
				ism.Validators = sortedRaw20(members)
			},
			want: "do not hash to the committed signer set",
		},
		"unsorted members": {
			drift: func(ism *types.BridgeUpstreamIsm) {
				members := append([][]byte(nil), ism.Validators...)
				members[0], members[1] = members[1], members[0]
				ism.Validators = members
			},
			want: "ascend strictly",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := initFixture(t)
			f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(1))
			installBridge(t, f, 1_000, 1_000)
			upstream := attachMatchingBridgeUpstream(t, f)
			require.NoError(t, f.keeper.ValidateBridgeUpstream(f.ctx))

			signerSet, err := f.keeper.BridgeSignerSet.Get(f.ctx)
			require.NoError(t, err)
			ism := upstream.isms[string(signerSet.LocalIsmId)]
			tc.drift(&ism)
			upstream.isms[string(signerSet.LocalIsmId)] = ism

			require.ErrorContains(t, f.keeper.ValidateBridgeUpstream(f.ctx), tc.want)
			_, err = f.keeper.PrepareBridgeTransfer(f.ctx, bridgeTransfer(keeper.BridgeInbound, 1, 0x11))
			require.ErrorContains(t, err, tc.want)
			_, err = keeper.NewQueryServerImpl(f.keeper).BridgeStatus(f.ctx, &types.QueryBridgeStatusRequest{})
			require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
			require.ErrorContains(t, unfreezeBridge(t, f, 7, types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_ACTIVE), tc.want)
		})
	}
}

// A default ISM id the upstream store does not hold is a missing object, not a
// zero-member ISM.
func TestBridgeUpstreamRejectsAMissingIsm(t *testing.T) {
	f := initFixture(t)
	installBridge(t, f, 1_000, 1_000)
	upstream := attachMatchingBridgeUpstream(t, f)
	upstream.isms = map[string]types.BridgeUpstreamIsm{}

	require.ErrorContains(t, f.keeper.ValidateBridgeUpstream(f.ctx), "local default ISM")
}

// unfreezeBridge freezes the bridge if needed and runs the accepted
// SetBridgeFreezeV1(false) action.
func unfreezeBridge(t *testing.T, f *fixture, proposalID uint64, lifecycle types.BridgeLifecycleV1) error {
	t.Helper()
	control, err := f.keeper.BridgeControl.Get(f.ctx)
	require.NoError(t, err)
	control.Frozen = true
	require.NoError(t, f.keeper.BridgeControl.Set(f.ctx, control))
	return f.keeper.ExecuteSetBridgeFreezeV1(f.ctx, keeper.AcceptedGovernanceActionContext{
		AuthorityAddress: sdk.AccAddress(f.keeper.GetAuthority()).String(),
		ProposalID:       proposalID,
		Accepted:         true,
	}, types.SetBridgeFreezeV1{ProposalId: proposalID, Frozen: false, ExpectedLifecycle: lifecycle})
}

func sortedRaw20(members [][]byte) [][]byte {
	for i := 1; i < len(members); i++ {
		for j := i; j > 0 && bytes.Compare(members[j-1], members[j]) > 0; j-- {
			members[j-1], members[j] = members[j], members[j-1]
		}
	}
	return members
}
