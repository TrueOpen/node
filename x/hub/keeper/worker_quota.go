package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	internaltypes "github.com/TrueOpen/node/x/hub/internal/types"
	"github.com/TrueOpen/node/x/hub/types"
)

// WithWorkerSettlementView supplies the Task-owned settlement period and the
// Worker's open obligations. Without it the quota query reports no period and
// the open-obligation condition on unbonding withdrawals is not evaluated.
func (k Keeper) WithWorkerSettlementView(view types.WorkerSettlementView) Keeper {
	k.workerSettlement = view
	return k
}

func (k Keeper) readWorkerQuota(ctx context.Context, operatorAddress string, period uint64) (types.WorkerQuotaState, bool, error) {
	stored, err := k.WorkerQuota.Get(ctx, types.NewWorkerQuotaKey(operatorAddress, period))
	if errors.Is(err, collections.ErrNotFound) {
		return types.WorkerQuotaState{OperatorAddress: operatorAddress, Period: period}, false, nil
	}
	if err != nil {
		return types.WorkerQuotaState{}, false, err
	}
	return types.WorkerQuotaState{
		OperatorAddress: operatorAddress, Period: period, ReservedValue: stored.ReservedValue,
		SettledValue: stored.SettledValue, UpdatedHeight: stored.UpdatedHeight,
	}, true, nil
}

func (k Keeper) writeWorkerQuota(ctx context.Context, row types.WorkerQuotaState) error {
	return k.WorkerQuota.Set(ctx, types.NewWorkerQuotaKey(row.OperatorAddress, row.Period), internaltypes.WorkerQuotaUsage{
		ReservedValue: row.ReservedValue, SettledValue: row.SettledValue, UpdatedHeight: row.UpdatedHeight,
	})
}

// workerPeriodQuota is the order value the operator may carry in one period
// at the current epoch; zero bps means no quota is configured.
func (k Keeper) workerPeriodQuota(ctx context.Context, operatorAddress string, height uint64) (quota uint64, bps uint32, err error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, 0, err
	}
	bps = params.Service.WorkerQuotaPeriodValueBpsOfBond
	if bps == 0 {
		return 0, 0, nil
	}
	bond, err := k.ReadServiceBondValue(ctx, types.NewServiceBondKey(operatorAddress))
	if err != nil {
		return 0, 0, err
	}
	epochLength, err := k.epochLengthBlocks(ctx)
	if err != nil {
		return 0, 0, err
	}
	return types.WorkerPeriodQuota(types.EffectiveActiveBond(bond, epochForHeight(height, epochLength)), bps), bps, nil
}

// ReserveWorkerQuota books the maximum order value of a task being recorded
// against the Worker's quota for the task's settlement period. It refuses with
// ErrWorkerQuotaExceeded when an enabled quota cannot cover the new value.
// Track usage even with enforcement off so settlement releases a reservation
// made at admission if governance enables the quota mid-period.
func (k Keeper) ReserveWorkerQuota(ctx context.Context, operatorAddress string, period, value, height uint64) error {
	return k.bookWorkerQuota(ctx, operatorAddress, period, value, height, true)
}

// RecordWorkerQuotaUsage books an order like ReserveWorkerQuota but never
// refuses it. Under stakeless admission the quota only decides whether a bonded
// Worker sits in the first or second dispatch batch, so usage may exceed it.
func (k Keeper) RecordWorkerQuotaUsage(ctx context.Context, operatorAddress string, period, value, height uint64) error {
	return k.bookWorkerQuota(ctx, operatorAddress, period, value, height, false)
}

// WorkerQuotaUsedUp reports whether an enabled quota of the operator for the
// period can no longer cover an order of the given value at this height.
// Without a configured quota it never is.
func (k Keeper) WorkerQuotaUsedUp(ctx context.Context, operatorAddress string, period, value, height uint64) (bool, error) {
	_, usedUp, err := k.workerQuotaUsage(ctx, operatorAddress, period, value, height)
	return usedUp, err
}

// workerQuotaUsage reads the operator's usage row for the period and whether
// an enabled quota cannot cover the value on top of it.
func (k Keeper) workerQuotaUsage(ctx context.Context, operatorAddress string, period, value, height uint64) (types.WorkerQuotaState, bool, error) {
	quota, bps, err := k.workerPeriodQuota(ctx, operatorAddress, height)
	if err != nil {
		return types.WorkerQuotaState{}, false, err
	}
	row, _, err := k.readWorkerQuota(ctx, operatorAddress, period)
	if err != nil {
		return types.WorkerQuotaState{}, false, err
	}
	return row, bps != 0 && value > types.WorkerQuotaRemaining(quota, row.ReservedValue, row.SettledValue), nil
}

func (k Keeper) bookWorkerQuota(ctx context.Context, operatorAddress string, period, value, height uint64, enforce bool) error {
	row, usedUp, err := k.workerQuotaUsage(ctx, operatorAddress, period, value, height)
	if err != nil {
		return err
	}
	if enforce && usedUp {
		return errorsmod.Wrapf(types.ErrWorkerQuotaExceeded, "operator %s period %d", operatorAddress, period)
	}
	used, err := checkedAdd(row.ReservedValue, row.SettledValue)
	if err != nil {
		return err
	}
	if _, err := checkedAdd(used, value); err != nil {
		return err
	}
	row.ReservedValue += value
	row.UpdatedHeight = height
	if err := k.writeWorkerQuota(ctx, row); err != nil {
		return err
	}
	return k.pruneWorkerQuota(ctx, operatorAddress, period)
}

// SettleWorkerQuota moves the released reservation to settled usage, capped
// by the actual order value. A missing row does not create usage at finality.
func (k Keeper) SettleWorkerQuota(ctx context.Context, operatorAddress string, period, reserved, actual, height uint64) error {
	row, found, err := k.readWorkerQuota(ctx, operatorAddress, period)
	if err != nil || !found {
		return err
	}
	released := min(row.ReservedValue, reserved)
	row.ReservedValue -= released
	row.SettledValue += min(actual, released)
	row.UpdatedHeight = height
	return k.writeWorkerQuota(ctx, row)
}

// pruneWorkerQuota deletes at most two of the operator's oldest rows that lie
// more than the retention behind the given period and hold no reservation.
func (k Keeper) pruneWorkerQuota(ctx context.Context, operatorAddress string, period uint64) error {
	if period <= types.WorkerQuotaRetentionPeriods {
		return nil
	}
	iter, err := k.WorkerQuota.Iterate(ctx, collections.NewPrefixedPairRange[string, uint64](operatorAddress).EndExclusive(period-types.WorkerQuotaRetentionPeriods))
	if err != nil {
		return err
	}
	var stale []types.WorkerQuotaKeyPair
	for visited := 0; iter.Valid() && visited < 2; iter.Next() {
		visited++
		entry, err := iter.KeyValue()
		if err != nil {
			iter.Close()
			return err
		}
		if entry.Value.ReservedValue == 0 {
			stale = append(stale, entry.Key)
		}
	}
	iter.Close()
	for _, key := range stale {
		if err := k.WorkerQuota.Remove(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// workerQuotaAnswer evaluates the quota of one operator for one period.
func (k Keeper) workerQuotaAnswer(ctx context.Context, operatorAddress string, requestedPeriod uint64) (*types.QueryWorkerQuotaResponse, error) {
	bond, err := k.ReadServiceBondValue(ctx, types.NewServiceBondKey(operatorAddress))
	if err != nil {
		return nil, err
	}
	answer := &types.QueryWorkerQuotaResponse{Period: requestedPeriod, DispatchPaused: bond.DispatchPaused, PauseReasons: bond.PauseReasons}
	height := sdkContextHeight(sdk.UnwrapSDKContext(ctx))
	quota, bps, err := k.workerPeriodQuota(ctx, operatorAddress, height)
	if err != nil {
		return nil, err
	}
	periodBlocks := uint64(0)
	if k.workerSettlement != nil {
		if periodBlocks, err = k.workerSettlement.WorkerQuotaPeriodBlocks(ctx); err != nil {
			return nil, err
		}
	}
	current, hasPeriod := types.WorkerSettlementPeriod(height, periodBlocks)
	// V1 protocol: the Task module numbers settlement periods from a schedule.
	if scheduled, ok := k.workerSettlement.(interface {
		CurrentWorkerSettlementPeriod(ctx context.Context, height uint64) (uint64, bool, error)
	}); ok {
		if current, hasPeriod, err = scheduled.CurrentWorkerSettlementPeriod(ctx, height); err != nil {
			return nil, err
		}
	}
	if requestedPeriod == 0 {
		answer.Period = current
	}
	row, _, err := k.readWorkerQuota(ctx, operatorAddress, answer.Period)
	if err != nil {
		return nil, err
	}
	answer.ReservedValue, answer.SettledValue = row.ReservedValue, row.SettledValue
	if bps == 0 || !hasPeriod {
		return answer, nil
	}
	answer.Enforced = true
	answer.Quota = quota
	answer.Remaining = types.WorkerQuotaRemaining(quota, row.ReservedValue, row.SettledValue)
	return answer, nil
}

// requireNoOpenWorkerObligations is the unbond_requires_no_open_tasks
// condition of a withdrawal: the operator has no task without a final verdict,
// no unsettled batch and no audit waiting for a late submission.
func (k Keeper) requireNoOpenWorkerObligations(ctx context.Context, operatorAddress string) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if !params.Service.UnbondRequiresNoOpenTasks || k.workerSettlement == nil {
		return nil
	}
	open, err := k.workerSettlement.WorkerHasOpenObligations(ctx, operatorAddress)
	if err != nil {
		return err
	}
	if open {
		return errorsmod.Wrap(types.ErrPendingResponsibility, "service unbonding cannot be withdrawn while the operator has tasks that are not final")
	}
	return nil
}

func (k Keeper) exportWorkerQuotas(ctx context.Context) ([]types.WorkerQuotaState, error) {
	iter, err := k.WorkerQuota.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var rows []types.WorkerQuotaState
	for ; iter.Valid(); iter.Next() {
		entry, err := iter.KeyValue()
		if err != nil {
			return nil, err
		}
		rows = append(rows, types.WorkerQuotaState{
			OperatorAddress: entry.Key.K1(), Period: entry.Key.K2(), ReservedValue: entry.Value.ReservedValue,
			SettledValue: entry.Value.SettledValue, UpdatedHeight: entry.Value.UpdatedHeight,
		})
	}
	return rows, nil
}

func (k Keeper) importWorkerQuotas(ctx context.Context, rows []types.WorkerQuotaState) error {
	for _, row := range rows {
		if _, canonical, err := k.requireCanonicalAddress("worker quota operator_address", row.OperatorAddress); err != nil || canonical != row.OperatorAddress {
			return fmt.Errorf("worker quota operator_address %q is not canonical", row.OperatorAddress)
		}
		if err := k.writeWorkerQuota(ctx, row); err != nil {
			return err
		}
	}
	return nil
}
