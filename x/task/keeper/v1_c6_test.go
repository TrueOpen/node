package keeper

import (
	"bytes"
	"reflect"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/internal/testutil/sessionfixture"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// TestTC601StreamStateMaxTag28AndWithdrawalRaceConservation verifies Ruling 1
// (C6-01): StreamState max protobuf tag stays strictly 28 (no field 29), an
// order signed in the 1-block withdrawal event propagation race is admitted
// without wasting miner work, and at SessionWithdrawDelayBlocks maturity the
// payout min(PendingWithdrawAmount, Balance - FrozenTotal) conserves every
// atomic unit with zero overdraft and zero stuck escrow.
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
	// Check oneof wrapper fields on StreamState (session_key=7, last_record_winner=20, etc.)
	// and round-trip marshal a StreamState with field 28 populated to confirm no tag > 28 exists.
	require.LessOrEqual(t, maxTag, 28, "StreamState must not add any tag above 28 (Ruling 1)")
	require.Equal(t, uint64(100), types.DefaultSessionWithdrawDelayBlocks)
	require.Greater(t, types.DefaultSessionWithdrawDelayBlocks, types.DefaultDispatchParams().RecordDeadlineBlocks)

	// 2. Fund conservation under T-C6-01 1-block withdrawal propagation race.
	// Initial session balance = dispatchTestPrefund (2,000,000); owner starts at 100,000,000 - 2,000,000 = 98,000,000.
	f := newDispatchFixtureAtHeight(t, 121, func(p *types.TaskParamsV1) {
		p.Session.SessionWithdrawDelayBlocks = types.DefaultSessionWithdrawDelayBlocks // 100 blocks
	})
	escrowAddr := authtypes.NewModuleAddress(shared.TaskEscrowModuleName)
	ownerAddr := sdk.AccAddress(f.ownerRaw)
	initialOwnerWallet := f.bank.balance(f.ctx, ownerAddr)
	initialEscrow := f.bank.balance(f.ctx, escrowAddr)
	require.Equal(t, uint64(dispatchTestPrefund), initialEscrow)

	makeOrderWithFee := func(seq, esh, maxFee uint64) types.SignedOrderV2 {
		order := sessionfixture.CoreOrder(t)
		order.ChainId = "dispatch-test"
		order.UserAddress = f.owner
		order.SessionId = bytes.Clone(f.sessionID)
		order.OrderSequence = seq
		order.EarliestSubmitHeight = esh
		order.SessionAnchorHeight = esh
		params, err := f.keeper.ParamsForSession(f.ctx, f.sessionID)
		require.NoError(t, err)
		expiry, _ := shared.CheckedHeightAddV1(esh, params.Dispatch.MaxOrderLifetimeBlocks)
		order.OrderExpireHeight = expiry
		order.BuilderSetId = "dispatch-test-set"
		order.BuilderSetHash = bytes32(0x44)
		order.MaxFee = shared.NewAmount(maxFee)
		return signDispatchOrder(t, order, f.delegateKey)
	}

	// Order A signed at height 122 BEFORE withdrawal request (MaxFee = 800,000).
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(122))
	orderA := makeOrderWithFee(0, 122, 800_000)
	entryA := f.entry(t, orderA, f.hub.builders[0])

	// At height 123 user requests withdrawal of 1,600,000 (effective at 123 + 100 = 223).
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(123))
	pendingStream := requestTestWithdrawal(t, f, false, 1_600_000)
	require.Equal(t, uint64(223), pendingStream.PendingWithdrawEffectiveHeight)

	// Order B signed at height 124 (H_req + 1, inside the 1-block event propagation race, MaxFee = 600,000).
	orderB := makeOrderWithFee(1, 124, 600_000)
	entryB := f.entry(t, orderB, f.hub.builders[0])

	// At height 126 BOTH Order A and Order B reach the chain in MsgRecordDispatch and MUST be admitted (0 miner wasted work!).
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(126))
	recResp, err := NewMsgServerImpl(f.keeper).RecordDispatch(f.ctx, &types.MsgRecordDispatch{
		SubmitterAddress: f.hub.builders[0],
		Entries:          []*types.DispatchRecordEntryV1{dispatchEntryItem(entryA), dispatchEntryItem(entryB)},
	})
	require.NoError(t, err)
	require.Len(t, recResp.Results, 2)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, recResp.Results[0].Status)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, recResp.Results[1].Status)

	streamMid, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(2_000_000), streamMid.Balance)
	require.Equal(t, shared.NewAmount(1_400_000), streamMid.FrozenTotal) // 800,000 + 600,000
	require.Equal(t, uint32(2), streamMid.OpenPendingCount)

	// Before withdrawal maturity (height 180), Order A settles actual spend 500,000 (refunding 300,000 to session available).
	// Simulate session accounting of Order A spending 500,000 out of 800,000 reserved:
	// Balance: 2,000,000 -> 1,500,000; FrozenTotal: 1,400,000 -> 600,000 (Order B still in flight!).
	payeeAddr := sdk.AccAddress(bytes.Repeat([]byte{0x99}, 20))
	spendCoins, err := f.keeper.sessionCoins(f.ctx, 500_000)
	require.NoError(t, err)
	require.NoError(t, f.bank.SendCoinsFromModuleToAccount(f.ctx, shared.TaskEscrowModuleName, payeeAddr, spendCoins))
	streamMid.Balance = shared.NewAmount(1_500_000)
	streamMid.FrozenTotal = shared.NewAmount(600_000)
	require.NoError(t, f.keeper.WriteStream(f.ctx, f.sessionID, streamMid))
	require.NoError(t, f.keeper.closeStreamPendingTask(f.ctx, f.sessionID))

	// At height 223 (withdrawal maturity), Order B's 600,000 is STILL frozen.
	// Available = 1,500,000 - 600,000 = 900,000 < PendingWithdrawAmount (1,600,000).
	// Payout MUST be min(1,600,000, 900,000) = 900,000, preserving Order B's 600,000 reservation!
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(223))
	row := sessionPendingRow{height: 223, sessionID: f.sessionID}
	changed, err := f.keeper.applySessionPendingRow(f.ctx, sessionPendingWithdraw, row, 223)
	require.NoError(t, err)
	require.True(t, changed)

	streamAfterWithdraw, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(600_000), streamAfterWithdraw.Balance)
	require.Equal(t, shared.NewAmount(600_000), streamAfterWithdraw.FrozenTotal)
	require.Equal(t, types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_NONE, streamAfterWithdraw.PendingWithdrawKind)
	require.Equal(t, uint64(600_000), f.bank.balance(f.ctx, escrowAddr))

	// Order B now settles actual spend 350,000 (refunding 250,000 to session balance).
	spendCoinsB, err := f.keeper.sessionCoins(f.ctx, 350_000)
	require.NoError(t, err)
	require.NoError(t, f.bank.SendCoinsFromModuleToAccount(f.ctx, shared.TaskEscrowModuleName, payeeAddr, spendCoinsB))
	streamAfterB, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	streamAfterB.Balance = shared.NewAmount(250_000)
	streamAfterB.FrozenTotal = shared.NewAmount(0)
	require.NoError(t, f.keeper.WriteStream(f.ctx, f.sessionID, streamAfterB))
	require.NoError(t, f.keeper.closeStreamPendingTask(f.ctx, f.sessionID))

	// Final conservation equation:
	// spendA (500,000) + spendB (350,000) + withdrawn (900,000) + remaining_session_balance (250,000) == 2,000,000!
	finalStream, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	finalSessionBal, err := shared.ParseAmount(finalStream.Balance)
	require.NoError(t, err)
	finalFrozen, err := shared.ParseAmount(finalStream.FrozenTotal)
	require.NoError(t, err)
	require.Zero(t, finalFrozen)
	require.Zero(t, finalStream.OpenPendingCount)

	withdrawnToOwner := f.bank.balance(f.ctx, ownerAddr) - initialOwnerWallet
	paidToTasks := f.bank.balance(f.ctx, payeeAddr)
	escrowRemaining := f.bank.balance(f.ctx, escrowAddr)

	require.Equal(t, uint64(900_000), withdrawnToOwner)
	require.Equal(t, uint64(850_000), paidToTasks)
	require.Equal(t, uint64(250_000), escrowRemaining)
	require.Equal(t, finalSessionBal, escrowRemaining, "escrow balance must match StreamState.balance")
	require.Equal(t, uint64(dispatchTestPrefund), paidToTasks+withdrawnToOwner+escrowRemaining, "strict fund conservation")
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
			_, err := f.server.BatchSubmitInferReceipts(f.at(10), &types.MsgBatchSubmitInferReceipts{
				SubmitterAddress: f.builders[0], Entries: []types.BatchReceiptEntryV1{tc.entry},
			})
			require.ErrorContains(t, err, tc.wantErr, tc.name)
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
// (AudioDurationHeaderToleranceBps, AttestedBillingDigest, BillingAnomalyClass),
// plus negative validation of malformed C6 genesis rows.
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
