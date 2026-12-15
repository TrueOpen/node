package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: the audit pool.
//
// The pool is a pass-through module account for the verification fee. Every
// V1 settlement that pays the Worker pays the user's verify share and a share
// of the Worker's network fee into it; the Verifiers of the audited tasks are
// paid out of it. AuditPoolLedgerState.balance_total mirrors the bank balance
// of the account at every step. When the pool cannot pay a fee that fell due,
// the fee becomes an arrears row and is paid first in, first out as soon as
// funds arrive; the pool balance therefore never goes negative.

func (k Keeper) v1PoolLedger(ctx context.Context) (types.AuditPoolLedgerState, uint64, uint64, error) {
	ledger, err := k.V1.PoolLedger.Get(ctx)
	if err != nil {
		if !errIsNotFound(err) {
			return ledger, 0, 0, err
		}
		ledger = types.AuditPoolLedgerState{
			BalanceTotal: shared.NewAmount(0), ArrearsTotal: shared.NewAmount(0), QuarantinedTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1,
		}
	}
	balance, err := shared.ParseAmount(ledger.BalanceTotal)
	if err != nil {
		return ledger, 0, 0, err
	}
	arrears, err := shared.ParseAmount(ledger.ArrearsTotal)
	if err != nil {
		return ledger, 0, 0, err
	}
	return ledger, balance, arrears, nil
}

func (k Keeper) v1SetPoolLedger(ctx context.Context, ledger types.AuditPoolLedgerState, balance, arrears uint64) error {
	ledger.BalanceTotal, ledger.ArrearsTotal = shared.NewAmount(balance), shared.NewAmount(arrears)
	ledger.QuarantinedTotal = v1AmountOrZero(ledger.QuarantinedTotal)
	return k.V1.PoolLedger.Set(ctx, ledger)
}

func (k Keeper) v1SendModule(ctx context.Context, from, to string, amount uint64) error {
	if amount == 0 {
		return nil
	}
	denom := k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).BusinessDenom
	if denom == "" {
		return errorsmod.Wrap(types.ErrInvariantBroken, "business denom is unavailable")
	}
	coins := sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(amount)))
	return k.bankKeeper.SendCoinsFromModuleToModule(ctx, from, to, coins)
}

// v1PoolDepositFromEscrow moves a settlement's pool share out of the task
// escrow and books it.
func (k Keeper) v1PoolDepositFromEscrow(ctx context.Context, amount uint64) (uint64, error) {
	ledger, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil {
		return 0, err
	}
	if amount == 0 {
		return balance, nil
	}
	next, overflow := checkedAddUint64(balance, amount)
	if overflow {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "audit pool balance overflows")
	}
	if err := k.v1SendModule(ctx, types.EscrowModuleName, types.AuditPoolModuleName, amount); err != nil {
		return 0, errorsmod.Wrap(types.ErrInsufficientEscrow, err.Error())
	}
	return next, k.v1SetPoolLedger(ctx, ledger, next, arrears)
}

// V1VerifierFee is one verification fee owed for an audited task: the gross
// seat fee of a Verifier that revealed validly, or the reference group's
// arbitration fee. C3 computes the amounts; C1 pays them.
type V1VerifierFee struct {
	Verifier    string
	Beneficiary string
	Gross       uint64
}

// v1PoolDisburse pays net to the beneficiary's earnings and maint to the
// Treasury out of the pool. The caller has checked that the pool covers both.
func (k Keeper) v1PoolDisburse(ctx context.Context, taskID, sessionID []byte, beneficiary string, net, maint, height uint64) error {
	// The Hub ledgers are credited before the coins move; both happen in the
	// caller's transaction, so a failure of either leaves neither.
	if net > 0 {
		if err := k.hubKeeper.CreditTaskSettlementEarnings(ctx, sessionID, taskID,
			[]hubtypes.TaskEarningsCredit{{Beneficiary: beneficiary, Amount: shared.NewAmount(net)}}, height); err != nil {
			return err
		}
	}
	if maint > 0 {
		if err := k.hubKeeper.CreditTaskMaintenance(ctx, taskID, shared.NewAmount(maint), height); err != nil {
			return err
		}
	}
	if err := k.v1SendModule(ctx, types.AuditPoolModuleName, hubtypes.RewardsModuleName, net); err != nil {
		return err
	}
	return k.v1SendModule(ctx, types.AuditPoolModuleName, hubtypes.TreasuryModuleName, maint)
}

// v1PoolPayFees pays the verification fees of one task. A fee the pool cannot
// cover in full becomes an arrears row; fees are taken in the order given, and
// once one is deferred every later one of the call is deferred too, so the
// first-in-first-out order of the arrears is the order of the fees.
func (k Keeper) v1PoolPayFees(ctx context.Context, taskID, sessionID []byte, fees []V1VerifierFee, maintenanceBps uint32, height uint64) error {
	if len(fees) == 0 {
		return nil
	}
	ledger, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil {
		return err
	}
	deferred := arrears > 0
	for _, fee := range fees {
		if fee.Gross == 0 {
			continue
		}
		if _, _, err := k.canonicalAddress("verifier", fee.Verifier); err != nil {
			return err
		}
		if _, _, err := k.canonicalAddress("beneficiary", fee.Beneficiary); err != nil {
			return err
		}
		maint, ok := mulDivFloorRound(fee.Gross, uint64(maintenanceBps), uint64(types.BasisPointsMaximum))
		if !ok || maint > fee.Gross {
			return errorsmod.Wrap(types.ErrInvariantBroken, "verification fee maintenance is invalid")
		}
		net := fee.Gross - maint
		if !deferred && balance >= fee.Gross {
			if err := k.v1PoolDisburse(ctx, taskID, sessionID, fee.Beneficiary, net, maint, height); err != nil {
				return err
			}
			balance -= fee.Gross
			if err := emitTypedEvent(ctx, &types.EventVerifierFeePaid{
				TaskId: append([]byte(nil), taskID...), Verifier: fee.Verifier, Beneficiary: fee.Beneficiary,
				Net: shared.NewAmount(net), Maintenance: shared.NewAmount(maint),
			}); err != nil {
				return err
			}
			continue
		}
		deferred = true
		next, overflow := checkedAddUint64(arrears, fee.Gross)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "verifier arrears overflow")
		}
		arrears = next
		seq := ledger.NextSeq
		ledger.NextSeq++
		if err := k.V1.Arrears.Set(ctx, seq, types.VerifierArrearsState{
			Seq: seq, TaskId: append([]byte(nil), taskID...), Verifier: fee.Verifier, Beneficiary: fee.Beneficiary,
			NetDue: shared.NewAmount(net), MaintDue: shared.NewAmount(maint), CreatedHeight: height,
			SessionId: append([]byte(nil), sessionID...),
		}); err != nil {
			return err
		}
		if err := emitTypedEvent(ctx, &types.EventVerifierArrearsRecorded{
			Seq: seq, TaskId: append([]byte(nil), taskID...), Verifier: fee.Verifier,
			NetDue: shared.NewAmount(net), MaintDue: shared.NewAmount(maint),
		}); err != nil {
			return err
		}
	}
	return k.v1SetPoolLedger(ctx, ledger, balance, arrears)
}

// v1PoolTopUp restores the pool from the Treasury when it is below its target
// reserve or owes arrears: at most audit_pool_auto_topup_max_per_block per
// block, and never drawing the Treasury below audit_pool_treasury_min_reserve.
func (k Keeper) v1PoolTopUp(ctx context.Context, height uint64, params types.TaskParamsV1) error {
	hub, ok := k.v1Hub()
	if !ok || !v1TaskEnabled(params) {
		return nil
	}
	ledger, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil {
		return err
	}
	target, err := shared.ParseAmount(types.V1Amount(params.Verification.AuditPoolTargetReserve))
	if err != nil {
		return err
	}
	needed, overflow := checkedAddUint64(target, arrears)
	if overflow {
		needed = ^uint64(0)
	}
	if balance >= needed {
		return nil
	}
	perBlock, err := shared.ParseAmount(types.V1Amount(params.Verification.AuditPoolAutoTopupMaxPerBlock))
	if err != nil {
		return err
	}
	minReserve, err := shared.ParseAmount(types.V1Amount(params.Verification.AuditPoolTreasuryMinReserve))
	if err != nil {
		return err
	}
	treasuryLedger, err := hub.TreasuryLedgerBalance(ctx)
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	denom := k.hubKeeper.GetHubParams(sdkCtx).BusinessDenom
	if denom == "" {
		return nil
	}
	held := k.bankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(hubtypes.TreasuryModuleName), denom).Amount
	available := treasuryLedger
	if held.IsUint64() && held.Uint64() < available {
		available = held.Uint64()
	}
	if available <= minReserve {
		return nil
	}
	amount := min(needed-balance, perBlock, available-minReserve)
	if amount == 0 {
		return nil
	}
	if err := hub.DebitTreasuryToAuditPool(ctx, amount, height); err != nil {
		return err
	}
	balance += amount
	if err := k.v1SetPoolLedger(ctx, ledger, balance, arrears); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventAuditPoolAutoReplenished{
		Height: height, Amount: shared.NewAmount(amount), PoolBalance: shared.NewAmount(balance), ArrearsTotal: shared.NewAmount(arrears),
	})
}

// v1PoolPayArrears pays arrears first in, first out while the pool covers the
// row at the head: at most limit rows per block. A row whose payment fails
// although the pool covers it is skipped, so the rows behind it are still
// paid; its failures are counted and at V1QueueFailureQuarantineThreshold it
// is moved to quarantine.
func (k Keeper) v1PoolPayArrears(ctx context.Context, height uint64, limit uint32) error {
	ledger, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil || arrears == 0 {
		return err
	}
	iter, err := k.V1.Arrears.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	rows := make([]types.VerifierArrearsState, 0, limit)
	for ; iter.Valid() && uint32(len(rows)) < limit; iter.Next() {
		row, err := iter.Value()
		if err != nil {
			_ = iter.Close()
			return err
		}
		rows = append(rows, row)
	}
	if err := iter.Close(); err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	changed := false
	for _, row := range rows {
		net, err := shared.ParseAmount(row.NetDue)
		if err != nil {
			return err
		}
		maint, err := shared.ParseAmount(row.MaintDue)
		if err != nil {
			return err
		}
		due, overflow := checkedAddUint64(net, maint)
		if overflow || due > arrears {
			return errorsmod.Wrap(types.ErrInvariantBroken, "verifier arrears row exceeds the arrears total")
		}
		if balance < due {
			// The queue waits for funds; nobody behind this row is paid first.
			break
		}
		cacheCtx, write := sdkCtx.CacheContext()
		cache := sdk.WrapSDKContext(cacheCtx)
		payErr := k.v1PoolDisburse(cache, row.TaskId, row.SessionId, row.Beneficiary, net, maint, height)
		if payErr == nil {
			payErr = emitTypedEvent(cache, &types.EventVerifierFeePaid{
				TaskId: append([]byte(nil), row.TaskId...), Verifier: row.Verifier, Beneficiary: row.Beneficiary,
				Net: row.NetDue, Maintenance: row.MaintDue, ArrearsSeq: row.Seq,
			})
		}
		changed = true
		if payErr != nil {
			sdkCtx.Logger().Error("V1 arrears payment failed; the row is skipped", "seq", row.Seq, "error", payErr.Error())
			if row.Failures < ^uint32(0) {
				row.Failures++
			}
			if row.Failures >= types.V1QueueFailureQuarantineThreshold {
				if err := k.v1QuarantineArrears(ctx, &ledger, row, due, height); err != nil {
					return err
				}
				arrears -= due
			} else if err := k.V1.Arrears.Set(ctx, row.Seq, row); err != nil {
				return err
			}
			continue
		}
		write()
		if err := k.V1.Arrears.Remove(ctx, row.Seq); err != nil {
			return err
		}
		balance -= due
		arrears -= due
	}
	if !changed {
		return nil
	}
	// head_seq is the lowest sequence still queued.
	ledger.HeadSeq = ledger.NextSeq
	if head, err := k.V1.Arrears.Iterate(ctx, nil); err != nil {
		return err
	} else {
		if head.Valid() {
			if seq, err := head.Key(); err == nil {
				ledger.HeadSeq = seq
			}
		}
		if err := head.Close(); err != nil {
			return err
		}
	}
	return k.v1SetPoolLedger(ctx, ledger, balance, arrears)
}
