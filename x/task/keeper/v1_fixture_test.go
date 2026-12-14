package keeper

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"testing"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- V1 audit draw fixture --------------------------------------------------

const v1TestDenom = "utrue"

// v1TestBank is a bank that keeps real balances, so that every test can check
// that money is neither made nor lost.
type v1TestBank struct {
	balances map[string]int64 // by bech32 address
}

func newV1TestBank() *v1TestBank { return &v1TestBank{balances: map[string]int64{}} }

func v1ModuleAddr(module string) string { return authtypes.NewModuleAddress(module).String() }

func (b *v1TestBank) module(module string) int64 { return b.balances[v1ModuleAddr(module)] }

func (b *v1TestBank) fund(module string, amount int64) { b.balances[v1ModuleAddr(module)] += amount }

func (b *v1TestBank) total() int64 {
	sum := int64(0)
	for _, value := range b.balances {
		sum += value
	}
	return sum
}

func (b *v1TestBank) move(from, to string, coins sdk.Coins) error {
	for _, coin := range coins {
		amount := coin.Amount.Int64()
		if b.balances[from] < amount {
			return fmt.Errorf("insufficient funds in %s: have %d, need %d", from, b.balances[from], amount)
		}
		b.balances[from] -= amount
		b.balances[to] += amount
	}
	return nil
}

func (b *v1TestBank) GetBalance(_ context.Context, addr sdk.AccAddress, denom string) sdk.Coin {
	return sdk.NewCoin(denom, sdkmath.NewInt(b.balances[addr.String()]))
}
func (b *v1TestBank) BlockedAddr(sdk.AccAddress) bool { return false }
func (b *v1TestBank) SendCoins(_ context.Context, from, to sdk.AccAddress, coins sdk.Coins) error {
	return b.move(from.String(), to.String(), coins)
}
func (b *v1TestBank) SendCoinsFromAccountToModule(_ context.Context, from sdk.AccAddress, module string, coins sdk.Coins) error {
	return b.move(from.String(), v1ModuleAddr(module), coins)
}
func (b *v1TestBank) SendCoinsFromModuleToAccount(_ context.Context, module string, to sdk.AccAddress, coins sdk.Coins) error {
	return b.move(v1ModuleAddr(module), to.String(), coins)
}
func (b *v1TestBank) SendCoinsFromModuleToModule(_ context.Context, from, to string, coins sdk.Coins) error {
	return b.move(v1ModuleAddr(from), v1ModuleAddr(to), coins)
}

// v1HubState is the mutable Hub state the V1 stub serves.
type v1HubState struct {
	beacons        map[uint64]hubtypes.BeaconState
	configs        map[string]hubtypes.ModelAuditConfigState
	declared       [][]byte
	treasury       uint64
	builders       []string
	stakeless      bool
	retention      uint64
	vrfFrom        uint64
	earnings       map[string]uint64
	maintenance    uint64
	beaconReads    int
	declaredScans  int
	treasuryDebits uint64
	maxQuotaPeriod uint64
	// failEarnings makes every earnings credit to this beneficiary fail.
	failEarnings string
	// c2 is the Hub state the C2 consequences use (bonds, security fund,
	// pause reasons); see v1c2_fixture_test.go.
	c2 *v1C2HubState
}

type v1HubStub struct {
	anchorOnlyHubStub
	st   *v1HubState
	bank *v1TestBank
}

func (s v1HubStub) GetBeaconAtHeight(_ context.Context, height uint64) (hubtypes.BeaconState, error) {
	s.st.beaconReads++
	beacon, ok := s.st.beacons[height]
	if !ok {
		return hubtypes.BeaconState{}, fmt.Errorf("no beacon at %d", height)
	}
	return beacon, nil
}

func (s v1HubStub) GetModelAuditConfig(_ context.Context, modelID []byte) (hubtypes.ModelAuditConfigState, bool, error) {
	config, ok := s.st.configs[string(modelID)]
	return config, ok, nil
}

func (s v1HubStub) WorkerDeclaredInferenceModels(context.Context, string) ([][]byte, error) {
	s.st.declaredScans++
	return s.st.declared, nil
}

func (s v1HubStub) TreasuryLedgerBalance(context.Context) (uint64, error) { return s.st.treasury, nil }

func (s v1HubStub) DebitTreasuryToAuditPool(ctx context.Context, amount, _ uint64) error {
	if s.st.treasury < amount {
		return fmt.Errorf("treasury ledger too low")
	}
	if err := s.bank.SendCoinsFromModuleToModule(ctx, hubtypes.TreasuryModuleName, types.AuditPoolModuleName,
		sdk.NewCoins(sdk.NewCoin(v1TestDenom, sdkmath.NewIntFromUint64(amount)))); err != nil {
		return err
	}
	s.st.treasury -= amount
	s.st.treasuryDebits += amount
	return nil
}

func (s v1HubStub) V1BeaconFacts(context.Context) (uint64, uint64, error) {
	return s.st.retention, s.st.vrfFrom, nil
}

func (s v1HubStub) MaxWorkerQuotaPeriod(context.Context) (uint64, error) {
	return s.st.maxQuotaPeriod, nil
}

func (s v1HubStub) GetHubParams(ctx sdk.Context) hubtypes.HubParamsSnapshot {
	params := s.anchorOnlyHubStub.GetHubParams(ctx)
	params.BusinessDenom = v1TestDenom
	params.DispatchWeight.StakelessAdmission = s.st.stakeless
	return params
}

func (s v1HubStub) GetBuilderSetForHeight(sdk.Context, uint64) (hubtypes.BuilderSetState, error) {
	return hubtypes.BuilderSetState{BuilderSetId: "builder-set-v1", ActiveBuilders: s.st.builders, ActiveBuilderCount: uint32(len(s.st.builders))}, nil
}

func (s v1HubStub) GetBuilderDispatchAuthority(_ context.Context, operator string) (hubtypes.DispatchBuilderAuthority, error) {
	return hubtypes.DispatchBuilderAuthority{Binding: hubtypes.CurrentServiceKeySnapshot{
		ParticipantType: shared.ParticipantTypeBuilder, OperatorAddress: operator, ServiceAddress: operator,
		Status: hubtypes.ServiceKeyStatusActive,
	}}, nil
}

func (s v1HubStub) CreditTaskSettlementEarnings(_ context.Context, _, _ []byte, credits []hubtypes.TaskEarningsCredit, _ uint64) error {
	for _, credit := range credits {
		if s.st.failEarnings != "" && credit.Beneficiary == s.st.failEarnings {
			return fmt.Errorf("earnings ledger refuses %s", credit.Beneficiary)
		}
		value, err := shared.ParseAmount(credit.Amount)
		if err != nil {
			return err
		}
		s.st.earnings[credit.Beneficiary] += value
	}
	return nil
}

func (s v1HubStub) CreditTaskMaintenance(_ context.Context, _ []byte, amount shared.Amount, _ uint64) error {
	value, err := shared.ParseAmount(amount)
	if err != nil {
		return err
	}
	s.st.maintenance += value
	s.st.treasury += value
	return nil
}

func (s v1HubStub) SettleWorkerQuota(context.Context, string, uint64, uint64, uint64, uint64) error {
	return nil
}

func (s v1HubStub) ReserveWorkerQuota(context.Context, string, uint64, uint64, uint64) error {
	return nil
}

// v1TestHooks records what the draw hands to C2 and C3 and lets a test play
// an active escalation.
type v1TestHooks struct {
	escalate       bool
	escalationID   uint64
	consumed       int
	asked          int
	sampled        []types.TaskAuditMetaState
	concluded      []types.TaskAuditMetaState
	uploadDeadline uint64
	retro          [][3]uint64
	// escalationErr makes every draw fail at the escalation lookup.
	escalationErr error
	// concludeErr makes OnAuditConcluded fail (after recording the call).
	concludeErr error
}

func (h *v1TestHooks) ConsumeEscalationSlot(context.Context, types.TaskAuditMetaState) (uint64, bool, error) {
	h.asked++
	if h.escalationErr != nil {
		return 0, false, h.escalationErr
	}
	if !h.escalate {
		return 0, false, nil
	}
	h.consumed++
	return h.escalationID, true, nil
}

func (h *v1TestHooks) OnTaskSampled(_ context.Context, meta types.TaskAuditMetaState) (uint64, error) {
	h.sampled = append(h.sampled, meta)
	return h.uploadDeadline, nil
}

func (h *v1TestHooks) OnAuditConcluded(_ context.Context, meta types.TaskAuditMetaState) error {
	h.concluded = append(h.concluded, meta)
	return h.concludeErr
}

func (h *v1TestHooks) OnRetroactiveOutage(_ context.Context, from, height, added uint64) error {
	h.retro = append(h.retro, [3]uint64{from, height, added})
	return nil
}

// The test hooks stand in for the production set, which concludes every
// sampled task.
func (h *v1TestHooks) ConcludesEverySampledTask() {}

// requireV1Wired binds the test hooks where nothing that concludes audits is
// bound yet, and declares the audit wired.
func requireV1Wired(t *testing.T, k Keeper) {
	t.Helper()
	if _, ok := k.v1HookSlot.hooks.(V1AuditConclusionHooks); !ok {
		k.SetV1AuditHooks(&v1TestHooks{})
	}
	require.NoError(t, k.MarkV1AuditWired())
}

// Amounts of the fixture's one task. Ten generated tokens at 20 per token.
const (
	v1Price        = uint64(20_000_000)
	v1Reserved     = uint64(20_000)
	v1Gross        = uint64(200) // W = 10 tokens * 20
	v1VerifyShare  = uint64(50)  // V_user = W * 25%
	v1Maintenance  = uint64(10)  // M_W = W * 5%
	v1PoolNetShare = uint64(2)   // 20% of M_W
	v1RoutingFee   = uint64(2)   // W * 1%
	v1ModelRevenue = uint64(4)   // W * 2%
	v1WorkerNet    = v1Gross - v1Maintenance
	v1PeriodBlocks = uint64(1_000)
)

type v1Fixture struct {
	*anchorOnlyFixture
	st       *v1HubState
	bank     *v1TestBank
	hooks    *v1TestHooks
	v1Params types.TaskParamsV1
	modelID  []byte
	total    int64
	// verifiers are three accounts that play audit Verifiers.
	verifiers []string
}

func v1TestAddress(tag byte) string {
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = tag
	}
	return sdk.AccAddress(raw).String()
}

// newV1Fixture stages the anchor-only fixture's task under the V1 protocol:
// V1 parameters in force, a fee rule 3 budget, a real bank with the task's
// reservation in escrow, and the task's dispatch recorded at height 5.
// anchorSchema false is a text Profile, true one that commits the anchor.
func newV1Fixture(t *testing.T, anchorSchema bool) *v1Fixture {
	t.Helper()
	f := newV1FixtureUndispatched(t, anchorSchema)
	f.dispatch(t, 5)
	return f
}

func newV1FixtureUndispatched(t *testing.T, anchorSchema bool) *v1Fixture {
	t.Helper()
	return newV1FixtureOn(t, newAnchorOnlyFixture(t, 1_000_000, anchorSchema))
}

// newV1FixtureOn stages an anchor-only fixture under the V1 protocol, as
// newV1FixtureUndispatched does.
func newV1FixtureOn(t *testing.T, aof *anchorOnlyFixture) *v1Fixture {
	t.Helper()
	st := &v1HubState{
		beacons: map[uint64]hubtypes.BeaconState{}, configs: map[string]hubtypes.ModelAuditConfigState{},
		builders: aof.builders, retention: 100_000, vrfFrom: 1, earnings: map[string]uint64{},
		c2: newV1C2HubState(),
	}
	bank := newV1TestBank()
	hooks := &v1TestHooks{escalationID: 77}
	aof.keeper.hubKeeper = v1HubStub{anchorOnlyHubStub: aof.keeper.hubKeeper.(anchorOnlyHubStub), st: st, bank: bank}
	aof.keeper.bankKeeper = bank
	aof.keeper = aof.keeper.WithV1AuditHooks(hooks)
	require.NoError(t, aof.keeper.MarkV1AuditWired())
	aof.server = msgServer{k: aof.keeper}

	params, err := aof.keeper.Params.Get(aof.ctx)
	require.NoError(t, err)
	params = params.WithV1Recommended(2)
	params.Verification.BatchSettlementPeriodBlocks = v1PeriodBlocks
	require.NoError(t, params.Validate())
	require.NoError(t, aof.keeper.Params.Set(aof.ctx, params))
	require.NoError(t, aof.keeper.v1EnsurePeriodSchedule(aof.ctx, params))

	budget, err := aof.keeper.TaskBudget.Get(aof.ctx, aof.taskKey)
	require.NoError(t, err)
	budget.FeeRuleVersion = types.TaskFeeRuleVersionV3
	budget.PriceBid = shared.NewAmount(v1Price)
	budget.WorkerMax, budget.VerifyMax = shared.NewAmount(12_800), shared.NewAmount(3_200)
	budget.OriginalReservedAmount, budget.ReservedAmount = shared.NewAmount(v1Reserved), shared.NewAmount(v1Reserved)
	budget.TxFeeReserveRemaining = shared.NewAmount(0)
	budget.RoutingFeeBpsSnapshot, budget.RoutingFeeMax, budget.RoutingFeePayee = 100, shared.NewAmount(128), v1TestAddress(0xd1)
	budget.ModelRevenueBpsSnapshot, budget.ModelRevenueMax, budget.ModelRevenuePayee = 200, shared.NewAmount(256), v1TestAddress(0xd2)
	require.NoError(t, types.ValidateTaskBudgetFeeRule(budget))
	require.NoError(t, aof.keeper.TaskBudget.Set(aof.ctx, aof.taskKey, budget))

	core, err := aof.keeper.TaskCore.Get(aof.ctx, aof.taskKey)
	require.NoError(t, err)
	sessionKey, err := sessionStoreKey(core.SessionId)
	require.NoError(t, err)
	stream, err := aof.keeper.ReadStream(aof.ctx, sessionKey)
	require.NoError(t, err)
	previous := stream
	stream.Balance, stream.FrozenTotal = shared.NewAmount(v1Reserved), shared.NewAmount(v1Reserved)
	require.NoError(t, aof.keeper.replaceStreamState(aof.ctx, previous, stream))
	aof.reserved, aof.priceTokens = v1Reserved, v1Price

	bank.fund(types.EscrowModuleName, int64(v1Reserved))
	return &v1Fixture{anchorOnlyFixture: aof, st: st, bank: bank, hooks: hooks, v1Params: params, modelID: core.ModelId, total: bank.total(),
		verifiers: []string{v1TestAddress(0xe1), v1TestAddress(0xe2), v1TestAddress(0xe3)}}
}

// dispatch records the task's dispatch the way applyDispatchRecord does.
func (f *v1Fixture) dispatch(t *testing.T, height uint64) types.TaskAuditMetaState {
	t.Helper()
	ctx := f.at(int64(height))
	require.NoError(t, f.keeper.joinWorkerBatch(ctx, f.taskKey, f.worker, height, f.v1Params))
	require.NoError(t, f.keeper.v1OnDispatchRecorded(ctx, f.taskKey, f.worker, f.modelID, height, f.v1Params))
	return f.meta(t)
}

func (f *v1Fixture) meta(t *testing.T) types.TaskAuditMetaState {
	t.Helper()
	meta, err := f.keeper.V1.AuditMeta.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	return meta
}

func (f *v1Fixture) workerKey(t *testing.T) types.AddrKey {
	t.Helper()
	key, err := f.keeper.sessionAddressToStore("worker", f.worker)
	require.NoError(t, err)
	return key
}

func (f *v1Fixture) c6Digest(t *testing.T, units uint64) []byte {
	t.Helper()
	contentHash := types.CanonicalV1TextContentHash([]byte("fixture-canonical-output"), nil, nil)
	digest, err := types.ComputeBillingAttestDigestV2(
		sdkChainID(f.ctx), f.taskID, types.V1BillingUnitKindTextOutputTokens, units, contentHash[:], 1,
	)
	require.NoError(t, err)
	return digest
}

// fastReceipt submits the receipt through the Task Builder batch at height.
func (f *v1Fixture) fastReceipt(t *testing.T, height uint64, billing types.BillingCheckStatusV1, opsForce bool, units uint64) types.BatchItemResultV1 {
	t.Helper()
	var (
		anomaly types.BillingAnomalyClassV1
		digest  []byte
	)
	if billing == types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING {
		anomaly = types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH
		digest = f.c6Digest(t, units)
	}
	response, err := f.server.BatchSubmitInferReceipts(f.at(int64(height)), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt: f.receiptMsg(t).Receipt, OpsForceAudit: opsForce, BillingStatus: billing, AttestedBillingUnits: units,
			AttestedBillingDigest: digest, BillingAnomalyClass: anomaly,
		}},
	})
	require.NoError(t, err)
	require.Len(t, response.Results, 1)
	return response.Results[0]
}

func (f *v1Fixture) verifiedReceipt(t *testing.T, height uint64) {
	t.Helper()
	result := f.fastReceipt(t, height, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, false, anchorOnlyGenerated)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
}

// slowReceipt submits the receipt on the Worker's own channel at height.
func (f *v1Fixture) slowReceipt(t *testing.T, height uint64) {
	t.Helper()
	response, err := f.server.SubmitInferReceipt(f.at(int64(height)), f.receiptMsg(t))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
}

func (f *v1Fixture) setBeacon(height uint64, proposer string, randomness []byte) {
	f.st.beacons[height] = hubtypes.BeaconState{
		Height: height, RandomnessHex: hex.EncodeToString(randomness), SourceTag: hubtypes.BeaconSourceProposerVRFV1,
		ProposerConsensusAddress: proposer, Verified: true,
	}
}

// block runs the V1 block hooks of one height and returns the events they emitted.
func (f *v1Fixture) block(t *testing.T, height uint64) sdk.Events {
	t.Helper()
	sdkCtx := sdk.UnwrapSDKContext(f.at(int64(height))).WithEventManager(sdk.NewEventManager())
	ctx := sdk.WrapSDKContext(sdkCtx)
	require.NoError(t, f.keeper.v1BeginBlock(ctx))
	require.NoError(t, f.keeper.v1EndBlock(ctx))
	return sdkCtx.EventManager().Events()
}

func (f *v1Fixture) blocks(t *testing.T, from, to uint64) {
	t.Helper()
	for height := from; height <= to; height++ {
		f.block(t, height)
	}
}

// v1DualSeed is the height seed of two distinct proposer beacons, computed
// here from the design's formula.
func v1DualSeed(chainID string, anchor, h1 uint64, p1 string, r1 []byte, h2 uint64, p2 string, r2 []byte) []byte {
	return shared.CanonicalHashBytes(types.V1HeightSeedDualDomain, []byte(chainID), shared.Uint64BE(anchor),
		shared.Uint64BE(h1), []byte(p1), r1, shared.Uint64BE(h2), []byte(p2), r2)
}

// drawWith sets the two beacons after anchor so that the fixture task's coin
// falls on the wanted side of rateBps, and runs the two blocks. It returns the
// events of the draw block.
func (f *v1Fixture) drawWith(t *testing.T, anchor uint64, rateBps uint32, wantSampled bool) sdk.Events {
	t.Helper()
	infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	for attempt := byte(1); attempt != 0; attempt++ {
		r1, r2 := bytes32(attempt), bytes32(attempt^0xff)
		seed := v1DualSeed(sdkChainID(f.ctx), anchor, anchor+2, "valcons-a", r1, anchor+3, "valcons-b", r2)
		taskSeed := shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, seed, f.taskKey, infer.InferReceiptHash)
		if (v1AuditCoin(taskSeed) < uint64(rateBps)) != wantSampled {
			continue
		}
		f.setBeacon(anchor+2, "valcons-a", r1)
		f.setBeacon(anchor+3, "valcons-b", r2)
		f.blocks(t, anchor, anchor+2)
		return f.block(t, anchor+3)
	}
	t.Fatalf("no randomness puts the coin on the wanted side of %d bps", rateBps)
	return nil
}

// seedPriorReceipt plays an earlier task of the same Worker and period: one
// dispatch whose receipt is on chain with the given verified revenue. The
// fixture's task, dispatched after it, is then past the first-order tier.
func (f *v1Fixture) seedPriorReceipt(t *testing.T, period, revenue uint64) {
	t.Helper()
	key := v1ActorPeriodKey(f.workerKey(t), period)
	seq, err := f.keeper.V1.WorkerSeq.Get(f.ctx, key)
	if err != nil {
		require.True(t, errIsNotFound(err))
	}
	seq++
	require.NoError(t, f.keeper.V1.WorkerSeq.Set(f.ctx, key, seq))
	require.NoError(t, f.keeper.v1FenwickAdd(f.ctx, f.workerKey(t), period, seq, 1, revenue))
}

// balances is the snapshot a funds test compares before and after.
type v1Balances struct {
	escrow, pool, treasury, rewards, held int64
}

func (f *v1Fixture) balances() v1Balances {
	return v1Balances{
		escrow: f.bank.module(types.EscrowModuleName), pool: f.bank.module(types.AuditPoolModuleName),
		treasury: f.bank.module(hubtypes.TreasuryModuleName), rewards: f.bank.module(hubtypes.RewardsModuleName),
		held: f.bank.module(shared.TaskChallengeEffectModuleName),
	}
}

// requireConserved checks that no money was made or lost, that the audit pool
// ledger equals the pool account, and that the escrow holds exactly what the
// session still owns.
func (f *v1Fixture) requireConserved(t *testing.T) {
	t.Helper()
	require.Equal(t, f.total, f.bank.total(), "the total supply must not change")
	require.NoError(t, f.keeper.EnsureAuditPoolCustodyInvariant(f.ctx, true))
	for address, balance := range f.bank.balances {
		require.GreaterOrEqualf(t, balance, int64(0), "%s went negative", address)
	}
	core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	sessionKey, err := sessionStoreKey(core.SessionId)
	require.NoError(t, err)
	stream, err := f.keeper.ReadStream(f.ctx, sessionKey)
	require.NoError(t, err)
	balance, err := shared.ParseAmount(stream.Balance)
	require.NoError(t, err)
	require.Equal(t, int64(balance), f.bank.module(types.EscrowModuleName), "the escrow holds the session balance")
}

func (f *v1Fixture) sessionBalance(t *testing.T) (balance, frozen uint64) {
	t.Helper()
	core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	sessionKey, err := sessionStoreKey(core.SessionId)
	require.NoError(t, err)
	stream, err := f.keeper.ReadStream(f.ctx, sessionKey)
	require.NoError(t, err)
	balance, err = shared.ParseAmount(stream.Balance)
	require.NoError(t, err)
	frozen, err = shared.ParseAmount(stream.FrozenTotal)
	require.NoError(t, err)
	return balance, frozen
}

func (f *v1Fixture) conclude(t *testing.T, height uint64, outcome V1AuditOutcome) error {
	t.Helper()
	return f.keeper.ApplyV1AuditConclusion(f.at(int64(height)), f.taskID, outcome)
}

// v1RowCount counts every primary row of the V1 stores, for the tests that
// require them to stay empty.
func (f *v1Fixture) v1RowCount(t *testing.T) int {
	t.Helper()
	return v1CountRows(t, f.ctx, f.keeper)
}

func v1CountRows(t *testing.T, ctx context.Context, k Keeper) int {
	t.Helper()
	var genesis types.GenesisState
	require.NoError(t, k.exportV1Genesis(ctx, &genesis))
	count := len(genesis.VerifierArrears) + len(genesis.TaskAuditMetas) + len(genesis.DrawHeightStates) +
		len(genesis.WorkerPeriodFloors) + len(genesis.WorkerPeriodDispatchSeqs) + len(genesis.WorkerPeriodSlowUncheckedCounts) +
		len(genesis.BuilderPeriodOpsForceCounts) + len(genesis.WorkerPeriodFenwicks) + len(genesis.WorkerPeriodPruneDues) +
		len(genesis.BuilderHeartbeats)
	if genesis.OutagePauseClock != nil {
		count++
	}
	if genesis.SettlementPeriodBase != nil {
		count++
	}
	if genesis.AuditPoolLedger != nil {
		count++
	}
	for _, set := range []func() (bool, error){
		func() (bool, error) { return v1AnyDue(ctx, k.V1.SlowReceiptDue) },
		func() (bool, error) { return v1AnyDue(ctx, k.V1.BillingHoldDue) },
		func() (bool, error) { return v1AnyDue(ctx, k.V1.PendingDraw) },
	} {
		present, err := set()
		require.NoError(t, err)
		if present {
			count++
		}
	}
	return count
}

func v1AnyDue(ctx context.Context, set collections.KeySet[types.DeadlineIndexKey]) (bool, error) {
	iter, err := set.Iterate(ctx, nil)
	if err != nil {
		return false, err
	}
	defer iter.Close()
	return iter.Valid(), nil
}

func v1SortedEarnings(st *v1HubState) []string {
	out := make([]string, 0, len(st.earnings))
	for address, amount := range st.earnings {
		out = append(out, fmt.Sprintf("%s=%d", address, amount))
	}
	sort.Strings(out)
	return out
}
