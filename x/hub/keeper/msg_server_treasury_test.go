package keeper_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/keeper"
	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// ExecutingGovernanceMsg makes the replay checker stub the app's x/gov
// execution locator as well.
func (s *governanceReplayCheckerStub) ExecutingGovernanceMsg(context.Context, sdk.Msg) (uint64, uint32, error) {
	if s.executingProposal == 0 {
		return 0, 0, fmt.Errorf("no governance proposal is executing")
	}
	return s.executingProposal, s.executingItem, nil
}

var _ keeper.GovernanceMsgExecutionLocator = (*governanceReplayCheckerStub)(nil)

func treasurySpendMsg(f *fixture, recipient string, amount uint64) *types.MsgTreasurySpend {
	return &types.MsgTreasurySpend{
		Authority: sdk.AccAddress(f.keeper.GetAuthority()).String(), Recipient: recipient,
		Amount: shared.NewAmount(amount), Memo: "grant: audit #7",
	}
}

// MsgTreasurySpend pays out of the treasury only when x/gov signs it inside an
// executing proposal, never more than the treasury holds or than the spend
// caps allow, and its event carries the purpose memo.
func TestMsgTreasurySpendIsGovernanceOnlyAndBounded(t *testing.T) {
	f, checker := treasurySpendFixture(t, 10)
	checker.executingProposal, checker.executingItem = 7, 0
	seedTreasury(t, f, 1_000, 3)
	server := keeper.NewMsgServerImpl(f.keeper)
	recipient := hubAddress(t, 221)
	spend := func(mutate func(*types.MsgTreasurySpend)) (*types.MsgTreasurySpendResponse, error) {
		msg := treasurySpendMsg(f, recipient, 400)
		if mutate != nil {
			mutate(msg)
		}
		return server.TreasurySpend(f.ctx, msg)
	}

	for name, mutate := range map[string]func(*types.MsgTreasurySpend){
		"not gov": func(m *types.MsgTreasurySpend) { m.Authority = hubAddress(t, 222) },
		"self recipient": func(m *types.MsgTreasurySpend) {
			m.Recipient = authtypes.NewModuleAddress(types.TreasuryModuleName).String()
		},
		"bad recipient": func(m *types.MsgTreasurySpend) { m.Recipient = "trueopen1nope" },
		"zero amount":   func(m *types.MsgTreasurySpend) { m.Amount = shared.NewAmount(0) },
		"over balance":  func(m *types.MsgTreasurySpend) { m.Amount = shared.NewAmount(1_001) },
		"empty memo":    func(m *types.MsgTreasurySpend) { m.Memo = "" },
		"long memo":     func(m *types.MsgTreasurySpend) { m.Memo = strings.Repeat("m", 257) },
		"invalid utf8":  func(m *types.MsgTreasurySpend) { m.Memo = string([]byte{0xff}) },
		"over proposal cap": func(m *types.MsgTreasurySpend) {
			m.Amount = shared.NewAmount(1_000_000_001)
		},
	} {
		_, err := spend(mutate)
		require.Error(t, err, name)
		state, getErr := f.keeper.Treasury.Get(f.ctx)
		require.NoError(t, getErr)
		require.Equal(t, shared.NewAmount(1_000), state.Balance, name)
		require.Equal(t, uint64(3), state.TreasuryVersion, name)
		require.Equal(t, uint64(1_000), f.bank.moduleBalance(types.TreasuryModuleName), name)
		has, hasErr := f.keeper.TreasurySpendReceipt.Has(f.ctx, types.NewTreasurySpendReceiptKey(7, 0))
		require.NoError(t, hasErr)
		require.False(t, has, name)
	}
	require.Zero(t, f.bank.accountBalance(recipient))

	// Outside an executing proposal the x/gov authority cannot spend either.
	checker.executingProposal = 0
	_, err := spend(nil)
	require.ErrorContains(t, err, "not an executing governance proposal item")
	require.Equal(t, uint64(1_000), f.bank.moduleBalance(types.TreasuryModuleName))
	checker.executingProposal = 7

	response, err := spend(nil)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(600), response.TreasuryBalance)
	require.Equal(t, uint64(4), response.TreasuryVersion)
	require.Equal(t, uint64(600), f.bank.moduleBalance(types.TreasuryModuleName))
	require.Equal(t, uint64(400), f.bank.accountBalance(recipient))
	events := sdk.UnwrapSDKContext(f.ctx).EventManager().Events()
	require.True(t, hasEventType(events, "hub.v1.EventTreasurySpent"))
	memoFound := false
	for _, event := range events {
		if event.Type != "hub.v1.EventTreasurySpent" {
			continue
		}
		for _, attribute := range event.Attributes {
			if attribute.Key == "memo" && strings.Contains(attribute.Value, "grant: audit #7") {
				memoFound = true
			}
		}
	}
	require.True(t, memoFound, "the event carries the purpose memo")

	// The spend is counted exactly as a typed treasury spend: a receipt at its
	// proposal item and the three accumulators.
	// The stored row is the internal store shape; read the public receipt
	// through the genesis export.
	exportedState, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, exportedState.TreasurySpendReceipts, 1)
	receipt := exportedState.TreasurySpendReceipts[0]
	require.Equal(t, uint64(7), receipt.ProposalId)
	require.Equal(t, uint32(0), receipt.ItemIndex)
	require.Equal(t, shared.NewAmount(400), receipt.Amount)
	require.Equal(t, recipient, receipt.Recipient)
	require.Equal(t, uint64(10), receipt.ExecutedHeight)
	require.Equal(t, uint64(4), receipt.TreasuryVersionAfter)
	require.Equal(t, types.TreasuryPurposeCode_TREASURY_PURPOSE_CODE_GOVERNANCE_OPERATION, receipt.PurposeCode)
	require.Len(t, receipt.ActionDigest, 32)
	require.NoError(t, receipt.Validate())
	proposal, err := f.keeper.TreasurySpendProposal.Get(f.ctx, 7)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(400), proposal.SpentAmount)
	require.Equal(t, uint32(1), proposal.ActiveReceiptCount)
	epoch, err := f.keeper.TreasurySpendEpoch.Get(f.ctx, receipt.RewardEpoch)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(400), epoch.SpentAmount)
	require.Equal(t, uint32(1), epoch.RecipientRowCount)
	has, err := f.keeper.TreasurySpendReceiptPruneIndex.Has(f.ctx, types.NewTreasurySpendReceiptPruneKey(receipt.PruneHeight, 7, 0))
	require.NoError(t, err)
	require.True(t, has)
	require.NoError(t, f.keeper.EnsureTreasurySpendReceiptInvariant(f.ctx))

	// The same proposal item cannot spend twice.
	_, err = spend(func(m *types.MsgTreasurySpend) { m.Amount = shared.NewAmount(1) })
	require.ErrorContains(t, err, "already has a receipt")

	// A ledger that disagrees with the module account refuses to spend.
	checker.executingItem = 1
	f.bank.seedModule(types.TreasuryModuleName, 1)
	_, err = spend(func(m *types.MsgTreasurySpend) { m.Amount = shared.NewAmount(1) })
	require.Error(t, err)
}

// MsgTreasurySpend and the typed ExecuteTreasurySpendV1 share one set of
// accumulators: whichever spends first, the other is held to what is left of
// the proposal, epoch and recipient caps, and a refused spend writes nothing.
func TestMsgTreasurySpendSharesTheTreasurySpendCaps(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*types.HubParamsV2)
		// second is the proposal ID and recipient byte of the second spend.
		secondProposal  uint64
		secondRecipient byte
	}{
		{name: "proposal", configure: func(p *types.HubParamsV2) { p.Treasury.TreasurySpendLimitPerProposal = shared.NewAmount(10) }, secondProposal: 90, secondRecipient: 212},
		{name: "epoch", configure: func(p *types.HubParamsV2) { p.Treasury.TreasurySpendLimitPerEpoch = shared.NewAmount(10) }, secondProposal: 91, secondRecipient: 212},
		{name: "recipient", configure: func(p *types.HubParamsV2) { p.Treasury.TreasurySpendLimitPerRecipient = shared.NewAmount(10) }, secondProposal: 91, secondRecipient: 211},
	}
	for _, test := range tests {
		for _, msgFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/msg_first=%v", test.name, msgFirst), func(t *testing.T) {
				f, checker := treasurySpendFixture(t, 10)
				params := types.DefaultHubParams()
				test.configure(&params)
				require.NoError(t, f.keeper.Params.Set(f.ctx, params))
				seedTreasury(t, f, 100, 1)
				server := keeper.NewMsgServerImpl(f.keeper)

				// The first spend uses the whole cap at proposal 90 item 0 to recipient 211.
				if msgFirst {
					checker.executingProposal, checker.executingItem = 90, 0
					_, err := server.TreasurySpend(f.ctx, treasurySpendMsg(f, hubAddress(t, 211), 10))
					require.NoError(t, err)
				} else {
					first := treasurySpendAction(t, 90, 0, 10)
					_, err := f.keeper.ExecuteTreasurySpendV1(f.ctx, acceptedTreasuryContext(f, 90, 0), first)
					require.NoError(t, err)
				}

				var err error
				if msgFirst {
					second := treasurySpendAction(t, test.secondProposal, 1, 1)
					second.Recipient = hubAddress(t, test.secondRecipient)
					_, err = f.keeper.ExecuteTreasurySpendV1(f.ctx, acceptedTreasuryContext(f, test.secondProposal, 1), second)
				} else {
					checker.executingProposal, checker.executingItem = test.secondProposal, 1
					_, err = server.TreasurySpend(f.ctx, treasurySpendMsg(f, hubAddress(t, test.secondRecipient), 1))
				}
				require.ErrorContains(t, err, "treasury "+test.name+" spend cap exceeded")
				has, getErr := f.keeper.TreasurySpendReceipt.Has(f.ctx, types.NewTreasurySpendReceiptKey(test.secondProposal, 1))
				require.NoError(t, getErr)
				require.False(t, has)
				require.Equal(t, uint64(90), f.bank.moduleBalance(types.TreasuryModuleName))
				require.NoError(t, f.keeper.EnsureTreasurySpendReceiptInvariant(f.ctx))
			})
		}
	}
}

// A MsgTreasurySpend receipt survives a genesis round trip and is retired by
// the same replay-window pruning as a typed spend's.
func TestMsgTreasurySpendReceiptRoundTripsAndPrunes(t *testing.T) {
	f, checker := treasurySpendFixture(t, 10)
	params := types.DefaultHubParams()
	params.Treasury.GovernanceActionReplayWindowBlocks = 5
	params.Epoch.EpochLengthBlocks, params.Epoch.DeltaWBlocks, params.Epoch.DeltaMBlocks = 10, 1, 2
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	seedTreasury(t, f, 100, 1)
	server := keeper.NewMsgServerImpl(f.keeper)
	checker.executingProposal, checker.executingItem = 33, 2
	_, err := server.TreasurySpend(f.ctx, treasurySpendMsg(f, hubAddress(t, 231), 25))
	require.NoError(t, err)
	action := treasurySpendAction(t, 33, 0, 5)
	_, err = f.keeper.ExecuteTreasurySpendV1(f.ctx, acceptedTreasuryContext(f, 33, 0), action)
	require.NoError(t, err)

	genesis, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, genesis.TreasurySpendReceipts, 2)
	require.Len(t, genesis.TreasurySpendProposals, 1)
	require.Equal(t, shared.NewAmount(30), genesis.TreasurySpendProposals[0].SpentAmount)
	restarted := initFixture(t)
	restarted.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(restarted.ctx).WithChainID(sdk.UnwrapSDKContext(f.ctx).ChainID()))
	restarted.bank.seedModule(types.TreasuryModuleName, 70)
	require.NoError(t, restarted.keeper.InitGenesis(restarted.ctx, *genesis))
	require.NoError(t, restarted.keeper.EnsureTreasurySpendReceiptInvariant(restarted.ctx))
	exported, err := restarted.keeper.ExportGenesis(restarted.ctx)
	require.NoError(t, err)
	require.Equal(t, genesis.TreasurySpendReceipts, exported.TreasurySpendReceipts)

	// Past the replay window and the epoch cleanup, both receipts retire.
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(24))
	_, err = f.keeper.ProcessTreasurySpendEpochCleanups(f.ctx, 24, 10)
	require.NoError(t, err)
	_, err = f.keeper.ProcessTreasurySpendReceiptPrunes(f.ctx, 24, 10)
	require.NoError(t, err)
	for _, item := range []uint32{0, 2} {
		has, err := f.keeper.TreasurySpendReceipt.Has(f.ctx, types.NewTreasurySpendReceiptKey(33, item))
		require.NoError(t, err)
		require.Falsef(t, has, "item %d", item)
	}
	has, err := f.keeper.TreasurySpendProposal.Has(f.ctx, 33)
	require.NoError(t, err)
	require.False(t, has)
	require.NoError(t, f.keeper.EnsureTreasurySpendReceiptInvariant(f.ctx))
}
