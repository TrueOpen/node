package keeper_test

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

type taskExternalAuthKeeper struct{}

func (taskExternalAuthKeeper) GetAccount(context.Context, sdk.AccAddress) sdk.AccountI { return nil }
func (taskExternalAuthKeeper) NewAccountWithAddress(_ context.Context, addr sdk.AccAddress) sdk.AccountI {
	return authtypes.NewBaseAccountWithAddress(addr)
}
func (taskExternalAuthKeeper) SetAccount(context.Context, sdk.AccountI) {}

type taskExternalBankKeeper struct{}

func (taskExternalBankKeeper) GetBalance(context.Context, sdk.AccAddress, string) sdk.Coin {
	return sdk.Coin{}
}
func (taskExternalBankKeeper) BlockedAddr(sdk.AccAddress) bool { return false }
func (taskExternalBankKeeper) SendCoins(context.Context, sdk.AccAddress, sdk.AccAddress, sdk.Coins) error {
	return nil
}
func (taskExternalBankKeeper) SendCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins) error {
	return nil
}
func (taskExternalBankKeeper) SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins) error {
	return nil
}

func (taskExternalBankKeeper) SendCoinsFromModuleToModule(context.Context, string, string, sdk.Coins) error {
	return nil
}
