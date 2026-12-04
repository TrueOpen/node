package app

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"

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

type isolatedOwnerAnteGuard struct {
	task  taskkeeper.Keeper
	distr distrkeeper.Keeper
}

func newIsolatedOwnerAnteGuard(task taskkeeper.Keeper, distr distrkeeper.Keeper) sdk.AnteDecorator {
	return isolatedOwnerAnteGuard{task: task, distr: distr}
}

func (g isolatedOwnerAnteGuard) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	wctx := sdk.WrapSDKContext(ctx)
	for _, msg := range tx.GetMsgs() {
		switch m := msg.(type) {
		case *distrtypes.MsgSetWithdrawAddress:
			if delAddr, err := sdk.AccAddressFromBech32(m.DelegatorAddress); err == nil {
				if restricted, err := g.task.IsIsolatedOwnerAccount(wctx, delAddr); err != nil {
					return ctx, err
				} else if restricted {
					return ctx, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated owner account cannot configure a distribution withdraw address")
				}
			}
			if withdrawAddr, err := sdk.AccAddressFromBech32(m.WithdrawAddress); err == nil {
				if restricted, err := g.task.IsIsolatedOwnerAccount(wctx, withdrawAddr); err != nil {
					return ctx, err
				} else if restricted {
					return ctx, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated owner account cannot be set as a distribution withdraw address")
				}
			}
		case *tasktypes.MsgCreateIsolatedSession:
			if _, ownerAcc, err := tasktypes.ParseIsolatedOwnerPubKey(m.OwnerPubkey); err == nil {
				var collision bool
				g.distr.IterateDelegatorWithdrawAddrs(ctx, func(del, withdraw sdk.AccAddress) bool {
					if del.Equals(ownerAcc) || withdraw.Equals(ownerAcc) {
						collision = true
						return true
					}
					return false
				})
				if collision {
					return ctx, tasktypes.ErrIsolatedOwnerAccountAlreadyExists.Wrap("owner address is registered as a distribution withdraw address")
				}
			}
		}
	}
	return next(ctx, tx, simulate)
}
