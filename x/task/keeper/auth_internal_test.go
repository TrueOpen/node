package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

type taskInternalAuthKeeper struct{}

func (taskInternalAuthKeeper) GetAccount(context.Context, sdk.AccAddress) sdk.AccountI { return nil }
func (taskInternalAuthKeeper) NewAccountWithAddress(_ context.Context, addr sdk.AccAddress) sdk.AccountI {
	return authtypes.NewBaseAccountWithAddress(addr)
}
func (taskInternalAuthKeeper) SetAccount(context.Context, sdk.AccountI) {}

type taskInternalBankKeeper struct{}

func (taskInternalBankKeeper) GetBalance(context.Context, sdk.AccAddress, string) sdk.Coin {
	return sdk.Coin{}
}
func (taskInternalBankKeeper) BlockedAddr(sdk.AccAddress) bool { return false }
func (taskInternalBankKeeper) SendCoins(context.Context, sdk.AccAddress, sdk.AccAddress, sdk.Coins) error {
	return nil
}
func (taskInternalBankKeeper) SendCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins) error {
	return nil
}
func (taskInternalBankKeeper) SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins) error {
	return nil
}

func (taskInternalBankKeeper) SendCoinsFromModuleToModule(context.Context, string, string, sdk.Coins) error {
	return nil
}
