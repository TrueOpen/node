package keeper

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/node/internal/testutil/sessionfixture"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

type tc601RealSettlementHub struct {
	*dispatchTestHub
	beacons map[uint64]hubtypes.BeaconState
}

func (h *tc601RealSettlementHub) GetCortexNode(_ sdk.Context, address sdk.AccAddress) (hubtypes.CortexNodeSnapshot, bool) {
	return hubtypes.CortexNodeSnapshot{
		OperatorAddress:           address.String(),
		ServiceAuthorizationNonce: 1,
		ServiceKeyStatus:          hubtypes.ServiceKeyStatusActive,
	}, true
}

func (h *tc601RealSettlementHub) VerifyCurrentCortexServiceDigest(context.Context, string, []byte, []byte, uint64) error {
	return nil
}

func (h *tc601RealSettlementHub) ReserveServiceKeyResponsibility(context.Context, hubtypes.ServiceKeyResponsibilityState) error {
	return nil
}

func (h *tc601RealSettlementHub) ReleaseServiceKeyResponsibility(context.Context, string, string, string) error {
	return nil
}

func (h *tc601RealSettlementHub) ReleaseServiceKeyResponsibilities(context.Context, string, string) error {
	return nil
}

func (h *tc601RealSettlementHub) CreditTaskSettlementEarnings(context.Context, []byte, []byte, []hubtypes.TaskEarningsCredit, uint64) error {
	return nil
}

func (h *tc601RealSettlementHub) CreditTaskMaintenance(context.Context, []byte, shared.Amount, uint64) error {
	return nil
}

func (h *tc601RealSettlementHub) RecordProfilePriceSample(context.Context, shared.ProfilePriceSampleV1) error {
	return nil
}

func (h *tc601RealSettlementHub) RecordTaskSupportCompletion(context.Context, hubtypes.TaskSupportCompletionFact) error {
	return nil
}

func (h *tc601RealSettlementHub) GetBeaconAtHeight(_ context.Context, height uint64) (hubtypes.BeaconState, error) {
	b, ok := h.beacons[height]
	if !ok {
		return hubtypes.BeaconState{}, fmt.Errorf("no beacon at height %d", height)
	}
	return b, nil
}

func (h *tc601RealSettlementHub) V1BeaconFacts(context.Context) (uint64, uint64, error) {
	return 100_000, 1, nil
}

// tc601EnvClass is the environment class the merged C3 admission needs: the
// Worker declares it and a reference Verifier covers it (integ/v1-chain).
const tc601EnvClass = "gpu.h100-sxm.vllm-031"

// GetModelAuditConfig is the model's V1 audit configuration as the merged C3
// and C4 admission read it: the environment class the Worker declares and
// the audit-material support. The floor tier stays the global default.
func (h *tc601RealSettlementHub) GetModelAuditConfig(_ context.Context, modelID []byte) (hubtypes.ModelAuditConfigState, bool, error) {
	return hubtypes.ModelAuditConfigState{ModelId: modelID, FloorTierAmount: shared.NewAmount(0), AllowedEnvClassIds: []string{tc601EnvClass},
		DeviationConfig: &hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: 50_000}, V1AuditMaterialSupported: true}, true, nil
}

// The C3 Verifier-panel Hub view (integ/v1-chain merges C3 under C6): the
// Worker has an active bond row locked to the Worker role; no Verifier is
// suspended or slashed in this test; third-party validator separation is
// off because the fixture has no validator set.
func (h *tc601RealSettlementHub) V1VerifierBond(_ context.Context, operator string) (hubtypes.ServiceBondState, bool, error) {
	return hubtypes.ServiceBondState{OperatorAddress: operator, Status: hubtypes.ServiceBondStatus_SERVICE_BOND_STATUS_ACTIVE,
		RoleLock: hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER, BondVersion: 1}, true, nil
}
func (h *tc601RealSettlementHub) SuspendV1Verifier(context.Context, string, uint64) error { return nil }
func (h *tc601RealSettlementHub) LiftV1VerifierSuspension(context.Context, string, uint64) error {
	return nil
}
func (h *tc601RealSettlementHub) ApplyV1VerifierPenalty(context.Context, string, []byte, []byte, uint64, uint64) (uint64, bool, error) {
	return 0, false, nil
}
func (h *tc601RealSettlementHub) V1BondSlashBase(context.Context, string) (uint64, error) {
	return 0, nil
}
func (h *tc601RealSettlementHub) SetV1Tombstone(context.Context, string, uint64) error { return nil }
func (h *tc601RealSettlementHub) V1HubParams(context.Context) (hubtypes.HubParamsV2, error) {
	params := hubtypes.DefaultHubParams().WithV1C3Recommended()
	params.Service.EnforceThirdPartyValidatorMinerSep = false
	return params, nil
}

func (h *tc601RealSettlementHub) WorkerDeclaredInferenceModels(context.Context, string) ([][]byte, error) {
	return nil, nil
}

func (h *tc601RealSettlementHub) TreasuryLedgerBalance(context.Context) (uint64, error) {
	return 0, nil
}

func (h *tc601RealSettlementHub) DebitTreasuryToAuditPool(context.Context, uint64, uint64) error {
	return nil
}

func (h *tc601RealSettlementHub) MaxWorkerQuotaPeriod(context.Context) (uint64, error) {
	return 0, nil
}

func (h *tc601RealSettlementHub) ReserveWorkerQuota(context.Context, string, uint64, uint64, uint64) error {
	return nil
}

func (h *tc601RealSettlementHub) SettleWorkerQuota(context.Context, string, uint64, uint64, uint64, uint64) error {
	return nil
}

func (h *tc601RealSettlementHub) GetParameterBucketVersion(context.Context, shared.BucketKind, string, uint64) (hubtypes.ParameterBucketVersionState, error) {
	return hubtypes.ParameterBucketVersionState{
		Version:         9,
		EffectiveHeight: 1,
		TimeoutEntries: hubtypes.TimeoutBucketEntriesV1{
			Entries: []hubtypes.TimeoutBucketEntryV1{{UpperWorkUnitsInclusive: 10_000, TimeoutBlocks: 200}},
		},
	}, nil
}

// TestTC601StreamStateMaxTag28AndWithdrawalRaceConservation verifies Ruling 1
// (C6-01) and Issue 13: StreamState max protobuf tag stays strictly 28 (no
// field 29), Order A and Order B go through the 100% real x/task CreateSession
// (1,000 deposit), WithdrawSession, RecordDispatch admission, real
// BatchSubmitInferReceipts + EndBlocker V1 draw + ApplyV1AuditConclusion
// settlement, and real +100 block EndBlocker session withdrawal execution path
// with zero manual balance or bank mutations, conserving paid + withdrawn +
// remaining_balance == 1000 and module escrow == remaining_balance.
func TestTC601StreamStateMaxTag28AndWithdrawalRaceConservation(t *testing.T) {
	// 1. Structural check: StreamState max protobuf tag is 28.
	rt := reflect.TypeOf(types.StreamState{})
	maxTag := 0
	for i := 0; i < rt.NumField(); i++ {
		pbTag := rt.Field(i).Tag.Get("protobuf")
		if pbTag == "" {
			continue
		}
		parts := strings.Split(pbTag, ",")
		if len(parts) >= 2 {
			tagNum, err := strconv.Atoi(parts[1])
			require.NoError(t, err)
			if tagNum > maxTag {
				maxTag = tagNum
			}
		}
	}
	require.LessOrEqual(t, maxTag, 28, "StreamState must not add any tag above 28 (Ruling 1)")
	require.Equal(t, uint64(100), types.DefaultSessionWithdrawDelayBlocks)
	require.Greater(t, types.DefaultSessionWithdrawDelayBlocks, types.DefaultDispatchParams().RecordDeadlineBlocks)

	// 2. Real end-to-end admission, receipt, V1 settlement, and +100 block EndBlocker withdrawal conservation.
	f := newDispatchFixtureAtHeight(t, 118, func(p *types.TaskParamsV1) {
		v1 := p.WithV1Recommended(1)
		v1.Session.SessionWithdrawDelayBlocks = types.DefaultSessionWithdrawDelayBlocks // 100 blocks
		v1.Session.SessionMinPrefund = shared.NewAmount(1_000)
		*p = v1
	})
	realHub := &tc601RealSettlementHub{
		dispatchTestHub: f.hub,
		beacons:         map[uint64]hubtypes.BeaconState{},
	}
	modelID := bytes.Repeat([]byte{0x55}, types.Hash32Len)
	baseProfile, _ := f.hub.GetProfileState(sdk.UnwrapSDKContext(f.ctx), modelID, 1)
	baseProfile.ModelID = modelID
	baseProfile.ProfileVersion = 1
	baseProfile.ExecutionSnapshot.TokenizerHash = bytes32(0x41)
	baseProfile.ExecutionSnapshot.SchemaHash = bytes32(0x42)
	baseProfile.ExecutionSnapshot.RequiredTopK = 16
	baseProfile.ExecutionSnapshot.GenerationType = shared.GenerationType_GENERATION_TYPE_SAMPLED
	vp := baseProfile.ExecutionSnapshot.VerificationProfile
	vp.EvidenceSchema = shared.NewPhase0WorkerEvidenceSchemaV1(1<<30, 1<<26)
	vp.EvidenceSchemaHash = nil
	evSchemaHash, err := hubtypes.EvidenceSchemaHash(shared.ModelProfileProjection{
		ModelId:             modelID,
		ProfileVersion:      1,
		TokenizerHash:       baseProfile.ExecutionSnapshot.TokenizerHash,
		RequiredTopK:        baseProfile.ExecutionSnapshot.RequiredTopK,
		GenerationType:      baseProfile.ExecutionSnapshot.GenerationType,
		VerificationProfile: vp,
		SchemaHash:          baseProfile.ExecutionSnapshot.SchemaHash,
	})
	require.NoError(t, err)
	vp.EvidenceSchemaHash = evSchemaHash
	baseProfile.ExecutionSnapshot.VerificationProfile = vp
	execSnapHash, err := hubtypes.ProfileExecutionSnapshotHash(baseProfile.ExecutionSnapshot)
	require.NoError(t, err)
	baseProfile.ExecutionSnapshotHash = execSnapHash
	f.hub.profile = &baseProfile
	f.keeper.hubKeeper = realHub
	requireV1Wired(t, f.keeper)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1EnsurePeriodSchedule(f.ctx, params))

	msgSrv := NewMsgServerImpl(f.keeper)
	escrowAddr := authtypes.NewModuleAddress(shared.TaskEscrowModuleName)
	holdAddr := authtypes.NewModuleAddress(shared.TaskChallengeEffectModuleName)
	poolAddr := authtypes.NewModuleAddress(types.AuditPoolModuleName)
	treasuryAddr := authtypes.NewModuleAddress(hubtypes.TreasuryModuleName)
	rewardsAddr := authtypes.NewModuleAddress(hubtypes.RewardsModuleName)
	ownerAddr := sdk.AccAddress(f.ownerRaw)

	// Open a brand-new real session with exactly 1,000 atomic units at height 120.
	// Snapshot baseline escrow from the fixture's pre-existing session so we measure
	// this 1,000-unit session's exact escrow delta.
	escrowBeforeSession := f.bank.balance(f.ctx, escrowAddr)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(120))
	delegate := shared.EVMAddressFromSecp256k1PublicKey(f.delegateKey.PubKey())
	createResp, err := msgSrv.CreateSession(f.ctx, &types.MsgCreateSession{
		SignerAddress:  f.owner,
		InitialBuilder: f.hub.builders[0],
		InitialDeposit: shared.NewAmount(1_000),
		SessionKey: &types.SessionKeyGrantV1{
			SessionKey:   delegate[:],
			ExpiryHeight: 600,
			SpendCap:     shared.NewAmount(1_000),
		},
	})
	require.NoError(t, err)
	f.sessionID = createResp.SessionId
	ownerAfterDeposit := f.bank.balance(f.ctx, ownerAddr)
	require.Equal(t, uint64(1_000), f.bank.balance(f.ctx, escrowAddr)-escrowBeforeSession)

	makeOrder := func(seq, esh, maxTokens, maxFee uint64) types.SignedOrderV2 {
		order := sessionfixture.CoreOrder(t)
		order.ChainId = "dispatch-test"
		order.UserAddress = f.owner
		order.SessionId = bytes.Clone(f.sessionID)
		order.OrderSequence = seq
		order.EarliestSubmitHeight = esh
		order.SessionAnchorHeight = esh
		order.GenerationParams.MaxOutputTokens = maxTokens
		order.PriceBid = shared.NewAmount(4_000_000) // 4 atomic units per token
		order.TxFeeReserve = shared.NewAmount(0)
		order.AssignmentPriorityFee = shared.NewAmount(0)
		order.MaxFee = shared.NewAmount(maxFee)
		order.BuilderSetId = "dispatch-test-set"
		order.BuilderSetHash = bytes32(0x44)
		sessParams, err := f.keeper.ParamsForSession(f.ctx, f.sessionID)
		require.NoError(t, err)
		expiry, _ := shared.CheckedHeightAddV1(esh, sessParams.Dispatch.MaxOrderLifetimeBlocks)
		order.OrderExpireHeight = expiry
		return signDispatchOrder(t, order, f.delegateKey)
	}

	buildReceipt := func(taskID []byte, generatedTokens uint64) types.InferReceiptV3 {
		taskKey := types.NewTaskKey(taskID)
		core, err := f.keeper.TaskCore.Get(f.ctx, taskKey)
		require.NoError(t, err)
		assignment, err := f.keeper.ReadTaskAssignment(f.ctx, taskKey)
		require.NoError(t, err)
		rc := types.InferReceiptV3{
			SchemaVersion:             types.InferReceiptSchemaVersionV3,
			ChainId:                   "dispatch-test",
			TaskId:                    append([]byte(nil), taskID...),
			TaskHash:                  append([]byte(nil), core.AcceptedTaskHash...),
			WorkerOperatorAddress:     f.worker,
			ServiceAuthorizationNonce: 1,
			GenerationParamsDigest:    append([]byte(nil), assignment.GenerationParamsDigest...),
			OutputHash:                bytes32(0x73),
			OutputSizeBytes:           64,
			RequiredEvidenceCommitments: []types.EvidenceCommitmentV1{
				{
					EvidenceKind:       shared.EvidenceKind_EVIDENCE_KIND_WORKER_VALUE_OPENING,
					EvidenceHashOrRoot: bytes32(0x74),
					EncodedSizeBytes:   100,
				},
				{
					EvidenceKind:       shared.EvidenceKind_EVIDENCE_KIND_WORKER_TOKEN_OPENING,
					EvidenceHashOrRoot: bytes32(0x75),
					EncodedSizeBytes:   8 + 4*(10+generatedTokens),
				},
			},
			ExpiryHeight:             500,
			GeneratedTokenCount:      generatedTokens,
			OutputLeafCount:          2,
			OutputKeyCommitment:      make([]byte, 32),
			WorkerTokenKeyCommitment: make([]byte, 32),
			WorkerValueKeyCommitment: make([]byte, 32),
			CiphertextOutputRoot:     make([]byte, 32),
			DispatchTicketHash:       append([]byte(nil), assignment.DispatchTicketHash...),
			ServiceSignature:         bytes.Repeat([]byte{0xab}, 64),
		}
		return rc
	}

	runBlock := func(h uint64) {
		f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(h)))
		realHub.beacons[h] = hubtypes.BeaconState{
			Height:                   h,
			RandomnessHex:            fmt.Sprintf("%064x", h),
			SourceTag:                hubtypes.BeaconSourceProposerVRFV1,
			ProposerConsensusAddress: fmt.Sprintf("trueopenvalcons1proposer%03d", h%5),
			Verified:                 true,
		}
		require.NoError(t, f.keeper.BeginBlocker(f.ctx))
		require.NoError(t, f.keeper.EndBlocker(f.ctx))
	}

	// Order A signed at height 122 BEFORE withdrawal request (MaxFee = 400).
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(122))
	orderA := makeOrder(0, 122, 50, 400)
	entryA := f.entry(t, orderA, f.hub.builders[0])

	// At height 123 user requests withdrawal of 800 (effective at 123 + 100 = 223).
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(123))
	pendingStream := requestTestWithdrawal(t, f, false, 800)
	require.Equal(t, uint64(223), pendingStream.PendingWithdrawEffectiveHeight)

	// Order B signed at height 124 (H_req + 1, inside the 1-block withdrawal propagation race, MaxFee = 350).
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(124))
	orderB := makeOrder(1, 124, 40, 350)
	entryB := f.entry(t, orderB, f.hub.builders[0])

	// At height 126 BOTH Order A and Order B are admitted through real MsgRecordDispatch.
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(126))
	// The merged C3 admission: a reference Verifier covers the class and the
	// Worker declares it.
	authority, err := f.keeper.addressCodec.BytesToString(f.keeper.authority)
	require.NoError(t, err)
	_, err = msgSrv.SetReferenceVerifiers(f.ctx, &types.MsgSetReferenceVerifiers{Authority: authority, Entries: []types.ReferenceVerifierEntry{{
		OperatorAddress: v1TestAddress(0xe7), Active: true, ModelIds: [][]byte{modelID}, EnvClassIds: []string{tc601EnvClass},
	}}})
	require.NoError(t, err)
	_, err = msgSrv.DeclareOperatorEnvClass(f.ctx, &types.MsgDeclareOperatorEnvClass{OperatorAddress: f.worker, EnvClassId: tc601EnvClass, ModelId: modelID})
	require.NoError(t, err)
	recResp, err := msgSrv.RecordDispatch(f.ctx, &types.MsgRecordDispatch{
		SubmitterAddress: f.hub.builders[0],
		Entries:          []*types.DispatchRecordEntryV1{dispatchEntryItem(entryA), dispatchEntryItem(entryB)},
	})
	require.NoError(t, err)
	require.Len(t, recResp.Results, 2)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, recResp.Results[0].Status)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, recResp.Results[1].Status)

	taskIDA := entryA.Record.TaskId
	taskIDB := entryB.Record.TaskId
	budgetA, err := f.keeper.TaskBudget.Get(f.ctx, types.NewTaskKey(taskIDA))
	require.NoError(t, err)
	budgetB, err := f.keeper.TaskBudget.Get(f.ctx, types.NewTaskKey(taskIDB))
	require.NoError(t, err)
	reservedA, err := shared.ParseAmount(budgetA.OriginalReservedAmount)
	require.NoError(t, err)
	reservedB, err := shared.ParseAmount(budgetB.OriginalReservedAmount)
	require.NoError(t, err)

	streamMid, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(1_000), streamMid.Balance)
	require.Equal(t, shared.NewAmount(reservedA+reservedB), streamMid.FrozenTotal)
	require.Equal(t, uint32(2), streamMid.OpenPendingCount)

	// At height 130 Order A submits a real VERIFIED receipt (25 tokens * 4 = 100 gross < reservedA)
	// and settles through real EndBlocker V1 draw + ApplyV1AuditConclusion before height 223.
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(130))
	batchRespA, err := msgSrv.BatchSubmitInferReceipts(f.ctx, &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.hub.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt:              buildReceipt(taskIDA, 25),
			BillingStatus:        types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
			AttestedBillingUnits: 25,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, batchRespA.Results[0].Status)

	runBlock(130)
	runBlock(131)
	runBlock(132)
	metaA, err := f.keeper.V1.AuditMeta.Get(f.ctx, types.NewTaskKey(taskIDA))
	require.NoError(t, err)
	require.NotZero(t, metaA.DrawHeight)
	if metaA.Sampled {
		f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(135))
		require.NoError(t, f.keeper.ApplyV1AuditConclusion(f.ctx, taskIDA, V1AuditOutcome{
			Conclusion:    types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS,
			VerifiedUnits: 25,
		}))
	}
	settlementA, err := f.keeper.ReadTaskSettlement(f.ctx, types.NewTaskKey(taskIDA))
	require.NoError(t, err)
	refundA, err := shared.ParseAmount(settlementA.RefundAmount)
	require.NoError(t, err)
	paidA := reservedA - refundA
	require.Positive(t, paidA)

	// At height 222 (1 block before +100 withdrawal maturity), real EndBlocker must NOT withdraw yet.
	runBlock(222)
	require.Equal(t, ownerAfterDeposit, f.bank.balance(f.ctx, ownerAddr))

	// At height 223 (123 + 100 blocks), real EndBlocker executes the matured session withdrawal:
	// payout = min(800, (1000 - paidA) - reservedB), preserving Order B's in-flight reservation!
	runBlock(223)
	streamAfterWithdraw, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(reservedB), streamAfterWithdraw.Balance)
	require.Equal(t, shared.NewAmount(reservedB), streamAfterWithdraw.FrozenTotal)
	require.Equal(t, types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE, streamAfterWithdraw.PendingWithdrawKind)
	require.Equal(t, reservedB, f.bank.balance(f.ctx, escrowAddr)-escrowBeforeSession)

	// At height 230 Order B submits its real VERIFIED receipt (20 tokens * 4 = 80 gross < reservedB)
	// and settles through real EndBlocker V1 draw + conclusion.
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(230))
	batchRespB, err := msgSrv.BatchSubmitInferReceipts(f.ctx, &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.hub.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt:              buildReceipt(taskIDB, 20),
			BillingStatus:        types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
			AttestedBillingUnits: 20,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, batchRespB.Results[0].Status)

	runBlock(230)
	runBlock(231)
	runBlock(232)
	metaB, err := f.keeper.V1.AuditMeta.Get(f.ctx, types.NewTaskKey(taskIDB))
	require.NoError(t, err)
	require.NotZero(t, metaB.DrawHeight)
	if metaB.Sampled {
		f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(235))
		require.NoError(t, f.keeper.ApplyV1AuditConclusion(f.ctx, taskIDB, V1AuditOutcome{
			Conclusion:    types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS,
			VerifiedUnits: 20,
		}))
	}
	settlementB, err := f.keeper.ReadTaskSettlement(f.ctx, types.NewTaskKey(taskIDB))
	require.NoError(t, err)
	refundB, err := shared.ParseAmount(settlementB.RefundAmount)
	require.NoError(t, err)
	paidB := reservedB - refundB
	require.Positive(t, paidB)

	// Verify strict conservation across real bank accounts and StreamState:
	// paid + withdrawn + remaining_balance == 1000, and escrow == remaining_balance.
	finalStream, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	remainingBalance, err := shared.ParseAmount(finalStream.Balance)
	require.NoError(t, err)
	finalFrozen, err := shared.ParseAmount(finalStream.FrozenTotal)
	require.NoError(t, err)
	require.Zero(t, finalFrozen)
	require.Zero(t, finalStream.OpenPendingCount)

	withdrawn := f.bank.balance(f.ctx, ownerAddr) - ownerAfterDeposit
	paid := f.bank.balance(f.ctx, holdAddr) +
		f.bank.balance(f.ctx, poolAddr) +
		f.bank.balance(f.ctx, treasuryAddr) +
		f.bank.balance(f.ctx, rewardsAddr)
	sessionEscrowRemaining := f.bank.balance(f.ctx, escrowAddr) - escrowBeforeSession

	require.Equal(t, paidA+paidB, paid, "bank settlement payouts must match settled task charges")
	require.Equal(t, uint64(1_000)-paidA-reservedB, withdrawn, "withdrawal paid min(800, available)")
	require.Equal(t, reservedB-paidB, remainingBalance)
	require.Equal(t, remainingBalance, sessionEscrowRemaining, "module escrow invariant must hold")
	require.Equal(t, uint64(1_000), paid+withdrawn+remainingBalance, "paid + withdrawn + remaining_balance == 1000")
}

// TestTC602FastAndSlowReceiptBillingCheckN11AndMandatoryDraw verifies C6 §2.1 &
// N-11 across fast and slow channels: field validation, mandatory 100% draw for
// both SUSPECTED_MISMATCH and RULE_UNCOVERED, RULE_UNCOVERED skipping digest
// comparison, SUSPECTED_MISMATCH digest mismatch escalating via
// DIGEST_CLUE_REFER_ARB (never direct HARD_REJECT), and full fund conservation.
func TestTC602FastAndSlowReceiptBillingCheckN11AndMandatoryDraw(t *testing.T) {
	// 1. Negative validation tests on fast channel MsgBatchSubmitInferReceipts.
	t.Run("negative_receipt_billing_validation", func(t *testing.T) {
		f := newV1Fixture(t, false)
		validDigest := f.c6Digest(t, 4)

		for _, tc := range []struct {
			name    string
			entry   types.BatchReceiptEntryV1
			wantErr string
		}{
			{
				name: "VERIFIED with SUSPECTED_MISMATCH",
				entry: types.BatchReceiptEntryV1{
					Receipt: f.receiptMsg(t).Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
					AttestedBillingUnits: anchorOnlyGenerated, AttestedBillingDigest: validDigest,
					BillingAnomalyClass: types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
				},
				wantErr: "UNSPECIFIED",
			},
			{
				name: "VERIFIED with non-zero digest",
				entry: types.BatchReceiptEntryV1{
					Receipt: f.receiptMsg(t).Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
					AttestedBillingUnits: anchorOnlyGenerated, AttestedBillingDigest: validDigest,
				},
				wantErr: "empty or all-zero",
			},
			{
				name: "PENDING with UNSPECIFIED anomaly class",
				entry: types.BatchReceiptEntryV1{
					Receipt: f.receiptMsg(t).Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
					AttestedBillingUnits: 4,
				},
				wantErr: "SUSPECTED_MISMATCH or RULE_UNCOVERED",
			},
			{
				name: "PENDING + SUSPECTED_MISMATCH with empty digest",
				entry: types.BatchReceiptEntryV1{
					Receipt: f.receiptMsg(t).Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
					AttestedBillingUnits: 4,
					BillingAnomalyClass:  types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
				},
				wantErr: "non-zero 32-byte",
			},
			{
				name: "PENDING + RULE_UNCOVERED with non-zero digest (N-11)",
				entry: types.BatchReceiptEntryV1{
					Receipt: f.receiptMsg(t).Receipt, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
					AttestedBillingUnits: 4, AttestedBillingDigest: validDigest,
					BillingAnomalyClass: types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED,
				},
				wantErr: "N-11",
			},
		} {
			// CHAINFIX1: a non-conforming entry is refused alone (REJECTED)
			// rather than failing the batch; the rule itself is unchanged.
			response, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
				SubmitterAddress: f.builders[0], Entries: []types.BatchReceiptEntryV1{tc.entry},
			})
			require.NoError(t, err, tc.name)
			require.Len(t, response.Results, 1)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, response.Results[0].Status, tc.name)
			attest := v1ReceiptAttestation{status: tc.entry.BillingStatus, units: tc.entry.AttestedBillingUnits,
				digest: tc.entry.AttestedBillingDigest, anomalyClass: tc.entry.BillingAnomalyClass}
			require.ErrorContains(t, attest.validate(tc.entry.Receipt.GeneratedTokenCount), tc.wantErr, tc.name)
		}
	})

	// 2. RULE_UNCOVERED on fast channel -> mandatory 100% draw, empty stored digest,
	// N-11 skips digest comparison -> PASS settlement conservation.
	t.Run("rule_uncovered_mandatory_draw_skips_digest_and_settles_pass", func(t *testing.T) {
		f := newV1FixtureUndispatched(t, false)
		f.bank.fund(types.AuditPoolModuleName, 1_000)
		f.total = f.bank.total()
		require.NoError(t, f.keeper.V1.PoolLedger.Set(f.ctx, types.AuditPoolLedgerState{
			BalanceTotal: shared.NewAmount(1_000), ArrearsTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1,
		}))
		// Seed prior receipt above floor so natural random draw rate is only 5% (Tier 3).
		f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
		f.dispatch(t, 5)

		resp, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
			SubmitterAddress: f.builders[0],
			Entries: []types.BatchReceiptEntryV1{{
				Receipt:              f.receiptMsg(t).Receipt,
				BillingStatus:        types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
				AttestedBillingUnits: 8,
				BillingAnomalyClass:  types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED,
			}},
		})
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, resp.Results[0].Status)

		// Even with VRF coin selected OUTSIDE the 5% random tier (wantSampled=false),
		// RULE_UNCOVERED MUST force 100% draw!
		f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
		meta := f.meta(t)
		require.True(t, meta.Sampled)
		require.Equal(t, types.BasisPointsMaximum, meta.AuditRateBps)
		require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING, meta.TriggerKind)
		require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED, meta.BillingAnomalyClass)
		require.Empty(t, meta.AttestedBillingDigest)

		// Verifier evaluates RULE_UNCOVERED: skips digest comparison completely (N-11).
		verdict, err := types.EvaluateV1VerifierBillingCheck(meta.BillingAnomalyClass, meta.AttestedBillingDigest, true, bytes.Repeat([]byte{0xff}, 32))
		require.NoError(t, err)
		require.Equal(t, types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, verdict)

		require.NoError(t, f.conclude(t, 50, V1AuditOutcome{
			Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, VerifiedUnits: 9, Fees: f.seatFees(),
		}))
		require.Equal(t, uint64(9), f.meta(t).SettledUnits)
		f.requireConserved(t)
	})

	// 3. SUSPECTED_MISMATCH on slow channel -> mandatory draw -> N-11 Case A (honest normalization boundary -> PASS)
	// and Case B (miner dual-signed output fraud -> HARD_REJECT), both escalating via DIGEST_CLUE_REFER_ARB (3).
	for _, fraud := range []bool{false, true} {
		name := "suspected_mismatch_clue_honest_pass"
		if fraud {
			name = "suspected_mismatch_clue_dual_sign_hard_reject"
		}
		t.Run(name, func(t *testing.T) {
			f := newV1FixtureUndispatched(t, false)
			f.bank.fund(types.AuditPoolModuleName, 1_000)
			f.total = f.bank.total()
			require.NoError(t, f.keeper.V1.PoolLedger.Set(f.ctx, types.AuditPoolLedgerState{
				BalanceTotal: shared.NewAmount(1_000), ArrearsTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1,
			}))
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			f.dispatch(t, 5)

			// Worker self-submits on slow channel at height 10; Builder attests at height 15 with SUSPECTED_MISMATCH.
			f.slowReceipt(t, 10)
			onChainDigest := f.c6Digest(t, 3)
			attResp, err := f.server.AttestSlowReceipts(f.at(15), &types.MsgAttestSlowReceipts{
				SubmitterAddress: f.builders[0],
				Items: []types.SlowReceiptAttestationV1{{
					TaskId:                f.taskID,
					BillingStatus:         types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
					AttestedBillingUnits:  3,
					AttestedBillingDigest: onChainDigest,
					BillingAnomalyClass:   types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
				}},
			})
			require.NoError(t, err)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, attResp.Results[0].Status)

			f.drawWith(t, 15, types.RecommendedTier3AuditRateBps, false)
			meta := f.meta(t)
			require.True(t, meta.Sampled)
			require.Equal(t, onChainDigest, meta.AttestedBillingDigest)
			require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, meta.BillingAnomalyClass)

			// All 3 panel Verifiers see a self-consistent C4 bundle whose canonical digest differs from onChainDigest.
			recomputed := f.c6Digest(t, 10)
			v1, err := types.EvaluateV1VerifierBillingCheck(meta.BillingAnomalyClass, meta.AttestedBillingDigest, true, recomputed)
			require.NoError(t, err)
			require.Equal(t, types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB, v1)

			// Panel aggregation MUST escalate to reference arbitration, never direct HARD_REJECT!
			_, referArb, err := types.AggregateV1PanelBillingVerdicts([]types.BillingCheckVerdictV1{v1, v1, v1})
			require.NoError(t, err)
			require.True(t, referArb)

			if !fraud {
				// Reference group confirms honest normalization edge -> PASS, 0 wrong votes!
				require.False(t, types.IsV1BillingVerdictWrongVote(v1, types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED))
				require.NoError(t, f.conclude(t, 60, V1AuditOutcome{
					Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, VerifiedUnits: anchorOnlyGenerated, Fees: f.seatFees(),
				}))
				require.Equal(t, anchorOnlyGenerated, f.meta(t).SettledUnits)
			} else {
				// Reference group confirms dual-signed output equivocation -> HARD_REJECT, user refunded 100%, 0 wrong votes for clue voters!
				require.False(t, types.IsV1BillingVerdictWrongVote(v1, types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_MISMATCH))
				require.NoError(t, f.conclude(t, 60, V1AuditOutcome{
					Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, Fees: f.seatFees(),
				}))
				require.Zero(t, f.meta(t).SettledUnits)
				bal, frozen := f.sessionBalance(t)
				require.Equal(t, v1Reserved, bal, "100% of user reservation refunded on HARD_REJECT")
				require.Zero(t, frozen)
			}
			f.requireConserved(t)
		})
	}
}

// TestTC6LateCheckedAttestationOnExpiredSlowPendingTaskGenesisRoundTrip verifies
// round-1 issue 3 under ruling 5 of round 2: when a slow-channel receipt
// expires into BILLING_CHECK_STATUS_V1_PENDING and later receives a valid late
// VERIFIED (CHECKED, class 0) MsgAttestSlowReceipts, the Task Builder's figure
// is recorded but BillingStatus stays PENDING (C6 design section 4), settlement
// respects min(receipt, builder_attested), and Genesis Export ->
// ValidateV1Genesis -> Import -> Export round-trip succeeds cleanly.
func TestTC6LateCheckedAttestationOnExpiredSlowPendingTaskGenesisRoundTrip(t *testing.T) {
	t.Run("late_checked_releases_billing_hold_and_roundtrips_genesis", func(t *testing.T) {
		f := newV1FixtureUndispatched(t, false)
		f.bank.fund(types.AuditPoolModuleName, 2_000)
		f.total = f.bank.total()
		require.NoError(t, f.keeper.V1.PoolLedger.Set(f.ctx, types.AuditPoolLedgerState{
			BalanceTotal: shared.NewAmount(2_000), ArrearsTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1,
		}))

		// Drive slow receipt to window expiry (status == PENDING, !HasBuilderAttestation)
		// -> mandatory draw -> UNVERIFIED_TIMEOUT -> SettlementHeldForBilling.
		heldHeight := f.heldTask(t)
		metaBefore := f.meta(t)
		require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, metaBefore.BillingStatus)
		require.False(t, metaBefore.HasBuilderAttestation)
		require.True(t, metaBefore.SettlementHeldForBilling)

		// Late valid VERIFIED (class 0, empty digest) attestation arrives via MsgAttestSlowReceipts.
		attResp, err := f.server.AttestSlowReceipts(f.at(int64(heldHeight+10)), &types.MsgAttestSlowReceipts{
			SubmitterAddress: f.builders[0],
			Items: []types.SlowReceiptAttestationV1{{
				TaskId:               f.taskID,
				BillingStatus:        types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
				AttestedBillingUnits: anchorOnlyGenerated,
				BillingAnomalyClass:  types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED,
			}},
		})
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, attResp.Results[0].Status)

		metaAfter := f.meta(t)
		require.True(t, metaAfter.HasBuilderAttestation)
		require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, metaAfter.BillingStatus,
			"a late VERIFIED check leaves the expired slow receipt billing-pending (ruling 5)")
		require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, metaAfter.BillingAnomalyClass)
		require.Empty(t, metaAfter.AttestedBillingDigest)
		require.False(t, metaAfter.SettlementHeldForBilling)
		require.Equal(t, min(anchorOnlyGenerated, metaAfter.AttestedBillingUnits), metaAfter.SettledUnits)
		f.requireConserved(t)

		// Export genesis -> ValidateV1Genesis -> Import into fresh wired Keeper -> Re-export byte-for-byte parity.
		exported1 := types.GenesisState{Params: f.v1Params}
		require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported1))
		require.NoError(t, types.ValidateV1Genesis(exported1))
		raw1, err := exported1.Marshal()
		require.NoError(t, err)

		poolBal := f.bank.module(types.AuditPoolModuleName)
		fresh := newAnchorOnlyFixture(t, 1_000_000, false)
		freshBank := newV1TestBank()
		freshBank.fund(types.AuditPoolModuleName, poolBal)
		fresh.keeper.bankKeeper = freshBank
		fresh.keeper.hubKeeper = f.hub
		requireV1Wired(t, fresh.keeper)
		require.NoError(t, fresh.keeper.Params.Set(fresh.ctx, exported1.Params))
		require.NoError(t, fresh.keeper.initV1Genesis(fresh.ctx, exported1))

		exported2 := types.GenesisState{Params: exported1.Params}
		require.NoError(t, fresh.keeper.exportV1Genesis(fresh.ctx, &exported2))
		require.NoError(t, types.ValidateV1Genesis(exported2))
		raw2, err := exported2.Marshal()
		require.NoError(t, err)
		require.Equal(t, raw1, raw2)
	})

	t.Run("late_checked_before_audit_conclusion_stays_pending_and_settles_min_on_timeout", func(t *testing.T) {
		f := newV1FixtureUndispatched(t, false)
		f.bank.fund(types.AuditPoolModuleName, 2_000)
		f.total = f.bank.total()
		require.NoError(t, f.keeper.V1.PoolLedger.Set(f.ctx, types.AuditPoolLedgerState{
			BalanceTotal: shared.NewAmount(2_000), ArrearsTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1,
		}))

		drawn := f.sampleFor(t, v1TriggerBillingSlow)
		require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, f.meta(t).BillingStatus)

		// Late VERIFIED check arrives while audit is still open (before conclusion).
		attResp, err := f.server.AttestSlowReceipts(f.at(int64(drawn+5)), &types.MsgAttestSlowReceipts{
			SubmitterAddress: f.builders[0],
			Items: []types.SlowReceiptAttestationV1{{
				TaskId:               f.taskID,
				BillingStatus:        types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
				AttestedBillingUnits: anchorOnlyGenerated,
			}},
		})
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, attResp.Results[0].Status)
		require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, f.meta(t).BillingStatus)
		require.True(t, f.meta(t).HasBuilderAttestation)

		// Genesis validation passes while open!
		openGen := types.GenesisState{Params: f.v1Params}
		require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &openGen))
		require.NoError(t, types.ValidateV1Genesis(openGen))

		// Subsequent UNVERIFIED_TIMEOUT settles immediately at min(receipt, builder_attested) without holding.
		require.NoError(t, f.conclude(t, drawn+40, V1AuditOutcome{
			Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT,
			Fees:       f.seatFees(),
		}))
		metaDone := f.meta(t)
		require.False(t, metaDone.SettlementHeldForBilling)
		require.Equal(t, anchorOnlyGenerated, metaDone.SettledUnits)
		f.requireConserved(t)

		doneGen := types.GenesisState{Params: f.v1Params}
		require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &doneGen))
		require.NoError(t, types.ValidateV1Genesis(doneGen))
	})
}

// TestTC6TaskBillingAttestationQueryExcludesDrawTriggerReason verifies Issue 11:
// the read-only TaskBillingAttestation query returns public billing attestation
// fields for SUSPECTED_MISMATCH, RULE_UNCOVERED, and VERIFIED (including audio
// millisecond units), returns NotFound / InvalidArgument appropriately, and
// strictly excludes any draw trigger reason (trigger_kind / ops_force_audit).
func TestTC6TaskBillingAttestationQueryExcludesDrawTriggerReason(t *testing.T) {
	// 1. Structural check: QueryTaskBillingAttestationResponse carries only tags 1..6
	// and never exposes trigger_kind, ops_force_audit, sampled, or audit_rate_bps.
	rt := reflect.TypeOf(types.QueryTaskBillingAttestationResponse{})
	for i := 0; i < rt.NumField(); i++ {
		lower := strings.ToLower(rt.Field(i).Name)
		if strings.HasPrefix(lower, "xxx_") {
			continue
		}
		require.NotContains(t, lower, "trigger", "query response must never expose draw trigger reason (R3-N3)")
		require.NotContains(t, lower, "opsforce", "query response must never expose ops_force_audit (R3-N3)")
		require.NotContains(t, lower, "sampled", "query response must never expose draw selection fields")
	}

	// 2. InvalidArgument on nil / bad task_id; NotFound on unknown task and dispatched-without-receipt task.
	f := newV1FixtureUndispatched(t, false)
	qSrv := NewQueryServerImpl(f.keeper)

	_, err := qSrv.TaskBillingAttestation(f.ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = qSrv.TaskBillingAttestation(f.ctx, &types.QueryTaskBillingAttestationRequest{TaskId: []byte{0x01, 0x02}})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = qSrv.TaskBillingAttestation(f.ctx, &types.QueryTaskBillingAttestationRequest{TaskId: bytes32(0xfe)})
	require.Equal(t, codes.NotFound, status.Code(err))

	f.dispatch(t, 5)
	_, err = qSrv.TaskBillingAttestation(f.ctx, &types.QueryTaskBillingAttestationRequest{TaskId: f.taskID})
	require.Equal(t, codes.NotFound, status.Code(err), "task without an accepted V1 receipt returns NotFound")

	// 3. Found task with PENDING + SUSPECTED_MISMATCH.
	mismatchDigest := f.c6Digest(t, 4)
	resp, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt:               f.receiptMsg(t).Receipt,
			OpsForceAudit:         true,
			BillingStatus:         types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
			AttestedBillingUnits:  4,
			AttestedBillingDigest: mismatchDigest,
			BillingAnomalyClass:   types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, resp.Results[0].Status)

	gotMismatch, err := qSrv.TaskBillingAttestation(f.ctx, &types.QueryTaskBillingAttestationRequest{TaskId: f.taskID})
	require.NoError(t, err)
	require.Equal(t, f.taskID, gotMismatch.TaskId)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, gotMismatch.BillingCheckStatus)
	require.True(t, gotMismatch.HasBuilderBillingAttestation)
	require.Equal(t, uint64(4), gotMismatch.BuilderAttestedBillingUnits)
	require.Equal(t, mismatchDigest, gotMismatch.AttestedBillingDigest)
	require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH, gotMismatch.BillingAnomalyClass)

	// 4. Found task with PENDING + RULE_UNCOVERED.
	fUncovered := newV1Fixture(t, false)
	qUncovered := NewQueryServerImpl(fUncovered.keeper)
	respU, err := fUncovered.server.BatchSubmitInferReceipts(fUncovered.at(10), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: fUncovered.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt:              fUncovered.receiptMsg(t).Receipt,
			BillingStatus:        types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
			AttestedBillingUnits: 7,
			BillingAnomalyClass:  types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, respU.Results[0].Status)

	gotUncovered, err := qUncovered.TaskBillingAttestation(fUncovered.ctx, &types.QueryTaskBillingAttestationRequest{TaskId: fUncovered.taskID})
	require.NoError(t, err)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, gotUncovered.BillingCheckStatus)
	require.True(t, gotUncovered.HasBuilderBillingAttestation)
	require.Equal(t, uint64(7), gotUncovered.BuilderAttestedBillingUnits)
	require.Empty(t, gotUncovered.AttestedBillingDigest)
	require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED, gotUncovered.BillingAnomalyClass)

	// 5. Found task with VERIFIED (CHECKED) using audio duration in milliseconds (600 ms <= MaxOutputTokens 640).
	fChecked := newV1Fixture(t, false)
	qChecked := NewQueryServerImpl(fChecked.keeper)
	audioReceipt := fChecked.receiptMsg(t).Receipt
	const audioDurationMs = uint64(600)
	audioReceipt.GeneratedTokenCount = audioDurationMs
	audioReceipt.RequiredEvidenceCommitments[1].EncodedSizeBytes = 8 + 4*(anchorOnlyPrompt+audioDurationMs)
	respC, err := fChecked.server.BatchSubmitInferReceipts(fChecked.at(10), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: fChecked.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt:              audioReceipt,
			BillingStatus:        types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
			AttestedBillingUnits: audioDurationMs,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, respC.Results[0].Status)

	gotChecked, err := qChecked.TaskBillingAttestation(fChecked.ctx, &types.QueryTaskBillingAttestationRequest{TaskId: fChecked.taskID})
	require.NoError(t, err)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, gotChecked.BillingCheckStatus)
	require.True(t, gotChecked.HasBuilderBillingAttestation)
	require.Equal(t, audioDurationMs, gotChecked.BuilderAttestedBillingUnits)
	require.Empty(t, gotChecked.AttestedBillingDigest)
	require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, gotChecked.BillingAnomalyClass)
}

// TestTC6BaselineParityWhenV1ProtocolDisabled verifies that when
// v1_protocol_enabled == false, default parameters and pre-V1 behavior stay
// untouched, V1 C6 receipt messages are refused, zero V1 store rows are
// written, and C1's production check forbidding V1 activation without wired
// C2/C3 hooks (ErrV1AuditNotWired) remains strictly enforced.
func TestTC6BaselineParityWhenV1ProtocolDisabled(t *testing.T) {
	// 1. C1 production check: switching V1 on without MarkV1AuditWired is refused.
	unwired := initInternalFixture(t)
	authority, err := unwired.keeper.addressCodec.BytesToString(unwired.keeper.authority)
	require.NoError(t, err)
	v1On := types.DefaultTaskParams().WithV1Recommended(2)
	_, err = NewMsgServerImpl(unwired.keeper).UpdateTaskParams(unwired.ctx, &types.MsgUpdateTaskParams{
		Params: v1On, Authority: authority,
	})
	require.ErrorContains(t, err, types.ErrV1AuditNotWired.Error())
	require.ErrorIs(t, unwired.keeper.initV1Genesis(unwired.ctx, types.GenesisState{Params: v1On}), types.ErrV1AuditNotWired)

	// 2. With v1_protocol_enabled == false, zero V1 rows are written and C6 messages are rejected.
	f := newAnchorOnlyFixture(t, 1_000_000, true)
	f.keeper.hubKeeper = v1HubStub{
		anchorOnlyHubStub: f.keeper.hubKeeper.(anchorOnlyHubStub),
		st:                &v1HubState{builders: f.builders, earnings: map[string]uint64{}},
		bank:              newV1TestBank(),
	}
	f.server = msgServer{k: f.keeper}
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	require.False(t, params.Verification.V1ProtocolEnabled)
	require.Zero(t, params.Verification.AudioDurationHeaderToleranceBps)

	digest := bytes.Repeat([]byte{0x42}, 32)
	batchResp, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt:               f.receiptMsg(t).Receipt,
			BillingStatus:         types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
			AttestedBillingUnits:  4,
			AttestedBillingDigest: digest,
			BillingAnomalyClass:   types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, batchResp.Results[0].Status)
	slowResp, err := f.server.AttestSlowReceipts(f.at(10), &types.MsgAttestSlowReceipts{
		SubmitterAddress: f.builders[0],
		Items: []types.SlowReceiptAttestationV1{{
			TaskId:                f.taskID,
			BillingStatus:         types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
			AttestedBillingUnits:  4,
			AttestedBillingDigest: digest,
			BillingAnomalyClass:   types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, slowResp.Results[0].Status)
	require.Zero(t, v1CountRows(t, f.ctx, f.keeper))

	// Pre-V1 SubmitInferReceipt path works identically to baseline.
	window := f.submitReceipt(t)
	require.NotZero(t, window.AssignmentDeadlineHeight)
	require.Zero(t, v1CountRows(t, f.ctx, f.keeper))
}

// TestTC6GenesisExportImportRoundTrip verifies deterministic GenesisState
// export -> validate -> import -> export byte-for-byte parity for all C6 fields
// (AudioDurationHeaderToleranceBps, AttestedBillingDigest at tag 39,
// BillingAnomalyClass at tag 40), plus negative validation of malformed C6
// genesis rows.
func TestTC6GenesisExportImportRoundTrip(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.bank.fund(types.AuditPoolModuleName, 5_000)
	require.NoError(t, f.keeper.V1.PoolLedger.Set(f.ctx, types.AuditPoolLedgerState{
		BalanceTotal: shared.NewAmount(5_000), ArrearsTotal: shared.NewAmount(0), NextSeq: 1, HeadSeq: 1,
	}))

	// Dispatch & submit fast receipt with SUSPECTED_MISMATCH + canonical TRUEOPEN_BILLING_ATTEST_V2 digest.
	f.dispatch(t, 5)
	digest := f.c6Digest(t, 6)
	resp, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0],
		Entries: []types.BatchReceiptEntryV1{{
			Receipt:               f.receiptMsg(t).Receipt,
			BillingStatus:         types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
			AttestedBillingUnits:  6,
			AttestedBillingDigest: digest,
			BillingAnomalyClass:   types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, resp.Results[0].Status)

	// Add a second TaskAuditMetaState row representing RULE_UNCOVERED (drawn).
	task2 := bytes32(0x88)
	require.NoError(t, f.keeper.V1.AuditMeta.Set(f.ctx, types.NewTaskKey(task2), types.TaskAuditMetaState{
		TaskId:                task2,
		DispatchPeriod:        0,
		DispatchSeq:           2,
		RecordHeight:          6,
		ReceiptHeight:         11,
		AnchorHeight:          11,
		DrawHeight:            14,
		Sampled:               true,
		AuditRateBps:          types.BasisPointsMaximum,
		TriggerKind:           types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING,
		DrawSeed:              bytes32(0x99),
		ReceiptGrossAmount:    shared.NewAmount(200),
		FenwickRevenue:        shared.NewAmount(0),
		BillingStatus:         types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING,
		HasBuilderAttestation: true,
		AttestedBillingUnits:  8,
		BillingAnomalyClass:   types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED,
		Worker:                f.worker,
		AttestingBuilder:      f.builders[0],
	}))

	exported1 := types.GenesisState{Params: f.v1Params}
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported1))
	require.NoError(t, types.ValidateV1Genesis(exported1))
	require.Equal(t, uint32(200), exported1.Params.Verification.AudioDurationHeaderToleranceBps)

	raw1, err := exported1.Marshal()
	require.NoError(t, err)

	// Import into a fresh wired Keeper and re-export.
	fresh := newAnchorOnlyFixture(t, 1_000_000, false)
	freshBank := newV1TestBank()
	freshBank.fund(types.AuditPoolModuleName, 5_000)
	fresh.keeper.bankKeeper = freshBank
	fresh.keeper.hubKeeper = f.hub
	requireV1Wired(t, fresh.keeper)
	require.NoError(t, fresh.keeper.Params.Set(fresh.ctx, exported1.Params))
	require.NoError(t, fresh.keeper.initV1Genesis(fresh.ctx, exported1))

	gotParams, err := fresh.keeper.Params.Get(fresh.ctx)
	require.NoError(t, err)
	exported2 := types.GenesisState{Params: gotParams}
	require.NoError(t, fresh.keeper.exportV1Genesis(fresh.ctx, &exported2))
	raw2, err := exported2.Marshal()
	require.NoError(t, err)
	require.Equal(t, raw1, raw2, "Genesis Export -> Import -> Export must be byte-for-byte identical")

	// Negative genesis validation checks for C6 invariants.
	bad := exported1
	bad.TaskAuditMetas = append([]types.TaskAuditMetaState(nil), exported1.TaskAuditMetas...)
	for i := range bad.TaskAuditMetas {
		if bad.TaskAuditMetas[i].BillingAnomalyClass == types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_RULE_UNCOVERED {
			bad.TaskAuditMetas[i].AttestedBillingDigest = digest
		}
	}
	require.ErrorContains(t, types.ValidateV1Genesis(bad), "N-11")
}
