package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
)

// SeedJailEscalationHeights is part of hub 5 -> 6 (plan
// v0.6.9-worker-bond-multiple). The binary that runs it is the first to
// record the height of an operator's last jail escalation (JailEscalationHeight,
// read by jailEpisodeCovers). An operator that is jailed when the upgrade runs
// has its episode start at the upgrade height: a duty it already held then was
// assigned before the jail took effect in this binary's terms, so missing it
// does not jail it again. This is what keeps a Verifier jailed by an overload
// before the upgrade (devnet: imgV1 at jail_count 2) from being tombstoned by
// the rest of that backlog. Operators that are not jailed get no row.
func (k Keeper) SeedJailEscalationHeights(ctx context.Context) error {
	height := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if height <= 0 {
		return nil
	}
	iter, err := k.ServiceBond.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	var operators []string
	for ; iter.Valid(); iter.Next() {
		operator, err := iter.Key()
		if err != nil {
			iter.Close()
			return err
		}
		operators = append(operators, operator)
	}
	iter.Close()
	for _, operator := range operators {
		bond, _, err := k.loadServiceBond(ctx, operator)
		if err != nil {
			return err
		}
		if bond.Status != types.ServiceBondStatusJailed || bond.JailCount == 0 {
			continue
		}
		if err := k.JailEscalationHeight.Set(ctx, operator, uint64(height)); err != nil {
			return err
		}
	}
	return nil
}
