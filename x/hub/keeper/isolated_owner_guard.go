package keeper

import (
	"bytes"
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func (k Keeper) requireNotIsolatedOwner(ctx context.Context, addr sdk.AccAddress, role string) error {
	if k.isolatedOwners == nil || len(addr) == 0 {
		return nil
	}
	restricted, err := k.isolatedOwners.IsIsolatedOwnerAccount(ctx, addr)
	if err != nil {
		return err
	}
	if restricted {
		return fmt.Errorf("%s address is a restricted isolated session owner account", role)
	}
	return nil
}

// IsRegisteredParticipantOrServiceAddress reports whether addr is already bound
// to a Hub operator, service bond, active/pending service key, VRF key,
// earnings ledger entry, or validator bridge signer. One-time isolated session
// owner accounts must never adopt an address that already holds any of these
// protocol roles.
func (k Keeper) IsRegisteredParticipantOrServiceAddress(ctx context.Context, addr sdk.AccAddress) (bool, error) {
	if len(addr) == 0 {
		return false, nil
	}
	addrStr, err := k.addressCodec.BytesToString(addr)
	if err != nil {
		return false, err
	}
	if has, err := k.CortexNode.Has(ctx, addrStr); err != nil || has {
		return has, err
	}
	if has, err := k.ServiceBond.Has(ctx, addrStr); err != nil || has {
		return has, err
	}
	if has, err := k.Builder.Has(ctx, addrStr); err != nil || has {
		return has, err
	}
	if has, err := k.BuilderAdmission.Has(ctx, addrStr); err != nil || has {
		return has, err
	}
	for _, role := range []shared.ParticipantType{
		shared.ParticipantType_PARTICIPANT_TYPE_CORTEX,
		shared.ParticipantType_PARTICIPANT_TYPE_BUILDER,
	} {
		if has, err := k.CurrentServiceAddressIndex.Has(ctx, types.NewCurrentServiceAddressIndexKey(role, addrStr)); err != nil || has {
			return has, err
		}
	}
	if has, err := k.PendingServiceAddressIndex.Has(ctx, addrStr); err != nil || has {
		return has, err
	}
	for _, role := range []shared.ParticipantType{
		shared.ParticipantType_PARTICIPANT_TYPE_VALIDATOR,
		shared.ParticipantType_PARTICIPANT_TYPE_CORTEX,
		shared.ParticipantType_PARTICIPANT_TYPE_BUILDER,
	} {
		if has, err := k.VrfKey.Has(ctx, types.NewParticipantKey(role, addrStr)); err != nil || has {
			return has, err
		}
	}
	if has, err := k.Earnings.Has(ctx, addrStr); err != nil || has {
		return has, err
	}
	if has, err := k.ValidatorBridgeSigner.Has(ctx, addrStr); err != nil || has {
		return has, err
	}
	if gm := sdk.UnwrapSDKContext(ctx).GasMeter(); gm != nil && gm.Limit() != 0 && gm.GasRemaining() < 1024 {
		gm.ConsumeGas(1024, "iterator_open_guard")
	}
	iter, err := k.ValidatorBridgeSigner.Iterate(ctx, nil)
	if err != nil {
		return false, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		row, err := iter.Value()
		if err != nil {
			return false, err
		}
		if bytes.Equal(row.BridgeSignerAddressRaw20, addr) {
			return true, nil
		}
	}
	modelIter, err := k.Model.Iterate(ctx, nil)
	if err != nil {
		return false, err
	}
	defer modelIter.Close()
	for ; modelIter.Valid(); modelIter.Next() {
		row, err := modelIter.Value()
		if err != nil {
			return false, err
		}
		if row.ProposerAddress == addrStr {
			return true, nil
		}
	}
	return false, nil
}
