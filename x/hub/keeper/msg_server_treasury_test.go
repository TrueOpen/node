package keeper_test

import (
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/keeper"
	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// MsgTreasurySpend pays out of the treasury only when x/gov signs it, never
// more than the treasury holds or than one item of the spend caps, and its
// event carries the purpose memo.
func TestMsgTreasurySpendIsGovernanceOnlyAndBounded(t *testing.T) {
	f, _ := treasurySpendFixture(t, 10)
	seedTreasury(t, f, 1_000, 3)
	server := keeper.NewMsgServerImpl(f.keeper)
	authority := sdk.AccAddress(f.keeper.GetAuthority()).String()
	recipient := hubAddress(t, 221)
	spend := func(mutate func(*types.MsgTreasurySpend)) (*types.MsgTreasurySpendResponse, error) {
		msg := &types.MsgTreasurySpend{Authority: authority, Recipient: recipient, Amount: shared.NewAmount(400), Memo: "grant: audit #7"}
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
	}
	require.Zero(t, f.bank.accountBalance(recipient))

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

	// A ledger that disagrees with the module account refuses to spend.
	f.bank.seedModule(types.TreasuryModuleName, 1)
	_, err = spend(func(m *types.MsgTreasurySpend) { m.Amount = shared.NewAmount(1) })
	require.Error(t, err)
}
