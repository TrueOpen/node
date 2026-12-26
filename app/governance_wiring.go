package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	upgradekeeper "cosmossdk.io/x/upgrade/keeper"
	hlcorekeeper "github.com/bcp-innovations/hyperlane-cosmos/x/core/keeper"
	cryptokey "github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govkeeper "github.com/cosmos/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	govv1beta1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1beta1"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	slashingkeeper "github.com/cosmos/cosmos-sdk/x/slashing/keeper"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"

	appbridge "github.com/TrueOpen/node/app/bridge"
	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
)

// GovernanceBankKeeperBinding is what keeps x/gov's forfeited deposits out of
// bank.BurnCoins; see bindGuardedInterface for why the names are derived rather
// than written.
var GovernanceBankKeeperBinding = bindGuardedInterface[govtypes.BankKeeper, GovernedGovBankKeeper]()

// governanceReplayChecker keeps TreasurySpend retention tied to the
// authoritative x/gov proposal lifecycle. A proposal that is still accepting
// deposits or votes may still reach execution; every terminal status cannot.
type governanceReplayChecker struct {
	keeper *govkeeper.Keeper
}

func ProvideGovernanceActionReplayChecker(keeper *govkeeper.Keeper) hubkeeper.GovernanceActionReplayChecker {
	return governanceReplayChecker{keeper: keeper}
}

func (c governanceReplayChecker) IsGovernanceActionReExecutable(ctx context.Context, proposalID uint64, itemIndex uint32) (bool, error) {
	proposal, err := c.keeper.Proposals.Get(ctx, proposalID)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	messages, err := proposal.GetMsgs()
	if err != nil {
		return false, err
	}
	if uint64(itemIndex) >= uint64(len(messages)) {
		return false, fmt.Errorf("governance proposal %d has no item %d", proposalID, itemIndex)
	}
	// A MsgTreasurySpend item leaves a receipt at its own (proposal, index)
	// exactly as a typed TreasurySpend action does.
	if _, isMsgSpend := messages[itemIndex].(*hubtypes.MsgTreasurySpend); !isMsgSpend {
		content, _, err := unwrapGovernanceContent(messages[itemIndex])
		if err != nil {
			return false, err
		}
		spend, ok := content.(*hubtypes.ExecuteTreasurySpendV1)
		if !ok || spend.ProposalId != proposalID || spend.ItemIndex != itemIndex {
			return false, fmt.Errorf("governance proposal %d item %d is not its TreasurySpend action", proposalID, itemIndex)
		}
	}
	switch proposal.Status {
	case govv1.ProposalStatus_PROPOSAL_STATUS_PASSED,
		govv1.ProposalStatus_PROPOSAL_STATUS_REJECTED,
		govv1.ProposalStatus_PROPOSAL_STATUS_FAILED:
		return false, nil
	default:
		return true, nil
	}
}

// ExecutingGovernanceMsg finds the x/gov proposal item that is executing msg.
// x/gov's EndBlocker takes a passed proposal off ActiveProposalsQueue, runs
// its messages, and only then writes its final status, so while a message
// runs its proposal is the one proposal still in the voting period whose
// voting has ended and that is no longer queued. Proposals that end in the
// same block either already carry a final status or are still queued. Within
// that proposal msg must appear exactly once.
func (c governanceReplayChecker) ExecutingGovernanceMsg(ctx context.Context, msg sdk.Msg) (uint64, uint32, error) {
	if msg == nil {
		return 0, 0, fmt.Errorf("governance message is nil")
	}
	blockTime := sdk.UnwrapSDKContext(ctx).BlockTime()
	iter, err := c.keeper.VotingPeriodProposals.Iterate(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	ids, err := iter.Keys()
	if err != nil {
		return 0, 0, err
	}
	var (
		found      bool
		proposalID uint64
		proposal   govv1.Proposal
	)
	for _, id := range ids {
		candidate, err := c.keeper.Proposals.Get(ctx, id)
		if err != nil {
			return 0, 0, err
		}
		if candidate.Status != govv1.ProposalStatus_PROPOSAL_STATUS_VOTING_PERIOD ||
			candidate.VotingEndTime == nil || candidate.VotingEndTime.After(blockTime) {
			continue
		}
		queued, err := c.keeper.ActiveProposalsQueue.Has(ctx, collections.Join(*candidate.VotingEndTime, id))
		if err != nil {
			return 0, 0, err
		}
		if queued {
			continue
		}
		if found {
			return 0, 0, fmt.Errorf("more than one governance proposal is at its execution boundary")
		}
		found, proposalID, proposal = true, id, candidate
	}
	if !found {
		return 0, 0, fmt.Errorf("no governance proposal is executing")
	}
	messages, err := proposal.GetMsgs()
	if err != nil {
		return 0, 0, err
	}
	match := -1
	for index, message := range messages {
		if proto.Equal(message, msg) {
			if match >= 0 {
				return 0, 0, fmt.Errorf("proposal %d repeats the executing message", proposalID)
			}
			match = index
		}
	}
	if match < 0 {
		return 0, 0, fmt.Errorf("proposal %d does not contain the executing message", proposalID)
	}
	return proposalID, uint32(match), nil
}

var (
	_ hubkeeper.GovernanceActionReplayChecker = governanceReplayChecker{}
	_ hubkeeper.GovernanceMsgExecutionLocator = governanceReplayChecker{}
)

type governanceRuntime struct {
	gov      *govkeeper.Keeper
	hub      hubkeeper.Keeper
	task     taskkeeper.Keeper
	distr    distrkeeper.Keeper
	staking  *stakingkeeper.Keeper
	slashing slashingkeeper.Keeper
	bank     bankkeeper.Keeper
	bridge   appbridge.BridgeAdmin
	upgrade  *upgradekeeper.Keeper
}

func ProvideGovernanceContentRuntime(
	gov *govkeeper.Keeper,
	hub hubkeeper.Keeper,
	task taskkeeper.Keeper,
	distr distrkeeper.Keeper,
	staking *stakingkeeper.Keeper,
	slashing slashingkeeper.Keeper,
	bank bankkeeper.Keeper,
	core *hlcorekeeper.Keeper,
	upgrade *upgradekeeper.Keeper,
) hubkeeper.GovernanceContentRuntime {
	return &governanceRuntime{
		gov: gov, hub: hub.WithIsolatedOwnerChecker(task), task: task, distr: distr, staking: staking, slashing: slashing, bank: bank,
		bridge: appbridge.NewBridgeAdmin(core), upgrade: upgrade,
	}
}

func (r *governanceRuntime) ValidateSubmittedGovernanceProposal(ctx context.Context, proposalID uint64) error {
	proposal, err := r.gov.Proposals.Get(ctx, proposalID)
	if err != nil {
		return err
	}
	messages, err := proposal.GetMsgs()
	if err != nil {
		return err
	}
	type located struct {
		index   uint32
		content govv1beta1.Content
	}
	actions := make([]located, 0)
	spends := make([]*hubtypes.MsgTreasurySpend, 0)
	for index, message := range messages {
		if _, isSetWithdraw := message.(*distrtypes.MsgSetWithdrawAddress); isSetWithdraw {
			return fmt.Errorf("governance proposal %d item %d: MsgSetWithdrawAddress is not permitted in governance proposals", proposalID, index)
		}
		// A MsgTreasurySpend is located by value when it executes, so a
		// proposal may not carry two identical ones.
		if spend, isSpend := message.(*hubtypes.MsgTreasurySpend); isSpend {
			for _, earlier := range spends {
				if proto.Equal(earlier, spend) {
					return fmt.Errorf("governance proposal %d item %d repeats an identical MsgTreasurySpend", proposalID, index)
				}
			}
			spends = append(spends, spend)
			continue
		}
		content, trueopen, err := unwrapGovernanceContent(message)
		if err != nil {
			return fmt.Errorf("governance proposal %d item %d: %w", proposalID, index, err)
		}
		if !trueopen {
			continue
		}
		if governanceContentProposalID(content) != proposalID {
			return fmt.Errorf("TrueOpen governance content proposal_id does not match assigned proposal %d", proposalID)
		}
		if spend, ok := content.(*hubtypes.ExecuteTreasurySpendV1); ok && spend.ItemIndex != uint32(index) {
			return fmt.Errorf("TreasurySpend item_index %d does not match proposal item %d", spend.ItemIndex, index)
		}
		actions = append(actions, located{index: uint32(index), content: content})
	}
	if len(actions) == 0 {
		return nil
	}
	contents := make([]govv1beta1.Content, len(actions))
	for i, action := range actions {
		contents[i] = action.content
	}
	if standaloneValidatorChange(contents) {
		inForce, err := r.standaloneValidatorChangeInForce(ctx)
		if err != nil {
			return err
		}
		if inForce {
			hasBridge, err := r.chainHasBridge(ctx)
			if err != nil {
				return err
			}
			if !hasBridge {
				return requireOneValidatorChange(contents)
			}
		}
	}
	beginIndex := -1
	for _, action := range actions {
		if _, ok := action.content.(*hubtypes.BeginBridgeCutoverV1); ok {
			if beginIndex >= 0 {
				return fmt.Errorf("a governance proposal may contain only one BeginBridgeCutoverV1")
			}
			beginIndex = int(action.index)
		}
	}
	for _, action := range actions {
		switch action.content.(type) {
		case *hubtypes.MintBondV1, *hubtypes.BurnBondV1, *hubtypes.RotateBridgeSignerV1:
			if beginIndex < 0 || int(action.index) >= beginIndex {
				return fmt.Errorf("validator/signer changes must precede one paired BeginBridgeCutoverV1 in the same proposal")
			}
		}
	}
	return nil
}

func (r *governanceRuntime) HandleGovernanceContent(ctx sdk.Context, content govv1beta1.Content) error {
	if err := content.ValidateBasic(); err != nil {
		return err
	}
	proposalID := governanceContentProposalID(content)
	execution, found, err := r.acceptedExecutionContext(ctx, proposalID, content)
	if err != nil {
		return err
	}
	if !found {
		// x/gov preflights legacy content in a throwaway cache before assigning
		// the proposal ID. ValidateBasic is the complete read-only path.
		return nil
	}
	switch action := content.(type) {
	case *hubtypes.ExecuteTreasurySpendV1:
		_, err = r.hub.ExecuteTreasurySpendV1(ctx, execution, *action)
	case *hubtypes.ReplaceBuilderSetV1:
		_, err = r.hub.ExecuteReplaceBuilderSetV1(ctx, execution, *action)
	case *hubtypes.SetBridgeFreezeV1:
		err = r.hub.ExecuteSetBridgeFreezeV1(ctx, execution, *action)
	case *hubtypes.SetBridgeLimitV1:
		err = r.hub.ExecuteSetBridgeLimitV1(ctx, execution, *action)
	case *hubtypes.RotateBridgeSignerV1:
		err = r.hub.ExecuteRotateBridgeSignerV1(ctx, execution, *action)
	case *hubtypes.BeginBridgeCutoverV1:
		err = r.executeBeginBridgeCutover(ctx, execution, *action)
	case *hubtypes.ConfirmBridgeCutoverV1:
		err = r.hub.ExecuteConfirmBridgeCutoverV1(ctx, execution, *action)
	case *hubtypes.MintBondV1:
		var standalone bool
		if standalone, err = r.checkStandaloneValidatorChange(ctx, proposalID); err == nil {
			err = r.executeMintBond(ctx, *action, standalone)
		}
	case *hubtypes.BurnBondV1:
		var standalone bool
		if standalone, err = r.checkStandaloneValidatorChange(ctx, proposalID); err == nil {
			err = r.executeBurnBond(ctx, *action, standalone)
		}
	default:
		return fmt.Errorf("unsupported TrueOpen governance content %T", content)
	}
	return err
}

func (r *governanceRuntime) acceptedExecutionContext(
	ctx sdk.Context,
	proposalID uint64,
	content govv1beta1.Content,
) (hubkeeper.AcceptedGovernanceActionContext, bool, error) {
	proposal, err := r.gov.Proposals.Get(ctx, proposalID)
	if errors.Is(err, collections.ErrNotFound) {
		return hubkeeper.AcceptedGovernanceActionContext{}, false, nil
	}
	if err != nil {
		return hubkeeper.AcceptedGovernanceActionContext{}, false, err
	}
	if proposal.Status != govv1.ProposalStatus_PROPOSAL_STATUS_VOTING_PERIOD ||
		proposal.VotingEndTime == nil || proposal.VotingEndTime.After(ctx.BlockTime()) {
		return hubkeeper.AcceptedGovernanceActionContext{}, false,
			fmt.Errorf("proposal %d is not at its accepted execution boundary", proposalID)
	}
	queued, err := r.gov.ActiveProposalsQueue.Has(ctx, collections.Join(*proposal.VotingEndTime, proposalID))
	if err != nil {
		return hubkeeper.AcceptedGovernanceActionContext{}, false, err
	}
	if queued {
		return hubkeeper.AcceptedGovernanceActionContext{}, false,
			fmt.Errorf("proposal %d has not entered accepted execution", proposalID)
	}
	messages, err := proposal.GetMsgs()
	if err != nil {
		return hubkeeper.AcceptedGovernanceActionContext{}, false, err
	}
	match := -1
	executingMessage, ok := content.(proto.Message)
	if !ok {
		return hubkeeper.AcceptedGovernanceActionContext{}, false,
			fmt.Errorf("TrueOpen governance content %T is not protobuf", content)
	}
	for index, message := range messages {
		candidate, trueopen, err := unwrapGovernanceContent(message)
		if err != nil {
			return hubkeeper.AcceptedGovernanceActionContext{}, false, err
		}
		candidateMessage, protobuf := candidate.(proto.Message)
		if trueopen && protobuf && proto.Equal(candidateMessage, executingMessage) {
			if match >= 0 {
				return hubkeeper.AcceptedGovernanceActionContext{}, false,
					fmt.Errorf("proposal %d repeats one TrueOpen governance action", proposalID)
			}
			match = index
		}
	}
	if match < 0 {
		return hubkeeper.AcceptedGovernanceActionContext{}, false,
			fmt.Errorf("proposal %d does not contain the executing TrueOpen action", proposalID)
	}
	return hubkeeper.AcceptedGovernanceActionContext{
		AuthorityAddress: r.gov.GetAuthority(),
		ProposalID:       proposalID,
		ItemIndex:        uint32(match),
		Accepted:         true,
	}, true, nil
}

func (r *governanceRuntime) executeBeginBridgeCutover(
	ctx sdk.Context,
	execution hubkeeper.AcceptedGovernanceActionContext,
	action hubtypes.BeginBridgeCutoverV1,
) error {
	route, err := r.hub.BridgeRoute.Get(ctx)
	if err != nil {
		return err
	}
	ismID, err := r.bridge.CreateMessageIDMultisigISM(
		ctx, execution.AuthorityAddress, action.NextSignerSet, action.NextThreshold,
	)
	if err != nil {
		return err
	}
	if err := r.bridge.SetMailboxDefaultISM(
		ctx, execution.AuthorityAddress, route.LocalMailboxId, ismID,
	); err != nil {
		return err
	}
	return r.hub.ExecuteBeginBridgeCutoverV1(ctx, execution, action, ismID)
}

func (r *governanceRuntime) executeMintBond(ctx sdk.Context, action hubtypes.MintBondV1, standalone bool) error {
	if _, err := hubtypes.MintBondActionDigest(ctx.ChainID(), action); err != nil {
		return err
	}
	target, err := sdk.AccAddressFromBech32(action.TargetOperator)
	if err != nil || target.String() != action.TargetOperator {
		return fmt.Errorf("MintBond target_operator is not canonical")
	}
	if restricted, err := r.task.IsIsolatedOwnerAccount(ctx, target); err != nil {
		return err
	} else if restricted {
		return fmt.Errorf("MintBond target_operator %s is a restricted isolated session owner account", action.TargetOperator)
	}
	if restricted, err := r.task.IsIsolatedOwnerAccount(ctx, sdk.AccAddress(action.BridgeSignerAddressRaw20)); err != nil {
		return err
	} else if restricted {
		return fmt.Errorf("MintBond bridge_signer_address_raw20 is a restricted isolated session owner account")
	}
	valAddr := sdk.ValAddress(target)
	if existing, err := r.staking.GetValidator(ctx, valAddr); err == nil {
		signer, signerErr := r.hub.GetValidatorBridgeSigner(ctx, action.TargetOperator)
		pubkey, pubkeyErr := existing.ConsPubKey()
		if signerErr == nil && pubkeyErr == nil &&
			bytes.Equal(pubkey.Bytes(), action.ConsensusPubkey) &&
			bytes.Equal(signer.BridgeSignerAddressRaw20, action.BridgeSignerAddressRaw20) &&
			bytes.Equal(signer.PopSignature, action.BridgeSignerPopSignature) &&
			signer.KeyVersion == 1 {
			return nil
		}
		return fmt.Errorf("MintBond target already has a conflicting Validator registration")
	}
	if _, err := r.hub.GetValidatorBridgeSigner(ctx, action.TargetOperator); err == nil {
		return fmt.Errorf("MintBond target already has a bridge signer")
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := r.requireUnusedBridgeSigner(ctx, action.BridgeSignerAddressRaw20); err != nil {
		return err
	}
	if err := hubtypes.VerifyBridgeSignerPoP(
		ctx.ChainID(), action.TargetOperator, action.BridgeSignerAddressRaw20,
		action.BridgeSignerPopSignature, 1,
	); err != nil {
		return err
	}
	params, err := r.hub.Params.Get(ctx)
	if err != nil {
		return err
	}
	bondUnit, err := strconv.ParseUint(params.Phase0.ValidatorBondUnit, 10, 64)
	if err != nil || bondUnit == 0 || strconv.FormatUint(bondUnit, 10) != params.Phase0.ValidatorBondUnit {
		return fmt.Errorf("validator_bond_unit is invalid")
	}
	stakingDenom, err := r.staking.BondDenom(ctx)
	if err != nil {
		return err
	}
	if params.Phase0.ConsensusBondDenom != stakingDenom {
		return fmt.Errorf("consensus bond denom %q does not match x/staking denom %q", params.Phase0.ConsensusBondDenom, stakingDenom)
	}
	if balance := r.bank.GetBalance(ctx, target, params.Phase0.ConsensusBondDenom); !balance.Amount.IsZero() {
		return fmt.Errorf("MintBond target already holds transferable consensus bond")
	}
	pubkey := &cryptokey.PubKey{Key: append([]byte(nil), action.ConsensusPubkey...)}
	if _, err := r.staking.GetValidatorByConsAddr(ctx, sdk.GetConsAddress(pubkey)); err == nil {
		return fmt.Errorf("MintBond consensus_pubkey is already registered")
	}
	minCommission, err := r.staking.MinCommissionRate(ctx)
	if err != nil {
		return err
	}
	coin := sdk.NewCoin(params.Phase0.ConsensusBondDenom, sdkmath.NewIntFromUint64(bondUnit))
	create, err := stakingtypes.NewMsgCreateValidator(
		valAddr.String(),
		pubkey,
		coin,
		stakingtypes.NewDescription(action.TargetOperator, "", "", "", ""),
		stakingtypes.NewCommissionRates(minCommission, sdkmath.LegacyOneDec(), sdkmath.LegacyZeroDec()),
		sdkmath.NewIntFromUint64(bondUnit),
	)
	if err != nil {
		return err
	}
	if err := r.bank.MintCoins(ctx, minttypes.ModuleName, sdk.NewCoins(coin)); err != nil {
		return err
	}
	if err := r.bank.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, target, sdk.NewCoins(coin)); err != nil {
		return err
	}
	if _, err := stakingkeeper.NewMsgServerImpl(r.staking).CreateValidator(ctx, create); err != nil {
		return err
	}
	if standalone {
		// The signer table belongs to the bridge: genesis refuses signer rows
		// without a bridge section, so a stored row would make this chain's
		// own export unimportable. The PoP above was still verified. Whatever
		// installs a bridge later must bring the signers of every Validator,
		// as it must for the genesis Validators.
		return nil
	}
	height, err := positiveGovernanceHeight(ctx)
	if err != nil {
		return err
	}
	return r.hub.StoreValidatorBridgeSigner(ctx, hubtypes.ValidatorBridgeSignerState{
		OperatorAddress:          action.TargetOperator,
		BridgeSignerAddressRaw20: append([]byte(nil), action.BridgeSignerAddressRaw20...),
		KeyVersion:               1,
		PopSignature:             append([]byte(nil), action.BridgeSignerPopSignature...),
		RegisteredHeight:         height,
	})
}

func (r *governanceRuntime) executeBurnBond(ctx sdk.Context, action hubtypes.BurnBondV1, standalone bool) error {
	if _, err := hubtypes.BurnBondActionDigest(ctx.ChainID(), action); err != nil {
		return err
	}
	target, err := sdk.AccAddressFromBech32(action.TargetOperator)
	if err != nil || target.String() != action.TargetOperator {
		return fmt.Errorf("BurnBond target_operator is not canonical")
	}
	valAddr := sdk.ValAddress(target)
	validator, err := r.staking.GetValidator(ctx, valAddr)
	if err != nil {
		return fmt.Errorf("BurnBond target has no Validator registration: %w", err)
	}
	params, err := r.hub.Params.Get(ctx)
	if err != nil {
		return err
	}
	bondUnit, err := strconv.ParseUint(params.Phase0.ValidatorBondUnit, 10, 64)
	if err != nil || bondUnit == 0 {
		return fmt.Errorf("validator_bond_unit is invalid")
	}
	delegations, err := r.staking.GetValidatorDelegations(ctx, valAddr)
	if err != nil {
		return err
	}
	if len(delegations) != 1 || delegations[0].DelegatorAddress != action.TargetOperator {
		return fmt.Errorf("BurnBond requires exactly the target's full self-delegation")
	}
	if !validator.Tokens.Equal(sdkmath.NewIntFromUint64(bondUnit)) {
		return fmt.Errorf("BurnBond validator tokens do not equal validator_bond_unit")
	}
	consAddr, err := validator.GetConsAddr()
	if err != nil {
		return err
	}
	if r.slashing.IsTombstoned(ctx, sdk.ConsAddress(consAddr)) {
		if _, signerErr := r.hub.GetValidatorBridgeSigner(ctx, action.TargetOperator); !errors.Is(signerErr, collections.ErrNotFound) {
			return fmt.Errorf("BurnBond replay retains a bridge signer")
		}
		if _, unbondErr := r.staking.GetUnbondingDelegation(ctx, target, valAddr); unbondErr != nil {
			return fmt.Errorf("BurnBond replay has no pending full unbond: %w", unbondErr)
		}
		return nil
	}
	if standalone {
		if err := r.requireQuorumWithout(ctx, validator.OperatorAddress); err != nil {
			return err
		}
	}
	if err := r.slashing.Tombstone(ctx, sdk.ConsAddress(consAddr)); err != nil {
		return err
	}
	// If the validator's distribution withdraw address was ever pointed at a
	// restricted isolated owner account, remove the custom withdraw-address
	// override directly (independent of x/distribution's WithdrawAddrEnabled
	// user parameter) so staking.Undelegate reward payout reverts to the
	// validator's own operator address and cannot be blocked.
	if withdrawAddr, err := r.distr.GetDelegatorWithdrawAddr(ctx, target); err != nil {
		return err
	} else if restricted, err := r.task.IsIsolatedOwnerAccount(ctx, withdrawAddr); err != nil {
		return err
	} else if restricted {
		if err := r.distr.DeleteDelegatorWithdrawAddr(ctx, target, withdrawAddr); err != nil {
			return err
		}
	}
	coin := sdk.NewCoin(params.Phase0.ConsensusBondDenom, sdkmath.NewIntFromUint64(bondUnit))
	if _, err := stakingkeeper.NewMsgServerImpl(r.staking).Undelegate(ctx, &stakingtypes.MsgUndelegate{
		DelegatorAddress: action.TargetOperator,
		ValidatorAddress: valAddr.String(),
		Amount:           coin,
	}); err != nil {
		return err
	}
	return r.hub.ValidatorBridgeSigner.Remove(ctx, action.TargetOperator)
}

// bridgelessValidatorChangeHubVersion is the hub module version from which a
// chain without a bridge may change its Validator set without a cutover. The
// version is written at the upgrade height, and by InitChain on a fresh chain,
// so both binaries agree on every block before it.
const bridgelessValidatorChangeHubVersion = 8

// minValidatorsAfterStandaloneBurn is the smallest set a standalone BurnBondV1
// may leave behind.
const minValidatorsAfterStandaloneBurn = 3

// standaloneValidatorChange reports whether the TrueOpen actions of a proposal
// contain a MintBondV1 or BurnBondV1 and no BeginBridgeCutoverV1.
func standaloneValidatorChange(contents []govv1beta1.Content) bool {
	change := false
	for _, content := range contents {
		switch content.(type) {
		case *hubtypes.BeginBridgeCutoverV1:
			return false
		case *hubtypes.MintBondV1, *hubtypes.BurnBondV1:
			change = true
		}
	}
	return change
}

// requireOneValidatorChange holds a standalone proposal to one Validator, and
// keeps a bridge signer rotation out of it: that one always needs a cutover.
func requireOneValidatorChange(contents []govv1beta1.Content) error {
	changes := 0
	for _, content := range contents {
		switch content.(type) {
		case *hubtypes.MintBondV1, *hubtypes.BurnBondV1:
			changes++
		case *hubtypes.RotateBridgeSignerV1:
			return fmt.Errorf("RotateBridgeSignerV1 must precede one paired BeginBridgeCutoverV1 in the same proposal")
		}
	}
	if changes != 1 {
		return fmt.Errorf("a proposal without a bridge cutover may change one validator, got %d", changes)
	}
	return nil
}

// standaloneValidatorChangeInForce reports whether this chain has passed the
// upgrade that brings the rule. The submission hook runs inside the proposer's
// transaction, and GasUsed is part of the block results hash, so this read must
// not be charged: before the upgrade the binary being replaced does not make it.
func (r *governanceRuntime) standaloneValidatorChangeInForce(ctx context.Context) (bool, error) {
	unmetered := sdk.UnwrapSDKContext(ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
	versions, err := r.upgrade.GetModuleVersionMap(unmetered)
	if err != nil {
		return false, fmt.Errorf("module versions are unavailable: %w", err)
	}
	return versions[hubtypes.ModuleName] >= bridgelessValidatorChangeHubVersion, nil
}

// chainHasBridge reads the row BridgeStatus reads.
func (r *governanceRuntime) chainHasBridge(ctx context.Context) (bool, error) {
	if _, err := r.hub.BridgeRoute.Get(ctx); errors.Is(err, collections.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}

// checkStandaloneValidatorChange repeats the submission check when the action
// runs. A bridge that appeared in between refuses the change. Before the
// upgrade it does nothing, as the binary it replaces.
func (r *governanceRuntime) checkStandaloneValidatorChange(ctx sdk.Context, proposalID uint64) (bool, error) {
	inForce, err := r.standaloneValidatorChangeInForce(ctx)
	if err != nil || !inForce {
		return false, err
	}
	proposal, err := r.gov.Proposals.Get(ctx, proposalID)
	if err != nil {
		return false, err
	}
	messages, err := proposal.GetMsgs()
	if err != nil {
		return false, err
	}
	contents := make([]govv1beta1.Content, 0, len(messages))
	for _, message := range messages {
		content, trueopen, err := unwrapGovernanceContent(message)
		if err != nil {
			return false, err
		}
		if trueopen {
			contents = append(contents, content)
		}
	}
	if !standaloneValidatorChange(contents) {
		return false, nil
	}
	hasBridge, err := r.chainHasBridge(ctx)
	if err != nil {
		return false, err
	}
	if hasBridge {
		return false, fmt.Errorf("validator changes without a bridge cutover need a chain without a bridge")
	}
	return true, requireOneValidatorChange(contents)
}

// requireQuorumWithout refuses a removal that leaves fewer than
// minValidatorsAfterStandaloneBurn bonded Validators, or whose remaining power
// is not above two thirds of the current total: the set in force until the
// removal reaches CometBFT must be able to commit without the target.
//
// That holds only while staking and CometBFT agree on the set, so a removal
// also waits for the previous change to come into force.
func (r *governanceRuntime) requireQuorumWithout(ctx sdk.Context, operator string) error {
	if err := r.requireSettledValidatorSet(ctx); err != nil {
		return err
	}
	validators, err := r.staking.GetLastValidators(ctx)
	if err != nil {
		return err
	}
	reduction := r.staking.PowerReduction(ctx)
	count, remaining, total := 0, sdkmath.ZeroInt(), sdkmath.ZeroInt()
	for _, validator := range validators {
		power := sdkmath.NewInt(validator.GetConsensusPower(reduction))
		total = total.Add(power)
		if validator.OperatorAddress != operator {
			count++
			remaining = remaining.Add(power)
		}
	}
	if count < minValidatorsAfterStandaloneBurn {
		return fmt.Errorf("BurnBond would leave %d bonded validators, need at least %d", count, minValidatorsAfterStandaloneBurn)
	}
	if !remaining.MulRaw(3).GT(total.MulRaw(2)) {
		return fmt.Errorf("BurnBond would leave voting power %s of %s, need more than two thirds", remaining, total)
	}
	return nil
}

// requireSettledValidatorSet refuses while a Validator change is on its way to
// CometBFT. x/gov runs before x/staking in EndBlock and CometBFT applies the
// updates of block H at H+2, so at H both a change made earlier in this block
// and one made in H-1 are still pending. The first shows as a difference
// between the power index and the set x/staking last sent; the second as a
// difference between the sets x/staking recorded at the start of H-1 and of H.
func (r *governanceRuntime) requireSettledValidatorSet(ctx sdk.Context) error {
	reduction := r.staking.PowerReduction(ctx)
	sent := map[string]int64{}
	if err := r.staking.IterateLastValidatorPowers(ctx, func(operator sdk.ValAddress, power int64) bool {
		sent[operator.String()] = power
		return false
	}); err != nil {
		return err
	}
	next := map[string]int64{}
	iterator, err := r.staking.ValidatorsPowerStoreIterator(ctx)
	if err != nil {
		return err
	}
	defer iterator.Close()
	maxValidators, err := r.staking.MaxValidators(ctx)
	if err != nil {
		return err
	}
	for ; iterator.Valid() && len(next) < int(maxValidators); iterator.Next() {
		validator, err := r.staking.GetValidator(ctx, sdk.ValAddress(iterator.Value()))
		if err != nil {
			return err
		}
		power := validator.PotentialConsensusPower(reduction)
		if power == 0 {
			break
		}
		next[validator.OperatorAddress] = power
	}
	if !maps.Equal(sent, next) {
		return fmt.Errorf("BurnBond must wait: another validator change was made in this block")
	}
	var recorded [2]map[string]int64
	for i := range recorded {
		height := ctx.BlockHeight() - int64(i)
		info, err := r.staking.GetHistoricalInfo(ctx, height)
		if err != nil {
			return fmt.Errorf("validator set at height %d: %w", height, err)
		}
		recorded[i] = map[string]int64{}
		for _, validator := range info.Valset {
			recorded[i][validator.OperatorAddress] = validator.PotentialConsensusPower(reduction)
		}
	}
	if !maps.Equal(recorded[0], recorded[1]) {
		return fmt.Errorf("BurnBond must wait: a validator change of the previous block is not in force yet")
	}
	return nil
}

func (r *governanceRuntime) requireUnusedBridgeSigner(ctx context.Context, signer []byte) error {
	rows, err := r.hub.ValidatorBridgeSigner.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer rows.Close()
	for ; rows.Valid(); rows.Next() {
		operator, err := rows.Key()
		if err != nil {
			return err
		}
		row, err := rows.Value()
		if err != nil {
			return err
		}
		if bytes.Equal(row.BridgeSignerAddressRaw20, signer) {
			return fmt.Errorf("bridge signer is already registered to %s", operator)
		}
	}
	return nil
}

func positiveGovernanceHeight(ctx sdk.Context) (uint64, error) {
	if ctx.BlockHeight() <= 0 {
		return 0, fmt.Errorf("governance action requires a positive block height")
	}
	return uint64(ctx.BlockHeight()), nil
}

func unwrapGovernanceContent(message sdk.Msg) (govv1beta1.Content, bool, error) {
	legacy, ok := message.(*govv1.MsgExecLegacyContent)
	if !ok {
		return nil, false, nil
	}
	content, err := govv1.LegacyContentFromMessage(legacy)
	if err != nil {
		return nil, false, err
	}
	switch content.(type) {
	case *hubtypes.ExecuteTreasurySpendV1, *hubtypes.MintBondV1, *hubtypes.BurnBondV1,
		*hubtypes.ReplaceBuilderSetV1, *hubtypes.RotateBridgeSignerV1,
		*hubtypes.BeginBridgeCutoverV1, *hubtypes.ConfirmBridgeCutoverV1,
		*hubtypes.SetBridgeFreezeV1, *hubtypes.SetBridgeLimitV1:
		return content, true, nil
	default:
		return content, false, nil
	}
}

func governanceContentProposalID(content govv1beta1.Content) uint64 {
	if action, ok := content.(interface{ GetProposalId() uint64 }); ok {
		return action.GetProposalId()
	}
	return 0
}

var _ hubkeeper.GovernanceContentRuntime = (*governanceRuntime)(nil)
