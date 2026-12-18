package keeper

import (
	"bytes"
	"context"
	"math"
	"unicode/utf8"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// maxTreasurySpendMemoBytes bounds the purpose memo of MsgTreasurySpend.
const maxTreasurySpendMemoBytes = 256

// TreasurySpend pays an amount of the business denom out of the treasury.
// Only x/gov signs it, so it executes only inside an accepted proposal. The
// amount is at most the treasury balance and, as one item, at most each of the
// three treasury spend caps governance already set for typed treasury spends
// (per proposal, per epoch, per recipient). It keeps no receipt and does not
// add to the typed spends' accumulators: x/gov itself executes the message once.
// The treasury ledger and its module account must agree before and move
// together.
func (m msgServer) TreasurySpend(ctx context.Context, req *types.MsgTreasurySpend) (*types.MsgTreasurySpendResponse, error) {
	if req == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidSigner, "nil request")
	}
	authority, err := m.k.addressCodec.StringToBytes(req.Authority)
	if err != nil || !bytes.Equal(authority, m.k.authority) {
		return nil, errorsmod.Wrap(types.ErrInvalidSigner, "authority does not match hub authority")
	}
	recipient, _, err := m.k.requireCanonicalAddress("treasury spend recipient", req.Recipient)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(recipient, authtypes.NewModuleAddress(types.TreasuryModuleName)) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "treasury cannot spend to itself")
	}
	amount, err := shared.ParseAmount(req.Amount)
	if err != nil || amount == 0 {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "treasury spend amount must be a positive canonical Amount")
	}
	if len(req.Memo) == 0 || len(req.Memo) > maxTreasurySpendMemoBytes || !utf8.ValidString(req.Memo) {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "treasury spend memo must be 1-%d bytes of UTF-8", maxTreasurySpendMemoBytes)
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, write := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	params, err := m.k.Params.Get(cache)
	if err != nil {
		return nil, err
	}
	for _, limit := range []struct {
		name  string
		value shared.Amount
	}{
		{"treasury_spend_limit_per_proposal", params.Treasury.TreasurySpendLimitPerProposal},
		{"treasury_spend_limit_per_epoch", params.Treasury.TreasurySpendLimitPerEpoch},
		{"treasury_spend_limit_per_recipient", params.Treasury.TreasurySpendLimitPerRecipient},
	} {
		value, err := shared.ParseAmount(limit.value)
		if err != nil {
			return nil, errorsmod.Wrapf(types.ErrInvariantBroken, "%s: %s", limit.name, err)
		}
		if amount > value {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "treasury spend amount %d exceeds %s %d", amount, limit.name, value)
		}
	}
	treasury, err := m.k.getOrInitTreasuryState(cache)
	if err != nil {
		return nil, err
	}
	balance, err := shared.ParseAmount(treasury.Balance)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	bankBalance := m.k.bankKeeper.GetBalance(cache, authtypes.NewModuleAddress(types.TreasuryModuleName), params.Phase0.BusinessDenom)
	if bankBalance.Denom != params.Phase0.BusinessDenom || !bankBalance.Amount.IsUint64() || bankBalance.Amount.Uint64() != balance {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "treasury logical balance does not match its module account")
	}
	if balance < amount {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInsufficientFunds, "treasury balance %d is below spend amount %d", balance, amount)
	}
	if treasury.TreasuryVersion == math.MaxUint64 {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "treasury version overflow")
	}
	treasury.Balance = shared.NewAmount(balance - amount)
	treasury.TreasuryVersion++
	if err := m.k.Treasury.Set(cache, treasury); err != nil {
		return nil, err
	}
	if err := m.k.sendModuleToAccount(cache, types.TreasuryModuleName, sdk.AccAddress(recipient), amount); err != nil {
		return nil, err
	}
	mustEmitHubEvent(cache, &types.EventTreasurySpent{
		Recipient: req.Recipient, Amount: shared.NewAmount(amount), Memo: req.Memo,
		TreasuryVersion: treasury.TreasuryVersion, TreasuryBalance: treasury.Balance,
	})
	write()
	return &types.MsgTreasurySpendResponse{TreasuryBalance: treasury.Balance, TreasuryVersion: treasury.TreasuryVersion}, nil
}
