package keeper

import (
	"bytes"
	"context"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// moveBudgetToFeeRule3 rewrites a fixture task's budget as fee rule 3
// admission would have written it: rate snapshots, worker_max and both maxima
// from the budget's own price, and the two payees.
func moveBudgetToFeeRule3(t *testing.T, ctx context.Context, k Keeper, taskKey types.TaskKey, routingBps, modelBps uint32, routingPayee, modelPayee string) types.TaskBudgetState {
	t.Helper()
	budget, err := k.TaskBudget.Get(ctx, taskKey)
	require.NoError(t, err)
	price, err := shared.ParseAmount(budget.PriceBid)
	require.NoError(t, err)
	workerMax, ok := mulDivFloorRound(budget.MaxOutputTokens, price, 1_000_000)
	require.True(t, ok)
	routingMax, ok := mulDivFloorRound(workerMax, uint64(routingBps), uint64(types.BasisPointsMaximum))
	require.True(t, ok)
	modelMax, ok := mulDivFloorRound(workerMax, uint64(modelBps), uint64(types.BasisPointsMaximum))
	require.True(t, ok)
	budget.FeeRuleVersion = types.TaskFeeRuleVersionV3
	budget.WorkerMax = shared.NewAmount(workerMax)
	budget.RoutingFeeBpsSnapshot, budget.ModelRevenueBpsSnapshot = routingBps, modelBps
	budget.RoutingFeeMax, budget.ModelRevenueMax = shared.NewAmount(routingMax), shared.NewAmount(modelMax)
	budget.RoutingFeePayee, budget.ModelRevenuePayee = routingPayee, modelPayee
	require.NoError(t, types.ValidateTaskBudgetFeeRule(budget))
	require.NoError(t, k.TaskBudget.Set(ctx, taskKey, budget))
	return budget
}

// feeRule3ModelRegistrant is a model registrant address in the keeper's own
// address encoding.
func feeRule3ModelRegistrant(t *testing.T, k Keeper) string {
	t.Helper()
	address, err := k.addressCodec.BytesToString(bytes.Repeat([]byte{0x6e}, 20))
	require.NoError(t, err)
	return address
}

// An anchor-only task pays the Worker its inference and the verify share. Fee
// rule 3 rounds the share's maintenance on its own and charges both fees on
// the inference alone; a task that does not pay the Worker charges neither,
// and the same task under fee rule 2 keeps the fields empty.
func TestFeeRule3PlanSplitsTheVerifyShareAndChargesTheInference(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	f.zeroAuditRate(t)
	f.submitReceipt(t)
	f.sampleRound(t)
	height := f.window.SelectionRandomnessHeight + 2
	inputs, err := f.keeper.loadSettlementInputs(f.at(int64(height)), f.taskKey, height)
	require.NoError(t, err)
	require.True(t, inputs.AnchorOnly)
	inputs.FaultSummaryHash = make([]byte, types.Hash32Len)
	build := func(in settlementInputs) (types.SettlementPlanV1, error) {
		facts, id, err := f.keeper.BuildSettlementFacts(f.at(int64(height)), in, height)
		require.NoError(t, err)
		plan, _, err := f.keeper.BuildSettlementPlan(f.at(int64(height)), in, facts, id, nil)
		return plan, err
	}

	// Ten tokens at 1e9 per million: gross 10000, verify share 2500 at 2500 bps.
	ruleThree := inputs
	ruleThree.Budget.PriceBid = shared.NewAmount(1_000_000_000)
	ruleThree.Budget.OriginalReservedAmount = shared.NewAmount(100_000)
	ruleThree.Budget.ReservedAmount = shared.NewAmount(100_000)
	ruleThree.Budget.MaintenanceRateBpsSnapshot = 333
	ruleThree.Budget.FeeRuleVersion = types.TaskFeeRuleVersionV3
	ruleThree.Budget.RoutingFeeBpsSnapshot, ruleThree.Budget.ModelRevenueBpsSnapshot = 30, 500
	ruleThree.Budget.RoutingFeeMax, ruleThree.Budget.ModelRevenueMax = shared.NewAmount(30), shared.NewAmount(500)
	registrant := feeRule3ModelRegistrant(t, f.keeper)
	ruleThree.Budget.RoutingFeePayee, ruleThree.Budget.ModelRevenuePayee = f.operators[1], registrant
	plan, err := build(ruleThree)
	require.NoError(t, err)
	require.Equal(t, types.TaskFeeRuleVersionV3, plan.FeeRuleVersion)
	require.Equal(t, shared.NewAmount(12_500), plan.WorkerGross)
	require.Equal(t, shared.NewAmount(2_500), plan.WorkerVerifyShareGross)
	require.Equal(t, shared.NewAmount(83), plan.WorkerVerifyShareMaintenance, "floor(2500 x 333 / 10000), rounded on its own")
	require.Equal(t, shared.NewAmount(333+83), plan.WorkerMaintenance, "floor(10000 x 333 / 10000) for the inference plus the share's")
	require.Equal(t, shared.NewAmount(12_500-416), plan.WorkerNet)
	require.Equal(t, shared.NewAmount(30), plan.RoutingFee, "30 bps of the inference 10000, not of 12500")
	require.Equal(t, shared.NewAmount(500), plan.ModelRevenue)
	require.Equal(t, f.operators[1], plan.RoutingFeePayee)
	require.Equal(t, registrant, plan.ModelRevenuePayee)
	require.Equal(t, shared.NewAmount(0), plan.UnpaidSeatTotal)
	require.Equal(t, shared.NewAmount(416), plan.MaintenanceFee, "neither fee pays maintenance")
	require.Equal(t, shared.NewAmount(100_000-12_084-416-30-500), plan.RefundAmount)
	_, err = types.SettlementPlanHash(sdkChainID(f.ctx), plan)
	require.NoError(t, err)

	// The maxima reserved at admission bound the fees.
	tooSmall := ruleThree
	tooSmall.Budget.ModelRevenueMax = shared.NewAmount(499)
	_, err = build(tooSmall)
	require.ErrorContains(t, err, "exceeds its admission maximum")

	// A task that does not pay the Worker charges neither fee.
	failed := ruleThree
	failed.EffectiveResult.Verdict = types.TaskVerdict_TASK_VERDICT_FAIL
	plan, err = build(failed)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(0), plan.RoutingFee)
	require.Equal(t, shared.NewAmount(0), plan.ModelRevenue)
	require.Equal(t, shared.NewAmount(0), plan.WorkerVerifyShareGross)
	require.Equal(t, f.operators[1], plan.RoutingFeePayee, "the payees are named even when nothing is charged")

	// Fee rule 2: one rounding over the whole Worker gross and no new field.
	ruleTwo := ruleThree
	ruleTwo.Budget.FeeRuleVersion = types.TaskFeeRuleVersionV2
	ruleTwo.Budget.RoutingFeeBpsSnapshot, ruleTwo.Budget.ModelRevenueBpsSnapshot = 0, 0
	ruleTwo.Budget.RoutingFeeMax, ruleTwo.Budget.ModelRevenueMax = shared.Amount{}, shared.Amount{}
	ruleTwo.Budget.RoutingFeePayee, ruleTwo.Budget.ModelRevenuePayee = "", ""
	plan, err = build(ruleTwo)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(416), plan.WorkerMaintenance, "floor(12500 x 333 / 10000)")
	require.Equal(t, shared.NewAmount(100_000-12_084-416), plan.RefundAmount)
	require.Equal(t, types.SettlementPlanV1{}.RoutingFee, plan.RoutingFee)
	require.Empty(t, plan.RoutingFeePayee)
	require.Empty(t, plan.ModelRevenuePayee)
}

// settleCapturingEvent settles the fixture's task at height and returns the
// settled event it emitted.
func (f *anchorOnlyFixture) settleCapturingEvent(t *testing.T, height uint64) *types.EventTaskSettled {
	t.Helper()
	events := typedEventsOf[*types.EventTaskSettled](t, sdk.UnwrapSDKContext(f.at(int64(height))), func(ctx sdk.Context) error {
		inputs, err := f.keeper.loadSettlementInputs(ctx, f.taskKey, height)
		if err != nil {
			return err
		}
		if _, err := f.keeper.authorizeSettlementSubmitter(ctx, inputs, inputs.DutyBuilder, height); err != nil {
			return err
		}
		_, err = f.keeper.executeLoadedTaskSettlement(ctx, inputs, height)
		return err
	})
	require.Len(t, events, 1)
	return events[0]
}

// A batch member settles under fee rule 3: the Worker's net is held for its
// batch, the routing fee and the model revenue are credited with the task, the
// panel seat of the member that did not vote is listed apart, and the event
// and the query list the same items.
func TestFeeRule3BatchMemberPaysTheFeesWithTheTask(t *testing.T) {
	f := newBatchFixture(t, 4_000, 6)
	routing, model := f.builders[0], feeRule3ModelRegistrant(t, f.keeper)
	moveBudgetToFeeRule3(t, f.ctx, f.keeper, f.taskKey, 1_000, 500, routing, model)

	f.openAndProveSampled(t, f.audit)
	f.reload(t)
	round := f.assign(t)
	f.castVotes(t, round, round.AssignmentHeight+1, votePass, votePass)
	audit := f.reload(t)
	f.sweep(t, audit.PublicationEndHeight)
	event := f.settleCapturingEvent(t, audit.PublicationEndHeight+1)
	settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.NoError(t, err)

	// 300 of inference: 30 at 1000 bps and 15 at 500 bps.
	require.Equal(t, types.TaskFeeRuleVersionV3, settlement.FeeRuleVersion)
	require.True(t, settlement.WorkerNetHeldForBatch)
	require.Equal(t, shared.NewAmount(batchWorkerNet), settlement.WorkerNet)
	require.Equal(t, shared.NewAmount(30), settlement.RoutingFee)
	require.Equal(t, shared.NewAmount(15), settlement.ModelRevenue)
	require.Equal(t, shared.NewAmount(batchSeat), settlement.UnpaidSeatTotal, "one member did not vote")
	require.Equal(t, shared.NewAmount(0), settlement.WorkerVerifyShareGross, "a panel takes the verify share")
	require.Equal(t, shared.NewAmount(1_000-batchWorkerNet-15-2*batchSeatNet-2-batchSeat-30-15), settlement.RefundAmount)

	require.Zero(t, f.credited(f.worker), "the Worker's net waits for the batch")
	require.Equal(t, uint64(30), f.credited(routing))
	require.Equal(t, uint64(15), f.credited(model))
	require.Equal(t, int64(2*batchSeatNet+30+15), f.transfers(shared.TaskEscrowModuleName, hubtypes.RewardsModuleName),
		"the fees go to the earnings account with the task")
	require.Equal(t, int64(batchWorkerNet), f.transfers(shared.TaskEscrowModuleName, shared.TaskChallengeEffectModuleName))

	core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	kind := func(name string) types.SettlementItemKindV1 {
		return types.SettlementItemKindV1(types.SettlementItemKindV1_value["SETTLEMENT_ITEM_KIND_V1_"+name])
	}
	want := []types.SettlementItemV1{
		{Kind: kind("WORKER_INFERENCE"), Beneficiary: f.worker, Amount: shared.NewAmount(batchWorkerNet), HeldForBatch: true},
		{Kind: kind("VERIFIER_FEE"), Beneficiary: round.Members[0], Amount: shared.NewAmount(batchSeatNet)},
		{Kind: kind("VERIFIER_FEE"), Beneficiary: round.Members[1], Amount: shared.NewAmount(batchSeatNet)},
		{Kind: kind("ROUTING_FEE"), Beneficiary: routing, Amount: shared.NewAmount(30)},
		{Kind: kind("MODEL_REVENUE"), Beneficiary: model, Amount: shared.NewAmount(15)},
		{Kind: kind("NETWORK_FEE"), Amount: shared.NewAmount(15 + 2)},
		{Kind: kind("UNPAID_SEAT"), Amount: shared.NewAmount(batchSeat)},
		{Kind: kind("REFUND"), Beneficiary: core.UserAddress, Amount: settlement.RefundAmount},
	}
	require.Equal(t, types.TaskFeeRuleVersionV3, event.FeeRuleVersion)
	require.Equal(t, want, event.Items)
	total := uint64(0)
	for _, item := range event.Items {
		amount, err := shared.ParseAmount(item.Amount)
		require.NoError(t, err)
		total += amount
	}
	require.Equal(t, uint64(1_000), total, "the items account for the whole reservation")

	response, err := (&queryServer{k: f.keeper}).Settlement(f.ctx, &types.QuerySettlementRequest{TaskId: f.taskID})
	require.NoError(t, err)
	require.Equal(t, event.Items, response.Items, "the query derives the same items as the event")
	require.Equal(t, settlement.SettlementPlanHash, event.SettlementPlanHash)
	planHash, err := types.SettlementPlanHash(sdkChainID(f.ctx), response.Plan)
	require.NoError(t, err)
	require.Equal(t, settlement.SettlementPlanHash, planHash[:], "the plan rebuilt from state commits under the fee rule 3 domain")
}

// Admission snapshots the rates in force, the maxima at those rates and the
// two payees, and refuses an order whose max_fee is one unit short of
// order_value + both maxima + tx_fee_reserve.
func TestFeeRule3AdmissionSnapshotsAndRefusesAShortMaxFee(t *testing.T) {
	setRates := func(f *dispatchFixture) types.TaskParamsV1 {
		params, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		params.Fee.RoutingFeeBps, params.Fee.ModelRevenueBps = 30, 500
		require.NoError(t, params.Validate())
		require.NoError(t, f.keeper.Params.Set(f.ctx, params))
		return params
	}
	orderWithMaxFee := func(t *testing.T, f *dispatchFixture, params types.TaskParamsV1, short uint64) types.SignedOrderV2 {
		order := f.signedOrder(t, 0, f.delegateKey).Order
		profile, found := f.hub.GetProfileState(sdk.UnwrapSDKContext(f.ctx), order.ModelId, order.ProfileVersion)
		require.True(t, found)
		order.MaxFee = shared.NewAmount(^uint64(0))
		costs, err := types.TaskOrderCosts(order, profile.PricingProfile.VerifyRatioBps, params.Fee.RoutingFeeBps, params.Fee.ModelRevenueBps)
		require.NoError(t, err)
		required := uint64(0)
		for _, amount := range []shared.Amount{costs.OrderValue, costs.RoutingFeeMax, costs.ModelRevenueMax, order.TxFeeReserve} {
			value, err := shared.ParseAmount(amount)
			require.NoError(t, err)
			required += value
		}
		order.MaxFee = shared.NewAmount(required - short)
		return signDispatchOrder(t, order, f.delegateKey)
	}
	record := func(t *testing.T, f *dispatchFixture, signed types.SignedOrderV2) (*types.DispatchEntryV1, *types.BatchItemResultV1) {
		entry := f.entry(t, signed, f.hub.builders[0])
		response, err := NewMsgServerImpl(f.keeper).RecordDispatch(f.ctx, &types.MsgRecordDispatch{SubmitterAddress: f.hub.builders[0], Entries: []*types.DispatchRecordEntryV1{dispatchEntryItem(entry)}})
		require.NoError(t, err)
		return entry, response.Results[0]
	}

	f := newDispatchFixture(t)
	params := setRates(f)
	entry, result := record(t, f, orderWithMaxFee(t, f, params, 0))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
	budget, err := f.keeper.TaskBudget.Get(f.ctx, entry.Record.TaskId)
	require.NoError(t, err)
	require.Equal(t, types.TaskFeeRuleVersionV3, budget.FeeRuleVersion)
	require.Equal(t, uint32(30), budget.RoutingFeeBpsSnapshot)
	require.Equal(t, uint32(500), budget.ModelRevenueBpsSnapshot)
	workerMax, err := shared.ParseAmount(budget.WorkerMax)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(workerMax*30/10_000), budget.RoutingFeeMax)
	require.Equal(t, shared.NewAmount(workerMax*500/10_000), budget.ModelRevenueMax)
	require.Equal(t, f.hub.builders[0], budget.RoutingFeePayee, "the recording Builder")
	require.Equal(t, f.hub.modelRegistrant, budget.ModelRevenuePayee, "the model's registrant at admission")
	require.NoError(t, types.ValidateTaskBudgetFeeRule(budget))
	core, err := f.keeper.TaskCore.Get(f.ctx, entry.Record.TaskId)
	require.NoError(t, err)
	orderValue, err := shared.ParseAmount(core.OrderValue)
	require.NoError(t, err)
	verifyMax, err := shared.ParseAmount(budget.VerifyMax)
	require.NoError(t, err)
	require.Equal(t, workerMax+verifyMax, orderValue, "neither maximum is part of order_value")

	f = newDispatchFixture(t)
	params = setRates(f)
	entry, result = record(t, f, orderWithMaxFee(t, f, params, 1))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, result.Status)
	require.Equal(t, types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_AMOUNT_INVALID, result.RejectCode)
	has, err := f.keeper.TaskCore.Has(f.ctx, entry.Record.TaskId)
	require.NoError(t, err)
	require.False(t, has, "a refused order writes no task")
	has, err = f.keeper.TaskBudget.Has(f.ctx, entry.Record.TaskId)
	require.NoError(t, err)
	require.False(t, has)
}

// A task that fails before its receipt settles under its fee rule 3 budget:
// the plan names the frozen rates and payees, charges nothing, and the query
// rebuilds it under the fee rule 3 domain.
func TestFeeRule3FailureBeforeTheReceiptNamesThePayeesAndChargesNothing(t *testing.T) {
	f := newDispatchFixture(t)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.Fee.RoutingFeeBps, params.Fee.ModelRevenueBps = 30, 500
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	entry, result := f.recordResult(t, 0)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
	f.timeOutInference(t, entry)

	response, err := (&queryServer{k: f.keeper}).Settlement(f.ctx, &types.QuerySettlementRequest{TaskId: entry.Record.TaskId})
	require.NoError(t, err)
	plan := response.Plan
	require.Equal(t, types.TaskFeeRuleVersionV3, plan.FeeRuleVersion)
	require.Equal(t, uint32(30), plan.RoutingFeeBps)
	require.Equal(t, uint32(500), plan.ModelRevenueBps)
	require.Equal(t, f.hub.builders[0], plan.RoutingFeePayee)
	require.Equal(t, f.hub.modelRegistrant, plan.ModelRevenuePayee)
	for _, amount := range []shared.Amount{plan.RoutingFee, plan.ModelRevenue, plan.WorkerVerifyShareGross, plan.WorkerVerifyShareMaintenance, plan.UnpaidSeatTotal} {
		require.Equal(t, shared.NewAmount(0), amount)
	}
	require.NotEmpty(t, response.Items)
	for _, item := range response.Items {
		require.NotEqual(t, types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_ROUTING_FEE, item.Kind)
		require.NotEqual(t, types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_MODEL_REVENUE, item.Kind)
	}
	require.Equal(t, types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_REFUND, response.Items[len(response.Items)-1].Kind)
}

// The fee rule 3 migration puts the live body on fee rule 3 as a new params
// version with zero rates and archives the fee rule 2 body under its own
// version and commitment. A task admitted before it keeps its budget and its
// bound body, and running it again changes nothing.
func TestMigrateFeeRuleV3KeepsTheRecordedBodyAndTheTasksInFlight(t *testing.T) {
	f := newDispatchFixture(t)
	entry, result := f.recordResult(t, 0)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
	taskKey := types.NewTaskKey(entry.Record.TaskId)

	// State as the previous binary left it: a fee rule 2 body, its commitment,
	// and a task admitted under it.
	current, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	ruleTwo := current
	ruleTwo.Fee.FeeRuleVersion = types.TaskFeeRuleVersionV2
	require.NoError(t, f.keeper.Params.Set(f.ctx, ruleTwo))
	meta, err := f.keeper.GetTaskParamsMeta(f.ctx)
	require.NoError(t, err)
	recorded, err := types.TaskParamsHashV1(sdkChainID(f.ctx), meta.ParamsVersion, ruleTwo)
	require.NoError(t, err)
	meta.ParamsHash = recorded
	require.NoError(t, f.keeper.ParamsMeta.Set(f.ctx, meta))
	budget, err := f.keeper.TaskBudget.Get(f.ctx, taskKey)
	require.NoError(t, err)
	budget.FeeRuleVersion = types.TaskFeeRuleVersionV2
	budget.RoutingFeeMax, budget.ModelRevenueMax = shared.Amount{}, shared.Amount{}
	budget.RoutingFeePayee, budget.ModelRevenuePayee = "", ""
	require.NoError(t, f.keeper.TaskBudget.Set(f.ctx, taskKey, budget))
	require.NoError(t, f.keeper.EnsureParamsVersionInvariant(f.ctx), "a fee rule 2 body keeps its commitment under the new framing")

	require.NoError(t, f.keeper.MigrateFeeRuleV3(f.ctx))
	migrated, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, ruleTwo.WithFeeRuleV3(), migrated)
	require.Equal(t, types.TaskFeeRuleVersionV3, migrated.Fee.FeeRuleVersion)
	require.Zero(t, migrated.Fee.RoutingFeeBps)
	require.Zero(t, migrated.Fee.ModelRevenueBps)
	after, err := f.keeper.GetTaskParamsMeta(f.ctx)
	require.NoError(t, err)
	require.Equal(t, meta.ParamsVersion+1, after.ParamsVersion)
	want, err := types.TaskParamsHashV1(sdkChainID(f.ctx), after.ParamsVersion, migrated)
	require.NoError(t, err)
	require.Equal(t, want, after.ParamsHash)
	history, err := f.keeper.ParamsHistory.Get(f.ctx, meta.ParamsVersion)
	require.NoError(t, err)
	require.Equal(t, ruleTwo, history.Params, "the replaced body is archived as recorded")
	require.NoError(t, f.keeper.EnsureParamsVersionInvariant(f.ctx))

	kept, err := f.keeper.TaskBudget.Get(f.ctx, taskKey)
	require.NoError(t, err)
	require.Equal(t, budget, kept, "the migration does not touch a task in flight")
	bound, err := f.keeper.ParamsForTask(f.ctx, taskKey)
	require.NoError(t, err)
	require.Equal(t, types.TaskFeeRuleVersionV2, bound.Fee.FeeRuleVersion, "the task reads the body it was admitted under")

	require.NoError(t, f.keeper.MigrateFeeRuleV3(f.ctx))
	again, err := f.keeper.GetTaskParamsMeta(f.ctx)
	require.NoError(t, err)
	require.Equal(t, after, again, "a second run changes nothing")
}

// A task admitted under fee rule 2, before the upgrade, settles under it after
// governance has raised the fee rule 3 rates: it pays neither fee, keeps the
// fee rule 2 plan and lists only fee rule 2 items.
func TestFeeRule2TaskSettlesUnchangedUnderRaisedFeeRule3Rates(t *testing.T) {
	f := newAnchorPanelFixture(t, 4_000, 6)
	budget, err := f.keeper.TaskBudget.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, types.TaskFeeRuleVersionV2, budget.FeeRuleVersion)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, types.TaskFeeRuleVersionV3, params.Fee.FeeRuleVersion)
	params.Fee.RoutingFeeBps, params.Fee.ModelRevenueBps = 1_000, 500
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))

	f.openAndProveSampled(t, f.audit)
	f.reload(t)
	round := f.assign(t)
	f.castVotes(t, round, round.AssignmentHeight+1, votePass, votePass)
	audit := f.reload(t)
	f.sweep(t, audit.PublicationEndHeight)
	event := f.settleCapturingEvent(t, audit.PublicationEndHeight+1)
	settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, types.TaskFeeRuleVersionV2, settlement.FeeRuleVersion)
	require.Equal(t, types.TaskFeeRuleVersionV2, event.FeeRuleVersion)
	require.Zero(t, settlement.RoutingFeeBps)
	require.Empty(t, settlement.RoutingFeePayee)
	require.Empty(t, settlement.ModelRevenuePayee)
	feeRule2Kinds := map[types.SettlementItemKindV1]bool{
		types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_WORKER_INFERENCE:  true,
		types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_VERIFIER_FEE:      true,
		types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_GAS_REIMBURSEMENT: true,
		types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_NETWORK_FEE:       true,
		types.SettlementItemKindV1_SETTLEMENT_ITEM_KIND_V1_REFUND:            true,
	}
	require.NotEmpty(t, event.Items)
	for _, item := range event.Items {
		require.True(t, feeRule2Kinds[item.Kind], "a fee rule 2 settlement lists only fee rule 2 items, not %s", item.Kind)
	}
	response, err := (&queryServer{k: f.keeper}).Settlement(f.ctx, &types.QuerySettlementRequest{TaskId: f.taskID})
	require.NoError(t, err)
	require.Equal(t, event.Items, response.Items)
	planHash, err := types.SettlementPlanHash(sdkChainID(f.ctx), response.Plan)
	require.NoError(t, err)
	require.Equal(t, settlement.SettlementPlanHash, planHash[:], "the fee rule 2 plan commits as before")
}
