package types_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// revenueSplitVectorFile is the Wire fixture for the fee rule 3 admission
// maxima and the settlement items.
const revenueSplitVectorFile = "testdata/revenue_split_v1.json"

const (
	revenueAddress1 = "1a642f0e3c3af545e7acbd38b07251b3990914f1"
	revenueAddress2 = "c0c1c2c3c4c5c6c7c8c9cacbcccdcecfd0d1d2d3"
)

// feeRule3VectorPlan is the plan of the settlement_plan_v2 vector: an
// anchor-only task whose verify share is paid to the Worker.
func feeRule3VectorPlan(t *testing.T) tasktypes.SettlementPlanV1 {
	t.Helper()
	return tasktypes.SettlementPlanV1{
		TaskId:                       settlementHash(t, repeatHex("11", 32)),
		SettlementId:                 settlementHash(t, repeatHex("bb", 32)),
		FeeRuleVersion:               tasktypes.TaskFeeRuleVersionV3,
		EffectiveVerifyRound:         1,
		GeneratedTokenCount:          1000,
		WorkUnit:                     1000,
		WorkerGross:                  shared.NewAmount(120_000),
		WorkerMaintenance:            shared.NewAmount(600),
		WorkerNet:                    shared.NewAmount(119_400),
		VerifierSlotGross:            shared.NewAmount(0),
		GasReimbursements:            []tasktypes.TaskGasReimbursementV1{settlementVectorGasItem(t)},
		GasReimbursementsHash:        settlementHash(t, "2b0307c665550120236cb703ef2acc083eb30573d886fed71eba267e00f5b1e3"),
		MaintenanceFee:               shared.NewAmount(600),
		RefundAmount:                 shared.NewAmount(34_680),
		OriginalReservedAmount:       shared.NewAmount(160_000),
		SettlementFactsHash:          settlementHash(t, repeatHex("dd", 32)),
		TaskRoundSummaryHash:         settlementHash(t, repeatHex("cd", 32)),
		SettlementBillHash:           settlementHash(t, repeatHex("ab", 32)),
		WorkerVerifyShareGross:       shared.NewAmount(20_000),
		WorkerVerifyShareMaintenance: shared.NewAmount(100),
		UnpaidSeatTotal:              shared.NewAmount(0),
		RoutingFeeBps:                30,
		RoutingFeePayee:              settlementAddress(t, revenueAddress1),
		RoutingFee:                   shared.NewAmount(300),
		ModelRevenueBps:              500,
		ModelRevenuePayee:            settlementAddress(t, revenueAddress2),
		ModelRevenue:                 shared.NewAmount(5_000),
	}
}

func TestSettlementPlanHashV2MatchesWireVector(t *testing.T) {
	vector := loadSettlementVector(t, "settlement_plan_v2")
	require.Equal(t, shared.DomainSettlementPlanV2, vector.Domain)
	plan := feeRule3VectorPlan(t)
	got, err := tasktypes.SettlementPlanHash("trueopen-golden-1", plan)
	require.NoError(t, err)
	require.Equal(t, vector.DigestHex, hex.EncodeToString(got[:]))

	// The charge base excludes the verify share: a routing fee taken on the
	// whole worker_gross is the published mutation, a different plan.
	plan.RoutingFee = shared.NewAmount(360)
	changed, err := tasktypes.SettlementPlanHash("trueopen-golden-1", plan)
	require.NoError(t, err)
	require.Equal(t, settlementMutationDigest(t, "settlement_plan_v2", "charge_base.includes_verify_share"), hex.EncodeToString(changed[:]))
}

// settlementMutationDigest reads the digest a published mutation row of a
// round_settlement_v1 vector produces.
func settlementMutationDigest(t *testing.T, vectorName, mutationName string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(settlementVectorFile))
	require.NoError(t, err)
	var set struct {
		Vectors []struct {
			Name      string `json:"name"`
			Mutations []struct {
				Name      string `json:"name"`
				DigestHex string `json:"digest_hex"`
			} `json:"mutations"`
		} `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &set))
	for _, vector := range set.Vectors {
		if vector.Name != vectorName {
			continue
		}
		for _, mutation := range vector.Mutations {
			if mutation.Name == mutationName {
				require.NotEmpty(t, mutation.DigestHex)
				return mutation.DigestHex
			}
		}
	}
	t.Fatalf("mutation %s/%s is missing from %s", vectorName, mutationName, settlementVectorFile)
	return ""
}

// Each fee rule 3 field is committed: changing any one moves the digest.
func TestSettlementPlanHashV2CommitsEveryFeeField(t *testing.T) {
	base, err := tasktypes.SettlementPlanHash("trueopen-golden-1", feeRule3VectorPlan(t))
	require.NoError(t, err)
	for name, mutate := range map[string]func(*tasktypes.SettlementPlanV1){
		"worker_verify_share_gross":       func(p *tasktypes.SettlementPlanV1) { p.WorkerVerifyShareGross = shared.NewAmount(20_001) },
		"worker_verify_share_maintenance": func(p *tasktypes.SettlementPlanV1) { p.WorkerVerifyShareMaintenance = shared.NewAmount(101) },
		"unpaid_seat_total":               func(p *tasktypes.SettlementPlanV1) { p.UnpaidSeatTotal = shared.NewAmount(1) },
		"routing_fee_bps":                 func(p *tasktypes.SettlementPlanV1) { p.RoutingFeeBps = 31 },
		"routing_fee_payee":               func(p *tasktypes.SettlementPlanV1) { p.RoutingFeePayee = settlementAddress(t, revenueAddress2) },
		"routing_fee":                     func(p *tasktypes.SettlementPlanV1) { p.RoutingFee = shared.NewAmount(301) },
		"model_revenue_bps":               func(p *tasktypes.SettlementPlanV1) { p.ModelRevenueBps = 501 },
		"model_revenue_payee":             func(p *tasktypes.SettlementPlanV1) { p.ModelRevenuePayee = settlementAddress(t, revenueAddress1) },
		"model_revenue":                   func(p *tasktypes.SettlementPlanV1) { p.ModelRevenue = shared.NewAmount(5_001) },
	} {
		plan := feeRule3VectorPlan(t)
		mutate(&plan)
		got, err := tasktypes.SettlementPlanHash("trueopen-golden-1", plan)
		require.NoError(t, err, name)
		require.NotEqual(t, base, got, name)
	}
}

// Fee rule 2 commits none of fields 20-28, so a fee rule 2 plan that sets any
// of them is refused instead of carrying an uncommitted value. Fee rule 3
// requires both payees, and an unregistered fee rule is refused.
func TestSettlementPlanHashRefusesFieldsOutsideItsFeeRule(t *testing.T) {
	ruleTwo := func() tasktypes.SettlementPlanV1 {
		plan := feeRule3VectorPlan(t)
		plan.FeeRuleVersion = tasktypes.TaskFeeRuleVersionV2
		plan.WorkerVerifyShareGross, plan.WorkerVerifyShareMaintenance = shared.Amount{}, shared.Amount{}
		plan.UnpaidSeatTotal, plan.RoutingFee, plan.ModelRevenue = shared.Amount{}, shared.Amount{}, shared.Amount{}
		plan.RoutingFeeBps, plan.ModelRevenueBps = 0, 0
		plan.RoutingFeePayee, plan.ModelRevenuePayee = "", ""
		return plan
	}
	_, err := tasktypes.SettlementPlanHash("trueopen-golden-1", ruleTwo())
	require.NoError(t, err, "empty fields 20-28 are the fee rule 2 form")
	for name, mutate := range map[string]func(*tasktypes.SettlementPlanV1){
		"worker_verify_share_gross":       func(p *tasktypes.SettlementPlanV1) { p.WorkerVerifyShareGross = shared.NewAmount(1) },
		"worker_verify_share_maintenance": func(p *tasktypes.SettlementPlanV1) { p.WorkerVerifyShareMaintenance = shared.NewAmount(1) },
		"unpaid_seat_total":               func(p *tasktypes.SettlementPlanV1) { p.UnpaidSeatTotal = shared.NewAmount(1) },
		"routing_fee_bps":                 func(p *tasktypes.SettlementPlanV1) { p.RoutingFeeBps = 1 },
		"routing_fee_payee":               func(p *tasktypes.SettlementPlanV1) { p.RoutingFeePayee = settlementAddress(t, revenueAddress1) },
		"routing_fee":                     func(p *tasktypes.SettlementPlanV1) { p.RoutingFee = shared.NewAmount(1) },
		"model_revenue_bps":               func(p *tasktypes.SettlementPlanV1) { p.ModelRevenueBps = 1 },
		"model_revenue_payee":             func(p *tasktypes.SettlementPlanV1) { p.ModelRevenuePayee = settlementAddress(t, revenueAddress2) },
		"model_revenue":                   func(p *tasktypes.SettlementPlanV1) { p.ModelRevenue = shared.NewAmount(1) },
	} {
		plan := ruleTwo()
		mutate(&plan)
		_, err := tasktypes.SettlementPlanHash("trueopen-golden-1", plan)
		require.ErrorContains(t, err, "fields 20-28", name)
	}

	for name, mutate := range map[string]func(*tasktypes.SettlementPlanV1){
		"routing_fee_payee absent":   func(p *tasktypes.SettlementPlanV1) { p.RoutingFeePayee = "" },
		"model_revenue_payee absent": func(p *tasktypes.SettlementPlanV1) { p.ModelRevenuePayee = "" },
		"unregistered fee rule":      func(p *tasktypes.SettlementPlanV1) { p.FeeRuleVersion = 5 },
		"fee rule 4 treasury_bps":    func(p *tasktypes.SettlementPlanV1) { p.TreasuryBps = 1 },
		"fee rule 4 treasury_fee":    func(p *tasktypes.SettlementPlanV1) { p.TreasuryFee = shared.NewAmount(1) },
		"fee rule 4 validator_bps":   func(p *tasktypes.SettlementPlanV1) { p.ValidatorBps = 1 },
		"fee rule 4 validator_fee":   func(p *tasktypes.SettlementPlanV1) { p.ValidatorFee = shared.NewAmount(1) },
		"fee rule 4 verify_share":    func(p *tasktypes.SettlementPlanV1) { p.VerifyShareBps = 1 },
	} {
		plan := feeRule3VectorPlan(t)
		mutate(&plan)
		_, err := tasktypes.SettlementPlanHash("trueopen-golden-1", plan)
		require.Error(t, err, name)
	}
}

// feeRule4VectorPlan is the fee rule 3 vector plan moved to fee rule 4: the
// same task, its gross split 5.5% / 0.25% / 0.25% with a 10% royalty and a
// 9.09% verify share paid into the audit pool.
func feeRule4VectorPlan(t *testing.T) tasktypes.SettlementPlanV1 {
	t.Helper()
	plan := feeRule3VectorPlan(t)
	plan.FeeRuleVersion = tasktypes.TaskFeeRuleVersionV4
	plan.WorkerGross, plan.WorkerMaintenance, plan.WorkerNet = shared.NewAmount(92_292), shared.NewAmount(0), shared.NewAmount(92_292)
	plan.WorkerVerifyShareGross, plan.WorkerVerifyShareMaintenance = shared.NewAmount(0), shared.NewAmount(0)
	plan.UnpaidSeatTotal = shared.NewAmount(9_228)
	plan.RoutingFeeBps, plan.RoutingFee = 25, shared.NewAmount(300)
	plan.ModelRevenueBps, plan.ModelRevenue = 1_000, shared.NewAmount(11_280)
	plan.TreasuryBps, plan.TreasuryFee = 550, shared.NewAmount(6_600)
	plan.ValidatorBps, plan.ValidatorFee = 25, shared.NewAmount(300)
	plan.VerifyShareBps = 909
	plan.MaintenanceFee = shared.NewAmount(6_600 + 9_228)
	plan.RefundAmount = shared.NewAmount(160_000 - 120_000 - 20) // 20 of gas reimbursed, as in the fee rule 3 vector
	return plan
}

// The fee rule 4 plan commitment is pinned: domain TRUEOPEN_SETTLEMENT_PLAN_V3,
// the fee rule 3 frame followed by fields 29-33, each of which moves it.
func TestFeeRuleV4SettlementPlanHashGolden(t *testing.T) {
	split, err := tasktypes.FeeRuleV4Split(120_000, 550, 25, 25, 1_000, 909)
	require.NoError(t, err)
	require.Equal(t, tasktypes.FeeRuleV4SplitV1{Gross: 120_000, Treasury: 6_600, Builder: 300, Validator: 300,
		Pool: 112_800, Royalty: 11_280, Compute: 101_520, Verify: 9_228}, split)
	require.Equal(t, uint64(92_292), split.Compute-split.Verify)

	plan := feeRule4VectorPlan(t)
	got, err := tasktypes.SettlementPlanHash("trueopen-golden-1", plan)
	require.NoError(t, err)
	require.Equal(t, feeRule4SettlementPlanGoldenHex, hex.EncodeToString(got[:]))
	ruleThree, err := tasktypes.SettlementPlanHash("trueopen-golden-1", feeRule3VectorPlan(t))
	require.NoError(t, err)
	require.NotEqual(t, ruleThree, got)

	seen := map[[32]byte]string{got: "<unmutated>"}
	for name, mutate := range map[string]func(*tasktypes.SettlementPlanV1){
		"treasury_bps":     func(p *tasktypes.SettlementPlanV1) { p.TreasuryBps++ },
		"treasury_fee":     func(p *tasktypes.SettlementPlanV1) { p.TreasuryFee = shared.NewAmount(6_601) },
		"validator_bps":    func(p *tasktypes.SettlementPlanV1) { p.ValidatorBps++ },
		"validator_fee":    func(p *tasktypes.SettlementPlanV1) { p.ValidatorFee = shared.NewAmount(301) },
		"verify_share_bps": func(p *tasktypes.SettlementPlanV1) { p.VerifyShareBps++ },
	} {
		mutated := feeRule4VectorPlan(t)
		mutate(&mutated)
		digest, err := tasktypes.SettlementPlanHash("trueopen-golden-1", mutated)
		require.NoError(t, err, name)
		previous, collided := seen[digest]
		require.False(t, collided, "%s collides with %s", name, previous)
		seen[digest] = name
	}
}

const feeRule4SettlementPlanGoldenHex = "35ee8f5a25a18c73ad2a67e0e21c5522e3910baeee7dc8cad9366e5574d423ef"

type revenueSplitAddress struct {
	Bech32 string `json:"bech32"`
	Hex    string `json:"hex"`
}

type revenueSplitFixture struct {
	AdmissionCases []struct {
		Name   string `json:"name"`
		Inputs struct {
			MaxOutputTokens string `json:"max_output_tokens"`
			PriceBid        string `json:"price_bid"`
			VerifyRatioBps  uint32 `json:"verify_ratio_bps"`
			RoutingFeeBps   uint32 `json:"routing_fee_bps"`
			ModelRevenueBps uint32 `json:"model_revenue_bps"`
			TxFeeReserve    string `json:"tx_fee_reserve"`
			MaxFee          string `json:"max_fee"`
		} `json:"inputs"`
		Expect          string `json:"expect"`
		WorkerMax       string `json:"worker_max"`
		VerifyMax       string `json:"verify_max"`
		OrderValue      string `json:"order_value"`
		RoutingFeeMax   string `json:"routing_fee_max"`
		ModelRevenueMax string `json:"model_revenue_max"`
	} `json:"admission_cases"`
	ItemCases []struct {
		Name string `json:"name"`
		Plan struct {
			FeeRuleVersion               uint64 `json:"fee_rule_version"`
			WorkerGross                  string `json:"worker_gross"`
			WorkerMaintenance            string `json:"worker_maintenance"`
			WorkerNet                    string `json:"worker_net"`
			WorkerVerifyShareGross       string `json:"worker_verify_share_gross"`
			WorkerVerifyShareMaintenance string `json:"worker_verify_share_maintenance"`
			VerifierPayouts              []struct {
				OperatorAddress       revenueSplitAddress `json:"operator_address"`
				SelectedVerifierIndex uint32              `json:"selected_verifier_index"`
				Gross                 string              `json:"gross"`
				Maintenance           string              `json:"maintenance"`
				Net                   string              `json:"net"`
			} `json:"verifier_payouts"`
			GasReimbursements []struct {
				FeePayer         revenueSplitAddress `json:"fee_payer"`
				ReimbursedAmount string              `json:"reimbursed_amount"`
			} `json:"gas_reimbursements"`
			MaintenanceFee         string               `json:"maintenance_fee"`
			UnpaidSeatTotal        string               `json:"unpaid_seat_total"`
			RoutingFeeBps          uint32               `json:"routing_fee_bps"`
			RoutingFeePayee        *revenueSplitAddress `json:"routing_fee_payee"`
			RoutingFee             string               `json:"routing_fee"`
			ModelRevenueBps        uint32               `json:"model_revenue_bps"`
			ModelRevenuePayee      *revenueSplitAddress `json:"model_revenue_payee"`
			ModelRevenue           string               `json:"model_revenue"`
			RefundAmount           string               `json:"refund_amount"`
			OriginalReservedAmount string               `json:"original_reserved_amount"`
		} `json:"plan"`
		WorkerOperatorAddress revenueSplitAddress `json:"worker_operator_address"`
		SessionOwner          revenueSplitAddress `json:"session_owner"`
		WorkerNetHeldForBatch bool                `json:"worker_net_held_for_batch"`
		Items                 []struct {
			Kind         string               `json:"kind"`
			Beneficiary  *revenueSplitAddress `json:"beneficiary"`
			Amount       string               `json:"amount"`
			HeldForBatch bool                 `json:"held_for_batch"`
		} `json:"items"`
	} `json:"item_cases"`
}

func loadRevenueSplitFixture(t *testing.T) revenueSplitFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(revenueSplitVectorFile))
	require.NoError(t, err)
	var fixture revenueSplitFixture
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.NotEmpty(t, fixture.AdmissionCases)
	require.NotEmpty(t, fixture.ItemCases)
	return fixture
}

// TaskOrderCosts reproduces every published admission case: the maxima, and
// acceptance only when order_value + both maxima + tx_fee_reserve fits.
func TestTaskOrderCostsMatchesRevenueSplitVector(t *testing.T) {
	for _, c := range loadRevenueSplitFixture(t).AdmissionCases {
		t.Run(c.Name, func(t *testing.T) {
			tokens, err := strconv.ParseUint(c.Inputs.MaxOutputTokens, 10, 64)
			require.NoError(t, err)
			order := tasktypes.TaskOrderV3{
				GenerationParams: tasktypes.GenerationParamsV1{MaxOutputTokens: tokens},
				PriceBid:         shared.Amount{AtomicUnits: c.Inputs.PriceBid},
				MaxFee:           shared.Amount{AtomicUnits: c.Inputs.MaxFee},
				TxFeeReserve:     shared.Amount{AtomicUnits: c.Inputs.TxFeeReserve},
			}
			costs, err := tasktypes.TaskOrderCosts(order, c.Inputs.VerifyRatioBps, c.Inputs.RoutingFeeBps, c.Inputs.ModelRevenueBps)
			if c.Expect == "reject" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.WorkerMax, costs.WorkerMax.AtomicUnits)
			require.Equal(t, c.VerifyMax, costs.VerifyMax.AtomicUnits)
			require.Equal(t, c.OrderValue, costs.OrderValue.AtomicUnits)
			require.Equal(t, c.RoutingFeeMax, costs.RoutingFeeMax.AtomicUnits)
			require.Equal(t, c.ModelRevenueMax, costs.ModelRevenueMax.AtomicUnits)
		})
	}
}

// SettlementItems reproduces every published item list from its plan.
func TestSettlementItemsMatchRevenueSplitVector(t *testing.T) {
	address := func(a *revenueSplitAddress) string {
		if a == nil {
			return ""
		}
		return settlementAddress(t, a.Hex)
	}
	amount := func(text string) shared.Amount {
		return shared.Amount{AtomicUnits: text}
	}
	for _, c := range loadRevenueSplitFixture(t).ItemCases {
		t.Run(c.Name, func(t *testing.T) {
			p := c.Plan
			plan := tasktypes.SettlementPlanV1{
				FeeRuleVersion: p.FeeRuleVersion,
				WorkerGross:    amount(p.WorkerGross), WorkerMaintenance: amount(p.WorkerMaintenance), WorkerNet: amount(p.WorkerNet),
				MaintenanceFee: amount(p.MaintenanceFee), RefundAmount: amount(p.RefundAmount),
				OriginalReservedAmount: amount(p.OriginalReservedAmount),
			}
			if p.FeeRuleVersion == tasktypes.TaskFeeRuleVersionV3 {
				plan.WorkerVerifyShareGross, plan.WorkerVerifyShareMaintenance = amount(p.WorkerVerifyShareGross), amount(p.WorkerVerifyShareMaintenance)
				plan.UnpaidSeatTotal, plan.RoutingFee, plan.ModelRevenue = amount(p.UnpaidSeatTotal), amount(p.RoutingFee), amount(p.ModelRevenue)
				plan.RoutingFeeBps, plan.RoutingFeePayee = p.RoutingFeeBps, address(p.RoutingFeePayee)
				plan.ModelRevenueBps, plan.ModelRevenuePayee = p.ModelRevenueBps, address(p.ModelRevenuePayee)
			}
			for _, payout := range p.VerifierPayouts {
				plan.VerifierPayouts = append(plan.VerifierPayouts, tasktypes.VerifierPayoutV1{
					OperatorAddress: address(&payout.OperatorAddress), SelectedVerifierIndex: payout.SelectedVerifierIndex,
					Gross: amount(payout.Gross), Maintenance: amount(payout.Maintenance), Net: amount(payout.Net),
				})
			}
			for _, gas := range p.GasReimbursements {
				plan.GasReimbursements = append(plan.GasReimbursements, tasktypes.TaskGasReimbursementV1{
					FeePayer: address(&gas.FeePayer), ReimbursedAmount: amount(gas.ReimbursedAmount),
				})
			}
			items, err := tasktypes.SettlementItems(plan, address(&c.WorkerOperatorAddress), address(&c.SessionOwner), c.WorkerNetHeldForBatch)
			require.NoError(t, err)
			require.Len(t, items, len(c.Items))
			for i, want := range c.Items {
				require.Equal(t, want.Kind, items[i].Kind.String(), "item %d", i)
				require.Equal(t, address(want.Beneficiary), items[i].Beneficiary, "item %d", i)
				require.Equal(t, want.Amount, items[i].Amount.AtomicUnits, "item %d", i)
				require.Equal(t, want.HeldForBatch, items[i].HeldForBatch, "item %d", i)
			}
		})
	}
}

// A fee rule 2 plan cannot be listed with fee rule 3 amounts, and an item
// with an amount must have a beneficiary.
func TestSettlementItemsRefuseInconsistentPlans(t *testing.T) {
	plan := feeRule3VectorPlan(t)
	plan.FeeRuleVersion = tasktypes.TaskFeeRuleVersionV2
	_, err := tasktypes.SettlementItems(plan, settlementAddress(t, revenueAddress1), settlementAddress(t, revenueAddress2), false)
	require.ErrorContains(t, err, "fields 20-28")

	plan = feeRule3VectorPlan(t)
	_, err = tasktypes.SettlementItems(plan, "", settlementAddress(t, revenueAddress2), false)
	require.ErrorContains(t, err, "no beneficiary", "the Worker's net needs the Worker")

	plan.UnpaidSeatTotal = shared.NewAmount(601)
	_, err = tasktypes.SettlementItems(plan, settlementAddress(t, revenueAddress1), settlementAddress(t, revenueAddress2), false)
	require.ErrorContains(t, err, "unpaid_seat_total exceeds maintenance_fee")
}

func TestTaskFeeParamsRatesAndRules(t *testing.T) {
	params := tasktypes.DefaultTaskParams().WithRecommendedAnchorWindows()
	require.Equal(t, tasktypes.TaskFeeRuleVersionV3, params.Fee.FeeRuleVersion)
	require.Zero(t, params.Fee.RoutingFeeBps)
	require.Zero(t, params.Fee.ModelRevenueBps)
	require.NoError(t, params.Validate())

	for _, bps := range []uint32{0, 30, 500, tasktypes.BasisPointsMaximum} {
		p := params
		p.Fee.RoutingFeeBps, p.Fee.ModelRevenueBps = bps, bps
		require.NoError(t, p.Validate(), "rate %d", bps)
	}
	p := params
	p.Fee.RoutingFeeBps = tasktypes.BasisPointsMaximum + 1
	require.Error(t, p.Validate())
	p = params
	p.Fee.ModelRevenueBps = tasktypes.BasisPointsMaximum + 1
	require.Error(t, p.Validate())

	// A fee rule 2 body is history only: it validates as a recorded body with
	// zero rates, never as the body in force.
	ruleTwo := params
	ruleTwo.Fee.FeeRuleVersion = tasktypes.TaskFeeRuleVersionV2
	require.Error(t, ruleTwo.Validate())
	require.NoError(t, tasktypes.ValidateHistoricalTaskParams(ruleTwo))
	withRate := ruleTwo
	withRate.Fee.RoutingFeeBps = 1
	require.Error(t, tasktypes.ValidateHistoricalTaskParams(withRate))

	// The fee rule 3 migration of a fee rule 2 body.
	migrated := ruleTwo.WithFeeRuleV3()
	require.Equal(t, tasktypes.TaskFeeRuleVersionV3, migrated.Fee.FeeRuleVersion)
	require.NoError(t, migrated.Validate())
	require.Equal(t, params, params.WithFeeRuleV3(), "a fee rule 3 body is left alone")

	// The fee section of a fee rule 2 body frames fields 1-7, so its two new
	// fields cannot change its commitment; under fee rule 3 they do.
	before, err := tasktypes.TaskParamsHashV1("trueopen-fee-rule", 1, ruleTwo)
	require.NoError(t, err)
	current, err := tasktypes.TaskParamsHashV1("trueopen-fee-rule", 1, migrated)
	require.NoError(t, err)
	require.NotEqual(t, before, current)
	raised := migrated
	raised.Fee.RoutingFeeBps = 30
	changed, err := tasktypes.TaskParamsHashV1("trueopen-fee-rule", 1, raised)
	require.NoError(t, err)
	require.NotEqual(t, current, changed)

	// Governance cannot move the fee rule.
	field, frozen := tasktypes.GenesisOnlyTaskParamsChanged(migrated, ruleTwo)
	require.True(t, frozen)
	require.Equal(t, "fee.fee_rule_version", field)
	_, frozen = tasktypes.GenesisOnlyTaskParamsChanged(migrated, raised)
	require.False(t, frozen, "governance sets the rates")
}

func TestTaskBudgetFeeRuleFields(t *testing.T) {
	routing, model := settlementAddress(t, revenueAddress1), settlementAddress(t, revenueAddress2)
	ruleThree := tasktypes.TaskBudgetState{
		FeeRuleVersion: tasktypes.TaskFeeRuleVersionV3, WorkerMax: shared.NewAmount(120_000),
		RoutingFeeBpsSnapshot: 30, ModelRevenueBpsSnapshot: 500,
		RoutingFeeMax: shared.NewAmount(360), ModelRevenueMax: shared.NewAmount(6_000),
		RoutingFeePayee: routing, ModelRevenuePayee: model,
	}
	require.NoError(t, tasktypes.ValidateTaskBudgetFeeRule(ruleThree))
	for name, mutate := range map[string]func(*tasktypes.TaskBudgetState){
		"maximum off its rate": func(b *tasktypes.TaskBudgetState) { b.RoutingFeeMax = shared.NewAmount(361) },
		"rate above 10000":     func(b *tasktypes.TaskBudgetState) { b.ModelRevenueBpsSnapshot = tasktypes.BasisPointsMaximum + 1 },
		"routing payee absent": func(b *tasktypes.TaskBudgetState) { b.RoutingFeePayee = "" },
		"model payee absent":   func(b *tasktypes.TaskBudgetState) { b.ModelRevenuePayee = "" },
		"unregistered rule":    func(b *tasktypes.TaskBudgetState) { b.FeeRuleVersion = 1 },
	} {
		budget := ruleThree
		mutate(&budget)
		require.Error(t, tasktypes.ValidateTaskBudgetFeeRule(budget), name)
	}

	ruleTwo := tasktypes.TaskBudgetState{FeeRuleVersion: tasktypes.TaskFeeRuleVersionV2, WorkerMax: shared.NewAmount(120_000)}
	require.NoError(t, tasktypes.ValidateTaskBudgetFeeRule(ruleTwo), "a budget admitted before fee rule 3 reads the fields empty")
	ruleTwo.RoutingFeePayee = routing
	require.Error(t, tasktypes.ValidateTaskBudgetFeeRule(ruleTwo))
}

func TestTaskSettlementFeeRuleFields(t *testing.T) {
	plan := feeRule3VectorPlan(t)
	ruleThree := tasktypes.TaskSettlementState{
		FeeRuleVersion: tasktypes.TaskFeeRuleVersionV3, WorkerGross: plan.WorkerGross, WorkerMaintenance: plan.WorkerMaintenance,
		MaintenanceFee: plan.MaintenanceFee, WorkerVerifyShareGross: plan.WorkerVerifyShareGross,
		WorkerVerifyShareMaintenance: plan.WorkerVerifyShareMaintenance, UnpaidSeatTotal: plan.UnpaidSeatTotal,
		RoutingFeeBps: plan.RoutingFeeBps, RoutingFeePayee: plan.RoutingFeePayee, RoutingFee: plan.RoutingFee,
		ModelRevenueBps: plan.ModelRevenueBps, ModelRevenuePayee: plan.ModelRevenuePayee, ModelRevenue: plan.ModelRevenue,
	}
	require.NoError(t, tasktypes.ValidateTaskSettlementFeeRule(ruleThree))
	for name, mutate := range map[string]func(*tasktypes.TaskSettlementState){
		"share above worker gross": func(s *tasktypes.TaskSettlementState) { s.WorkerVerifyShareGross = shared.NewAmount(120_001) },
		"unpaid above maintenance": func(s *tasktypes.TaskSettlementState) { s.UnpaidSeatTotal = shared.NewAmount(601) },
		"payee absent":             func(s *tasktypes.TaskSettlementState) { s.ModelRevenuePayee = "" },
		"amount not canonical":     func(s *tasktypes.TaskSettlementState) { s.RoutingFee = shared.Amount{} },
	} {
		state := ruleThree
		mutate(&state)
		require.Error(t, tasktypes.ValidateTaskSettlementFeeRule(state), name)
	}
	ruleTwo := tasktypes.TaskSettlementState{FeeRuleVersion: tasktypes.TaskFeeRuleVersionV2}
	require.NoError(t, tasktypes.ValidateTaskSettlementFeeRule(ruleTwo))
	ruleTwo.RoutingFee = shared.NewAmount(1)
	require.Error(t, tasktypes.ValidateTaskSettlementFeeRule(ruleTwo))
}
