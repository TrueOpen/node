package keeper

import (
	"bytes"
	"context"
	"testing"

	addresscodec "cosmossdk.io/core/address"
	sdkmath "cosmossdk.io/math"
	bech32codec "github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- C3 Hub stand-in ---------------------------------------------------------

const c3Env = "gpu.h100-sxm.vllm-031"

// v1C3HubState is the Hub state the panel reads: bond rows with the C3
// fields, the Hub parameters, capabilities, and the Verifier slashes.
type v1C3HubState struct {
	rows      map[string]hubtypes.ServiceBondState
	params    hubtypes.HubParamsV2
	capable   map[string]bool
	jailed    map[string]bool
	slashes   []c3Slash
	suspended map[string]uint64
}

type c3Slash struct {
	operator  string
	requested uint64
	applied   uint64
}

// The C1/C2 Hub stub answers the C3 panel interface with a Hub at schema
// version 3 and no Verifier rows, so that the C1/C2 tests can switch the V1
// protocol on now that the switch checks the panel's Hub support.
func (s v1HubStub) V1VerifierBond(context.Context, string) (hubtypes.ServiceBondState, bool, error) {
	return hubtypes.ServiceBondState{}, false, nil
}
func (s v1HubStub) SuspendV1Verifier(context.Context, string, uint64) error        { return nil }
func (s v1HubStub) LiftV1VerifierSuspension(context.Context, string, uint64) error { return nil }
func (s v1HubStub) ApplyV1VerifierPenalty(context.Context, string, []byte, []byte, uint64, uint64) (uint64, bool, error) {
	return 0, false, nil
}
func (s v1HubStub) V1HubParams(context.Context) (hubtypes.HubParamsV2, error) {
	return hubtypes.DefaultHubParams().WithV1C3Recommended(), nil
}

// c3HubStub adds the V1PanelHubKeeper and the verifier capability reads to
// the C1/C2 Hub stub.
type c3HubStub struct {
	v1HubStub
	c3 *v1C3HubState
}

func (s c3HubStub) V1VerifierBond(_ context.Context, operator string) (hubtypes.ServiceBondState, bool, error) {
	row, ok := s.c3.rows[operator]
	if ok {
		row.EffectiveActiveBond = s.st.c2.bonds[operator]
		row.ActiveBond = s.st.c2.bonds[operator]
	}
	return row, ok, nil
}

func (s c3HubStub) SuspendV1Verifier(_ context.Context, operator string, until uint64) error {
	row, ok := s.c3.rows[operator]
	if !ok {
		return nil
	}
	row.VerifierAutoSuspended = true
	row.VerifierSuspendedUntilHeight = max(row.VerifierSuspendedUntilHeight, until)
	s.c3.rows[operator] = row
	s.c3.suspended[operator] = row.VerifierSuspendedUntilHeight
	return nil
}

func (s c3HubStub) LiftV1VerifierSuspension(_ context.Context, operator string, until uint64) error {
	row, ok := s.c3.rows[operator]
	if !ok || !row.VerifierAutoSuspended || row.VerifierSuspendedUntilHeight <= until {
		return nil
	}
	row.VerifierSuspendedUntilHeight = until
	s.c3.rows[operator] = row
	s.c3.suspended[operator] = until
	return nil
}

func (s c3HubStub) ApplyV1VerifierPenalty(ctx context.Context, operator string, _, sourceID []byte, requested, _ uint64) (uint64, bool, error) {
	c := s.st.c2
	if c.replays[string(sourceID)] {
		return 0, true, nil
	}
	c.replays[string(sourceID)] = true
	applied := min(requested, c.bonds[operator])
	if applied > 0 {
		coins := sdk.NewCoins(sdk.NewCoin(v1TestDenom, sdkmath.NewIntFromUint64(applied)))
		if err := s.bank.SendCoinsFromModuleToModule(ctx, hubtypes.ServiceBondModuleName, hubtypes.SecurityFundModuleName, coins); err != nil {
			return 0, false, err
		}
		c.bonds[operator] -= applied
		c.securityFund += applied
	}
	s.c3.slashes = append(s.c3.slashes, c3Slash{operator: operator, requested: requested, applied: applied})
	return applied, false, nil
}

func (s c3HubStub) V1HubParams(context.Context) (hubtypes.HubParamsV2, error) {
	return s.c3.params, nil
}

func (s c3HubStub) GetModelCapability(_ sdk.Context, provider sdk.AccAddress, modelID []byte) (hubtypes.ModelCapabilitySnapshot, bool) {
	if !s.c3.capable[provider.String()] {
		return hubtypes.ModelCapabilitySnapshot{}, false
	}
	return hubtypes.ModelCapabilitySnapshot{OperatorAddress: provider.String(), ModelID: modelID, VerificationCapability: true, CapabilityVersion: 1}, true
}

func (s c3HubStub) GetModelSupport(_ sdk.Context, provider sdk.AccAddress, modelID []byte) (hubtypes.ModelSupportSnapshot, bool) {
	if !s.c3.capable[provider.String()] {
		return hubtypes.ModelSupportSnapshot{}, false
	}
	return hubtypes.ModelSupportSnapshot{OperatorAddress: provider.String(), ModelID: modelID, DeclaredSupport: true, SupportActive: true,
		SupportVersion: 1, SupportFreshUntilEpoch: 1 << 40}, true
}

func (s c3HubStub) GetNodeJailStatus(_ sdk.Context, addr sdk.AccAddress, _ string) hubtypes.JailStatus {
	if s.c3.jailed[addr.String()] {
		return hubtypes.JailStatusJailed
	}
	return hubtypes.JailStatusNone
}

func (s c3HubStub) GetNodeTombstone(_ sdk.Context, addr sdk.AccAddress) bool {
	return s.st.c2.tombstoned[addr.String()]
}

// c3Staking is an empty validator set with an optional bonded validator
// account.
type c3Staking struct {
	anchorStakingStub
}

// ---- fixture -----------------------------------------------------------------

type v1C3Fixture struct {
	*v1Fixture
	c3        *v1C3HubState
	staking   anchorStakingStub
	authority string
}

func c3Addr(tag byte) string { return v1TestAddress(tag) }

// newV1C3Fixture stages the fixture task with the production C3 panel: the
// complete hook set bound and wired, Hub parameters at schema version 3, the
// model configured for c3Env, the Worker in c3Env, and nothing else.
func newV1C3Fixture(t *testing.T) *v1C3Fixture {
	t.Helper()
	f := newV1FixtureUndispatched(t, false)
	// A short publication window keeps the penalty tests to a few hundred
	// blocks.
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.Verification.BatchPublicationWindowBlocks = 200
	require.NoError(t, params.Validate())
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
	c3 := &v1C3HubState{
		rows: map[string]hubtypes.ServiceBondState{}, capable: map[string]bool{}, jailed: map[string]bool{},
		suspended: map[string]uint64{},
	}
	hubParams := hubtypes.DefaultHubParams().WithV1C3Recommended()
	hubParams.Service.ServiceBondMinInitial = shared.NewAmount(1)
	c3.params = hubParams
	stub := c3HubStub{v1HubStub: f.keeper.hubKeeper.(v1HubStub), c3: c3}
	valCodec := bech32codec.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix())
	staking := anchorStakingStub{codec: valCodec, powers: map[string]int64{}, consensus: map[string]bool{}}
	k := f.keeper
	k.hubKeeper = stub
	k = k.WithStakingKeeper(staking).WithV1AuditHooks(&v1TestHooks{})
	require.NoError(t, k.WireV1Audit())
	f.keeper = k
	f.server = msgServer{k: k}
	authority, err := k.addressCodec.BytesToString(k.authority)
	require.NoError(t, err)

	f.st.configs[string(f.modelID)] = hubtypes.ModelAuditConfigState{
		ModelId: f.modelID, FloorTierAmount: shared.NewAmount(0), AllowedEnvClassIds: []string{c3Env},
		DeviationConfig: &hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: 50_000},
	}
	fx := &v1C3Fixture{v1Fixture: f, c3: c3, staking: staking, authority: authority}
	fx.addRow(f.worker, hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER, 1_000)
	fx.declareEnv(t, f.worker, c3Env)
	return fx
}

var _ addresscodec.Codec = bech32codec.Bech32Codec{}

// addRow gives the operator a bond row and a bond.
func (f *v1C3Fixture) addRow(operator string, role hubtypes.ServiceRoleLockV1, bond uint64) {
	f.c3.rows[operator] = hubtypes.ServiceBondState{OperatorAddress: operator, Status: hubtypes.ServiceBondStatus_SERVICE_BOND_STATUS_ACTIVE,
		RoleLock: role, BondVersion: 1}
	f.bond(operator, bond)
}

func (f *v1C3Fixture) declareEnv(t *testing.T, operator, env string) {
	t.Helper()
	_, err := f.server.DeclareOperatorEnvClass(f.at(4), &types.MsgDeclareOperatorEnvClass{OperatorAddress: operator, EnvClassId: env, ModelId: f.modelID})
	require.NoError(t, err)
}

// addVerifier registers an independent Verifier of c3Env.
func (f *v1C3Fixture) addVerifier(t *testing.T, operator string) {
	t.Helper()
	f.addRow(operator, hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER, 1_000)
	f.c3.capable[operator] = true
	f.declareEnv(t, operator, c3Env)
}

// addReference registers an active reference Verifier covering the model in
// c3Env.
func (f *v1C3Fixture) addReference(t *testing.T, operator string) {
	t.Helper()
	f.c3.capable[operator] = true
	_, err := f.server.SetReferenceVerifiers(f.at(4), &types.MsgSetReferenceVerifiers{Authority: f.authority, Entries: []types.ReferenceVerifierEntry{{
		OperatorAddress: operator, Active: true, ModelIds: [][]byte{f.modelID}, EnvClassIds: []string{c3Env},
	}}})
	require.NoError(t, err)
}

// dispatch records the fixture task at height as an admitted V1 dispatch
// does: the C3 freeze (the Worker's class and addresses, the pool snapshot)
// and then the C1/C2 dispatch record. The C3 admission rules have their own
// tests.
func (f *v1C3Fixture) dispatch(t *testing.T, height uint64) types.TaskAuditMetaState {
	t.Helper()
	ctx := f.at(int64(height))
	env, err := f.keeper.v1OperatorEnvClass(ctx, f.worker)
	require.NoError(t, err)
	hub, err := f.keeper.v1C3Hub()
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1FreezeDispatch(ctx, hub, f.taskKey, f.worker, f.modelID, env, f.v1Params, height))
	return f.v1Fixture.dispatch(t, height)
}

// allowPurePanels switches force_reference_majority off in the stored
// parameters (bypassing the rule that keeps it on), so a test can reach the
// purely random panel of case A. It runs before the dispatch freezes the
// task's parameters.
func (f *v1C3Fixture) allowPurePanels(t *testing.T) {
	t.Helper()
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	params.Verification.ForceReferenceMajority = false
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))
	f.v1Params = params
}

func (f *v1C3Fixture) panel(t *testing.T) types.V1PanelAssignmentState {
	t.Helper()
	panel, err := f.keeper.V1C3.Panel.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	return panel
}

func (f *v1C3Fixture) hasPanel(t *testing.T) bool {
	t.Helper()
	has, err := f.keeper.V1C3.Panel.Has(f.ctx, f.taskKey)
	require.NoError(t, err)
	return has
}

func (f *v1C3Fixture) inflight(t *testing.T, operator string) uint64 {
	t.Helper()
	raw, err := f.keeper.addressCodec.StringToBytes(operator)
	require.NoError(t, err)
	count, err := f.keeper.v1Inflight(f.ctx, raw)
	require.NoError(t, err)
	return count
}

// c3Result is one Verifier's recomputed result.
type c3Result struct {
	mean    uint32
	missing uint32
	billing types.BillingCheckVerdictV1
	units   uint64
}

func c3Pass() c3Result {
	return c3Result{mean: 1_000, billing: types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: anchorOnlyGenerated}
}

func (r c3Result) summary() types.MetricSummaryV1 {
	return types.MetricSummaryV1{FiniteCount: uint32(anchorOnlyGenerated) - r.missing, MissingComparedCount: r.missing, MeanAbsLogprobDiffFp_1E6: r.mean}
}

// receipt builds the schema 4 reveal of operator.
func (f *v1C3Fixture) receipt(t *testing.T, operator string, r c3Result, height uint64) types.ResultReceiptV3 {
	t.Helper()
	assignment, err := f.keeper.ReadTaskAssignment(f.ctx, f.taskKey)
	require.NoError(t, err)
	root, err := types.V1PanelValueRoot(types.V1PanelResultInput{
		ChainID: f.chainID(), TaskID: f.taskID, VerifyRound: 1, VerifierOperatorAddress: operator,
		MetricSummary: r.summary(), BillingCheckVerdict: r.billing, VerifiedBillingUnits: r.units,
	})
	require.NoError(t, err)
	return types.ResultReceiptV3{
		SchemaVersion: types.ResultReceiptSchemaVersionV1Panel, ChainId: f.chainID(), TaskId: f.taskID, VerifyRound: 1,
		VerifierOperatorAddress: operator, ServiceAuthorizationNonce: f.nonce(),
		GenerationParamsDigest: assignment.GenerationParamsDigest, MetricRoot: bytes32(0x61), MetricSummary: r.summary(),
		AggregateProofHash: bytes32(0x62), VerifierEvidenceBundleHash: bytes32(0x63), VerifierEvidenceManifestSizeBytes: 1,
		Salt: bytes32(0x64), ExpiryHeight: height + 1_000, ServiceSignature: bytes.Repeat([]byte{1}, 64),
		VerifierValueRoot: root[:], MetricLeafCount: uint32(anchorOnlyGenerated), VerifierEvidenceKeyCommitment: make([]byte, 32),
		BillingCheckVerdict: r.billing, VerifiedBillingUnits: r.units,
	}
}

func (f *v1C3Fixture) chainID() string { return sdk.UnwrapSDKContext(f.ctx).ChainID() }

func (f *v1C3Fixture) nonce() uint64 {
	return f.keeper.hubKeeper.(c3HubStub).v1HubStub.anchorOnlyHubStub.anchorHubStub.verificationHubStub.nonce
}

// commit submits operator's commitment to r through the Task Builder batch.
func (f *v1C3Fixture) commit(t *testing.T, operator string, r c3Result, height uint64) error {
	t.Helper()
	receipt := f.receipt(t, operator, r, height)
	core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	commitment, err := types.ResultCommitmentHash(receipt.ChainId, receipt.TaskId, core.AcceptedTaskHash, 1, operator, receipt.VerifierValueRoot, receipt.Salt)
	require.NoError(t, err)
	_, err = f.server.BatchSubmitVerifyCommit(f.at(int64(height)), &types.MsgBatchSubmitVerifyCommit{
		SubmitterAddress: f.builders[0],
		Commits: []types.VerifyCommitV1{{
			SchemaVersion: 1, ChainId: f.chainID(), TaskId: f.taskID, VerifyRound: 1, VerifierOperatorAddress: operator,
			ServiceAuthorizationNonce: f.nonce(), CommitHash: commitment[:], ExpiryHeight: height + 1_000,
			ServiceSignature: bytes.Repeat([]byte{2}, 64),
		}},
	})
	return err
}

// reveal submits operator's reveal of r through the Task Builder batch.
func (f *v1C3Fixture) reveal(t *testing.T, operator string, r c3Result, height uint64) error {
	t.Helper()
	_, err := f.server.BatchSubmitVerifyResult(f.at(int64(height)), &types.MsgBatchSubmitVerifyResult{
		SubmitterAddress: f.builders[0], Receipts: []types.ResultReceiptV3{f.receipt(t, operator, r, height)},
	})
	return err
}

// sampleAndLock samples the task at 13 (panel drawn in the draw block) and
// locks its material at 15.
func (f *v1C3Fixture) sampleAndLock(t *testing.T) {
	t.Helper()
	f.dispatch(t, 5)
	f.sample(t)
	f.compareLogprob()
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
}

// compareLogprob makes the frozen profile compare the capped mean logprob
// difference: PASS up to 10,000, HARD_REJECT from 100,000, GRAY between. It
// runs after the receipt, which checks the profile against the snapshot hash
// the task froze; the stored hash is kept.
func (f *v1C3Fixture) compareLogprob() {
	hub := f.keeper.hubKeeper.(c3HubStub).v1HubStub.anchorOnlyHubStub.anchorHubStub.verificationHubStub
	hub.profile.ExecutionSnapshot.VerificationProfile.Metrics.CompareLogprobDiff = true
	hub.profile.ExecutionSnapshot.VerificationThresholds = shared.VerificationThresholds{
		PassMeanAbsLogprobDiffMax: 10_000, PassAbsLogprobDiffP95Max: 900_000, PassAbsLogprobDiffP99Max: 900_000,
		RejectMeanAbsLogprobDiffMin: 100_000, RejectAbsLogprobDiffP95Min: 1_000_000, RejectAbsLogprobDiffP99Min: 1_000_000,
	}
}

func (f *v1C3Fixture) standing(t *testing.T, operator string) types.V1VerifierStandingState {
	t.Helper()
	raw, err := f.keeper.addressCodec.StringToBytes(operator)
	require.NoError(t, err)
	standing, err := f.keeper.V1C3.Standing.Get(f.ctx, raw)
	if errIsNotFound(err) {
		return types.V1VerifierStandingState{}
	}
	require.NoError(t, err)
	return standing
}

func (f *v1C3Fixture) penalties(t *testing.T) []types.V1VerifierPendingPenaltyState {
	t.Helper()
	var out []types.V1VerifierPendingPenaltyState
	require.NoError(t, f.keeper.V1C3.Penalty.Walk(f.ctx, nil, func(_ uint64, v types.V1VerifierPendingPenaltyState) (bool, error) {
		out = append(out, v)
		return false, nil
	}))
	return out
}
