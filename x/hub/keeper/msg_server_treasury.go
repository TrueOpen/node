package keeper

import (
	"bytes"
	"context"
	"errors"
	"math"
	"unicode/utf8"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// maxTreasurySpendMemoBytes bounds the purpose memo of MsgTreasurySpend.
const maxTreasurySpendMemoBytes = 256

// GovernanceMsgExecutionLocator names the accepted x/gov proposal item that is
// executing msg right now. x/gov hands a proposal message to its handler
// without the proposal ID, so the app reads it back from x/gov's own state (the
// one proposal whose voting has ended and that x/gov has taken off its active
// queue but not yet finalised) and finds msg among that proposal's messages.
// The app's governance replay checker implements it.
type GovernanceMsgExecutionLocator interface {
	ExecutingGovernanceMsg(ctx context.Context, msg sdk.Msg) (proposalID uint64, itemIndex uint32, err error)
}

// TreasurySpend pays an amount of the business denom out of the treasury.
// Only x/gov signs it, so it executes only inside an accepted proposal. It is
// counted exactly as a typed ExecuteTreasurySpendV1 item is: it adds to the
// proposal, epoch and recipient accumulators under the three treasury spend
// caps (shared with typed spends of the same proposal, epoch and recipient),
// and it leaves a TreasurySpendReceipt at its (proposal_id, item_index) that
// the replay-window pruning retires like any other. The receipt's
// purpose_code is GOVERNANCE_OPERATION and its action digest is the
// TRUEOPEN_TREASURY_SPEND_V1 digest of the equivalent typed action pinned to
// the execution height (not_before_height = expiry_height = that height); the
// memo is carried by EventTreasurySpent. The treasury ledger and its module
// account must agree before and move together.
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
	if sdkCtx.BlockHeight() <= 0 || sdkCtx.ChainID() == "" {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "treasury spend requires a positive height and non-empty chain_id")
	}
	height := uint64(sdkCtx.BlockHeight())
	if m.k.governanceActionReplayChecker == nil || m.k.governanceActionReplayChecker.checker == nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "treasury spend governance replay checker is unavailable")
	}
	locator, ok := m.k.governanceActionReplayChecker.checker.(GovernanceMsgExecutionLocator)
	if !ok {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "treasury spend governance execution locator is unavailable")
	}
	proposalID, itemIndex, err := locator.ExecutingGovernanceMsg(ctx, req)
	if err != nil {
		return nil, errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "treasury spend is not an executing governance proposal item: %s", err)
	}
	if proposalID == 0 {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "treasury spend governance proposal_id is zero")
	}
	digest, err := treasurySpendActionDigest(
		sdkCtx.ChainID(), proposalID, itemIndex, recipient, req.Amount,
		types.TreasuryPurposeCode_TREASURY_PURPOSE_CODE_GOVERNANCE_OPERATION, height, height,
	)
	if err != nil {
		return nil, err
	}

	cacheCtx, write := sdkCtx.CacheContext()
	cache := sdk.WrapSDKContext(cacheCtx)
	key := types.NewTreasurySpendReceiptKey(proposalID, itemIndex)
	if _, err := m.k.getTreasurySpendReceipt(cache, key); err == nil {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "treasury spend item %d/%d already has a receipt", proposalID, itemIndex)
	} else if !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	params, err := m.k.Params.Get(cache)
	if err != nil {
		return nil, err
	}
	rewardEpoch := epochForHeight(height, normalizedEpochLengthBlocks(params))
	_, epochEnd, err := epochHeightRange(rewardEpoch, normalizedEpochLengthBlocks(params))
	if err != nil {
		return nil, errorsmod.Wrapf(types.ErrInvariantBroken, "treasury spend epoch range: %s", err)
	}
	newEpochCleanupHeight, err := checkedAdd(epochEnd, params.Treasury.GovernanceActionReplayWindowBlocks)
	if err != nil {
		return nil, errorsmod.Wrapf(types.ErrInvariantBroken, "treasury spend epoch cleanup height overflow: %s", err)
	}
	pruneHeight, err := checkedAdd(height, params.Treasury.GovernanceActionReplayWindowBlocks)
	if err != nil {
		return nil, errorsmod.Wrapf(types.ErrInvariantBroken, "treasury spend prune height overflow: %s", err)
	}
	cleanupHeight, err := m.k.applyTreasurySpendCaps(
		cache, proposalID, rewardEpoch, recipient, req.Recipient, amount, height, newEpochCleanupHeight, params.Treasury,
	)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	pruneHeight = max(pruneHeight, cleanupHeight)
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
	receipt := types.TreasurySpendReceiptState{
		ProposalId: proposalID, ItemIndex: itemIndex,
		ExecutedHeight: height, PruneHeight: pruneHeight,
		ActionDigest: digest, TreasuryVersionAfter: treasury.TreasuryVersion,
		Recipient: req.Recipient, Amount: shared.NewAmount(amount), RewardEpoch: rewardEpoch,
		PurposeCode: types.TreasuryPurposeCode_TREASURY_PURPOSE_CODE_GOVERNANCE_OPERATION,
	}
	if err := m.k.Treasury.Set(cache, treasury); err != nil {
		return nil, err
	}
	if err := m.k.storeTreasurySpendReceipt(cache, key, receipt); err != nil {
		return nil, err
	}
	if err := m.k.TreasurySpendReceiptPruneIndex.Set(cache, types.NewTreasurySpendReceiptPruneKey(pruneHeight, proposalID, itemIndex)); err != nil {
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
