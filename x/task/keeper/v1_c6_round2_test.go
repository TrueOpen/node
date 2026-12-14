package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// C6 code audit round 2: speech receipts in milliseconds (ruling 4) and the
// slow channel after expiry (ruling 5).

const (
	c6SpeechWorkUnits = uint64(640) // the fixture budget's max_output_tokens (W)
	c6SpeechMs        = uint64(30_000)
)

// newV1SpeechFixture is the V1 fixture on an image/video/speech Profile
// (anchor commitment schema version 3) with the task's type set to taskType.
func newV1SpeechFixture(t *testing.T, taskType shared.TaskType) *v1Fixture {
	t.Helper()
	aof := newAnchorOnlyFixtureWithSchema(t, 1_000_000, true, shared.WorkerAnchorCommitmentSchemaVersionV3)
	core, err := aof.keeper.TaskCore.Get(aof.ctx, aof.taskKey)
	require.NoError(t, err)
	core.TaskType = taskType
	require.NoError(t, aof.keeper.TaskCore.Set(aof.ctx, aof.taskKey, core))
	f := newV1FixtureOn(t, aof)
	budget, err := f.keeper.TaskBudget.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, c6SpeechWorkUnits, budget.MaxOutputTokens)
	return f
}

func (f *v1Fixture) speechBatch(t *testing.T, height, durationMs uint64, status types.BillingCheckStatusV1, attested uint64) types.BatchItemResultV1 {
	t.Helper()
	receipt := f.receiptMsg(t).Receipt
	receipt.GeneratedTokenCount = durationMs
	entry := types.BatchReceiptEntryV1{Receipt: receipt, BillingStatus: status, AttestedBillingUnits: attested}
	if status == types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING {
		entry.BillingAnomalyClass = types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH
		entry.AttestedBillingDigest = f.c6Digest(t, attested)
	}
	response, err := f.server.BatchSubmitInferReceipts(f.at(int64(height)), &types.MsgBatchSubmitInferReceipts{
		SubmitterAddress: f.builders[0], Entries: []types.BatchReceiptEntryV1{entry},
	})
	require.NoError(t, err)
	require.Len(t, response.Results, 1)
	return response.Results[0]
}

// Ruling 4: under V1 a speech receipt (TTS and ASR) states milliseconds and is
// bounded by speech_max_billing_duration_ms, not by max_output_tokens; the task
// is still priced in the order's work units, so a task settled at its full
// receipt duration is paid W, as before the receipt carried milliseconds.
func TestTC6SpeechReceiptBillsMillisecondsUnderV1(t *testing.T) {
	for _, taskType := range []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_GENERATION, shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION} {
		t.Run(taskType.String(), func(t *testing.T) {
			f := newV1SpeechFixture(t, taskType)
			f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
			f.dispatch(t, 5)
			verified := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED

			// Beyond the duration bound: the entry is refused, nothing is recorded.
			over := types.RecommendedSpeechMaxBillingDurationMs + 1
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, f.speechBatch(t, 10, over, verified, over).Status)
			require.Zero(t, f.meta(t).ReceiptHeight)

			// 30 s of audio, far above max_output_tokens (640): accepted.
			require.Greater(t, c6SpeechMs, c6SpeechWorkUnits)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.speechBatch(t, 10, c6SpeechMs, verified, c6SpeechMs).Status)
			infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
			require.NoError(t, err)
			require.Equal(t, c6SpeechMs, infer.GeneratedTokenCount)
			meta := f.meta(t)
			gross := c6SpeechWorkUnits * v1Price / 1_000_000
			require.Equal(t, shared.NewAmount(gross), meta.ReceiptGrossAmount, "the receipt is priced in the order's work units")
			require.Equal(t, shared.NewAmount(gross), meta.FenwickRevenue)

			f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
			meta = f.meta(t)
			require.False(t, meta.Sampled)
			require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS, meta.Conclusion)
			require.Equal(t, c6SpeechMs, meta.SettledUnits, "SettledUnits keeps the billing quantity")
			settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
			require.NoError(t, err)
			require.Equal(t, types.TaskVerdict_TASK_VERDICT_PASS, settlement.Verdict)
			require.Equal(t, c6SpeechWorkUnits, settlement.GeneratedTokenCount)
			require.Equal(t, shared.NewAmount(gross), settlement.WorkerGross)
			f.requireConserved(t)
		})
	}
}

// A billing-pending speech task settled at the smaller duration is paid
// floor(W * settled / receipt) work units.
func TestTC6SpeechPendingSettlesTheSmallerDurationInWorkUnits(t *testing.T) {
	f := newV1SpeechFixture(t, shared.TaskType_TASK_TYPE_SPEECH_GENERATION)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	half := c6SpeechMs / 2
	result := f.speechBatch(t, 10, c6SpeechMs, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, half)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status)
	f.drawWith(t, 10, types.RecommendedTier3AuditRateBps, false)
	meta := f.meta(t)
	require.True(t, meta.Sampled)
	require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING, meta.TriggerKind)

	require.NoError(t, f.conclude(t, meta.DrawHeight+5, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT}))
	meta = f.meta(t)
	require.False(t, meta.SettlementHeldForBilling)
	require.Equal(t, half, meta.SettledUnits)
	settlement, err := f.keeper.ReadTaskSettlement(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, c6SpeechWorkUnits/2, settlement.GeneratedTokenCount)
	require.Equal(t, shared.NewAmount(c6SpeechWorkUnits/2*v1Price/1_000_000), settlement.WorkerGross)
	f.requireConserved(t)
}

// With the V1 protocol off a speech receipt is checked exactly as before: it
// counts the order's work units, max_output_tokens.
func TestTC6SpeechReceiptUnchangedWhenV1Off(t *testing.T) {
	for _, taskType := range []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_GENERATION, shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION} {
		t.Run(taskType.String(), func(t *testing.T) {
			f := newAnchorOnlyFixtureWithSchema(t, 0, true, shared.WorkerAnchorCommitmentSchemaVersionV3)
			params, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			require.False(t, params.Verification.V1ProtocolEnabled)
			core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
			require.NoError(t, err)
			core.TaskType = taskType
			require.NoError(t, f.keeper.TaskCore.Set(f.ctx, f.taskKey, core))

			msg := f.receiptMsg(t)
			msg.Receipt.GeneratedTokenCount = c6SpeechMs
			_, err = f.server.SubmitInferReceipt(f.at(10), msg)
			require.ErrorContains(t, err, "generated_token_count exceeds the frozen Task limit")
			msg.Receipt.GeneratedTokenCount = c6SpeechWorkUnits - 1
			_, err = f.server.SubmitInferReceipt(f.at(10), msg)
			require.ErrorContains(t, err, "counts the order's work units")
			msg.Receipt.GeneratedTokenCount = c6SpeechWorkUnits
			response, err := f.server.SubmitInferReceipt(f.at(10), msg)
			require.NoError(t, err)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
		})
	}
}

func (f *v1Fixture) builderOpsCounters(t *testing.T) int {
	t.Helper()
	iter, err := f.keeper.V1.BuilderOpsCnt.Iterate(f.ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	count := 0
	for ; iter.Valid(); iter.Next() {
		count++
	}
	return count
}

// c6GenesisRoundTrip exports the V1 genesis, validates it, imports it into a
// fresh keeper and requires the re-export to be byte-identical.
func c6GenesisRoundTrip(t *testing.T, f *v1Fixture) {
	t.Helper()
	exported1 := types.GenesisState{Params: f.v1Params}
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported1))
	require.NoError(t, types.ValidateV1Genesis(exported1))
	raw1, err := exported1.Marshal()
	require.NoError(t, err)

	fresh := newAnchorOnlyFixture(t, 1_000_000, false)
	freshBank := newV1TestBank()
	freshBank.fund(types.AuditPoolModuleName, f.bank.module(types.AuditPoolModuleName))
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
}

// Ruling 5 (C6 design section 4): once a slow-channel receipt has expired into
// billing-pending, a late "checked" attestation records the Task Builder's
// figure but neither cancels the task's 100% audit nor adds a forced-audit
// flag; the task settles at min(receipt, figure).
func TestTC6LateCheckedAfterSlowExpiryKeepsTheMandatoryDraw(t *testing.T) {
	f := newV1FixtureUndispatched(t, false)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	f.slowReceipt(t, 10)
	// The check window (20 blocks) lapses at height 30.
	f.blocks(t, 10, 30)
	meta := f.meta(t)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, meta.BillingStatus)
	require.False(t, meta.HasBuilderAttestation)
	require.Zero(t, meta.DrawHeight, "the draw anchored at the expiry has not run yet")
	require.Zero(t, f.builderOpsCounters(t))

	// A late "checked" attestation that also asks for a forced audit.
	response, err := f.server.AttestSlowReceipts(f.at(31), &types.MsgAttestSlowReceipts{
		SubmitterAddress: f.builders[0],
		Items: []types.SlowReceiptAttestationV1{{
			TaskId: f.taskID, BillingStatus: types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED,
			OpsForceAudit: true, AttestedBillingUnits: anchorOnlyGenerated,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
	meta = f.meta(t)
	require.Equal(t, types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, meta.BillingStatus, "the task stays billing-pending")
	require.True(t, meta.HasBuilderAttestation)
	require.Equal(t, anchorOnlyGenerated, meta.AttestedBillingUnits)
	require.Equal(t, types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_UNSPECIFIED, meta.BillingAnomalyClass)
	require.Empty(t, meta.AttestedBillingDigest)
	require.False(t, meta.OpsForceAudit, "a late check adds no forced-audit flag")
	require.Zero(t, f.builderOpsCounters(t), "and is counted against no Task Builder")
	c6GenesisRoundTrip(t, f)

	// The draw: the coin would not select the task, the pending billing does.
	infer, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	drawn := false
	for attempt := byte(1); attempt != 0 && !drawn; attempt++ {
		r1, r2 := bytes32(attempt), bytes32(attempt^0xff)
		seed := v1DualSeed(sdkChainID(f.ctx), 30, 32, "valcons-a", r1, 33, "valcons-b", r2)
		taskSeed := shared.CanonicalHashBytes(types.V1TaskDrawSeedDomain, seed, f.taskKey, infer.InferReceiptHash)
		if v1AuditCoin(taskSeed) < uint64(types.RecommendedTier3AuditRateBps) {
			continue
		}
		f.setBeacon(32, "valcons-a", r1)
		f.setBeacon(33, "valcons-b", r2)
		f.blocks(t, 31, 33)
		drawn = true
	}
	require.True(t, drawn)
	meta = f.meta(t)
	require.Equal(t, uint64(33), meta.DrawHeight)
	require.True(t, meta.Sampled, "the 100% audit of the expired slow receipt stands")
	require.Equal(t, types.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_BILLING_PENDING, meta.TriggerKind)
	require.Equal(t, types.BasisPointsMaximum, meta.AuditRateBps)
	require.Len(t, f.hooks.sampled, 1)
	c6GenesisRoundTrip(t, f)

	// Nobody verifies the quantity: the smaller of the two figures is billed.
	require.NoError(t, f.conclude(t, 60, V1AuditOutcome{Conclusion: types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT}))
	meta = f.meta(t)
	require.False(t, meta.SettlementHeldForBilling)
	require.Equal(t, min(anchorOnlyGenerated, meta.AttestedBillingUnits), meta.SettledUnits)
	f.requireConserved(t)
	c6GenesisRoundTrip(t, f)
}
