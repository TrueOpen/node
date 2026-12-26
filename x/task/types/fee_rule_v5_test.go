package types_test

import (
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	tasktypes "github.com/TrueOpen/node/x/task/types"
)

const feeV5TO1 = uint64(1_000_000)

func feeV5Rates() tasktypes.FeeRuleV5Rates {
	return tasktypes.FeeRuleV5Rates{InQuotaBps: 600, OverQuotaBps: 2_100, GatewayBps: 25, ValidatorBps: 25, VerifyShareBps: 200}
}

// The order of 100 of the economic model document: 106 inside the quota, 121
// without one, and 115 when the quota covers 40 of it.
func TestFeeRuleV5DocumentExamples(t *testing.T) {
	for _, tc := range []struct {
		quota uint64
		want  tasktypes.FeeRuleV5SplitV1
	}{
		{100 * feeV5TO1, tasktypes.FeeRuleV5SplitV1{InQuota: 100 * feeV5TO1, InQuotaFee: 6 * feeV5TO1,
			TotalFee: 6 * feeV5TO1, Treasury: 5_500_000, UserPays: 106 * feeV5TO1}},
		{40 * feeV5TO1, tasktypes.FeeRuleV5SplitV1{InQuota: 40 * feeV5TO1, OverQuota: 60 * feeV5TO1, InQuotaFee: 2_400_000,
			OverQuotaFee: 12_600_000, TotalFee: 15 * feeV5TO1, Treasury: 14_500_000, UserPays: 115 * feeV5TO1}},
		{0, tasktypes.FeeRuleV5SplitV1{OverQuota: 100 * feeV5TO1, OverQuotaFee: 21 * feeV5TO1,
			TotalFee: 21 * feeV5TO1, Treasury: 20_500_000, UserPays: 121 * feeV5TO1}},
	} {
		tc.want.Gross, tc.want.Gateway, tc.want.Validator = 100*feeV5TO1, 250_000, 250_000
		tc.want.Inference, tc.want.Verify = 98*feeV5TO1, 2*feeV5TO1
		got, err := tasktypes.FeeRuleV5Split(100*feeV5TO1, tc.quota, feeV5Rates())
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	charge, err := tasktypes.FeeRuleV5MaxCharge(100*feeV5TO1, feeV5Rates())
	require.NoError(t, err)
	require.Equal(t, 121*feeV5TO1, charge)
}

func TestFeeRuleV5QuotaEdges(t *testing.T) {
	const gross = 100 * feeV5TO1
	for _, tc := range []struct{ quota, inQuota, fee uint64 }{
		{0, 0, 21_000_000},
		{1, 1, 20_999_999}, // floor(0.06) + floor(20,999,999.79)
		{gross - 1, gross - 1, 5_999_999},
		{gross, gross, 6_000_000}, // used up exactly
		{gross + 1, gross, 6_000_000},
		{math.MaxUint64, gross, 6_000_000},
	} {
		got, err := tasktypes.FeeRuleV5Split(gross, tc.quota, feeV5Rates())
		require.NoError(t, err)
		require.Equal(t, tc.inQuota, got.InQuota, "quota %d", tc.quota)
		require.Equal(t, tc.fee, got.TotalFee, "quota %d", tc.quota)
	}
}

// Tiny orders round to a small or no fee; the model's minimum order value is
// what keeps them out.
func TestFeeRuleV5TinyOrders(t *testing.T) {
	for _, tc := range []struct{ gross, quota, fee, treasury, gateway, validator uint64 }{
		{0, 0, 0, 0, 0, 0},
		{0, 100, 0, 0, 0, 0},
		{1, 1, 0, 0, 0, 0},
		{16, 16, 0, 0, 0, 0},
		{17, 17, 1, 1, 0, 0},
		{4, 0, 0, 0, 0, 0},
		{5, 0, 1, 1, 0, 0},
		{20, 16, 0, 0, 0, 0}, // 0.96 and 0.84, floored separately
		{399, 399, 23, 23, 0, 0},
		{400, 400, 24, 22, 1, 1},
	} {
		got, err := tasktypes.FeeRuleV5Split(tc.gross, tc.quota, feeV5Rates())
		require.NoError(t, err)
		require.Equal(t, []uint64{tc.fee, tc.treasury, tc.gateway, tc.validator, tc.gross + tc.fee},
			[]uint64{got.TotalFee, got.Treasury, got.Gateway, got.Validator, got.UserPays}, "gross %d quota %d", tc.gross, tc.quota)
	}
	// Every small order at every quota: the node shares always fit in the fee.
	for gross := uint64(0); gross <= 850; gross++ {
		for quota := uint64(0); quota <= gross; quota++ {
			requireFeeV5Conserves(t, gross, quota, feeV5Rates())
		}
	}
}

// requireFeeV5Conserves checks one split against unbounded integers and the
// sum of what is paid out against what the user pays.
func requireFeeV5Conserves(t *testing.T, gross, quota uint64, r tasktypes.FeeRuleV5Rates) {
	t.Helper()
	got, err := tasktypes.FeeRuleV5Split(gross, quota, r)
	if err != nil {
		t.Fatalf("gross %d quota %d rates %+v: %v", gross, quota, r, err)
	}
	n := func(v uint64) *big.Int { return new(big.Int).SetUint64(v) }
	share := func(base uint64, bps uint32) *big.Int {
		v := new(big.Int).Mul(n(base), n(uint64(bps)))
		return v.Div(v, n(10_000))
	}
	inQuota := min(gross, quota)
	fee := new(big.Int).Add(share(inQuota, r.InQuotaBps), share(gross-inQuota, r.OverQuotaBps))
	pays := new(big.Int).Add(n(gross), fee)
	// Rounding may leave the fee one unit short of the node shares; the gateway
	// gives way before the validators do.
	validator, gateway := share(gross, r.ValidatorBps), share(gross, r.GatewayBps)
	if short := new(big.Int).Sub(new(big.Int).Add(validator, gateway), fee); short.Sign() > 0 {
		if short.Cmp(n(1)) != 0 || got.Treasury != 0 {
			t.Fatalf("gross %d quota %d rates %+v: short by %s: %+v", gross, quota, r, short, got)
		}
		if gateway.Sign() > 0 {
			gateway.Sub(gateway, short)
		} else {
			validator.Sub(validator, short)
		}
	}
	paidOut := new(big.Int)
	for _, v := range []uint64{got.Inference, got.Verify, got.Treasury, got.Gateway, got.Validator} {
		paidOut.Add(paidOut, n(v))
	}
	if n(got.TotalFee).Cmp(fee) != 0 || n(got.UserPays).Cmp(pays) != 0 || paidOut.Cmp(pays) != 0 ||
		n(got.Gateway).Cmp(gateway) != 0 || n(got.Validator).Cmp(validator) != 0 ||
		n(got.Verify).Cmp(share(gross, r.VerifyShareBps)) != 0 || got.InQuota != inQuota || got.InQuota+got.OverQuota != gross {
		t.Fatalf("gross %d quota %d rates %+v: %+v", gross, quota, r, got)
	}
	charge, err := tasktypes.FeeRuleV5MaxCharge(gross, r)
	if err != nil || got.UserPays > charge {
		t.Fatalf("gross %d quota %d rates %+v: pays %d above the maximum %d (%v)", gross, quota, r, got.UserPays, charge, err)
	}
}

func TestFeeRuleV5ConservationRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(20261226))
	// Any gross up to half of uint64, at every magnitude: the payment is at
	// most twice the gross, so it always fits.
	magnitude := func() uint64 { return rng.Uint64() >> uint(1+rng.Intn(62)) }
	for range 300_000 {
		gross := magnitude()
		quota := magnitude()
		if rng.Intn(2) == 0 && gross > 0 {
			quota = rng.Uint64() % gross
		}
		requireFeeV5Conserves(t, gross, quota, feeV5Rates())

		// Any governed rates Validate accepts, down to no margin at all.
		rates := tasktypes.FeeRuleV5Rates{GatewayBps: uint32(rng.Intn(500)), ValidatorBps: uint32(rng.Intn(500)), VerifyShareBps: uint32(rng.Intn(10_001))}
		least := rates.GatewayBps + rates.ValidatorBps
		rates.InQuotaBps = least + uint32(rng.Intn(int(10_001-least)))
		rates.OverQuotaBps = least + uint32(rng.Intn(int(10_001-least)))
		requireFeeV5Conserves(t, gross, quota, rates)
	}
}

func TestFeeRuleV5Refusals(t *testing.T) {
	for name, mutate := range map[string]func(*tasktypes.FeeRuleV5Rates){
		"in quota above 100%":     func(r *tasktypes.FeeRuleV5Rates) { r.InQuotaBps = 10_001 },
		"over quota above 100%":   func(r *tasktypes.FeeRuleV5Rates) { r.OverQuotaBps = 10_001 },
		"gateway wraps":           func(r *tasktypes.FeeRuleV5Rates) { r.GatewayBps = math.MaxUint32 },
		"validator wraps":         func(r *tasktypes.FeeRuleV5Rates) { r.ValidatorBps = math.MaxUint32 },
		"verify share above 100%": func(r *tasktypes.FeeRuleV5Rates) { r.VerifyShareBps = 10_001 },
		"node shares above fee":   func(r *tasktypes.FeeRuleV5Rates) { r.GatewayBps = 576 },
	} {
		rates := feeV5Rates()
		mutate(&rates)
		got, err := tasktypes.FeeRuleV5Split(100, 0, rates)
		require.Error(t, err, name)
		require.Zero(t, got, name)
		_, err = tasktypes.FeeRuleV5MaxCharge(100, rates)
		require.Error(t, err, name)
	}

	_, err := tasktypes.FeeRuleV5Split(math.MaxUint64, 0, feeV5Rates())
	require.ErrorContains(t, err, "user payment overflows")
	_, err = tasktypes.FeeRuleV5MaxCharge(math.MaxUint64, feeV5Rates())
	require.ErrorContains(t, err, "maximum charge overflows")
}

// Total fees only a few basis points above the node shares, on small orders:
// rounding never fails the split, and nothing is lost or made up.
func TestFeeRuleV5ThinMarginIsCutNotRefused(t *testing.T) {
	// 195 inside and 605 beyond the quota floor to a fee of 0 + 3, one less
	// than the two node shares of 2.
	thin := tasktypes.FeeRuleV5Rates{InQuotaBps: 51, OverQuotaBps: 51, GatewayBps: 25, ValidatorBps: 25, VerifyShareBps: 200}
	got, err := tasktypes.FeeRuleV5Split(800, 195, thin)
	require.NoError(t, err)
	require.Equal(t, tasktypes.FeeRuleV5SplitV1{Gross: 800, InQuota: 195, OverQuota: 605, OverQuotaFee: 3, TotalFee: 3,
		Validator: 2, Gateway: 1, Inference: 784, Verify: 16, UserPays: 803}, got)

	// With no gateway share to give way, the validators take the cut.
	got, err = tasktypes.FeeRuleV5Split(200, 100, tasktypes.FeeRuleV5Rates{InQuotaBps: 50, OverQuotaBps: 50, ValidatorBps: 50})
	require.NoError(t, err)
	require.Equal(t, tasktypes.FeeRuleV5SplitV1{Gross: 200, InQuota: 100, OverQuota: 100, Inference: 200, UserPays: 200}, got)

	cut := 0
	for _, nodes := range [][2]uint32{{25, 25}, {50, 0}, {0, 50}, {33, 17}} {
		for margin := uint32(0); margin <= 4; margin++ {
			rates := tasktypes.FeeRuleV5Rates{InQuotaBps: 50 + margin, OverQuotaBps: 50 + margin, GatewayBps: nodes[0], ValidatorBps: nodes[1], VerifyShareBps: 200}
			for gross := uint64(0); gross <= 500; gross++ {
				for quota := uint64(0); quota <= gross; quota += 5 {
					requireFeeV5Conserves(t, gross, quota, rates)
					split, err := tasktypes.FeeRuleV5Split(gross, quota, rates)
					if err != nil {
						t.Fatal(err)
					}
					if split.Gateway+split.Validator < gross*uint64(nodes[0])/10_000+gross*uint64(nodes[1])/10_000 {
						cut++
					}
				}
			}
		}
	}
	require.Positive(t, cut, "the grid must reach the cut")
}
