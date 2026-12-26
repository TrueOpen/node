package app

import (
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
)

// Evidence of a double sign costs the Validator the configured fraction of its
// stake and its seat, once.
func TestDoubleSignEvidenceSlashesAndRemovesTheValidator(t *testing.T) {
	f := newValidatorChangeFixture(t)
	for i, seed := range []byte{0x21, 0x22, 0x23} {
		require.NoError(t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	require.Equal(t, 4, f.bonded())
	params, err := f.app.SlashingKeeper.GetParams(f.ctx)
	require.NoError(t, err)
	params.SlashFractionDoubleSign = sdkmath.LegacyMustNewDecFromStr("0.05")
	require.NoError(t, f.app.SlashingKeeper.SetParams(f.ctx, params))

	valAddr := sdk.ValAddress(f.operator(0x22))
	validator, err := f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
	require.NoError(t, err)
	cons, err := validator.GetConsAddr()
	require.NoError(t, err)
	supply := f.app.BankKeeper.GetSupply(f.ctx, sdk.DefaultBondDenom)

	report := func(limits cmtproto.EvidenceParams, age time.Duration) {
		t.Helper()
		ctx := f.ctx.WithConsensusParams(cmtproto.ConsensusParams{Evidence: &limits}).WithCometInfo(baseapp.NewBlockInfo([]abci.Misbehavior{{
			Type: abci.MisbehaviorType_DUPLICATE_VOTE, Validator: abci.Validator{Address: cons, Power: 1},
			Height: f.ctx.BlockHeight() - int64(age/time.Second), Time: f.ctx.BlockTime().Add(-age), TotalVotingPower: 4,
		}}, nil, nil, abci.CommitInfo{}))
		require.NoError(t, f.app.EvidenceKeeper.BeginBlocker(ctx))
	}
	limits := cmtproto.EvidenceParams{MaxAgeNumBlocks: 2, MaxAgeDuration: 2 * time.Second}
	report(limits, 3*time.Second)
	validator, err = f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
	require.NoError(t, err)
	require.EqualValues(t, 1_000_000, validator.Tokens.Int64(), "evidence past its age limit is ignored")
	require.False(t, validator.Jailed)

	report(limits, 0)
	f.settle()

	validator, err = f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
	require.NoError(t, err)
	require.EqualValues(t, 950_000, validator.Tokens.Int64())
	require.True(t, validator.Jailed)
	require.Equal(t, stakingtypes.Unbonding, validator.Status)
	require.True(t, f.app.SlashingKeeper.IsTombstoned(f.ctx, cons))
	require.Equal(t, 3, f.bonded())
	require.EqualValues(t, 50_000, supply.Sub(f.app.BankKeeper.GetSupply(f.ctx, sdk.DefaultBondDenom)).Amount.Int64(), "the slashed stake is burned")
	require.Error(t, f.app.SlashingKeeper.Unjail(f.ctx.WithBlockTime(f.ctx.BlockTime().Add(1_000*time.Hour)), valAddr), "there is no way back")

	report(limits, 0)
	validator, err = f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
	require.NoError(t, err)
	require.EqualValues(t, 950_000, validator.Tokens.Int64(), "a second report costs nothing more")
}

// A chain that jumps over the plan that added a store still gets the store.
func TestCumulativeStoresIncludeEveryEarlierPlan(t *testing.T) {
	plans := append((&App{}).plannedUpgrades(), upgrade{name: "a later plan"})
	require.Equal(t, []string{"shield", "evidence"}, cumulativeCandidateAddedStores(plans, "a later plan").Added)
	require.Equal(t, []string{"shield", "evidence"}, cumulativeCandidateAddedStores(plans, ValidatorExitEvidenceUpgradeName).Added)
	require.Equal(t, []string{"shield"}, cumulativeCandidateAddedStores(plans, ValidatorChangeUpgradeName).Added)
	require.Nil(t, cumulativeCandidateAddedStores(plans, "unknown"))
}

func TestSubmitEvidenceIsClosed(t *testing.T) {
	allowed, err := distributionWithdrawClosedCircuit{}.IsAllowed(t.Context(), msgSubmitEvidenceTypeURL)
	require.Error(t, err)
	require.False(t, allowed)
}

// Evidence can outlive the Validator it is about. It must not stop the chain.
func TestEvidenceAgainstADeletedValidatorIsIgnored(t *testing.T) {
	f := newValidatorChangeFixture(t)
	for i, seed := range []byte{0x21, 0x22, 0x23} {
		require.NoError(t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	valAddr := sdk.ValAddress(f.operator(0x23))
	validator, err := f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
	require.NoError(t, err)
	cons, err := validator.GetConsAddr()
	require.NoError(t, err)
	signed, signedAt := f.ctx.BlockHeight(), f.ctx.BlockTime()
	require.NoError(t, f.run(4, f.burn(4, 0x23)))
	unbonding, err := f.app.StakingKeeper.UnbondingTime(f.ctx)
	require.NoError(t, err)
	f.ctx = f.ctx.WithBlockTime(signedAt.Add(unbonding + time.Hour))
	f.settle()
	_, err = f.app.StakingKeeper.BlockValidatorUpdates(f.ctx)
	require.NoError(t, err)
	_, err = f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
	require.ErrorIs(t, err, stakingtypes.ErrNoValidatorFound)
	supply := f.app.BankKeeper.GetSupply(f.ctx, sdk.DefaultBondDenom)

	fresh := cmtproto.EvidenceParams{MaxAgeNumBlocks: 1_000_000, MaxAgeDuration: 2 * unbonding}
	ctx := f.ctx.WithConsensusParams(cmtproto.ConsensusParams{Evidence: &fresh}).WithCometInfo(baseapp.NewBlockInfo([]abci.Misbehavior{{
		Type: abci.MisbehaviorType_DUPLICATE_VOTE, Validator: abci.Validator{Address: cons, Power: 1},
		Height: signed, Time: signedAt, TotalVotingPower: 4,
	}}, nil, nil, abci.CommitInfo{}))
	require.NoError(t, f.app.EvidenceKeeper.BeginBlocker(ctx))
	require.Equal(t, supply, f.app.BankKeeper.GetSupply(f.ctx, sdk.DefaultBondDenom))
	require.Equal(t, 3, f.bonded())
}

func TestEvidenceMustExpireBeforeAnExitMatures(t *testing.T) {
	const day = 24 * time.Hour
	for name, tc := range map[string]struct {
		blocks int64
		age    time.Duration
		ok     bool
	}{
		"SDK defaults":        {100_000, 48 * time.Hour, true},
		"two thirds":          {1_209_600, 14 * day, true},
		"a block too many":    {1_209_601, 14 * day, false},
		"too long":            {1_209_600, 14*day + time.Second, false},
		"equal to the period": {4_536_000, 21 * day, false},
	} {
		err := validateEvidenceAge(&cmtproto.EvidenceParams{MaxAgeNumBlocks: tc.blocks, MaxAgeDuration: tc.age}, 21*day)
		require.Equal(t, tc.ok, err == nil, name)
	}
	require.Error(t, validateEvidenceAge(nil, 21*day))

	f := newValidatorChangeFixture(t)
	staking, err := f.app.StakingKeeper.GetParams(f.ctx)
	require.NoError(t, err)
	staking.UnbondingTime = 2 * day
	shorter := []sdk.Msg{&stakingtypes.MsgUpdateParams{Params: staking}}
	longer := []sdk.Msg{&consensustypes.MsgUpdateParams{Evidence: &cmtproto.EvidenceParams{MaxAgeNumBlocks: 10, MaxAgeDuration: 20 * day}}}
	defaults := cmtproto.EvidenceParams{MaxAgeNumBlocks: 100_000, MaxAgeDuration: 48 * time.Hour}
	testChain := f.ctx.WithConsensusParams(cmtproto.ConsensusParams{Evidence: &defaults})
	production := testChain.WithChainID("trueopen-1")
	for _, change := range [][]sdk.Msg{shorter, longer} {
		require.NoError(t, f.rt.checkProposedEvidenceAge(testChain, change))
		require.ErrorContains(t, f.rt.checkProposedEvidenceAge(production, change), "two thirds")
	}
	require.NoError(t, f.rt.checkProposedEvidenceAge(production, nil))
	f.setHubVersion(fullStakeBurnHubVersion - 1)
	require.NoError(t, f.rt.checkProposedEvidenceAge(production, longer), "the rule before the upgrade")
}
