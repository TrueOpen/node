package app

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"

	shieldtypes "github.com/TrueOpen/node/x/shield/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// installIsolatedOwnerBankRestriction registers a bank-layer SendRestrictionFn
// enforcing that registered one-time isolated session owner accounts:
//   - may only debit funds to the fee_collector module account (transaction fees),
//     blocking MsgSend, MultiSend, escrow/bond/challenge funding, and any other debit;
//   - may never receive incoming transfers after atomic creation (admin_reserve is
//     transferred before the address is recorded in IsolatedOwnerAccounts).
func (app *App) installIsolatedOwnerBankRestriction() {
	feeCollectorAddr := app.AuthKeeper.GetModuleAddress(authtypes.FeeCollectorName)
	if len(feeCollectorAddr) == 0 {
		panic("fee_collector module address is required for isolated owner bank guard")
	}
	app.BankKeeper.AppendSendRestriction(func(ctx context.Context, fromAddr, toAddr sdk.AccAddress, _ sdk.Coins) (sdk.AccAddress, error) {
		fromIsolated, err := app.TaskKeeper.IsIsolatedOwnerAccount(ctx, fromAddr)
		if err != nil {
			return nil, err
		}
		if fromIsolated && !toAddr.Equals(feeCollectorAddr) {
			return nil, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated session owner accounts may only pay transaction fees")
		}
		toIsolated, err := app.TaskKeeper.IsIsolatedOwnerAccount(ctx, toAddr)
		if err != nil {
			return nil, err
		}
		if toIsolated {
			return nil, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated session owner accounts cannot receive transfers")
		}
		return toAddr, nil
	})
}

type distributionWithdrawAddrChecker struct {
	distr distrkeeper.Keeper
}

// ProvideDistributionWithdrawAddrChecker exposes x/distribution's custom
// delegator withdraw-address lookup to x/task so CreateIsolatedSession can
// reject colliding addresses at message-execution time under full gas metering.
func ProvideDistributionWithdrawAddrChecker(distr distrkeeper.Keeper) tasktypes.DistributionWithdrawAddrChecker {
	return distributionWithdrawAddrChecker{distr: distr}
}

func (c distributionWithdrawAddrChecker) IsDistributionWithdrawAddress(ctx context.Context, addr sdk.AccAddress) (bool, error) {
	if len(addr) == 0 {
		return false, nil
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if gm := sdkCtx.GasMeter(); gm != nil && gm.Limit() != 0 && gm.GasRemaining() < 1024 {
		gm.ConsumeGas(1024, "iterator_open_guard")
	}
	var found bool
	c.distr.IterateDelegatorWithdrawAddrs(sdkCtx, func(del, withdraw sdk.AccAddress) bool {
		if del.Equals(addr) || withdraw.Equals(addr) {
			found = true
			return true
		}
		return false
	})
	return found, nil
}

type isolatedOwnerAnteGuard struct {
	task taskkeeper.Keeper
}

func newIsolatedOwnerAnteGuard(task taskkeeper.Keeper) sdk.AnteDecorator {
	return isolatedOwnerAnteGuard{task: task}
}

// AnteHandle blocks MsgSetWithdrawAddress from targeting or originating from
// either an already-registered isolated owner account or an isolated owner
// created earlier/later in the same multi-message transaction. It performs
// only O(1) point lookups per message and runs inside SetUpContextDecorator's
// gas-recovery boundary; existing withdraw-address collisions for
// MsgCreateIsolatedSession are checked at message-execution time in x/task.
func (g isolatedOwnerAnteGuard) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	wctx := sdk.WrapSDKContext(ctx)
	msgs := tx.GetMsgs()
	var createdOwners map[string]struct{}
	for _, msg := range msgs {
		var ownerPubkey []byte
		switch create := msg.(type) {
		case *tasktypes.MsgCreateIsolatedSession:
			ownerPubkey = create.OwnerPubkey
		case *shieldtypes.MsgCreateShieldedSession:
			ownerPubkey = create.OwnerPubkey
		default:
			continue
		}
		if _, ownerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(ownerPubkey); err == nil {
			if createdOwners == nil {
				createdOwners = make(map[string]struct{}, 1)
			}
			createdOwners[string(ownerAcc)] = struct{}{}
		}
	}
	for _, msg := range msgs {
		m, ok := msg.(*distrtypes.MsgSetWithdrawAddress)
		if !ok {
			continue
		}
		if delAddr, err := sdk.AccAddressFromBech32(m.DelegatorAddress); err == nil {
			if _, sameTx := createdOwners[string(delAddr)]; sameTx {
				return ctx, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated owner account cannot configure a distribution withdraw address in the same transaction")
			}
			if restricted, err := g.task.IsIsolatedOwnerAccount(wctx, delAddr); err != nil {
				return ctx, err
			} else if restricted {
				return ctx, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated owner account cannot configure a distribution withdraw address")
			}
		}
		if withdrawAddr, err := sdk.AccAddressFromBech32(m.WithdrawAddress); err == nil {
			if _, sameTx := createdOwners[string(withdrawAddr)]; sameTx {
				return ctx, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated owner account cannot be set as a distribution withdraw address in the same transaction")
			}
			if restricted, err := g.task.IsIsolatedOwnerAccount(wctx, withdrawAddr); err != nil {
				return ctx, err
			} else if restricted {
				return ctx, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated owner account cannot be set as a distribution withdraw address")
			}
		}
	}
	return next(ctx, tx, simulate)
}
