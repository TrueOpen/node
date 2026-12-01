package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/TrueOpen/node/x/hub/types"
)

// bridgeUpstreamHolder is shared by every value copy derived from one Keeper.
// Depinject creates those copies before the Hyperlane keepers are available, so
// installing the adapter on the AppModule copy must also make it visible to the
// app, ante and guarded-bank copies created from the same keeper.
type bridgeUpstreamHolder struct {
	upstream types.BridgeUpstream
}

// WithBridgeUpstream returns the module-owned Keeper copy that can read the
// Hyperlane objects. The dependency is installed by app wiring rather than taken
// in NewKeeper for the same reason the freeze and validator adapters are: the
// Task module holds a dependency-free HubKeeper copy and must not drag the
// upstream modules in behind it.
func (k Keeper) WithBridgeUpstream(upstream types.BridgeUpstream) Keeper {
	if k.bridgeUpstream == nil {
		k.bridgeUpstream = &bridgeUpstreamHolder{}
	}
	k.bridgeUpstream.upstream = upstream
	return k
}

// ValidateBridgeUpstream re-derives the agreement
// between the frozen route and the live upstream objects.
//
// It is a no-op when the chain has no bridge, and when no adapter is installed
// it reports that rather than passing: a check that silently does nothing is
// worse than one that is absent, because it reads like coverage.
func (k Keeper) ValidateBridgeUpstream(ctx context.Context) error {
	route, err := k.BridgeRoute.Get(ctx)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil
		}
		return err
	}
	if k.bridgeUpstream == nil || k.bridgeUpstream.upstream == nil {
		return fmt.Errorf("bridge upstream adapter is not installed, so the route cannot be checked against the Hyperlane objects")
	}
	view, err := k.liveBridgeSignerView(ctx)
	if err != nil {
		return err
	}
	authority, err := k.addressCodec.BytesToString(k.authority)
	if err != nil {
		return err
	}
	if expected, err := k.addressCodec.BytesToString(authtypes.NewModuleAddress(types.GovModuleName)); err == nil && expected != authority {
		// The keeper authority is what x/gov actually executes as; the upstream
		// owners are required to be that same account.
		authority = expected
	}
	return types.ValidateBridgeUpstream(ctx, k.bridgeUpstream.upstream, sdk.UnwrapSDKContext(ctx).ChainID(), route, view.local, authority)
}

// bridgeSignerView is the signer state the live chain must agree with at the
// current lifecycle stage.
type bridgeSignerView struct {
	// local is what the Mailbox default ISM must currently be.
	local types.BridgeUpstreamSignerSet
	// The most recent EVM deployment x/gov has confirmed.
	confirmedEvmIsmAddress    []byte
	confirmedEvmSignerSetHash []byte
}

// liveBridgeSignerView picks the rows that describe the live state.
//
// BeginBridgeCutover repoints the Mailbox at the next ISM in the same
// transaction, but BridgeSignerSet keeps the previous committed values until
// unfreeze promotes the cutover. Reading BridgeSignerSet during
// PENDING_EVM_CONFIRMATION would therefore compare the live Mailbox against an
// ISM it no longer uses. The cutover row is the authority for the local side
// until then, and its EVM confirmation tail, once x/gov has recorded it, is the
// most recent confirmed EVM deployment; before that the last promoted one
// still is. The bridge cannot move funds in this stage regardless, because
// PENDING is required to stay frozen.
func (k Keeper) liveBridgeSignerView(ctx context.Context) (bridgeSignerView, error) {
	signerSet, err := k.BridgeSignerSet.Get(ctx)
	if err != nil {
		return bridgeSignerView{}, fmt.Errorf("bridge signer set state is unavailable: %w", err)
	}
	control, err := k.BridgeControl.Get(ctx)
	if err != nil {
		return bridgeSignerView{}, fmt.Errorf("bridge control state is unavailable: %w", err)
	}
	cutover, err := k.BridgeCutover.Get(ctx)
	hasCutover := err == nil
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return bridgeSignerView{}, err
	}
	view := bridgeSignerView{
		local: types.BridgeUpstreamSignerSet{
			LocalIsmID: signerSet.LocalIsmId, SignerSetHash: signerSet.LocalSignerSetHash,
			Threshold: signerSet.Threshold, SignerCount: signerSet.SignerCount,
		},
		confirmedEvmIsmAddress:    signerSet.ConfirmedEvmIsmAddress,
		confirmedEvmSignerSetHash: signerSet.ConfirmedEvmSignerSetHash,
	}
	switch control.Lifecycle {
	case types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_ACTIVE:
		if hasCutover {
			return bridgeSignerView{}, fmt.Errorf("an ACTIVE bridge must not carry a cutover row")
		}
		return view, nil
	case types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_PENDING_EVM_CONFIRMATION:
		if !hasCutover {
			return bridgeSignerView{}, fmt.Errorf("a PENDING_EVM_CONFIRMATION bridge has no cutover row")
		}
		if !control.Frozen {
			return bridgeSignerView{}, fmt.Errorf("a PENDING_EVM_CONFIRMATION bridge must be frozen")
		}
		view.local = types.BridgeUpstreamSignerSet{
			LocalIsmID: cutover.NextLocalIsmId, SignerSetHash: cutover.NextSignerSetHash,
			Threshold: cutover.NextThreshold, SignerCount: cutover.NextSignerCount,
		}
		if cutover.XConfirmedEvmIsmAddress != nil {
			view.confirmedEvmIsmAddress = cutover.GetConfirmedEvmIsmAddress()
			view.confirmedEvmSignerSetHash = cutover.GetConfirmedEvmSignerSetHash()
		}
		return view, nil
	default:
		return bridgeSignerView{}, fmt.Errorf("bridge lifecycle %s is neither ACTIVE nor PENDING_EVM_CONFIRMATION", control.Lifecycle)
	}
}
