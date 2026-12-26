package app

import (
	"bytes"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	govv1beta1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1beta1"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

const pairedCutoverRule = "validator/signer changes must precede one paired BeginBridgeCutoverV1 in the same proposal"

type validatorChangeFixture struct {
	t   *testing.T
	app *App
	ctx sdk.Context
	rt  *governanceRuntime
}

func newValidatorChangeFixture(t *testing.T) *validatorChangeFixture {
	t.Helper()
	app := bootAppMinimal(t)
	ctx := app.NewUncachedContext(false, cmtproto.Header{ChainID: SimAppChainID, Height: 2, Time: time.Unix(1_700_000_000, 0).UTC()})
	params, err := app.HubKeeper.Params.Get(ctx)
	require.NoError(t, err)
	params.Phase0.ValidatorBondUnit = "1000000"
	params.Phase0.ConsensusBondDenom, err = app.StakingKeeper.BondDenom(ctx)
	require.NoError(t, err)
	require.NoError(t, app.HubKeeper.Params.Set(ctx, params))
	rt := ProvideGovernanceContentRuntime(app.GovKeeper, app.HubKeeper, app.TaskKeeper, app.DistrKeeper,
		app.StakingKeeper, app.SlashingKeeper, app.BankKeeper, nil, app.UpgradeKeeper).(*governanceRuntime)
	f := &validatorChangeFixture{t: t, app: app, ctx: ctx, rt: rt}
	f.settle()
	return f
}

func (f *validatorChangeFixture) operator(seed byte) sdk.AccAddress {
	return sdk.AccAddress(bytes.Repeat([]byte{seed}, 20))
}

func (f *validatorChangeFixture) mint(proposalID uint64, seed byte) *hubtypes.MintBondV1 {
	f.t.Helper()
	key, err := ethcrypto.ToECDSA(bytes.Repeat([]byte{seed}, 32))
	require.NoError(f.t, err)
	raw20 := ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()
	digest, err := hubtypes.BridgeSignerPoPDigest(SimAppChainID, f.operator(seed).String(), raw20, 1)
	require.NoError(f.t, err)
	pop, err := ethcrypto.Sign(digest[:], key)
	require.NoError(f.t, err)
	pop[64] += 27
	return &hubtypes.MintBondV1{
		ProposalId: proposalID, TargetOperator: f.operator(seed).String(),
		ConsensusPubkey:          bytes.Repeat([]byte{seed}, 32),
		DisclosureDigest:         bytes.Repeat([]byte{8}, 32),
		BridgeSignerAddressRaw20: raw20, BridgeSignerPopSignature: pop,
	}
}

func (f *validatorChangeFixture) burn(proposalID uint64, seed byte) *hubtypes.BurnBondV1 {
	return &hubtypes.BurnBondV1{ProposalId: proposalID, TargetOperator: f.operator(seed).String()}
}

func cutoverContent(proposalID uint64) *hubtypes.BeginBridgeCutoverV1 {
	return &hubtypes.BeginBridgeCutoverV1{ProposalId: proposalID}
}

// propose stores a proposal the way x/gov leaves it when it executes it, and
// returns what the submission hook says about it.
func (f *validatorChangeFixture) propose(id uint64, contents ...govv1beta1.Content) error {
	f.t.Helper()
	msgs := make([]sdk.Msg, 0, len(contents))
	for _, content := range contents {
		msg, err := govv1.NewLegacyContent(content, f.app.GovKeeper.GetAuthority())
		require.NoError(f.t, err)
		msgs = append(msgs, msg)
	}
	past := f.ctx.BlockTime().Add(-time.Hour)
	proposal, err := govv1.NewProposal(msgs, id, past, past, "", "probe", "probe", f.operator(1), false)
	require.NoError(f.t, err)
	proposal.Status = govv1.ProposalStatus_PROPOSAL_STATUS_VOTING_PERIOD
	proposal.VotingEndTime = &past
	require.NoError(f.t, f.app.GovKeeper.Proposals.Set(f.ctx, id, proposal))
	return f.rt.ValidateSubmittedGovernanceProposal(f.ctx, id)
}

// run submits and executes one proposal and lets its change come into force.
func (f *validatorChangeFixture) run(id uint64, content govv1beta1.Content) error {
	f.t.Helper()
	if err := f.propose(id, content); err != nil {
		return err
	}
	if err := f.execute(content); err != nil {
		return err
	}
	f.settle()
	return nil
}

func (f *validatorChangeFixture) execute(content govv1beta1.Content) error {
	cached, write := f.ctx.CacheContext()
	err := f.rt.HandleGovernanceContent(cached, content)
	if err == nil {
		write()
	}
	return err
}

// nextBlock ends the current block the way x/staking does and begins the next.
func (f *validatorChangeFixture) nextBlock() {
	f.t.Helper()
	_, err := f.app.StakingKeeper.ApplyAndReturnValidatorSetUpdates(f.ctx)
	require.NoError(f.t, err)
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1)
	require.NoError(f.t, f.app.StakingKeeper.TrackHistoricalInfo(f.ctx))
}

// settle lets the change of the current block reach CometBFT (H+2).
func (f *validatorChangeFixture) settle() {
	f.nextBlock()
	f.nextBlock()
}

func (f *validatorChangeFixture) setHubVersion(version uint64) {
	versions, err := f.app.UpgradeKeeper.GetModuleVersionMap(f.ctx)
	require.NoError(f.t, err)
	versions[hubtypes.ModuleName] = version
	require.NoError(f.t, f.app.UpgradeKeeper.SetModuleVersionMap(f.ctx, versions))
}

func (f *validatorChangeFixture) setBondUnit(unit string) {
	params, err := f.app.HubKeeper.Params.Get(f.ctx)
	require.NoError(f.t, err)
	params.Phase0.ValidatorBondUnit = unit
	require.NoError(f.t, f.app.HubKeeper.Params.Set(f.ctx, params))
}

func (f *validatorChangeFixture) installBridge() {
	require.NoError(f.t, f.app.HubKeeper.BridgeRoute.Set(f.ctx, hubtypes.BridgeRouteState{UsdcRouteId: bytes.Repeat([]byte{1}, 32)}))
}

func (f *validatorChangeFixture) bonded() int {
	validators, err := f.app.StakingKeeper.GetBondedValidatorsByPower(f.ctx)
	require.NoError(f.t, err)
	return len(validators)
}

// A fresh chain gets the rule from InitChain, an upgraded one from the
// migration; both write the module version the rule reads.
func TestValidatorChangeRuleVersionIsTheModuleVersion(t *testing.T) {
	f := newValidatorChangeFixture(t)
	versions, err := f.app.UpgradeKeeper.GetModuleVersionMap(f.ctx)
	require.NoError(t, err)
	require.EqualValues(t, fullStakeBurnHubVersion, versions[hubtypes.ModuleName])
	require.Greater(t, fullStakeBurnHubVersion, bridgelessValidatorChangeHubVersion)
}

// The submission matrix, in the three states a chain can be in. The two that
// must keep the old rule must keep its exact words too.
func TestValidatorChangeSubmission(t *testing.T) {
	type state struct {
		name  string
		setup func(*validatorChangeFixture)
		open  bool
	}
	states := []state{
		{"no bridge", func(*validatorChangeFixture) {}, true},
		{"no bridge, before the upgrade", func(f *validatorChangeFixture) { f.setHubVersion(7) }, false},
		{"with a bridge", func(f *validatorChangeFixture) { f.installBridge() }, false},
	}
	for _, st := range states {
		t.Run(st.name, func(t *testing.T) {
			f := newValidatorChangeFixture(t)
			st.setup(f)
			for _, single := range []govv1beta1.Content{f.mint(1, 0x21), f.burn(1, 0x21)} {
				if err := f.propose(1, single); st.open {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, pairedCutoverRule)
				}
			}
			for name, contents := range map[string][]govv1beta1.Content{
				"two mints":          {f.mint(1, 0x21), f.mint(1, 0x22)},
				"mint and burn":      {f.mint(1, 0x21), f.burn(1, 0x22)},
				"mint and rotate":    {f.mint(1, 0x21), &hubtypes.RotateBridgeSignerV1{ProposalId: 1}},
				"rotate alone":       {&hubtypes.RotateBridgeSignerV1{ProposalId: 1}},
				"cutover, then mint": {cutoverContent(1), f.mint(1, 0x21)},
			} {
				err := f.propose(1, contents...)
				require.Error(t, err, name)
				if !st.open {
					require.EqualError(t, err, pairedCutoverRule, name)
				}
			}
			// The paired form is accepted at submission in every state.
			require.NoError(t, f.propose(1, f.mint(1, 0x21), f.burn(1, 0x22), cutoverContent(1)))
		})
	}
}

func TestValidatorChangeMintWithoutBridge(t *testing.T) {
	f := newValidatorChangeFixture(t)
	before := f.bonded()
	mint := f.mint(1, 0x21)
	bad := *mint
	bad.BridgeSignerPopSignature = f.mint(1, 0x22).BridgeSignerPopSignature
	require.ErrorContains(t, f.run(1, &bad), "PoP", "the proof is checked although it is not stored")

	require.NoError(t, f.run(1, mint))
	require.Equal(t, before+1, f.bonded())
	validator, err := f.app.StakingKeeper.GetValidator(f.ctx, sdk.ValAddress(f.operator(0x21)))
	require.NoError(t, err)
	require.EqualValues(t, 1, validator.GetConsensusPower(f.app.StakingKeeper.PowerReduction(f.ctx)))

	// Genesis refuses signer rows without a bridge section: none may be
	// written, or this chain could not import its own export.
	genesis, err := f.app.HubKeeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Empty(t, genesis.ValidatorBridgeSigners)
	require.Zero(t, genesis.Bridge.SchemaVersion)
}

func TestValidatorChangeRefusedWhenABridgeAppearsBeforeExecution(t *testing.T) {
	f := newValidatorChangeFixture(t)
	mint := f.mint(1, 0x21)
	require.NoError(t, f.propose(1, mint))
	f.installBridge()
	require.ErrorContains(t, f.execute(mint), "need a chain without a bridge")
	_, err := f.app.StakingKeeper.GetValidator(f.ctx, sdk.ValAddress(f.operator(0x21)))
	require.Error(t, err, "nothing may be left behind")
}

// Before the upgrade, execution must match the binary being replaced, which
// has no check of its own there: the signer row is written as it always was.
func TestValidatorChangeExecutionIsUnchangedBeforeTheUpgrade(t *testing.T) {
	f := newValidatorChangeFixture(t)
	mint := f.mint(1, 0x21)
	require.NoError(t, f.propose(1, mint))
	f.setHubVersion(7)
	require.NoError(t, f.execute(mint))
	_, err := f.app.HubKeeper.ValidatorBridgeSigner.Get(f.ctx, mint.TargetOperator)
	require.NoError(t, err)
}

func TestValidatorChangeBurnKeepsThreeValidators(t *testing.T) {
	f := newValidatorChangeFixture(t)
	require.Equal(t, 1, f.bonded())
	for i, seed := range []byte{0x21, 0x22, 0x23} {
		require.NoError(t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	require.Equal(t, 4, f.bonded())

	require.NoError(t, f.run(4, f.burn(4, 0x23)))
	require.Equal(t, 3, f.bonded())
	err := f.run(5, f.burn(5, 0x22))
	require.ErrorContains(t, err, "would leave 2 bonded validators, need at least 3")
	require.Equal(t, 3, f.bonded())

	// The consensus key is spent: it cannot come back under any operator.
	again := f.mint(6, 0x24)
	again.ConsensusPubkey = bytes.Repeat([]byte{0x23}, 32)
	require.Error(t, f.run(6, again))
}

func TestValidatorChangeBurnKeepsTwoThirdsOfThePower(t *testing.T) {
	f := newValidatorChangeFixture(t)
	for i, seed := range []byte{0x21, 0x22, 0x23} {
		require.NoError(t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	f.setBondUnit("2000000")
	require.NoError(t, f.run(4, f.mint(4, 0x24)))
	require.Equal(t, 5, f.bonded())
	// 1+1+1+1 of 6 is exactly two thirds, which does not commit a block.
	require.ErrorContains(t, f.run(5, f.burn(5, 0x24)), "voting power 4 of 6")
	require.Equal(t, 5, f.bonded())
}

// Five equal validators minus two is 3/5 of the set CometBFT still runs, so the
// second burn must not pass against the total the first one already lowered.
func TestValidatorChangeSecondBurnWaitsForTheFirst(t *testing.T) {
	f := newValidatorChangeFixture(t)
	for i, seed := range []byte{0x21, 0x22, 0x23, 0x24} {
		require.NoError(t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	require.Equal(t, 5, f.bonded())
	first, second := f.burn(5, 0x24), f.burn(6, 0x23)
	require.NoError(t, f.propose(5, first))
	require.NoError(t, f.propose(6, second))

	require.NoError(t, f.execute(first))
	require.ErrorContains(t, f.execute(second), "another validator change was made in this block")
	f.nextBlock()
	require.ErrorContains(t, f.execute(second), "previous block is not in force yet")
	f.nextBlock()
	require.NoError(t, f.execute(second), "the first removal is in force from here on")
	f.settle()
	require.Equal(t, 3, f.bonded())
}

func TestValidatorChangeBurnWaitsForAMint(t *testing.T) {
	f := newValidatorChangeFixture(t)
	for i, seed := range []byte{0x21, 0x22, 0x23} {
		require.NoError(t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	mint, burn := f.mint(4, 0x24), f.burn(5, 0x23)
	require.NoError(t, f.propose(4, mint))
	require.NoError(t, f.propose(5, burn))
	require.NoError(t, f.execute(mint))
	require.Error(t, f.execute(burn))
	f.nextBlock()
	require.Error(t, f.execute(burn))
	f.nextBlock()
	require.NoError(t, f.execute(burn))
}

// GasUsed of a refused proposal goes into the block results hash, so before
// the upgrade the new check must cost the proposer nothing. The reads the old
// binary makes for this proposal are exactly one: the proposal itself.
func TestValidatorChangeSubmissionGasIsUnchangedBeforeTheUpgrade(t *testing.T) {
	f := newValidatorChangeFixture(t)
	f.setHubVersion(7)
	require.EqualError(t, f.propose(1, f.mint(1, 0x21)), pairedCutoverRule)

	old := f.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err := f.app.GovKeeper.Proposals.Get(old, 1)
	require.NoError(t, err)
	now := f.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	require.EqualError(t, f.rt.ValidateSubmittedGovernanceProposal(now, 1), pairedCutoverRule)
	require.NotZero(t, old.GasMeter().GasConsumed())
	require.Equal(t, old.GasMeter().GasConsumed(), now.GasMeter().GasConsumed())
}

// fiveValidators is one genesis Validator and four minted ones. All five have
// one vote, but the stake of 0x24 is minted under another bond unit when
// oddUnit is set, and is therefore not the unit in force at the end.
func (f *validatorChangeFixture) fiveValidators(oddUnit string) {
	f.t.Helper()
	for i, seed := range []byte{0x21, 0x22, 0x23, 0x24} {
		if seed == 0x24 && oddUnit != "" {
			f.setBondUnit(oddUnit)
		}
		require.NoError(f.t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	f.setBondUnit("1000000")
	require.Equal(f.t, 5, f.bonded())
}

// slash takes a fraction of a Validator's stake, as x/slashing does for a
// fault committed at the current height.
func (f *validatorChangeFixture) slash(seed byte, fraction string) {
	f.t.Helper()
	validator, err := f.app.StakingKeeper.GetValidator(f.ctx, sdk.ValAddress(f.operator(seed)))
	require.NoError(f.t, err)
	cons, err := validator.GetConsAddr()
	require.NoError(f.t, err)
	power := validator.GetConsensusPower(f.app.StakingKeeper.PowerReduction(f.ctx))
	_, err = f.app.StakingKeeper.Slash(f.ctx, cons, f.ctx.BlockHeight(), power, sdkmath.LegacyMustNewDecFromStr(fraction))
	require.NoError(f.t, err)
	f.settle()
}

// A stake that is not the bond unit is released in full, and burned in full
// once the unbonding period is over: nothing stays behind and nothing becomes
// transferable.
func TestValidatorChangeBurnReleasesAStakeOfAnySize(t *testing.T) {
	for name, tc := range map[string]struct {
		unit  string
		slash string
		stake int64
	}{
		"above the unit":                      {unit: "1999999", stake: 1_999_999},
		"slashed below the unit":              {slash: "0.333333333333333333", stake: 666_667},
		"above the unit, then slashed":        {unit: "1999999", slash: "0.1", stake: 1_899_999},
		"equal to the unit, as it was before": {stake: 1_000_000},
	} {
		t.Run(name, func(t *testing.T) {
			f := newValidatorChangeFixture(t)
			f.fiveValidators(tc.unit)
			if tc.slash != "" {
				f.slash(0x24, tc.slash)
			}
			operator, valAddr := f.operator(0x24), sdk.ValAddress(f.operator(0x24))
			validator, err := f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
			require.NoError(t, err)
			require.Equal(t, tc.stake, validator.Tokens.Int64())
			denom, err := f.app.StakingKeeper.BondDenom(f.ctx)
			require.NoError(t, err)
			supply := f.app.BankKeeper.GetSupply(f.ctx, denom).Amount

			require.NoError(t, f.run(5, f.burn(5, 0x24)))
			require.Equal(t, 4, f.bonded())
			validator, err = f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
			require.NoError(t, err)
			require.True(t, validator.Tokens.IsZero(), "no stake stays with the validator: %s", validator.Tokens)
			require.True(t, validator.DelegatorShares.IsZero(), "no share stays with the validator: %s", validator.DelegatorShares)
			unbonding, err := f.app.StakingKeeper.GetUnbondingDelegation(f.ctx, operator, valAddr)
			require.NoError(t, err)
			require.Len(t, unbonding.Entries, 1)
			require.Equal(t, tc.stake, unbonding.Entries[0].Balance.Int64())

			f.ctx = f.ctx.WithBlockTime(unbonding.Entries[0].CompletionTime.Add(time.Second))
			_, err = f.app.StakingKeeper.BlockValidatorUpdates(f.ctx)
			require.NoError(t, err)
			_, err = f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
			require.Error(t, err, "the registration ends with the unbonding period")
			require.True(t, f.app.BankKeeper.GetBalance(f.ctx, operator, denom).IsZero(), "a released bond never becomes transferable")
			require.Equal(t, tc.stake, supply.Sub(f.app.BankKeeper.GetSupply(f.ctx, denom).Amount).Int64(), "all of it is burned")

			// Its consensus key stays spent after the registration is gone.
			again := f.mint(6, 0x25)
			again.ConsensusPubkey = bytes.Repeat([]byte{0x24}, 32)
			require.ErrorContains(t, f.run(6, again), "belonged to a removed Validator")
			f.setHubVersion(fullStakeBurnHubVersion - 1)
			cached, _ := f.ctx.CacheContext()
			require.NoError(t, f.rt.executeMintBond(cached, *again, true), "the rule before the upgrade")
		})
	}
}

// Before the upgrade, and for a burn paired with a bridge cutover, the amount
// must still equal the bond unit.
func TestValidatorChangeBurnKeepsTheExactAmountElsewhere(t *testing.T) {
	const exact = "BurnBond validator tokens do not equal validator_bond_unit"
	f := newValidatorChangeFixture(t)
	f.fiveValidators("1999999")
	burn := f.burn(5, 0x24)

	f.setHubVersion(fullStakeBurnHubVersion - 1)
	require.ErrorContains(t, f.run(5, burn), exact)

	f.setHubVersion(fullStakeBurnHubVersion)
	cached, _ := f.ctx.CacheContext()
	require.EqualError(t, f.rt.executeBurnBond(cached, *burn, false), exact)
	require.Equal(t, 5, f.bonded())
	require.NoError(t, f.run(5, burn))
}

// The floors hold for a large stake: a set that cannot commit without the
// target keeps it.
func TestValidatorChangeBurnOfALargeStakeKeepsTwoThirdsOfThePower(t *testing.T) {
	f := newValidatorChangeFixture(t)
	f.fiveValidators("1000000000") // 1000 votes against 4
	require.ErrorContains(t, f.run(5, f.burn(5, 0x24)), "voting power 4 of 1004")
	require.Equal(t, 5, f.bonded())
}

// A double signer is slashed, jailed and tombstoned by x/evidence. It is out of
// the set, so it may leave even when only the minimum is left, and its
// consensus key stays spent.
func TestValidatorChangeBurnRetiresADoubleSigner(t *testing.T) {
	f := newValidatorChangeFixture(t)
	for i, seed := range []byte{0x21, 0x22} {
		require.NoError(t, f.run(uint64(i+1), f.mint(uint64(i+1), seed)))
	}
	require.Equal(t, 3, f.bonded())
	valAddr := sdk.ValAddress(f.operator(0x22))
	validator, err := f.app.StakingKeeper.GetValidator(f.ctx, valAddr)
	require.NoError(t, err)
	cons, err := validator.GetConsAddr()
	require.NoError(t, err)
	f.slash(0x22, "0.05")
	require.NoError(t, f.app.SlashingKeeper.Jail(f.ctx, cons))
	require.NoError(t, f.app.SlashingKeeper.Tombstone(f.ctx, cons))
	f.settle()
	require.Equal(t, 2, f.bonded())

	burn := f.burn(3, 0x22)
	f.setHubVersion(fullStakeBurnHubVersion - 1)
	require.Error(t, f.run(3, burn), "the rule before the upgrade")
	f.setHubVersion(fullStakeBurnHubVersion)
	require.NoError(t, f.run(3, burn))
	unbonding, err := f.app.StakingKeeper.GetUnbondingDelegation(f.ctx, f.operator(0x22), valAddr)
	require.NoError(t, err)
	require.Len(t, unbonding.Entries, 1)
	require.EqualValues(t, 950_000, unbonding.Entries[0].Balance.Int64())
	require.True(t, f.app.SlashingKeeper.IsTombstoned(f.ctx, cons))
	require.Error(t, f.run(3, burn), "a second burn finds nothing to release")
	require.ErrorContains(t, f.run(4, f.burn(4, 0x21)), "would leave 1 bonded validators", "an active validator is still held")
}
