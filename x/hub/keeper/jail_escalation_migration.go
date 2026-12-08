package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// The start of an operator's miss episode (JailEscalationHeight, read by
// jailEpisodeCovers) is written by the fault path from plan v0.6.9 on. These
// functions seed it for operators whose jails predate the record, from the
// role fault rows that survive: the last Verifier-duty timeout fault that
// raised the jail (jail_delta 1) is the height that jail struck. That height
// is its settlement, not the missed deadline, so it covers a little more than
// an episode started by the fault path does; it is the best the stored state
// knows.

// SeedJailEscalationHeights is part of hub 5 -> 6 (plan
// v0.6.9-worker-bond-multiple). Every operator with a jail count that is not
// tombstoned gets its episode start: the height of its last jailing duty
// miss, or the upgrade height when no fault row of any of its jails survives
// (an unknown jail is assumed to be a miss episode, so the backlog it left
// cannot tombstone an honest Verifier). An operator whose surviving jail rows
// are all for something it did gets no episode. Plan v0.6.9 as first shipped
// (and run on the shared devnet) seeded only JAILED operators, at the upgrade
// height; hub 6 -> 7 fills in the rest (FillJailEscalationHeights).
func (k Keeper) SeedJailEscalationHeights(ctx context.Context) error {
	height := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if height <= 0 {
		return nil
	}
	return k.seedJailEscalationHeights(ctx, false, uint64(height))
}

// FillJailEscalationHeights is part of hub 6 -> 7 (plan v0.6.10-audit3) and of
// InitGenesis. It seeds, as SeedJailEscalationHeights does, every operator
// with a jail count that is not tombstoned and has no episode start yet: an
// UNBONDING operator with jails (which plan v0.6.9 skipped), and on an
// imported chain every jailed operator (the record is not exported). An
// existing start is kept: on the shared devnet plan v0.6.9 seeded imgV1 at
// its upgrade height, and moving that back now could tombstone it for duties
// it took under the earlier binary; those duties are all assigned before
// that height, so the start covers no new seat. fallback is the start of an
// operator with no surviving jail row (zero: none).
func (k Keeper) FillJailEscalationHeights(ctx context.Context, fallback uint64) error {
	return k.seedJailEscalationHeights(ctx, true, fallback)
}

func (k Keeper) seedJailEscalationHeights(ctx context.Context, keepExisting bool, fallback uint64) error {
	missJails, anyJails, err := k.lastJailHeights(ctx)
	if err != nil {
		return err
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
		if bond.JailCount == 0 || bond.Status == types.ServiceBondStatusTombstoned {
			continue
		}
		if keepExisting {
			if has, err := k.JailEscalationHeight.Has(ctx, operator); err != nil {
				return err
			} else if has {
				continue
			}
		}
		start, known := missJails[operator]
		if !known {
			if anyJails[operator] || fallback == 0 {
				// Its surviving jails are for what it did: no miss episode.
				continue
			}
			start = fallback
		}
		if err := k.JailEscalationHeight.Set(ctx, operator, start); err != nil {
			return err
		}
	}
	return nil
}

// lastJailHeights reads the surviving role fault rows: per operator, the
// height of the last Verifier-duty timeout fault that raised its jail, and
// whether any of its rows raised a jail.
func (k Keeper) lastJailHeights(ctx context.Context) (map[string]uint64, map[string]bool, error) {
	miss, any := map[string]uint64{}, map[string]bool{}
	iter, err := k.RoleFault.Iterate(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		stored, err := iter.Value()
		if err != nil {
			return nil, nil, err
		}
		if stored.JailDelta == 0 {
			continue
		}
		state, err := k.ProjectRoleFaultStore(stored)
		if err != nil {
			return nil, nil, err
		}
		any[state.OperatorAddress] = true
		if state.Duty != shared.DutyVerifier || state.FaultClass != shared.FaultKind_FAULT_KIND_TIMEOUT {
			continue
		}
		if state.RecordedHeight > miss[state.OperatorAddress] {
			miss[state.OperatorAddress] = state.RecordedHeight
		}
	}
	return miss, any, nil
}
