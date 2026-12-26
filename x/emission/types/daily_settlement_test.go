package types_test

import (
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/emission/types"
)

const (
	to1 = types.UTO1PerTO1

	firstSupplyQuota    = 13_440_000 * to1
	firstBuilderQuota   = 3_780_000 * to1
	firstValidatorFloor = 300_000 * to1
	fullBucket          = 60 * firstSupplyQuota
)

func presetParams() types.DailyParams {
	return types.DailyParams{
		EmissionRatePPM: 330_000,
		SplitGPU:        29, SplitGateway: 2, SplitValidator: 2,
		BuilderTeam: 12_500, BuilderInvestor: 9_375, BuilderFoundation: 6_250,
		BucketCapDays: 60, ReliefMultiple: 10,
		DecayNum: 97, DecayDen: 100, PeriodDays: 30,
	}
}

func genesisState() types.BucketState {
	return types.BucketState{SupplyQuota: firstSupplyQuota, BuilderQuota: firstBuilderQuota, ValidatorFloor: firstValidatorFloor}
}

// The six worked examples of the design document, to the last uto1.
func TestSettleDayDesignExamples(t *testing.T) {
	quotas := func(r types.DayResult) types.DayResult {
		r.SupplyQuota, r.BuilderQuota, r.ValidatorFloor = firstSupplyQuota, firstBuilderQuota, firstValidatorFloor
		return r
	}
	for _, tc := range []struct {
		name  string
		day   uint64
		water uint64
		flow  uint64
		want  types.DayResult
	}{
		{"A one order of 100, empty bucket", 0, 0, 100 * to1, quotas(types.DayResult{
			MaxOut: firstSupplyQuota,
			Paid:   33 * to1, GPU: 29 * to1, Gateway: 2 * to1, ValidatorShare: 2 * to1, ValidatorTopUp: 299_998 * to1,
			Team: 4_125_000, Investor: 3_093_750, Foundation: 2_062_500, WaterAfter: 13_139_969 * to1,
		})},
		{"B flow of 10 million, empty bucket", 0, 0, 10_000_000 * to1, quotas(types.DayResult{
			MaxOut: firstSupplyQuota,
			Paid:   3_300_000 * to1, GPU: 2_900_000 * to1, Gateway: 200_000 * to1, ValidatorShare: 200_000 * to1, ValidatorTopUp: 100_000 * to1,
			Team: 412_500 * to1, Investor: 309_375 * to1, Foundation: 206_250 * to1, WaterAfter: 10_040_000 * to1,
		})},
		{"C flow of 100 million, empty bucket", 0, 0, 100_000_000 * to1, quotas(types.DayResult{
			MaxOut: firstSupplyQuota,
			Paid:   firstSupplyQuota, GPU: 11_810_909_090_910, Gateway: 814_545_454_545, ValidatorShare: 814_545_454_545,
			Team: 1_680_000 * to1, Investor: 1_260_000 * to1, Foundation: 840_000 * to1,
		})},
		{"D flow of 1 billion, full bucket", 0, fullBucket, 1_000_000_000 * to1, quotas(types.DayResult{
			WaterBefore: fullBucket, MaxOut: 10 * firstSupplyQuota,
			Paid: 10 * firstSupplyQuota, GPU: 118_109_090_909_092, Gateway: 8_145_454_545_454, ValidatorShare: 8_145_454_545_454,
			Team: 16_800_000 * to1, Investor: 12_600_000 * to1, Foundation: 8_400_000 * to1, WaterAfter: 685_440_000 * to1,
		})},
		{"E no flow, full bucket", 0, fullBucket, 0, quotas(types.DayResult{
			WaterBefore: fullBucket, MaxOut: 10 * firstSupplyQuota, ValidatorTopUp: 300_000 * to1,
			Overflow: 13_140_000 * to1, OverflowBuilder: 3_695_625 * to1, WaterAfter: fullBucket,
		})},
		{"F first day of period 2, no flow, bucket full from period 1", 30, fullBucket, 0, types.DayResult{
			Day: 30, SupplyQuota: 13_036_800 * to1, BuilderQuota: 3_666_600 * to1, ValidatorFloor: 291_000 * to1,
			WaterBefore: fullBucket, MaxOut: 130_368_000 * to1, ValidatorTopUp: 291_000 * to1,
			Overflow: 36_937_800 * to1, OverflowBuilder: 10_388_756_250_000, WaterAfter: 782_208_000 * to1,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := genesisState()
			state.Day, state.Water = tc.day, tc.water
			got, next, err := types.SettleDay(state, presetParams(), tc.flow)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, types.BucketState{
				Day: tc.day + 1, Water: tc.want.WaterAfter,
				SupplyQuota: tc.want.SupplyQuota, BuilderQuota: tc.want.BuilderQuota, ValidatorFloor: tc.want.ValidatorFloor,
			}, next)
		})
	}
}

// The order of 100 of the economic model document: 33 to the supply side as
// 29 : 2 : 2 and 9.28125 to the builders, 42.28125 minted in total.
func TestSettleDayHundredOrderMint(t *testing.T) {
	state := genesisState()
	state.ValidatorFloor = 0 // leave the daily floor out: the document counts one order
	got, _, err := types.SettleDay(state, presetParams(), 100*to1)
	require.NoError(t, err)
	require.Equal(t, 33*to1, got.SupplySideMint())
	require.Equal(t, uint64(9_281_250), got.BuilderSideMint())
	require.Equal(t, uint64(42_281_250), got.SupplySideMint()+got.BuilderSideMint())
}

// The decay table of the economic model document (pages 3 and 4). exact is what
// the chain computes; document is the printed figure in units of 100 TO1. The
// printed figures of periods 37, 61 and 121 are 0.10% to 0.16% too high, so
// they are recorded here as a known difference and not as an expectation.
func TestDecayTable(t *testing.T) {
	type row struct{ total, supply, builder, team uint64 }
	for _, tc := range []struct {
		period   uint64
		exact    row // team is left to the rounding below
		document row
		differs  bool
	}{
		{1, row{17_220_000_000_000, 13_440_000_000_000, 3_780_000_000_000, 0}, row{172_200, 134_400, 37_800, 16_800}, false},
		{3, row{16_202_298_000_000, 12_645_696_000_000, 3_556_602_000_000, 0}, row{162_023, 126_457, 35_566, 15_807}, false},
		{13, row{11_947_965_456_334, 9_325_241_331_775, 2_622_724_124_559, 0}, row{119_480, 93_252, 26_227, 11_657}, false},
		{37, row{5_751_956_337_469, 4_489_331_775_591, 1_262_624_561_878, 0}, row{57_580, 44_940, 12_639, 5_618}, true},
		{61, row{2_769_090_840_524, 2_161_241_631_636, 607_849_208_888, 0}, row{27_731, 21_644, 6_087, 2_705}, true},
		{121, row{445_288_274_253, 347_542_067_719, 97_746_206_534, 0}, row{4_459, 3_480, 979, 435}, true},
	} {
		supply, err := types.DecayedQuota(firstSupplyQuota, 97, 100, tc.period-1)
		require.NoError(t, err)
		builder, err := types.DecayedQuota(firstBuilderQuota, 97, 100, tc.period-1)
		require.NoError(t, err)
		require.Equal(t, tc.exact.supply, supply, "period %d", tc.period)
		require.Equal(t, tc.exact.builder, builder, "period %d", tc.period)
		require.Equal(t, tc.exact.total, supply+builder, "period %d", tc.period)

		round := func(v uint64) uint64 { return (v + 50*to1) / (100 * to1) }
		printed := row{round(supply + builder), round(supply), round(builder), round(builder * 4 / 9)}
		if !tc.differs {
			require.Equal(t, tc.document, printed, "period %d", tc.period)
			continue
		}
		for _, pair := range [][2]uint64{
			{tc.document.total * 100 * to1, supply + builder}, {tc.document.supply * 100 * to1, supply},
			{tc.document.builder * 100 * to1, builder}, {tc.document.team * 100 * to1, builder * 4 / 9},
		} {
			excess := float64(pair[0])/float64(pair[1]) - 1
			require.Greater(t, excess, 0.0010, "period %d", tc.period)
			require.Less(t, excess, 0.0016, "period %d", tc.period)
		}
	}
}

// The "remaining reserve" column. The document prints the end of the period
// for periods 1 and 3 and the start of it from period 13 on.
func TestDecayTableRemainingReserve(t *testing.T) {
	want := map[uint64][2]uint64{ // period: start, end, in units of 0.01 x 10^8 TO1
		1: {17_220, 16_703}, 3: {16_202, 15_716}, 13: {11_948, 11_590}, 37: {5_752, 5_579}, 61: {2_769, 2_686}, 121: {445, 432},
	}
	remaining := types.MaxSupplySideMint + types.MaxBuilderSideMint
	supply, builder := uint64(firstSupplyQuota), uint64(firstBuilderQuota)
	round := func(v uint64) uint64 { return (v + 500_000*to1) / (1_000_000 * to1) }
	for period := uint64(1); period <= 121; period++ {
		end := remaining - 30*(supply+builder)
		if row, ok := want[period]; ok {
			require.Equal(t, row, [2]uint64{round(remaining), round(end)}, "period %d", period)
		}
		remaining, supply, builder = end, supply*97/100, builder*97/100
	}
}

func TestDecayedQuota(t *testing.T) {
	for _, tc := range []struct{ first, num, den, periods, want uint64 }{
		{100, 97, 100, 0, 100}, {100, 97, 100, 1, 97}, {100, 97, 100, 2, 94}, {1, 97, 100, 1, 0},
		{firstSupplyQuota, 97, 100, math.MaxUint64, 0}, {100, 1, 1, math.MaxUint64, 100}, {100, 0, 1, 1, 0},
		{math.MaxUint64, math.MaxUint64, math.MaxUint64, 5, math.MaxUint64},
	} {
		got, err := types.DecayedQuota(tc.first, tc.num, tc.den, tc.periods)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	for _, bad := range [][2]uint64{{1, 0}, {2, 1}} {
		_, err := types.DecayedQuota(100, bad[0], bad[1], 1)
		require.Error(t, err)
	}
}

// referenceDay restates the settlement steps in unbounded integers, so that a
// wrap or a rounding slip in SettleDay shows up as a difference.
func referenceDay(state types.BucketState, p types.DailyParams, flow uint64) map[string]*big.Int {
	n := func(v uint64) *big.Int { return new(big.Int).SetUint64(v) }
	add := func(a, b *big.Int) *big.Int { return new(big.Int).Add(a, b) }
	sub := func(a, b *big.Int) *big.Int { return new(big.Int).Sub(a, b) }
	mul := func(a *big.Int, b uint64) *big.Int { return new(big.Int).Mul(a, n(b)) }
	div := func(a *big.Int, b uint64) *big.Int { return new(big.Int).Div(a, n(b)) }
	least := func(a, b *big.Int) *big.Int {
		if a.Cmp(b) < 0 {
			return a
		}
		return b
	}
	positive := func(a *big.Int) *big.Int {
		if a.Sign() < 0 {
			return new(big.Int)
		}
		return a
	}
	quota, floor := n(state.SupplyQuota), n(state.ValidatorFloor)
	if state.Day > 0 && state.Day%p.PeriodDays == 0 {
		quota, floor = div(mul(quota, p.DecayNum), p.DecayDen), div(mul(floor, p.DecayNum), p.DecayDen)
	}
	avail := add(n(state.Water), quota)
	maxOut := least(avail, mul(quota, p.ReliefMultiple))
	paid := least(div(mul(n(flow), p.EmissionRatePPM), 1_000_000), maxOut)
	weights := p.SplitGPU + p.SplitGateway + p.SplitValidator
	validator, gateway := div(mul(paid, p.SplitValidator), weights), div(mul(paid, p.SplitGateway), weights)
	topUp := least(positive(sub(floor, validator)), sub(avail, paid))
	team, investor := div(mul(paid, p.BuilderTeam), 100_000), div(mul(paid, p.BuilderInvestor), 100_000)
	rate := p.BuilderTeam + p.BuilderInvestor + p.BuilderFoundation
	rest := sub(sub(avail, paid), topUp)
	over := positive(sub(rest, mul(quota, p.BucketCapDays)))
	return map[string]*big.Int{
		"quota": quota, "max_out": maxOut, "paid": paid, "validator": validator, "gateway": gateway,
		"gpu": sub(sub(paid, validator), gateway), "top_up": topUp, "team": team, "investor": investor,
		"foundation": sub(sub(div(mul(paid, rate), 100_000), team), investor),
		"over":       over, "over_builder": div(mul(over, rate), 100_000), "water": sub(rest, over),
	}
}

func requireMatchesReference(t *testing.T, state types.BucketState, p types.DailyParams, flow uint64, r types.DayResult) {
	t.Helper()
	got := map[string]uint64{
		"quota": r.SupplyQuota, "max_out": r.MaxOut, "paid": r.Paid, "validator": r.ValidatorShare, "gateway": r.Gateway,
		"gpu": r.GPU, "top_up": r.ValidatorTopUp, "team": r.Team, "investor": r.Investor, "foundation": r.Foundation,
		"over": r.Overflow, "over_builder": r.OverflowBuilder, "water": r.WaterAfter,
	}
	for name, want := range referenceDay(state, p, flow) {
		if !want.IsUint64() || want.Uint64() != got[name] {
			t.Fatalf("%s: got %d, want %s (state %+v params %+v flow %d)", name, got[name], want, state, p, flow)
		}
	}
	// The identities, independent of the reference.
	in := new(big.Int).Add(new(big.Int).SetUint64(state.Water), new(big.Int).SetUint64(r.SupplyQuota))
	out := new(big.Int)
	for _, v := range []uint64{r.GPU, r.Gateway, r.ValidatorShare, r.ValidatorTopUp, r.Overflow, r.WaterAfter} {
		out.Add(out, new(big.Int).SetUint64(v))
	}
	if in.Cmp(out) != 0 || r.Paid > r.MaxOut {
		t.Fatalf("identity broken (state %+v params %+v flow %d result %+v)", state, p, flow, r)
	}
	if err := r.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

// spread draws values of every magnitude up to limit.
func spread(rng *rand.Rand, limit uint64) uint64 {
	switch rng.Intn(10) {
	case 0:
		return 0
	case 1:
		return limit
	}
	v := rng.Uint64() >> uint(rng.Intn(64))
	if limit == math.MaxUint64 {
		return v
	}
	return v % (limit + 1)
}

func TestSettleDayRandomPresetParams(t *testing.T) {
	rng := rand.New(rand.NewSource(20261226))
	for range 200_000 {
		state := genesisState()
		state.Day = uint64(rng.Intn(40_000))
		for i := rng.Intn(900); i > 0; i-- {
			state.SupplyQuota, state.BuilderQuota, state.ValidatorFloor = state.SupplyQuota*97/100, state.BuilderQuota*97/100, state.ValidatorFloor*97/100
		}
		state.Water = spread(rng, fullBucket)
		flow := spread(rng, 21_000_000_000*to1)
		got, next, err := types.SettleDay(state, presetParams(), flow)
		require.NoError(t, err)
		requireMatchesReference(t, state, presetParams(), flow, got)
		if next.Water > 60*got.SupplyQuota {
			t.Fatalf("water %d above the bucket capacity", next.Water)
		}
	}
}

func TestSettleDayRandomParams(t *testing.T) {
	rng := rand.New(rand.NewSource(12242026))
	settled := 0
	for range 200_000 {
		p := types.DailyParams{
			EmissionRatePPM: spread(rng, 1_000_000),
			SplitGPU:        spread(rng, 1_000), SplitGateway: spread(rng, 1_000), SplitValidator: spread(rng, 1_000),
			BuilderTeam: spread(rng, 40_000), BuilderInvestor: spread(rng, 30_000), BuilderFoundation: spread(rng, 30_000),
			BucketCapDays: spread(rng, math.MaxUint64), ReliefMultiple: spread(rng, math.MaxUint64),
			DecayDen: 1 + spread(rng, math.MaxUint64-1), PeriodDays: 1 + spread(rng, 60),
		}
		p.DecayNum = spread(rng, p.DecayDen)
		state := types.BucketState{
			Day: spread(rng, math.MaxUint64-1), Water: spread(rng, math.MaxUint64), SupplyQuota: spread(rng, math.MaxUint64),
			BuilderQuota: spread(rng, math.MaxUint64), ValidatorFloor: spread(rng, math.MaxUint64),
		}
		flow := spread(rng, math.MaxUint64)
		got, next, err := types.SettleDay(state, p, flow)
		if p.SplitGPU+p.SplitGateway+p.SplitValidator == 0 {
			require.Error(t, err)
			continue
		}
		if err != nil {
			// The only refusal left is water plus quota leaving uint64.
			sum := new(big.Int).Add(new(big.Int).SetUint64(state.Water), referenceDay(state, p, flow)["quota"])
			require.False(t, sum.IsUint64(), "unexpected refusal: %v", err)
			require.Equal(t, state, next)
			continue
		}
		settled++
		requireMatchesReference(t, state, p, flow, got)
	}
	require.Greater(t, settled, 100_000)
}

func TestSettleDayExtremes(t *testing.T) {
	maxed := types.DailyParams{
		EmissionRatePPM: 1_000_000, SplitGPU: 1_000_000, SplitGateway: 1_000_000, SplitValidator: 1_000_000,
		BuilderTeam: 100_000, BucketCapDays: math.MaxUint64, ReliefMultiple: math.MaxUint64,
		DecayNum: math.MaxUint64, DecayDen: math.MaxUint64, PeriodDays: 1,
	}
	state := types.BucketState{Day: 7, Water: math.MaxUint64 - 5, SupplyQuota: 5, BuilderQuota: math.MaxUint64, ValidatorFloor: math.MaxUint64}
	got, _, err := types.SettleDay(state, maxed, math.MaxUint64)
	require.NoError(t, err)
	require.Equal(t, uint64(math.MaxUint64), got.Paid)
	requireMatchesReference(t, state, maxed, math.MaxUint64, got)

	state.SupplyQuota = 6
	_, unchanged, err := types.SettleDay(state, maxed, 0)
	require.ErrorContains(t, err, "available water overflows")
	require.Equal(t, state, unchanged)

	_, _, err = types.SettleDay(types.BucketState{Day: math.MaxUint64}, presetParams(), 0)
	require.ErrorContains(t, err, "day counter")

	// Quota at zero: whatever water is left leaves through the overflow.
	got, next, err := types.SettleDay(types.BucketState{Day: 1, Water: 1_000}, presetParams(), math.MaxUint64)
	require.NoError(t, err)
	require.Zero(t, got.Paid)
	require.Equal(t, uint64(1_000), got.Overflow)
	require.Zero(t, next.Water)

	// An empty bucket cannot lift the validators to the floor.
	got, _, err = types.SettleDay(types.BucketState{SupplyQuota: 100, ValidatorFloor: 1_000}, presetParams(), 0)
	require.NoError(t, err)
	require.Equal(t, uint64(100), got.ValidatorTopUp)
	require.Zero(t, got.WaterAfter)
}

func TestSettleDayParamsRefused(t *testing.T) {
	for name, mutate := range map[string]func(*types.DailyParams){
		"emission rate":     func(p *types.DailyParams) { p.EmissionRatePPM = 1_000_001 },
		"split weight":      func(p *types.DailyParams) { p.SplitGateway = 1_000_001 },
		"no split":          func(p *types.DailyParams) { p.SplitGPU, p.SplitGateway, p.SplitValidator = 0, 0, 0 },
		"builder above one": func(p *types.DailyParams) { p.BuilderTeam = 90_000 },
		"builder wraps":     func(p *types.DailyParams) { p.BuilderTeam = math.MaxUint64 },
		"decay grows":       func(p *types.DailyParams) { p.DecayNum = 101 },
		"decay by zero":     func(p *types.DailyParams) { p.DecayNum, p.DecayDen = 0, 0 },
		"zero period":       func(p *types.DailyParams) { p.PeriodDays = 0 },
	} {
		params := presetParams()
		mutate(&params)
		state := genesisState()
		got, next, err := types.SettleDay(state, params, 1)
		require.Error(t, err, name)
		require.Zero(t, got, name)
		require.Equal(t, state, next, name)
	}
}

func TestCheckConservationDetectsTampering(t *testing.T) {
	good, _, err := types.SettleDay(genesisState(), presetParams(), 10_000_000*to1)
	require.NoError(t, err)
	require.NoError(t, good.CheckConservation())
	for name, mutate := range map[string]func(*types.DayResult){
		"water":   func(r *types.DayResult) { r.WaterAfter++ },
		"gpu":     func(r *types.DayResult) { r.GPU++ },
		"top up":  func(r *types.DayResult) { r.ValidatorTopUp-- },
		"max out": func(r *types.DayResult) { r.MaxOut = r.Paid - 1 },
		"wrap":    func(r *types.DayResult) { r.Overflow = math.MaxUint64 },
	} {
		bad := good
		mutate(&bad)
		require.Error(t, bad.CheckConservation(), name)
	}
}

// From genesis until both quotas are zero, under very different demand, the
// cumulative mint stays below every limit.
func TestLifetimeMintStaysUnderTheCap(t *testing.T) {
	const genesisMint = 3_780_000_000 * to1
	rng := rand.New(rand.NewSource(1))
	for name, flow := range map[string]func(day uint64) uint64{
		"no flow":             func(uint64) uint64 { return 0 },
		"burst every day":     func(uint64) uint64 { return math.MaxUint64 },
		"burst every 61 days": func(day uint64) uint64 { return (day % 61 / 60) * math.MaxUint64 },
		"small steady flow":   func(uint64) uint64 { return 1_000_000 * to1 },
		"random flow":         func(uint64) uint64 { return spread(rng, 1_000_000_000*to1) },
	} {
		t.Run(name, func(t *testing.T) {
			state, totals := genesisState(), types.MintTotals{Genesis: genesisMint}
			var poured, periods uint64
			for state.SupplyQuota > 0 || state.BuilderQuota > 0 || state.Water > 0 {
				if state.Day%30 == 0 {
					periods++
				}
				day, next, err := types.SettleDay(state, presetParams(), flow(state.Day))
				if err != nil {
					t.Fatal(err)
				}
				poured += day.SupplyQuota
				if totals, err = totals.Add(day.SupplySideMint(), day.BuilderSideMint()); err != nil {
					t.Fatalf("day %d: %v", state.Day, err)
				}
				if totals.SupplySide+next.Water != poured {
					t.Fatalf("day %d: minted %d and holding %d of %d", state.Day, totals.SupplySide, next.Water, poured)
				}
				state = next
				if state.Day > 40_000 {
					t.Fatal("the quotas never reach zero")
				}
			}
			// 896 periods with a quota, and the first day of the next one,
			// which finds both quotas at zero.
			require.Equal(t, uint64(897), periods)
			require.Equal(t, totals.SupplySide, poured)
			require.LessOrEqual(t, totals.SupplySide, types.MaxSupplySideMint)
			require.Greater(t, totals.SupplySide, types.MaxSupplySideMint-to1)
			require.LessOrEqual(t, totals.Genesis+totals.SupplySide+totals.BuilderSide, types.MaxSupply)
			t.Logf("minted %d supply side, %d builder side, %d below the cap after %d days", totals.SupplySide, totals.BuilderSide,
				types.MaxSupply-totals.Genesis-totals.SupplySide-totals.BuilderSide, state.Day)
		})
	}
}

// Both daily quotas, poured in full until they round down to zero.
func TestLifetimeQuotaTotal(t *testing.T) {
	supply, builder := uint64(firstSupplyQuota), uint64(firstBuilderQuota)
	var total, periods uint64
	for ; supply > 0 || builder > 0; periods++ {
		total += 30 * (supply + builder)
		supply, builder = supply*97/100, builder*97/100
	}
	require.Equal(t, uint64(896), periods)
	require.Equal(t, uint64(17_219_999_999_097_480), total)
	require.Less(t, total, types.MaxSupplySideMint+types.MaxBuilderSideMint)
}
