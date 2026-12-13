package keeper

import (
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C2: the Hub half of a V1 penalty. The Task module decides the
// amounts; the Hub runs its single service-slash waterfall (active bond,
// unbonding rows, claimable earnings) with the security fund as custody and,
// for the proportional slash of a confirmed cheat, pays the priority shares
// out of it before booking the rest on the security fund ledger:
//
//	1. the unpaid routing fee and gas of the refunded trigger task (to their
//	   payees' earnings),
//	2. the audit pool's unreimbursed net subsidy of the trigger period,
//	3. the remainder to the security fund.
//
// Nothing here is reached while the V1 protocol is off.

// ApplyV1WorkerPenalty slashes the operator for a V1 penalty in one cache
// transaction. A replay of the same SourceID returns the recorded slash and
// moves nothing again.
func (k Keeper) ApplyV1WorkerPenalty(ctx context.Context, req types.V1WorkerPenaltyRequest) (types.V1WorkerPenaltyResult, error) {
	if req.Destination != types.SlashDestination_SLASH_DESTINATION_SECURITY_FUND &&
		req.Destination != types.SlashDestination_SLASH_DESTINATION_V1_CHEAT_WATERFALL {
		return types.V1WorkerPenaltyResult{}, fmt.Errorf("V1 penalty destination is invalid")
	}
	if req.Destination == types.SlashDestination_SLASH_DESTINATION_SECURITY_FUND && len(req.Payouts) != 0 {
		return types.V1WorkerPenaltyResult{}, fmt.Errorf("a security fund penalty has no priority payouts")
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	sourceKey, err := types.SlashSummarySourceKey(types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, req.SourceID)
	if err != nil {
		return types.V1WorkerPenaltyResult{}, err
	}
	if _, err := k.ReadSlashSummaryValue(cache, types.NewSlashSummaryKey(types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, sourceKey, 0)); err == nil {
		return types.V1WorkerPenaltyResult{Replayed: true}, nil
	}
	slash, err := k.applyServiceSlashInCache(cache, ApplyServiceSlashRequest{
		OperatorAddress: req.OperatorAddress, Duty: shared.DutyWorker, TaskID: req.TaskID,
		Requested: req.Requested, Height: req.Height,
		SummaryID: req.SourceID, SourceKind: types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, SourceID: req.SourceID,
		Destination: req.Destination,
	})
	if err != nil {
		return types.V1WorkerPenaltyResult{}, err
	}
	result := types.V1WorkerPenaltyResult{Applied: slash.Applied, PayoutsPaid: make([]uint64, len(req.Payouts))}
	remaining := slash.Applied
	for index, payout := range req.Payouts {
		if remaining == 0 {
			break
		}
		take := minUint64(remaining, payout.Amount)
		if take == 0 {
			continue
		}
		switch {
		case payout.ToAuditPool && payout.Beneficiary == "":
			if err := k.sendModuleToModule(cache, types.SecurityFundModuleName, types.AuditPoolModuleName, take); err != nil {
				return types.V1WorkerPenaltyResult{}, err
			}
			result.ToAuditPool += take
		case !payout.ToAuditPool && payout.Beneficiary != "":
			if err := k.sendModuleToModule(cache, types.SecurityFundModuleName, types.RewardsModuleName, take); err != nil {
				return types.V1WorkerPenaltyResult{}, err
			}
			if err := k.CreditTaskSettlementEarnings(cache, req.SourceID, req.TaskID, []types.TaskEarningsCredit{
				{Beneficiary: payout.Beneficiary, Amount: shared.NewAmount(take)},
			}, req.Height); err != nil {
				return types.V1WorkerPenaltyResult{}, err
			}
		default:
			return types.V1WorkerPenaltyResult{}, fmt.Errorf("V1 penalty payout %d must name exactly one destination", index)
		}
		result.PayoutsPaid[index] = take
		remaining -= take
	}
	if err := k.CreditSecurityFund(cache, remaining); err != nil {
		return types.V1WorkerPenaltyResult{}, err
	}
	result.ToSecurityFund = remaining
	write()
	return result, nil
}

// V1BondSlashBase is the base of a proportional V1 slash: the active bond
// plus the bond still unbonding, read before any clawback (§3.2).
func (k Keeper) V1BondSlashBase(ctx context.Context, operatorAddress string) (uint64, error) {
	bond, exists, err := k.loadServiceBond(ctx, operatorAddress)
	if err != nil || !exists {
		return 0, err
	}
	total, err := checkedAdd(bond.ActiveBond, bond.PendingUnbondingTotal)
	if err != nil {
		return 0, err
	}
	return total, nil
}

// SetV1Tombstone removes the operator for good (third step of the transition
// ladder, or a second undelivered material inside the rolling window).
func (k Keeper) SetV1Tombstone(ctx context.Context, operatorAddress string, height uint64) error {
	if _, exists, err := k.loadServiceBond(ctx, operatorAddress); err != nil || !exists {
		return err
	}
	return k.SetTombstone(ctx, operatorAddress, height, "v1_cheat")
}

// V1ServiceFacts returns the Hub service parameters the V1 switch is checked
// against (§4.2): the unbonding period and the three unbonding and dispatch
// flags that keep a penalised bond from leaving.
func (k Keeper) V1ServiceFacts(ctx context.Context) (unbondingPeriod uint64, stopDispatchOnUnbond, unbondRequiresNoOpenTasks, minValidatorSeparation bool, err error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, false, false, false, err
	}
	return params.Service.ServiceUnbondingPeriodBlocks, params.Service.StopDispatchOnUnbondRequest,
		params.Service.UnbondRequiresNoOpenTasks, params.Service.MinValidatorSeparation, nil
}

// DeleteV1PenaltySummary removes the slash summary of one V1 penalty step.
// The Task module calls it once the step can no longer be replayed (its
// pending effect is gone and its ledger entry is out of its window).
func (k Keeper) DeleteV1PenaltySummary(ctx context.Context, sourceID []byte) error {
	sourceKey, err := types.SlashSummarySourceKey(types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, sourceID)
	if err != nil {
		return err
	}
	return k.SlashSummary.Remove(ctx, types.NewSlashSummaryKey(types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, sourceKey, 0))
}
