package app

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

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
