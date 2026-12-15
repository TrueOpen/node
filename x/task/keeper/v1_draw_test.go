package keeper

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- seed -----------------------------------------------------------------------

func (f *v1Fixture) drawState(t *testing.T, anchor uint64) (types.DrawHeightSeedState, bool) {
	t.Helper()
	state, err := f.keeper.V1.DrawHeight.Get(f.ctx, anchor)
	if err != nil {
		require.True(t, errIsNotFound(err))
		return state, false
	}
	return state, true
}

// The seed of a receipt at height H is built from the first two verified
// proposer beacons from H+2 on that come from different proposers. Nothing
// from H or H+1 is used, an unverified beacon is skipped, and a second beacon
// of the same proposer is skipped.
func TestV1SeedUsesTheFirstTwoDistinctProposersFromHPlus2(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, 0)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	// Beacons the seed must ignore.
	f.setBeacon(10, "valcons-x", bytes32(0x01))
	f.setBeacon(11, "valcons-x", bytes32(0x02))
	unverified := hubtypes.BeaconState{Height: 12, RandomnessHex: strings.Repeat("03", 32), SourceTag: hubtypes.BeaconSourceProposerVRFV1, ProposerConsensusAddress: "valcons-y"}
	f.st.beacons[12] = unverified
	placeholder := hubtypes.BeaconState{Height: 13, RandomnessHex: strings.Repeat("04", 32), SourceTag: "placeholder_blockhash_v1", ProposerConsensusAddress: "valcons-y", Verified: true}
	f.st.beacons[13] = placeholder
	// The beacons it must use: 14 (a), then 16 (b); 15 is a again.
	f.setBeacon(14, "valcons-a", bytes32(0x05))
	f.setBeacon(15, "valcons-a", bytes32(0x06))
	f.setBeacon(16, "valcons-b", bytes32(0x07))

	f.blocks(t, 10, 13)
	state, found := f.drawState(t, 10)
	require.True(t, found)
	require.Equal(t, types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_COLLECTING, state.Status)
	require.Zero(t, state.H1, "no beacon before height 14 qualifies")
	f.blocks(t, 14, 15)
	state, _ = f.drawState(t, 10)
	require.Equal(t, uint64(14), state.H1)
	require.Zero(t, state.H2, "a second beacon of the same proposer does not complete the seed")
	reads := f.st.beaconReads
	f.block(t, 16)
	require.Equal(t, reads+1, f.st.beaconReads, "one beacon read per block")

	meta := f.meta(t)
	require.Equal(t, uint64(16), meta.DrawHeight)
	require.False(t, meta.BeaconDegraded)
	seed := v1DualSeed(sdkChainID(f.ctx), 10, 14, "valcons-a", bytes32(0x05), 16, "valcons-b", bytes32(0x07))
	infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, seed, f.taskKey, infer.InferReceiptHash), meta.DrawSeed)
	collecting, err := f.keeper.V1.CollectingHeights.Has(f.ctx, 10)
	require.NoError(t, err)
	require.False(t, collecting)
}

// When the wait runs out with one verified beacon, the seed is built from it
// alone and marked degraded; the draw itself is the ordinary one.
func TestV1SeedDegradesToASingleBeaconAfterTheWait(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, 0)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	wait := types.RecommendedMaxVRFWaitBlocks
	for height := uint64(12); height <= 12+wait; height++ {
		f.setBeacon(height, "valcons-a", bytes32(byte(height)))
	}
	f.blocks(t, 10, 11+wait)
	state, _ := f.drawState(t, 10)
	require.Equal(t, types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_COLLECTING, state.Status, "the wait is max_vrf_wait_blocks counted from H+2")
	events := f.block(t, 12+wait)
	meta := f.meta(t)
	require.Equal(t, 12+wait, meta.DrawHeight)
	require.True(t, meta.BeaconDegraded)
	require.False(t, meta.ForcedNoBeacon)
	require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER, meta.TriggerKind)
	seed := shared.CanonicalHashBytes(types.V1HeightSeedDegradedDomain, []byte(sdkChainID(f.ctx)), shared.Uint64BE(10),
		shared.Uint64BE(12), []byte("valcons-a"), bytes32(12))
	infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, seed, f.taskKey, infer.InferReceiptHash), meta.DrawSeed)
	require.Equal(t, types.V1BeaconDegradedSingle, v1DegradedMode(t, events))
}

// Without a single verified beacon the seed is predictable, so it decides
// nothing: every task of the height is audited, never as a random-tier audit,
// and flagged so that C3 hands it to the reference group.
func TestV1SeedWithoutAnyBeaconForcesTheAudit(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	f.verifiedReceipt(t, 10)
	wait := types.RecommendedMaxVRFWaitBlocks
	// Beacons before H+2 exist and must not be read into the seed.
	f.setBeacon(10, "valcons-a", bytes32(0x01))
	f.setBeacon(11, "valcons-b", bytes32(0x02))
	f.blocks(t, 10, 11+wait)
	events := f.block(t, 12+wait)
	meta := f.meta(t)
	require.True(t, meta.Sampled)
	require.True(t, meta.BeaconDegraded)
	require.True(t, meta.ForcedNoBeacon)
	require.Equal(t, types.BasisPointsMaximum, meta.AuditRateBps)
	require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_OPS_FORCE, meta.TriggerKind)
	seed := shared.CanonicalHashBytes(types.V1HeightSeedForcedDomain, []byte(sdkChainID(f.ctx)), shared.Uint64BE(10))
	infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, seed, f.taskKey, infer.InferReceiptHash), meta.DrawSeed)
	require.Equal(t, types.V1BeaconDegradedForced, v1DegradedMode(t, events))
	require.Len(t, f.hooks.sampled, 1)
	require.True(t, f.hooks.sampled[0].ForcedNoBeacon)
}

func v1DegradedMode(t *testing.T, events sdk.Events) string {
	t.Helper()
	for _, event := range events {
		if event.Type != "task.v1.EventAuditDrawBeaconDegraded" {
			continue
		}
		for _, attribute := range event.Attributes {
			if attribute.Key == "mode" {
				return strings.Trim(attribute.Value, `"`)
			}
		}
	}
	return ""
}

// v1CountingStaking reports a fixed number of bonded validators.
type v1CountingStaking struct {
	anchorStakingStub
	bonded int
}

func (s v1CountingStaking) IterateLastValidatorPowers(_ context.Context, handler func(sdk.ValAddress, int64) bool) error {
	for i := 0; i < s.bonded; i++ {
		if handler(sdk.ValAddress{byte(i + 1)}, 1) {
			return nil
		}
	}
	return nil
}

// min_distinct_vrf_proposers 1 is honoured only while one validator is
// bonded; with two bonded the chain applies 2 whatever the parameter says.
func TestV1SingleProposerSeedOnlyOnASingleValidatorChain(t *testing.T) {
	for _, bonded := range []int{1, 2} {
		t.Run(fmt.Sprintf("bonded_%d", bonded), func(t *testing.T) {
			f := newV1FixtureUndispatched(t, false)
			f.keeper.stakingKeeper = v1CountingStaking{anchorStakingStub: f.staking, bonded: bonded}
			f.server = msgServer{k: f.keeper}
			params := f.v1Params
			params.Verification.MinDistinctVrfProposers = 1
			require.NoError(t, f.keeper.Params.Set(f.ctx, params))
			f.seedPriorReceipt(t, 0, 0)
			f.dispatch(t, 5)
			f.verifiedReceipt(t, 10)
			f.setBeacon(12, "valcons-a", bytes32(0x09))
			f.setBeacon(13, "valcons-a", bytes32(0x0a))
			f.blocks(t, 10, 13)
			meta := f.meta(t)
			if bonded == 2 {
				require.Zero(t, meta.DrawHeight, "two bonded validators: one proposer is not enough")
				return
			}
			require.Equal(t, uint64(12), meta.DrawHeight)
			seed := shared.CanonicalHashBytes(types.V1HeightSeedSingleDomain, []byte(sdkChainID(f.ctx)), shared.Uint64BE(10),
				shared.Uint64BE(12), []byte("valcons-a"), bytes32(0x09))
			infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
			require.NoError(t, err)
			require.Equal(t, shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, seed, f.taskKey, infer.InferReceiptHash), meta.DrawSeed)
		})
	}
}

// ---- the coin ---------------------------------------------------------------------

// The coin is a pure function of the task seed, and the task seed of the
// height seed, the task and its receipt.
func TestV1CoinIsDeterministicAndBoundToItsInputs(t *testing.T) {
	seed := shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, bytes32(1), bytes32(2), bytes32(3))
	require.Equal(t, v1AuditCoin(seed), v1AuditCoin(append([]byte(nil), seed...)))
	require.Less(t, v1AuditCoin(seed), uint64(types.BasisPointsMaximum))
	seen := map[string]struct{}{string(seed): {}}
	for _, other := range [][]byte{
		shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, bytes32(9), bytes32(2), bytes32(3)),
		shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, bytes32(1), bytes32(9), bytes32(3)),
		shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, bytes32(1), bytes32(2), bytes32(9)),
		shared.CanonicalHashBytes(types.V1HeightSeedDualDomain, bytes32(1), bytes32(2), bytes32(3)),
	} {
		_, duplicate := seen[string(other)]
		require.False(t, duplicate)
		seen[string(other)] = struct{}{}
	}
	// The coin's formula, spelled out.
	require.Equal(t, v1AuditCoin(seed), func() uint64 {
		digest := sha256Of([]byte(types.V1AuditCoinDomain), seed)
		return binary.BigEndian.Uint64(digest[:8]) % 10_000
	}())
}

// Over many seeds the coin selects at the configured rates.
func TestV1CoinSelectsAtTheConfiguredRates(t *testing.T) {
	const draws = 200_000
	below := map[uint32]int{types.RecommendedTier3AuditRateBps: 0, types.RecommendedTier2AuditRateBps: 0}
	seed := make([]byte, 32)
	for i := 0; i < draws; i++ {
		binary.BigEndian.PutUint64(seed, uint64(i))
		coin := v1AuditCoin(shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, bytes32(7), seed, bytes32(8)))
		for rate := range below {
			if coin < uint64(rate) {
				below[rate]++
			}
		}
	}
	// Five standard deviations: sqrt(p(1-p)/n) is 0.05% at 5% and 0.1% at 25%.
	require.InDelta(t, 0.05, float64(below[types.RecommendedTier3AuditRateBps])/draws, 0.0025)
	require.InDelta(t, 0.25, float64(below[types.RecommendedTier2AuditRateBps])/draws, 0.005)
}

// ---- tiers ------------------------------------------------------------------------

func TestV1TierBoundaries(t *testing.T) {
	v := types.DefaultTaskParams().WithV1Recommended(2).Verification
	floor := types.RecommendedDefaultFloorTierAmount
	for _, tc := range []struct {
		name            string
		receipts, value uint64
		want            uint32
	}{
		{"no earlier receipt: first order", 0, 0, 10_000},
		{"no earlier receipt, whatever the revenue", 0, floor * 2, 10_000},
		{"one receipt, no revenue", 1, 0, v.Tier2AuditRateBps},
		{"one unit below the floor", 5, floor - 1, v.Tier2AuditRateBps},
		{"exactly at the floor", 5, floor, v.Tier3AuditRateBps},
		{"above the floor", 5, floor + 1, v.Tier3AuditRateBps},
	} {
		require.Equal(t, tc.want, v1TierRate(tc.receipts, tc.value, floor, v), tc.name)
	}
}

// The tier of a task follows what is on chain among the tasks dispatched
// before it, in dispatch order, within its own settlement period.
func TestV1TierFollowsEarlierReceiptsOfTheSamePeriod(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	worker := f.workerKey(t)
	floor := types.RecommendedDefaultFloorTierAmount
	require.NoError(t, f.keeper.V1.WorkerFloor.Set(f.ctx, v1ActorPeriodKey(worker, 0), floor))
	rate := func(period, seq uint64) uint32 {
		decision, err := f.keeper.v1DecideDraw(f.ctx,
			types.TaskAuditMetaState{Worker: f.worker, DispatchPeriod: period, DispatchSeq: seq, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED},
			types.DrawHeightSeedState{}, bytes32(1), f.v1Params)
		require.NoError(t, err)
		require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER, decision.trigger)
		return decision.rateBps
	}
	// Three dispatched, no receipt yet: each of them is a first order.
	for seq := uint64(1); seq <= 3; seq++ {
		require.Equal(t, uint32(10_000), rate(0, seq))
	}
	// The receipt of seq 2 arrives first, verified, below the floor.
	require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, worker, 0, 2, 1, floor-1))
	require.Equal(t, uint32(10_000), rate(0, 1), "nothing was dispatched before seq 1")
	require.Equal(t, uint32(10_000), rate(0, 2), "seq 2 does not count itself")
	require.Equal(t, f.v1Params.Verification.Tier2AuditRateBps, rate(0, 3))
	// A billing-pending receipt of seq 1 counts as a receipt and adds no revenue.
	require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, worker, 0, 1, 1, 0))
	require.Equal(t, f.v1Params.Verification.Tier2AuditRateBps, rate(0, 2))
	require.Equal(t, f.v1Params.Verification.Tier2AuditRateBps, rate(0, 3))
	// One more unit of verified revenue reaches the floor exactly.
	require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, worker, 0, 1, 0, 1))
	require.Equal(t, f.v1Params.Verification.Tier3AuditRateBps, rate(0, 3))
	require.Equal(t, f.v1Params.Verification.Tier2AuditRateBps, rate(0, 2), "seq 2 sees only seq 1")
	// A later receipt never changes the tier of an earlier sequence.
	require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, worker, 0, 9, 1, floor))
	require.Equal(t, f.v1Params.Verification.Tier2AuditRateBps, rate(0, 2))
	// The next period starts over.
	require.Equal(t, uint32(10_000), rate(1, 1))
	require.Equal(t, uint32(10_000), rate(1, 4))
}

// The tree agrees with a plain array under random updates, including at the
// far end of its range.
func TestV1FenwickMatchesPlainPrefixSums(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	worker := f.workerKey(t)
	const size = 300
	counts, revenue := make([]uint64, size+1), make([]uint64, size+1)
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 600; i++ {
		seq := uint64(rng.Intn(size) + 1)
		count, value := uint32(rng.Intn(2)), uint64(rng.Intn(1_000))
		require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, worker, 3, seq, count, value))
		counts[seq] += uint64(count)
		revenue[seq] += value
	}
	var sumCount, sumRevenue uint64
	for seq := uint64(0); seq <= size; seq++ {
		sumCount += counts[seq]
		sumRevenue += revenue[seq]
		gotCount, gotRevenue, err := f.keeper.v1FenwickPrefix(f.ctx, worker, 3, seq)
		require.NoError(t, err)
		require.Equal(t, sumCount, gotCount, "count prefix %d", seq)
		require.Equal(t, sumRevenue, gotRevenue, "revenue prefix %d", seq)
	}
	last := uint64(types.V1FenwickCapacity - 1)
	require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, worker, 3, last, 1, 5))
	gotCount, gotRevenue, err := f.keeper.v1FenwickPrefix(f.ctx, worker, 3, last)
	require.NoError(t, err)
	require.Equal(t, sumCount+1, gotCount)
	require.Equal(t, sumRevenue+5, gotRevenue)
	require.Error(t, f.keeper.v1FenwickAdd(f.ctx, worker, 3, uint64(types.V1FenwickCapacity), 1, 1))
	require.Error(t, f.keeper.v1FenwickAdd(f.ctx, worker, 3, 0, 1, 1))
	// Another period and another Worker are untouched.
	gotCount, _, err = f.keeper.v1FenwickPrefix(f.ctx, worker, 4, last)
	require.NoError(t, err)
	require.Zero(t, gotCount)
}

// The floor of a period is the highest tier among the models the Worker
// declares and the models it is given; it rises with a new declaration and
// never falls.
func TestV1FloorIsTheHighestTierAndNeverFalls(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	expensive, cheap := bytes32(0xa1), bytes32(0xa2)
	f.st.configs[string(expensive)] = hubtypes.ModelAuditConfigState{ModelId: expensive, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(900_000_000)}
	f.st.configs[string(cheap)] = hubtypes.ModelAuditConfigState{ModelId: cheap, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(0)}
	f.st.declared = [][]byte{cheap, expensive}
	key := v1ActorPeriodKey(f.workerKey(t), 0)

	f.dispatch(t, 5)
	floor, err := f.keeper.V1.WorkerFloor.Get(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, uint64(900_000_000), floor, "the first record takes the highest tier of every declared model")
	require.Equal(t, 1, f.st.declaredScans)

	// The Worker withdraws the expensive model: the floor stays.
	f.st.declared = [][]byte{cheap}
	require.NoError(t, f.keeper.V1RaiseWorkerPeriodFloor(f.at(20), f.worker, cheap, 20))
	floor, _ = f.keeper.V1.WorkerFloor.Get(f.ctx, key)
	require.Equal(t, uint64(900_000_000), floor)

	// A newly declared, dearer model raises it at once.
	dearer := bytes32(0xa3)
	f.st.configs[string(dearer)] = hubtypes.ModelAuditConfigState{ModelId: dearer, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(950_000_000)}
	require.NoError(t, f.keeper.V1RaiseWorkerPeriodFloor(f.at(21), f.worker, dearer, 21))
	floor, _ = f.keeper.V1.WorkerFloor.Get(f.ctx, key)
	require.Equal(t, uint64(950_000_000), floor)
	require.Equal(t, 1, f.st.declaredScans, "declared models are scanned once per period")

	// A model without an override uses the default; an override of zero is zero.
	tier, err := f.keeper.v1ResolveFloorTier(f.ctx, bytes32(0xa9), f.v1Params)
	require.NoError(t, err)
	require.Equal(t, types.RecommendedDefaultFloorTierAmount, tier)
	tier, err = f.keeper.v1ResolveFloorTier(f.ctx, cheap, f.v1Params)
	require.NoError(t, err)
	require.Zero(t, tier)
}

// ---- priorities -------------------------------------------------------------------

// The forced-audit reasons are tried in order: pending billing, an active
// escalation, the forced-audit flag. A height without any verified beacon
// audits everything and names the first reason that applies, or OPS_FORCE.
func TestV1ForcedAuditPriorities(t *testing.T) {
	pending := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING
	verified := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED
	billing := types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING
	escalation := types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION
	ops := types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_OPS_FORCE
	random := types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_RANDOM_TIER
	for _, tc := range []struct {
		name                        string
		status                      types.BillingCheckStatusV1
		escalate, opsForce, noBacon bool
		want                        types.AuditTriggerKindV1
		consumed                    int
	}{
		{"billing beats everything and uses no escalation slot", pending, true, true, false, billing, 0},
		{"escalation beats the forced-audit flag", verified, true, true, false, escalation, 1},
		{"the forced-audit flag", verified, false, true, false, ops, 0},
		{"nothing forced: the random tier", verified, false, false, false, random, 0},
		{"no beacon, billing pending", pending, true, true, true, billing, 0},
		{"no beacon, escalation", verified, true, false, true, escalation, 1},
		{"no beacon, forced flag", verified, false, true, true, ops, 0},
		{"no beacon, nothing else: never the random tier", verified, false, false, true, ops, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newV1FixtureUndispatched(t, false)
			f.hooks.escalate = tc.escalate
			// Past the first order and the floor: the random tier would be 5%.
			require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, f.workerKey(t), 0, 1, 1, types.RecommendedDefaultFloorTierAmount))
			decision, err := f.keeper.v1DecideDraw(f.ctx,
				types.TaskAuditMetaState{Worker: f.worker, DispatchSeq: 2, BillingStatus: tc.status, OpsForceAudit: tc.opsForce},
				types.DrawHeightSeedState{ForceSampleAll: tc.noBacon}, bytes32(1), f.v1Params)
			require.NoError(t, err)
			require.Equal(t, tc.want, decision.trigger)
			require.Equal(t, tc.consumed, f.hooks.consumed)
			if tc.want == random {
				require.Equal(t, types.RecommendedTier3AuditRateBps, decision.rateBps)
				return
			}
			require.True(t, decision.sampled)
			require.Equal(t, types.BasisPointsMaximum, decision.rateBps)
			if tc.want == escalation {
				require.Equal(t, uint64(77), decision.escalationID)
			}
		})
	}
}

// ---- events -----------------------------------------------------------------------

// What the chain publishes about an audited task is the same whatever the
// task is audited for: no event of the receipt, the draw or the conclusion
// names the trigger, the rate or the forced-audit flag.
func TestV1EventsDoNotRevealWhyATaskIsAudited(t *testing.T) {
	type published struct {
		receipt, draw, conclusion []string
	}
	shape := func(events sdk.Events, taskHex string) []string {
		var out []string
		for _, event := range events {
			keys := make([]string, 0, len(event.Attributes))
			for _, attribute := range event.Attributes {
				lower := strings.ToLower(attribute.Key + "=" + attribute.Value)
				for _, leak := range []string{"trigger", "audit_rate", "rate_bps", "ops_force", "forced", "billing_status", "billing_pending", "escalation", "probe", "random_tier"} {
					require.NotContainsf(t, lower, leak, "event %s leaks the audit reason in %s", event.Type, attribute.Key)
				}
				keys = append(keys, attribute.Key)
			}
			out = append(out, event.Type+"("+strings.Join(keys, ",")+")")
		}
		return out
	}
	var all []published
	for trigger := v1TriggerFirstOrder; trigger <= v1TriggerBillingAttested; trigger++ {
		f := newV1FixtureUndispatched(t, false)
		f.bank.fund(types.AuditPoolModuleName, 1_000)
		f.total = f.bank.total()
		require.NoError(t, f.keeper.V1.PoolLedger.Set(f.ctx, types.AuditPoolLedgerState{
			BalanceTotal: shared.NewAmount(1_000), ArrearsTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1}))
		if trigger != v1TriggerFirstOrder {
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		}
		f.dispatch(t, 5)
		f.hooks.uploadDeadline = 500
		f.hooks.escalate = trigger == v1TriggerEscalation
		status, units := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, anchorOnlyGenerated
		var (
			anomaly types.BillingAnomalyClassV1
			digest  []byte
		)
		if trigger == v1TriggerBillingAttested {
			status, units = types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, v1BillingAttested
			anomaly = types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH
			digest = f.c6Digest(t, units)
		}
		receiptCtx := sdk.UnwrapSDKContext(f.at(10)).WithEventManager(sdk.NewEventManager())
		_, err := f.server.BatchSubmitInferReceipts(sdk.WrapSDKContext(receiptCtx), &types.MsgBatchSubmitInferReceipts{
			SubmitterAddress: f.builders[0],
			Entries: []types.BatchReceiptEntryV1{{
				Receipt: f.receiptMsg(t).Receipt, OpsForceAudit: trigger == v1TriggerOpsForce, BillingStatus: status, AttestedBillingUnits: units,
				AttestedBillingDigest: digest, BillingAnomalyClass: anomaly,
			}},
		})
		require.NoError(t, err)
		rate, want := types.RecommendedTier3AuditRateBps, false
		if trigger == v1TriggerFirstOrder || trigger == v1TriggerTier3 {
			want = true
		}
		if trigger == v1TriggerFirstOrder {
			rate = types.BasisPointsMaximum
		}
		draw := f.drawWith(t, 10, rate, want)
		require.True(t, f.meta(t).Sampled)
		concludeCtx := sdk.UnwrapSDKContext(f.at(80)).WithEventManager(sdk.NewEventManager())
		require.NoError(t, f.keeper.ApplyV1AuditConclusion(sdk.WrapSDKContext(concludeCtx), f.taskID,
			V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY, Fees: f.seatFees()}))
		all = append(all, published{
			receipt: shape(receiptCtx.EventManager().Events(), ""), draw: shape(draw, ""),
			conclusion: shape(concludeCtx.EventManager().Events(), ""),
		})
	}
	// Every trigger publishes the same events with the same attributes.
	for index := 1; index < len(all); index++ {
		require.Equal(t, all[0].receipt, all[index].receipt, "receipt events differ for trigger %d", index)
		require.Equal(t, all[0].draw, all[index].draw, "draw events differ for trigger %d", index)
		require.Equal(t, all[0].conclusion, all[index].conclusion, "conclusion events differ for trigger %d", index)
	}
	sampled := ""
	for _, event := range all[0].draw {
		if strings.HasPrefix(event, "task.v1.EventTaskSampledForAudit(") {
			sampled = event
		}
	}
	keys := strings.Split(strings.TrimSuffix(strings.TrimPrefix(sampled, "task.v1.EventTaskSampledForAudit("), ")"), ",")
	require.ElementsMatch(t, []string{"task_id", "worker", "upload_deadline_height", "dispatch_period"}, keys)
}

func sha256Of(parts ...[]byte) [32]byte {
	h := sha256.New()
	for _, part := range parts {
		h.Write(part)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}
