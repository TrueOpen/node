package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// MigrateDispatchWeight brings an upgraded store to the dispatch weight
// contract with both switches off: weights and admission stay as they were
// while counting, penalties and slot indexes start.
//
//   - The parameter group gets its defaults and the body is recommitted.
//   - A jail count of 1 or 2 becomes a penalty tier of the same depth for both
//     duties; tombstoned bonds keep their terminal status.
//   - The bonded slot index, the unbonded allocation order and the free-slot
//     index are built from the slot table.
//   - Every registered node starts its activity clock at the upgrade height,
//     so a node whose bond later reaches zero is not judged idle at once.
//   - Snapshot headers activated before the weight rule was frozen are given
//     rule 1 and the score floor; the facts are not pool-hash inputs and rule 1
//     does not read the floor, so no commitment or weight changes.
func (k Keeper) MigrateDispatchWeight(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	params.DispatchWeight = types.DefaultDispatchWeightParams()
	if err := params.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, params); err != nil {
		return err
	}
	if err := k.RecommitParams(ctx); err != nil {
		return err
	}
	height := sdkContextHeight(sdk.UnwrapSDKContext(ctx))
	if err := k.migrateLegacyJailToPenalty(ctx, height); err != nil {
		return err
	}
	if err := k.migrateCandidateSlotIndexes(ctx); err != nil {
		return err
	}
	if err := k.migrateOperatorActivity(ctx, height); err != nil {
		return err
	}
	return k.migrateActivatedSnapshotRules(ctx, params)
}

func (k Keeper) migrateLegacyJailToPenalty(ctx context.Context, height uint64) error {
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
		if bond.Status == types.ServiceBondStatusTombstoned || bond.JailCount == 0 || bond.JailCount >= types.MaxPenaltyJailTier {
			continue
		}
		for _, duty := range []shared.Duty{shared.Duty_DUTY_WORKER, shared.Duty_DUTY_VERIFIER} {
			state := types.PenaltyState{
				SchemaVersion: types.PenaltyStateSchemaVersionV1, OperatorAddress: operator, Duty: duty,
				JailTier: bond.JailCount, UpdatedHeight: height,
			}
			if err := k.PenaltyState.Set(ctx, types.NewPenaltyStateKey(operator, duty), state); err != nil {
				return err
			}
		}
	}
	return nil
}

func (k Keeper) migrateCandidateSlotIndexes(ctx context.Context) error {
	iter, err := k.CandidateSlotCurrent.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	var slots []types.CandidateSlotCurrentState
	for ; iter.Valid(); iter.Next() {
		stored, err := iter.Value()
		if err != nil {
			iter.Close()
			return err
		}
		slot, err := k.ProjectCandidateSlotCurrentStore(stored)
		if err != nil {
			iter.Close()
			return err
		}
		slots = append(slots, slot)
	}
	iter.Close()
	for _, slot := range slots {
		if err := k.noteCandidateSlotStatus(ctx, slot); err != nil {
			return err
		}
		if slot.Status != candidateSlotAllocated {
			continue
		}
		bond, err := k.GetServiceBondState(ctx, slot.OperatorAddress)
		if err != nil {
			return err
		}
		if err := k.indexSlotHolder(ctx, slot.OperatorAddress, candidateSlotBond(bond)); err != nil {
			return err
		}
	}
	return nil
}

func (k Keeper) migrateOperatorActivity(ctx context.Context, height uint64) error {
	iter, err := k.CortexNode.Iterate(ctx, nil)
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
		if err := k.touchOperatorActivity(ctx, operator, height); err != nil {
			return err
		}
	}
	return nil
}

func (k Keeper) migrateActivatedSnapshotRules(ctx context.Context, params types.HubParamsV2) error {
	iter, err := k.CandidatePoolSnapshot.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	var snapshots []types.CandidatePoolSnapshotState
	for ; iter.Valid(); iter.Next() {
		snapshot, err := iter.Value()
		if err != nil {
			iter.Close()
			return err
		}
		snapshots = append(snapshots, snapshot)
	}
	iter.Close()
	for _, snapshot := range snapshots {
		if snapshot.PublishedHeight == 0 || snapshot.WeightRuleVersion != 0 {
			continue
		}
		snapshot.WeightRuleVersion = types.WeightRuleVersionV1
		snapshot.ScoreFloorPpm = params.DispatchWeight.ScoreFloorPpm
		if err := k.CandidatePoolSnapshot.Set(ctx, snapshot.SnapshotId, snapshot); err != nil {
			return err
		}
	}
	return nil
}
