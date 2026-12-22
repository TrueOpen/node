package cmd

// Fee rule 4 on the V1 chain: one application built by nodeapp.New whose
// genesis selects fee rule 4 with the recommended split and a model royalty.
// A sampled and an unsampled task settle; every party's share is read from
// the settlement and from the balances it moved; the Validator share reaches
// the validator through x/distribution; the Builder, the royalty payee and the
// Worker claim; a governance fee change waits out its notice; a governance
// treasury spend pays out with its memo and is counted under the treasury
// spend caps with a receipt, like a typed treasury spend.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

const (
	v4cRoyaltyBps = uint32(1_000)
	v4cNotice     = uint64(30)
)

func init() {
	v1Signers["/hub.v1.MsgClaimEarnings"] = func(m sdk.Msg) string { return m.(*hubtypes.MsgClaimEarnings).SignerAddress }
	v1Signers["/hub.v1.MsgTreasurySpend"] = func(m sdk.Msg) string { return m.(*hubtypes.MsgTreasurySpend).Authority }
	v1Signers["/cosmos.distribution.v1beta1.MsgWithdrawDelegatorReward"] = func(m sdk.Msg) string {
		return m.(*distrtypes.MsgWithdrawDelegatorReward).DelegatorAddress
	}
	v1Signers["/task.v1.MsgRecordBuilderTee"] = func(m sdk.Msg) string { return m.(*tasktypes.MsgRecordBuilderTee).BuilderAddress }
}

func v4cAmount(t *testing.T, amount shared.Amount) uint64 {
	t.Helper()
	value, err := shared.ParseAmount(amount)
	require.NoError(t, err)
	return value
}

// v4cShares checks a settled fee rule 4 task against the split of its gross
// and returns the split.
func (c *v1Chain) v4cShares(task *v1Task, treasuryBps uint32) tasktypes.FeeRuleV4SplitV1 {
	t := c.t
	t.Helper()
	settlement, settled := c.settlement(task.realTask)
	require.True(t, settled)
	require.Equal(t, tasktypes.TaskFeeRuleVersionV4, settlement.FeeRuleVersion)
	gross := settlement.GeneratedTokenCount * (v1cPriceBid / 1_000_000)
	split, err := tasktypes.FeeRuleV4Split(gross, treasuryBps, tasktypes.RecommendedBuilderBpsV4, tasktypes.RecommendedValidatorBpsV4,
		v4cRoyaltyBps, tasktypes.RecommendedVerifyShareBpsV4)
	require.NoError(t, err)
	require.Equal(t, treasuryBps, settlement.TreasuryBps)
	require.Equal(t, split.Treasury, v4cAmount(t, settlement.TreasuryFee))
	require.Equal(t, split.Builder, v4cAmount(t, settlement.RoutingFee))
	require.Equal(t, split.Validator, v4cAmount(t, settlement.ValidatorFee))
	require.Equal(t, split.Royalty, v4cAmount(t, settlement.ModelRevenue))
	require.Equal(t, split.Verify, v4cAmount(t, settlement.UnpaidSeatTotal), "a V1 task pays its verify share into the audit pool")
	require.Equal(t, split.Compute-split.Verify, v4cAmount(t, settlement.WorkerNet))
	require.Equal(t, split.Treasury+split.Verify, v4cAmount(t, settlement.MaintenanceFee))
	require.Equal(t, c.builders[0], settlement.RoutingFeePayee, "the recording Builder")
	sum := v4cAmount(t, settlement.TreasuryFee) + v4cAmount(t, settlement.RoutingFee) + v4cAmount(t, settlement.ValidatorFee) +
		v4cAmount(t, settlement.ModelRevenue) + v4cAmount(t, settlement.UnpaidSeatTotal) + v4cAmount(t, settlement.WorkerNet)
	require.Equal(t, gross, sum, "the shares add up to what the user pays")
	t.Logf("task %x: T=%d treasury=%d builder=%d validator=%d royalty=%d verify(pool)=%d worker=%d refund=%d",
		task.id[:4], gross, split.Treasury, split.Builder, split.Validator, split.Royalty, split.Verify,
		v4cAmount(t, settlement.WorkerNet), v4cAmount(t, settlement.RefundAmount))
	return split
}

// v4cReceiptAndConclude submits the task's receipt and, when the draw
// samples it, has its panel vote PASS, until the task settles.
func (c *v1Chain) v4cReceiptAndConclude(task *v1Task) {
	c.t.Helper()
	c.receipt(task)
	if c.drawn(task).Sampled {
		c.runUntil(10, "the panel", func() bool { return c.hasPanel(task) })
		c.attest(task)
		c.votePanel(task, c.allVotes(task, v1PassVote()))
		c.runUntil(20, "the conclusion", func() bool { return c.concluded(task) })
	}
	c.runUntil(5, "the settlement", func() bool { _, settled := c.settlement(task.realTask); return settled })
}

func (c *v1Chain) v4cClaim(address string) uint64 {
	c.t.Helper()
	before := c.balance(address)
	var response hubtypes.MsgClaimEarningsResponse
	c.mustExec(&hubtypes.MsgClaimEarnings{ClaimClass: hubtypes.ClaimClassV1_CLAIM_CLASS_V1_ALL, SignerAddress: address}, &response)
	claimed := v4cAmount(c.t, response.ClaimedAmount)
	require.Equal(c.t, before+claimed, c.balance(address), "the claim pays the account")
	return claimed
}

func (c *v1Chain) v4cValidatorRewards() sdk.DecCoins {
	c.t.Helper()
	validators, err := c.app.StakingKeeper.GetAllValidators(c.ctx())
	require.NoError(c.t, err)
	require.Len(c.t, validators, 1)
	operator, err := sdk.ValAddressFromBech32(validators[0].OperatorAddress)
	require.NoError(c.t, err)
	rewards, err := c.app.DistrKeeper.GetValidatorOutstandingRewardsCoins(c.ctx(), operator)
	require.NoError(c.t, err)
	return rewards
}

func TestV1ChainFeeRuleV4(t *testing.T) {
	royaltyPayee := newV1cUser(7).address
	c, err := bootV1ChainSeeded(t, func(_ *v1Chain, seed *genesisSeed) {
		seed.Models[0].Profile.PricingProfile.RoyaltyBps = v4cRoyaltyBps
		seed.Models[0].Profile.PricingProfile.RoyaltyPayee = royaltyPayee
	}, func(task *tasktypes.GenesisState, _ *hubtypes.GenesisState) {
		task.Params = task.Params.WithFeeRuleV4()
		task.Params.Fee.FeeChangeNoticeBlocks = v4cNotice
	})
	require.NoError(t, err)
	// Report the validator's commit votes, as CometBFT does, so x/distribution
	// pays the collected fees to it.
	// The harness genesis gives the validator no signing info; x/slashing
	// needs one to process its votes.
	consensus := sdk.ConsAddress(c.proposer)
	require.NoError(t, c.deliver(func(ctx sdk.Context) error {
		return c.app.SlashingKeeper.SetValidatorSigningInfo(ctx, consensus,
			slashingtypes.NewValidatorSigningInfo(consensus, c.height, 0, time.Unix(0, 0).UTC(), false, 0))
	}))
	c.advance(1)
	c.commitVotePower = 1
	params, err := c.app.TaskKeeper.Params.Get(c.ctx())
	require.NoError(t, err)
	require.Equal(t, tasktypes.TaskFeeRuleVersionV4, params.Fee.FeeRuleVersion)
	require.True(t, params.Verification.V1ProtocolEnabled)

	c.run(1)
	c.register()
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	session := c.openSessionFor(c.users[0])
	c.run(1)
	c.requireConserved(session)

	// Without an active on-chain hardware attestation verifier, non-NONE Builder
	// TEE declarations are rejected while NONE succeeds; once a verifier is
	// configured on TaskKeeper, verified hardware declarations are stored.
	attestation := bytes.Repeat([]byte{0x5e}, 1_024)
	_, err = c.exec(&tasktypes.MsgRecordBuilderTee{BuilderAddress: c.builders[0], TeeType: tasktypes.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, TeeAttestation: attestation})
	require.ErrorContains(t, err, "on-chain hardware attestation verification is not active")
	c.mustExec(&tasktypes.MsgRecordBuilderTee{BuilderAddress: c.builders[0], TeeType: tasktypes.TeeTypeV1_TEE_TYPE_V1_NONE}, nil)
	c.app.TaskKeeper.SetBuilderTeeVerifier(func(_ context.Context, _ string, _ tasktypes.TeeTypeV1, _ []byte) error {
		return nil
	})
	defer c.app.TaskKeeper.SetBuilderTeeVerifier(nil)
	c.mustExec(&tasktypes.MsgRecordBuilderTee{BuilderAddress: c.builders[0], TeeType: tasktypes.TeeTypeV1_TEE_TYPE_V1_INTEL_TDX, TeeAttestation: attestation}, nil)
	tee, err := c.app.TaskKeeper.FeeV4.BuilderTee.Get(c.ctx(), []byte(sdk.MustAccAddressFromBech32(c.builders[0])))
	require.NoError(t, err)
	digest := sha256.Sum256(attestation)
	require.Equal(t, digest[:], tee.TeeAttestationHash)

	treasuryBefore := c.moduleBalance(hubtypes.TreasuryModuleName)
	distributionBefore := c.moduleBalance(distrtypes.ModuleName)
	builderBefore, royaltyBefore := c.earned(c.builders[0]), c.earned(royaltyPayee)

	// ---- 1. sampled task (first order of the Worker's period), PASS ----
	sampled := c.dispatchTask(c.users[0], session, c.workers[0])
	budget, err := c.app.TaskKeeper.TaskBudget.Get(c.ctx(), sampled.key)
	require.NoError(t, err)
	require.Equal(t, tasktypes.RecommendedTreasuryBpsV4, budget.TreasuryBpsSnapshot, "admission snapshots the rates in force")
	require.Equal(t, v4cRoyaltyBps, budget.ModelRevenueBpsSnapshot)
	require.Equal(t, royaltyPayee, budget.ModelRevenuePayee)
	c.run(1)
	c.receipt(sampled)
	require.True(t, c.drawn(sampled).Sampled)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(sampled) })
	panel := c.panel(sampled)
	c.attest(sampled)
	c.votePanel(sampled, map[string]v1Vote{panel.PrimaryVerifiers[0]: v1PassVote(), panel.PrimaryVerifiers[1]: v1PassVote(), panel.PrimaryVerifiers[2]: v1PassVote()})
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(sampled) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(sampled).Conclusion)
	first := c.v4cShares(sampled, tasktypes.RecommendedTreasuryBpsV4)
	c.run(2)
	c.requireConserved(session)

	// ---- 2. unsampled task, settles in its draw block ----
	unsampled := c.dispatchTask(c.users[0], session, c.workers[0])
	c.run(1)
	c.receipt(unsampled)
	require.False(t, c.drawn(unsampled).Sampled)
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS, c.meta(unsampled).Conclusion)
	second := c.v4cShares(unsampled, tasktypes.RecommendedTreasuryBpsV4)
	c.run(2)
	c.requireConserved(session)

	treasuryIn := c.moduleBalance(hubtypes.TreasuryModuleName) - treasuryBefore
	t.Logf("treasury %d -> %d (+%d)", treasuryBefore, c.moduleBalance(hubtypes.TreasuryModuleName), treasuryIn)
	require.Equal(t, first.Treasury+second.Treasury, treasuryIn, "the treasury share reaches hub_treasury")
	require.Equal(t, first.Builder+second.Builder, c.earned(c.builders[0])-builderBefore, "the Builder share is claimable")
	require.Equal(t, first.Royalty+second.Royalty, c.earned(royaltyPayee)-royaltyBefore, "the royalty is claimable by its payee")

	// The Validator share goes to fee_collector and x/distribution hands it to
	// the validator (less the community tax) at the next block's BeginBlock.
	require.Zero(t, c.moduleBalance(authtypes.FeeCollectorName), "fee_collector is emptied every block")
	distributed := c.moduleBalance(distrtypes.ModuleName) - distributionBefore
	rewards := c.v4cValidatorRewards()
	feePool, err := c.app.DistrKeeper.FeePool.Get(c.ctx())
	require.NoError(t, err)
	t.Logf("x/distribution received %d %s; validator outstanding rewards %s; community pool %s",
		distributed, realDenom, rewards, feePool.CommunityPool)
	require.Equal(t, first.Validator+second.Validator, distributed, "the Validator share reached x/distribution")
	booked := rewards.AmountOf(realDenom).Add(feePool.CommunityPool.AmountOf(realDenom))
	require.Equal(t, int64(distributed), booked.TruncateInt64(), "x/distribution booked all of it")
	require.True(t, rewards.AmountOf(realDenom).IsPositive(), "the validator holds the Validator share as rewards")
	delegations, err := c.app.StakingKeeper.GetAllDelegations(c.ctx())
	require.NoError(t, err)
	require.NotEmpty(t, delegations)
	delegatorBefore := c.balance(delegations[0].DelegatorAddress)
	c.mustExec(&distrtypes.MsgWithdrawDelegatorReward{DelegatorAddress: delegations[0].DelegatorAddress, ValidatorAddress: delegations[0].ValidatorAddress}, nil)
	withdrawn := c.balance(delegations[0].DelegatorAddress) - delegatorBefore
	t.Logf("the validator's delegator withdrew %d %s of rewards", withdrawn, realDenom)
	require.Positive(t, withdrawn, "the Validator share reaches the validator's delegator")

	// ---- 3. claims ----
	builderClaim := c.v4cClaim(c.builders[0])
	royaltyClaim := c.v4cClaim(royaltyPayee)
	t.Logf("claims: Builder %d, royalty payee %d", builderClaim, royaltyClaim)
	require.GreaterOrEqual(t, builderClaim, first.Builder+second.Builder)
	require.Equal(t, first.Royalty+second.Royalty, royaltyClaim)
	c.runUntil(int(2*v1cPeriod), "the Worker's batch payout", func() bool { return c.earned(c.workers[0].address) > 0 })
	workerClaim := c.v4cClaim(c.workers[0].address)
	t.Logf("claims: Worker %d (net of the two tasks %d)", workerClaim, first.Compute-first.Verify+second.Compute-second.Verify)
	require.Equal(t, first.Compute-first.Verify+second.Compute-second.Verify, workerClaim)
	c.requireConserved(session)

	// ---- 4. a governance fee change waits out the notice ----
	params, err = c.app.TaskKeeper.Params.Get(c.ctx())
	require.NoError(t, err)
	meta, err := c.app.TaskKeeper.GetTaskParamsMeta(c.ctx())
	require.NoError(t, err)
	next := params
	next.Fee.TreasuryBps = 600
	c.mustExec(&tasktypes.MsgUpdateTaskParams{Authority: c.authority, ExpectedVersion: meta.ParamsVersion, Params: next}, nil)
	pending, err := c.app.TaskKeeper.FeeV4.PendingFeeChange.Get(c.ctx())
	require.NoError(t, err)
	t.Logf("fee change scheduled at %d, effective at %d", pending.ScheduledHeight, pending.EffectiveHeight)
	require.Equal(t, pending.ScheduledHeight+v4cNotice, pending.EffectiveHeight)
	before := c.dispatchTask(c.users[0], session, c.workers[0])
	budget, err = c.app.TaskKeeper.TaskBudget.Get(c.ctx(), before.key)
	require.NoError(t, err)
	require.Equal(t, tasktypes.RecommendedTreasuryBpsV4, budget.TreasuryBpsSnapshot, "admission inside the notice reads the rate in force")
	c.runUntil(int(v4cNotice)+5, "the fee change", func() bool {
		current, err := c.app.TaskKeeper.Params.Get(c.ctx())
		return err == nil && current.Fee.TreasuryBps == 600
	})
	t.Logf("fee change in force at height %d", c.height)
	require.GreaterOrEqual(t, uint64(c.height), pending.EffectiveHeight)
	after := c.dispatchTask(c.users[0], session, c.workers[0])
	budget, err = c.app.TaskKeeper.TaskBudget.Get(c.ctx(), after.key)
	require.NoError(t, err)
	require.Equal(t, uint32(600), budget.TreasuryBpsSnapshot, "admission after the notice reads the new rate")
	c.run(1)
	c.v4cReceiptAndConclude(before)
	c.v4cReceiptAndConclude(after)
	c.v4cShares(before, tasktypes.RecommendedTreasuryBpsV4)
	c.v4cShares(after, 600)
	c.requireConserved(session)

	// ---- 5. governance treasury spend ----
	recipient := c.users[1].address
	recipientBefore, treasuryNow := c.balance(recipient), c.moduleBalance(hubtypes.TreasuryModuleName)
	spend := min(uint64(100), treasuryNow)
	require.Positive(t, spend)
	// Outside an executing proposal even the x/gov authority cannot spend.
	_, err = c.exec(&hubtypes.MsgTreasurySpend{Authority: c.authority, Recipient: recipient, Amount: shared.NewAmount(spend), Memo: "no proposal"})
	require.Error(t, err, "MsgTreasurySpend executes only as an accepted proposal item")
	require.Equal(t, treasuryNow, c.moduleBalance(hubtypes.TreasuryModuleName))
	var response hubtypes.MsgTreasurySpendResponse
	result, proposalID, err := c.v4cGovExec(&hubtypes.MsgTreasurySpend{Authority: c.authority, Recipient: recipient, Amount: shared.NewAmount(spend), Memo: "e1 localnet grant"})
	require.NoError(t, err)
	require.NotEmpty(t, result.MsgResponses)
	require.NoError(t, response.Unmarshal(result.MsgResponses[0].Value))
	require.Equal(t, recipientBefore+spend, c.balance(recipient))
	require.Equal(t, treasuryNow-spend, c.moduleBalance(hubtypes.TreasuryModuleName))
	// It is counted like a typed treasury spend: a receipt at its proposal
	// item and the proposal, epoch and recipient accumulators.
	c.must(func(ctx sdk.Context) error {
		hub := c.app.HubKeeper
		receipt, err := hub.TreasurySpendReceipt.Get(ctx, hubtypes.NewTreasurySpendReceiptKey(proposalID, 0))
		if err != nil {
			return err
		}
		if receipt.RewardEpoch == 0 && receipt.ExecutedHeight == 0 {
			return fmt.Errorf("treasury spend receipt is empty")
		}
		proposal, err := hub.TreasurySpendProposal.Get(ctx, proposalID)
		if err != nil {
			return err
		}
		require.Equal(t, shared.NewAmount(spend), proposal.SpentAmount)
		require.Equal(t, uint32(1), proposal.ActiveReceiptCount)
		epoch, err := hub.TreasurySpendEpoch.Get(ctx, receipt.RewardEpoch)
		if err != nil {
			return err
		}
		require.GreaterOrEqual(t, v4cAmount(t, epoch.SpentAmount), spend)
		return hub.EnsureTreasurySpendReceiptInvariant(ctx)
	})
	_, err = c.exec(&hubtypes.MsgTreasurySpend{Authority: c.users[1].address, Recipient: recipient, Amount: shared.NewAmount(1), Memo: "not gov"})
	require.Error(t, err, "only x/gov may spend")
	_, _, err = c.v4cGovExec(&hubtypes.MsgTreasurySpend{Authority: c.authority, Recipient: recipient, Amount: shared.NewAmount(treasuryNow), Memo: "too much"})
	require.Error(t, err, "never more than the treasury holds")
	t.Logf("treasury spend %d to %s; treasury %d -> %d", spend, recipient, treasuryNow, c.moduleBalance(hubtypes.TreasuryModuleName))
	c.run(1)
	c.requireConserved(session)
}

// v4cGovExec runs msg the way x/gov's EndBlocker runs a passed proposal's
// message: a proposal carrying msg is submitted (the Hub's submission hook
// runs), then left in the state the SDK leaves it in while its messages
// execute - still VOTING_PERIOD, voting ended, off the active queue - and the
// router's handler runs on that state. The proposal is then closed as PASSED
// and taken off the deposit queue, as x/gov does. Nothing is kept on error.
func (c *v1Chain) v4cGovExec(msg sdk.Msg) (*sdk.Result, uint64, error) {
	c.t.Helper()
	c.requireSigner(msg)
	var (
		result     *sdk.Result
		proposalID uint64
	)
	err := c.deliver(func(ctx sdk.Context) error {
		gov := c.app.GovKeeper
		proposer := c.users[0].address
		proposerAddr, err := sdk.AccAddressFromBech32(proposer)
		if err != nil {
			return err
		}
		proposal, err := gov.SubmitProposal(ctx, []sdk.Msg{msg}, "", "e1 treasury spend", "e1 treasury spend", proposerAddr, false)
		if err != nil {
			return err
		}
		proposalID = proposal.Id
		if proposal.DepositEndTime != nil {
			if err := gov.InactiveProposalsQueue.Remove(ctx, collections.Join(*proposal.DepositEndTime, proposal.Id)); err != nil {
				return err
			}
		}
		// Voting ends at this block's time: x/gov runs a proposal whose end
		// time is not after the block time. (The harness's block time is the
		// zero time, which an earlier end could not be encoded as.)
		ended := ctx.BlockTime()
		proposal.Status = govv1.ProposalStatus_PROPOSAL_STATUS_VOTING_PERIOD
		proposal.VotingStartTime = &ended
		proposal.VotingEndTime = &ended
		if err := gov.SetProposal(ctx, proposal); err != nil {
			return err
		}
		handler := c.app.MsgServiceRouter().Handler(msg)
		if handler == nil {
			return fmt.Errorf("the router has no handler for %s", sdk.MsgTypeURL(msg))
		}
		result, err = handler(ctx, msg)
		if err != nil {
			return err
		}
		proposal.Status = govv1.ProposalStatus_PROPOSAL_STATUS_PASSED
		return gov.SetProposal(ctx, proposal)
	})
	return result, proposalID, err
}
