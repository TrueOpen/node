package keeper

import (
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- end to end: unselected and selected ------------------------------------

// A receipt the Task Builder verified, on a Worker past its first order and
// its floor, is drawn at the steady rate. Not selected, it settles in the
// block of the draw: the Worker is paid, the user's verify share and the
// pool's share of the network fee go to the audit pool, the rest of the
// reservation returns to the session.
func TestV1UnselectedTaskSettlesInTheDrawBlock(t *testing.T) {
	for _, anchorSchema := range []bool{false, true} {
		t.Run(fmt.Sprintf("anchor_schema_%t", anchorSchema), func(t *testing.T) {
			f := newV1FixtureUndispatched(t, anchorSchema)
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			meta := f.dispatch(t, 5)
			require.Equal(t, uint64(2), meta.DispatchSeq)
			f.verifiedReceipt(t, 10)

			// The receipt froze the round-1 skeleton and nothing that would hand
			// the task to the pre-V1 sampling or to a verify-open deadline.
			window, err := f.keeper.VerifierCandidateWindow.Get(f.ctx, types.NewVerifyRoundKey(f.taskKey, types.VerifyRoundV1))
			require.NoError(t, err)
			require.True(t, isAnchorOnlyWindow(window))
			f.window = window
			f.requireNoVerifierState(t)
			for name, has := range map[string]func() (bool, error){
				"selection randomness index": func() (bool, error) {
					return f.keeper.VerifierSelectionRandomnessIndex.Has(f.ctx, types.NewVerifyRoundIndexKey(window.SelectionRandomnessHeight, f.taskKey, types.VerifyRoundV1))
				},
				"verify-open deadline": func() (bool, error) {
					return f.keeper.VerifyOpenDeadlineIndex.Has(f.ctx, types.NewDeadlineIndexKey(window.AssignmentDeadlineHeight, f.taskKey))
				},
				"anchor audit": func() (bool, error) { return f.keeper.AnchorAudit.Has(f.ctx, f.taskKey) },
			} {
				found, err := has()
				require.NoError(t, err)
				require.False(t, found, "a V1 receipt must leave no %s", name)
			}

			before := f.balances()
			events := f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)

			meta = f.meta(t)
			require.False(t, meta.Sampled)
			require.Equal(t, uint64(13), meta.DrawHeight)
			require.Equal(t, types.RecommendedTier3AuditRateBps, meta.AuditRateBps)
			require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER, meta.TriggerKind)
			require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS, meta.Conclusion)
			require.Equal(t, uint64(13), meta.ConclusionHeight)
			require.Equal(t, anchorOnlyGenerated, meta.SettledUnits)

			settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
			require.NoError(t, err)
			require.Equal(t, types.TaskVerdict_TASK_VERDICT_PASS, settlement.Verdict)
			require.Equal(t, uint64(13), settlement.SettlementHeight)
			require.Equal(t, shared.NewAmount(v1Gross), settlement.WorkerGross, "the verify share is not the Worker's under V1")
			require.Equal(t, shared.NewAmount(v1WorkerNet), settlement.WorkerNet)
			require.Equal(t, shared.NewAmount(v1VerifyShare), settlement.UnpaidSeatTotal)
			require.Equal(t, shared.NewAmount(v1Maintenance+v1VerifyShare), settlement.MaintenanceFee)
			refund := v1Reserved - v1Gross - v1VerifyShare - v1RoutingFee - v1ModelRevenue
			require.Equal(t, shared.NewAmount(refund), settlement.RefundAmount)

			after := f.balances()
			require.Equal(t, int64(v1VerifyShare+v1PoolNetShare), after.pool-before.pool)
			require.Equal(t, int64(v1Maintenance-v1PoolNetShare), after.treasury-before.treasury)
			require.Equal(t, int64(v1WorkerNet), after.held-before.held, "the Worker's net waits in its batch")
			require.Equal(t, int64(v1RoutingFee+v1ModelRevenue), after.rewards-before.rewards)
			require.Equal(t, int64(refund), after.escrow)
			require.Equal(t, v1Maintenance-v1PoolNetShare, f.st.maintenance, "the Treasury ledger is credited its own part only")
			balance, frozen := f.sessionBalance(t)
			require.Equal(t, refund, balance)
			require.Zero(t, frozen)
			f.requireConserved(t)

			// Nothing of the task is left for a later sweep to act on.
			require.False(t, anyV1Deadline(t, f), "the settlement deadline row must be gone")
			queued, err := v1AnyDue(f.ctx, f.keeper.V1.PendingDraw)
			require.NoError(t, err)
			require.False(t, queued)
			_, err = f.keeper.V1.DrawHeight.Get(f.ctx, 10)
			require.True(t, errIsNotFound(err), "a drained draw height is removed")
			require.Len(t, f.hooks.concluded, 1)
			require.Empty(t, f.hooks.sampled)

			var unselected, funded bool
			for _, event := range events {
				switch event.Type {
				case "task.v1.EventTaskUnselectedSettled":
					unselected = true
				case "task.v1.EventAuditPoolFunded":
					funded = true
				}
			}
			require.True(t, unselected)
			require.True(t, funded)
		})
	}
}

func anyV1Deadline(t *testing.T, f *v1Fixture) bool {
	t.Helper()
	iter, err := f.keeper.SettlementDeadlineIndex.Iterate(f.ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	return iter.Valid()
}

// ---- the funds matrix ----------------------------------------------------------

type v1Trigger int

const (
	v1TriggerFirstOrder v1Trigger = iota // RANDOM_TIER at 100%
	v1TriggerTier3                       // RANDOM_TIER at the steady rate
	v1TriggerEscalation
	v1TriggerOpsForce
	v1TriggerBillingAttested // BILLING_PENDING with a Task Builder figure
	v1TriggerBillingSlow     // BILLING_PENDING after an unchecked slow receipt
)

func (trigger v1Trigger) String() string {
	return [...]string{"first_order", "tier3", "escalation", "ops_force", "billing_attested", "billing_slow"}[trigger]
}

// v1BillingAttested is the quantity the Task Builder measured on the
// billing-pending rows: fewer than the receipt's ten.
const v1BillingAttested = uint64(8)

// sampleFor drives the fixture's task to "selected for audit" through the
// given trigger and returns the height it was drawn at.
func (f *v1Fixture) sampleFor(t *testing.T, trigger v1Trigger) uint64 {
	t.Helper()
	verified := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED
	want := types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER
	drawn := uint64(13)
	switch trigger {
	case v1TriggerFirstOrder:
		f.dispatch(t, 5)
		f.verifiedReceipt(t, 10)
		f.drawWith(t, 10, types.BasisPointsMaximum, true)
	case v1TriggerTier3:
		f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		f.dispatch(t, 5)
		f.verifiedReceipt(t, 10)
		f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, true)
	case v1TriggerEscalation:
		f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		f.dispatch(t, 5)
		f.hooks.escalate = true
		f.verifiedReceipt(t, 10)
		// The coin would not have selected it.
		f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
		want = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION
	case v1TriggerOpsForce:
		f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		f.dispatch(t, 5)
		result := f.fastReceipt(t, 10, verified, true, anchorOnlyGenerated)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
		f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
		want = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_OPS_FORCE
	case v1TriggerBillingAttested:
		f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		f.dispatch(t, 5)
		result := f.fastReceipt(t, 10, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, false, v1BillingAttested)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
		f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
		want = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING
	case v1TriggerBillingSlow:
		f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		f.dispatch(t, 5)
		f.slowReceipt(t, 10)
		// The check window (20 blocks) lapses at height 30: the draw is
		// anchored there.
		f.blocks(t, 10, 29)
		f.drawWith(t, 30, types.RecommendedTier3AuditRateBps, false)
		want = types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING
		drawn = 33
	}
	meta := f.meta(t)
	require.True(t, meta.Sampled, "trigger %s must select the task", trigger)
	require.Equal(t, want, meta.TriggerKind)
	require.Equal(t, drawn, meta.DrawHeight)
	require.Len(t, f.hooks.sampled, 1)
	_, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.Error(t, err, "a selected task is not settled before its conclusion")
	f.requireConserved(t)
	return drawn
}

// v1SeatGross is the seat fee the matrix pays each of three Verifiers; its
// network fee at 5% is 1 (floor of 1.5).
const (
	v1SeatGross = uint64(30)
	v1SeatMaint = uint64(1)
	v1Seats     = 3
)

func (f *v1Fixture) seatFees() []V1VerifierFee {
	fees := make([]V1VerifierFee, v1Seats)
	for i := range fees {
		fees[i] = V1VerifierFee{Verifier: f.verifiers[i], Beneficiary: f.verifiers[i], Gross: v1SeatGross}
	}
	return fees
}

// TestV1FundsMatrix drives every reachable cell of the trigger x conclusion
// matrix and checks, for each, where every unit of the reservation went.
//
// A conclusion that pays the Worker moves: the Worker net into its batch; the
// routing fee and the model revenue into the rewards account; the verify share
// and 20% of the Worker's network fee into the audit pool; the rest of that
// fee into the Treasury; the remainder back to the session. A conclusion that
// refunds returns the whole reservation to the session. Either way three seat
// fees leave the audit pool: their net for the rewards account, their network
// fee for the Treasury. The pool starts funded so that the fees are paid at
// once; arrears are tested separately.
func TestV1FundsMatrix(t *testing.T) {
	conclusions := []types.AuditConclusionV1{
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED,
	}
	for trigger := v1TriggerFirstOrder; trigger <= v1TriggerBillingSlow; trigger++ {
		for _, conclusion := range conclusions {
			t.Run(fmt.Sprintf("%s/%s", trigger, conclusion), func(t *testing.T) {
				f := newV1FixtureUndispatched(t, false)
				// A funded pool: what a running chain has.
				poolStart := uint64(1_000)
				f.bank.fund(types.AuditPoolModuleName, int64(poolStart))
				f.total = f.bank.total()
				require.NoError(t, f.keeper.V1.PoolLedger.Set(f.ctx, types.AuditPoolLedgerState{
					BalanceTotal: shared.NewAmount(poolStart), ArrearsTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1,
				}))
				drawn := f.sampleFor(t, trigger)
				before := f.balances()
				height := drawn + 50

				outcome := V1AuditOutcome{Conclusion: conclusion, Fees: f.seatFees()}
				billing := trigger == v1TriggerBillingAttested || trigger == v1TriggerBillingSlow
				// The quantity the settlement must bill, zero for a refund.
				units := uint64(0)
				held := false
				switch conclusion {
				case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS:
					units = anchorOnlyGenerated
					if billing {
						// The audit confirmed fewer tokens than the receipt claims.
						outcome.VerifiedUnits = 6
						units = 6
					}
				case types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT:
					units = anchorOnlyGenerated
					if trigger == v1TriggerBillingAttested {
						units = v1BillingAttested // min(receipt 10, attested 8)
					}
					if trigger == v1TriggerBillingSlow {
						held = true // no Task Builder figure: nothing to bill yet
					}
				}
				require.NoError(t, f.conclude(t, height, outcome))
				require.Error(t, f.conclude(t, height+1, outcome), "a conclusion is applied once")

				after := f.balances()
				meta := f.meta(t)
				require.Equal(t, conclusion, meta.Conclusion)
				feesNet := int64(v1Seats * (v1SeatGross - v1SeatMaint))
				feesMaint := int64(v1Seats * v1SeatMaint)
				feesGross := int64(v1Seats * v1SeatGross)

				if held {
					// The seat fees are paid; the task's own funds have not moved.
					require.True(t, meta.SettlementHeldForBilling)
					require.Equal(t, height+types.RecommendedBillingAttestMaxHoldBlocks, meta.HoldExpireHeight)
					require.Zero(t, meta.ConclusionHeight)
					require.Equal(t, before.escrow, after.escrow)
					require.Equal(t, before.held, after.held)
					require.Equal(t, -feesGross, after.pool-before.pool)
					require.Equal(t, feesMaint, after.treasury-before.treasury)
					require.Equal(t, feesNet, after.rewards-before.rewards)
					_, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
					require.Error(t, err)
					f.requireConserved(t)
					return
				}

				settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
				require.NoError(t, err)
				require.Equal(t, height, settlement.SettlementHeight)
				require.Equal(t, height, meta.ConclusionHeight)
				require.Equal(t, units, meta.SettledUnits)
				if units == 0 {
					// Refund: the user pays nothing and nobody is paid for the task.
					require.Equal(t, types.TaskVerdict_TASK_VERDICT_NO_CONSENSUS, settlement.Verdict)
					require.Equal(t, shared.NewAmount(0), settlement.WorkerNet)
					require.Equal(t, shared.NewAmount(v1Reserved), settlement.RefundAmount)
					require.Equal(t, int64(v1Reserved), after.escrow)
					require.Equal(t, before.held, after.held)
					require.Equal(t, -feesGross, after.pool-before.pool, "the pool carries the fees of a refunded audit")
					require.Equal(t, feesMaint, after.treasury-before.treasury)
					require.Equal(t, feesNet, after.rewards-before.rewards)
					balance, frozen := f.sessionBalance(t)
					require.Equal(t, v1Reserved, balance)
					require.Zero(t, frozen)
				} else {
					gross := units * v1Price / 1_000_000
					verifyShare := gross * 2500 / 10_000
					maintenance := gross * 500 / 10_000
					poolNet := maintenance * 2000 / 10_000
					routing, model := gross*100/10_000, gross*200/10_000
					refund := v1Reserved - gross - verifyShare - routing - model
					require.Equal(t, types.TaskVerdict_TASK_VERDICT_PASS, settlement.Verdict)
					require.Equal(t, units, settlement.GeneratedTokenCount)
					require.Equal(t, shared.NewAmount(gross), settlement.WorkerGross)
					require.Equal(t, shared.NewAmount(gross-maintenance), settlement.WorkerNet)
					require.Equal(t, shared.NewAmount(refund), settlement.RefundAmount, "the user pays the same whether or not the task is audited")
					require.Equal(t, int64(refund), after.escrow)
					require.Equal(t, int64(gross-maintenance), after.held-before.held)
					require.Equal(t, int64(verifyShare+poolNet)-feesGross, after.pool-before.pool)
					require.Equal(t, int64(maintenance-poolNet)+feesMaint, after.treasury-before.treasury)
					require.Equal(t, int64(routing+model)+feesNet, after.rewards-before.rewards)
					balance, frozen := f.sessionBalance(t)
					require.Equal(t, refund, balance)
					require.Zero(t, frozen)
				}
				for _, fee := range outcome.Fees {
					require.Equal(t, v1SeatGross-v1SeatMaint, f.st.earnings[fee.Beneficiary])
				}
				require.Len(t, f.hooks.concluded, 1)
				require.Equal(t, conclusion, f.hooks.concluded[0].Conclusion)
				require.Empty(t, *f.faults, "C1 applies no fault for any conclusion")
				f.requireConserved(t)
			})
		}
	}
}

// A task that was not selected cannot be given an audit conclusion, and a
// selected one cannot be settled as unselected.
func TestV1ConclusionMustFitTheDraw(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.sampleFor(t, v1TriggerFirstOrder)
	require.ErrorIs(t, f.conclude(t, 70, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS}), types.ErrInvalidAuditConclusion)
	require.ErrorIs(t, f.keeper.v1ApplyConclusion(f.at(70), f.taskKey, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS}), types.ErrInvalidAuditConclusion)
	require.ErrorIs(t, f.conclude(t, 70, V1AuditOutcome{Conclusion: types.AuditConclusionV1(99)}), types.ErrInvalidAuditConclusion)

	undrawn := newV1Fixture(t, false)
	undrawn.verifiedReceipt(t, 10)
	require.ErrorIs(t, undrawn.conclude(t, 11, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS}), types.ErrInvalidAuditConclusion)
}

// ---- billing hold ---------------------------------------------------------------

func (f *v1Fixture) heldTask(t *testing.T) uint64 {
	t.Helper()
	drawn := f.sampleFor(t, v1TriggerBillingSlow)
	height := drawn + 50
	require.NoError(t, f.conclude(t, height, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT}))
	require.True(t, f.meta(t).SettlementHeldForBilling)
	return height
}

// A settlement held for a missing Task Builder billing check is refunded to
// the user in full when the hold expires: the Worker is paid nothing for the
// task and is not faulted, and nothing stays locked in escrow.
func TestV1BillingHoldExpiryRefundsTheUserInFull(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	held := f.heldTask(t)
	expire := held + types.RecommendedBillingAttestMaxHoldBlocks
	before := f.balances()

	f.block(t, expire-1)
	require.True(t, f.meta(t).SettlementHeldForBilling, "the hold runs to its last block")
	events := f.block(t, expire)

	meta := f.meta(t)
	require.False(t, meta.SettlementHeldForBilling)
	require.Equal(t, expire, meta.ConclusionHeight)
	require.Zero(t, meta.SettledUnits)
	settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(v1Reserved), settlement.RefundAmount)
	require.Equal(t, shared.NewAmount(0), settlement.WorkerNet)
	after := f.balances()
	require.Equal(t, before.escrow, after.escrow, "the reservation stays in escrow, now as free session balance")
	require.Equal(t, before.pool, after.pool)
	require.Equal(t, before.held, after.held)
	balance, frozen := f.sessionBalance(t)
	require.Equal(t, v1Reserved, balance)
	require.Zero(t, frozen, "nothing stays frozen")
	require.Empty(t, *f.faults)
	hold, err := v1AnyDue(f.ctx, f.keeper.V1.BillingHoldDue)
	require.NoError(t, err)
	require.False(t, hold)
	refunded := false
	for _, event := range events {
		refunded = refunded || event.Type == "task.v1.EventBillingHoldExpiredRefunded"
	}
	require.True(t, refunded)
	f.requireConserved(t)
}

// A billing check that arrives while the settlement is held releases it at
// the smaller of the two quantities.
func TestV1BillingHoldReleasedByALateCheckSettlesTheSmallerQuantity(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	held := f.heldTask(t)
	before := f.balances()
	response, err := f.server.AttestSlowReceipts(f.at(int64(held+10)), &types.MsgAttestSlowReceipts{
		SubmitterAddress: f.builders[0],
		Items: []types.SlowReceiptAttestationV1{{
			TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, AttestedBillingUnits: 4,
			AttestedBillingDigest: f.c6Digest(t, 4),
			BillingAnomalyClass:   types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
	meta := f.meta(t)
	require.False(t, meta.SettlementHeldForBilling)
	require.Equal(t, uint64(4), meta.SettledUnits)
	gross := 4 * v1Price / 1_000_000
	after := f.balances()
	require.Equal(t, int64(gross-gross*500/10_000), after.held-before.held)
	f.requireConserved(t)

	// The expiry finds nothing left to do.
	f.block(t, held+types.RecommendedBillingAttestMaxHoldBlocks)
	require.Equal(t, after, f.balances())
}

// ---- audit pool -------------------------------------------------------------------

// Without funds the pool pays nothing and records what it owes; it is topped
// up from the Treasury, never below the Treasury's minimum reserve and never
// by more than the per-block cap, and pays its arrears first in, first out.
func TestV1AuditPoolArrearsAreRecordedAndPaidInOrder(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	drawn := f.sampleFor(t, v1TriggerFirstOrder)
	require.Zero(t, f.bank.module(types.AuditPoolModuleName))

	// GRAY: the pool receives nothing from the task and owes three seats.
	require.NoError(t, f.conclude(t, drawn+50, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY, Fees: f.seatFees()}))
	ledger, balance, arrears, err := f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Zero(t, balance)
	require.Equal(t, v1Seats*v1SeatGross, arrears)
	require.Equal(t, uint64(4), ledger.NextSeq)
	require.Empty(t, f.st.earnings[f.verifiers[0]], "nothing is paid out of an empty pool")
	f.requireConserved(t)

	// A Treasury exactly at its minimum reserve gives nothing.
	params := f.v1Params
	minReserve := uint64(1_000)
	reserve := shared.NewAmount(minReserve)
	params.Verification.AuditPoolTreasuryMinReserve = &reserve
	perBlock := shared.NewAmount(40)
	params.Verification.AuditPoolAutoTopupMaxPerBlock = &perBlock
	target := shared.NewAmount(10)
	params.Verification.AuditPoolTargetReserve = &target
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.bank.fund(hubtypes.TreasuryModuleName, int64(minReserve))
	f.st.treasury = minReserve
	f.total = f.bank.total()
	f.block(t, drawn+51)
	require.Zero(t, f.st.treasuryDebits, "the top-up never draws the Treasury below its minimum reserve")

	// 75 above the reserve: 40 in the first block (the cap). The first seat's
	// network fee (1) returns to the Treasury, so the second block finds 36
	// above the reserve and takes exactly that.
	f.bank.fund(hubtypes.TreasuryModuleName, 75)
	f.st.treasury += 75
	f.total = f.bank.total()
	f.block(t, drawn+52)
	require.Equal(t, uint64(40), f.st.treasuryDebits)
	// 40 covers the first seat (30): it is paid, the second waits.
	require.Equal(t, v1SeatGross-v1SeatMaint, f.st.earnings[f.verifiers[0]])
	require.Zero(t, f.st.earnings[f.verifiers[1]])
	f.block(t, drawn+53)
	require.Equal(t, uint64(76), f.st.treasuryDebits)
	require.Equal(t, v1SeatGross-v1SeatMaint, f.st.earnings[f.verifiers[1]])
	require.Zero(t, f.st.earnings[f.verifiers[2]], "the third seat waits for funds, in order")
	require.Equal(t, int64(minReserve)+int64(v1SeatMaint), f.bank.module(hubtypes.TreasuryModuleName),
		"the Treasury was drawn down to its reserve and no further; the second seat's network fee then returned to it")
	_, balance, arrears, err = f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(16), balance)
	require.Equal(t, v1SeatGross, arrears)
	f.requireConserved(t)

	// Funds arrive: the last seat is paid and the arrears are gone.
	f.bank.fund(hubtypes.TreasuryModuleName, 100)
	f.st.treasury += 100
	f.total = f.bank.total()
	f.block(t, drawn+54)
	require.Equal(t, v1SeatGross-v1SeatMaint, f.st.earnings[f.verifiers[2]])
	_, _, arrears, err = f.keeper.v1PoolLedger(f.ctx)
	require.NoError(t, err)
	require.Zero(t, arrears)
	rows := 0
	require.NoError(t, v1CollectMap(f.ctx, f.keeper.V1.Arrears, func(uint64, types.VerifierArrearsState) error { rows++; return nil }))
	require.Zero(t, rows)
	f.requireConserved(t)
}

// While arrears are outstanding a new fee joins the queue behind them even if
// the pool could cover it: nobody jumps the queue.
func TestV1AuditPoolNewFeeQueuesBehindArrears(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	ctx := f.at(100)
	require.NoError(t, f.keeper.v1PoolPayFees(ctx, f.taskID, bytes32(0x61), []V1VerifierFee{{Verifier: f.verifiers[0], Beneficiary: f.verifiers[0], Gross: 500}}, 500, 100))
	f.bank.fund(types.AuditPoolModuleName, 100)
	f.total = f.bank.total()
	ledger, _, arrears, err := f.keeper.v1PoolLedger(ctx)
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1SetPoolLedger(ctx, ledger, 100, arrears))
	require.NoError(t, f.keeper.v1PoolPayFees(ctx, f.taskID, bytes32(0x61), []V1VerifierFee{{Verifier: f.verifiers[1], Beneficiary: f.verifiers[1], Gross: 50}}, 500, 100))
	require.Zero(t, f.st.earnings[f.verifiers[1]])
	_, balance, arrears, err := f.keeper.v1PoolLedger(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(100), balance)
	require.Equal(t, uint64(550), arrears)
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(ctx, true))
}

var _ = sdk.Events{}
