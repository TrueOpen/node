package types

import (
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/stretchr/testify/require"
)

const taskParamsGoldenChainID = "trueopen-task-params-golden"

func TestDefaultTaskParamsValidate(t *testing.T) {
	params := DefaultTaskParams()
	require.NoError(t, params.Validate())
	require.NoError(t, ValidateVerifyOpenClock(params.Deadlines, 100, 100))
}

func TestTaskParamsValidateCrossFieldBounds(t *testing.T) {
	t.Run("weight sum", func(t *testing.T) {
		params := DefaultTaskParams()
		params.Weights.WorkerStakeWeightPpm--
		require.ErrorContains(t, params.Validate(), "worker weights")
	})
	t.Run("version catalog order", func(t *testing.T) {
		params := DefaultTaskParams()
		params.Evidence.EvidenceSchemaVersionSupported = []string{"v2", "v1"}
		require.ErrorContains(t, params.Validate(), "sorted and unique")
	})
	t.Run("generation total", func(t *testing.T) {
		params := DefaultTaskParams()
		params.Generation.StopSequenceMaxTotalBytes = 4096
		params.Generation.StopSequenceMaxItems = 1
		require.ErrorContains(t, params.Validate(), "items times bytes_each")
	})
	t.Run("verify-open clock", func(t *testing.T) {
		params := DefaultTaskParams()
		params.Deadlines.VerifyOpenDeadlineBlocks = 310
		require.Error(t, ValidateVerifyOpenClock(params.Deadlines, 100, 100))
	})
	t.Run("collection covers commit reveal and settle", func(t *testing.T) {
		params := DefaultTaskParams()
		params.Deadlines.CollectionWindowBlocks = 39
		require.ErrorContains(t, params.Validate(), "collection_window_blocks")
		params.Deadlines.CollectionWindowBlocks = 40
		require.NoError(t, params.Validate())
	})
	t.Run("cancel order gas guard", func(t *testing.T) {
		params := DefaultTaskParams()
		params.Session.CancelOrderMinGas = 0
		require.ErrorContains(t, params.Validate(), "cancel_order_min_gas")
		params.Session.CancelOrderMinGas = MaxCancelOrderMinGasLimit + 1
		require.ErrorContains(t, params.Validate(), "cancel_order_min_gas")
	})
	t.Run("fresh schema limits", func(t *testing.T) {
		params := DefaultTaskParams()
		params.Session.SessionChangeDelayBlocks = 0
		require.ErrorContains(t, params.Validate(), "session_change_delay_blocks")

		params = DefaultTaskParams()
		params.Evidence.MaxOutputMmrLeaves = 0
		require.ErrorContains(t, params.Validate(), "max_output_mmr_leaves")

		params = DefaultTaskParams()
		params.Evidence.MinOutputStreamFrameBytes = 0
		require.ErrorContains(t, params.Validate(), "min_output_stream_frame_bytes")

		params = DefaultTaskParams()
		params.Evidence.MaxWorkerEvidenceBytesV1 = 0
		require.ErrorContains(t, params.Validate(), "max_worker_evidence_bytes_v1")

		params = DefaultTaskParams()
		params.Generation.MaxOutputTokens = MaxGenerationOutputTokensLimit + 1
		require.ErrorContains(t, params.Validate(), "generation.max_output_tokens")
	})
}

func TestTaskParamsHashCoversGroupedFields(t *testing.T) {
	base := DefaultTaskParams()
	baseHash, err := TaskParamsHashV1("trueopen-test", 1, base)
	require.NoError(t, err)
	mutated := base
	mutated.Batch.MaxBatchCommitItems++
	mutatedHash, err := TaskParamsHashV1("trueopen-test", 1, mutated)
	require.NoError(t, err)
	require.NotEqual(t, baseHash, mutatedHash)
	versionedHash, err := TaskParamsHashV1("trueopen-test", 2, base)
	require.NoError(t, err)
	require.NotEqual(t, baseHash, versionedHash)

	typed := CanonicalTaskParamsTypedFields(base)
	require.Len(t, typed, 13)
	require.Equal(t, uint8(0), typed[0].Depth())
	for index, field := range typed[1:] {
		// typed[6] is EvidenceLimitParamsV1, whose two repeated fields are each a
		// REPEATED_V1 frame inside the section frame, so that section is one level
		// deeper than the nine all-scalar ones.
		want := uint8(1)
		if index+1 == 1 || index+1 == 6 || index+1 == 10 || index+1 == 11 || index+1 == 12 {
			want = 2
		}
		if index+1 == 12 {
			want = 4
		}
		require.Equal(t, want, field.Depth(), "typed[%d]", index+1)
	}
	body := shared.NewCanonicalFrameBuilderV1().Field(typed...).Build()
	require.NoError(t, body.Err())
	require.Equal(t, uint8(5), body.Depth())

}

func TestTaskParamsHashCoversEveryField(t *testing.T) {
	makeBase := func() TaskParamsV1 {
		params := DefaultTaskParamsV2()
		params.IsolatedSession.IsolatedSessionFunderTypes = []SessionFunderKindV1{
			SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		}
		params.IsolatedSession.IsolatedSessionAdminReserve = shared.NewAmount(50_000)
		// The V1 protocol fields are framed from schema version 3 on.
		params.SchemaVersion = TaskParamsSchemaVersionV3
		for _, amount := range []**shared.Amount{
			&params.Verification.DefaultFloorTierAmount, &params.Verification.AuditPoolTargetReserve,
			&params.Verification.AuditPoolAutoTopupMaxPerBlock, &params.Verification.AuditPoolTreasuryMinReserve,
		} {
			zero := shared.NewAmount(0)
			*amount = &zero
		}
		return params
	}
	unmutated := taskParamsHashUncheckedForTest(t, taskParamsGoldenChainID, 1, makeBase())
	seen := map[string]string{hex.EncodeToString(unmutated): "<unmutated>"}
	mutations := taskParamsFieldMutations(t, makeBase)
	require.NotEmpty(t, mutations)
	skipped := 0
	for path, mutated := range mutations {
		// Fee rule 3 and fee rule 4 fields are omitted from the
		// fee_rule_version 2 frame by contract.
		if path == "params.Fee.RoutingFeeBps" || path == "params.Fee.ModelRevenueBps" || feeRule4ParamsPaths[path] {
			skipped++
			continue
		}
		digest := taskParamsHashUncheckedForTest(t, taskParamsGoldenChainID, 1, mutated)
		hash := hex.EncodeToString(digest)
		if previous, exists := seen[hash]; exists {
			t.Fatalf("params hash collision: %s and %s produce %s", previous, path, hash)
		}
		seen[hash] = path
	}
	require.Equal(t, 2+len(feeRule4ParamsPaths), skipped)
	require.Len(t, seen, len(mutations)-skipped+1)
}

// feeRule4ParamsPaths are TaskFeeParamsV1 fields 10-17, framed only in a fee
// rule 4 body.
var feeRule4ParamsPaths = map[string]bool{
	"params.Fee.TreasuryBps": true, "params.Fee.BuilderBps": true, "params.Fee.ValidatorBps": true,
	"params.Fee.VerifyShareBps": true, "params.Fee.RoyaltyCapBps": true, "params.Fee.FeeChangeNoticeBlocks": true,
	"params.Fee.SlashAppealWindowBlocks": true, "params.Fee.MaxTeeAttestationBytes": true,
}

// A fee rule 4 body frames every fee field, the eight new ones included, and
// a fee rule 3 body hashes exactly as it did before fee rule 4 existed: the
// new fields are not framed, and a fee rule 3 body that sets one is refused.
func TestTaskParamsHashFeeRule4FramesEveryFeeField(t *testing.T) {
	base := DefaultTaskParamsV2()
	base.Fee.FeeRuleVersion = TaskFeeRuleVersionV3
	ruleThree := taskParamsHashUncheckedForTest(t, taskParamsGoldenChainID, 1, base)
	ruleFour := base.WithFeeRuleV4()
	require.Equal(t, TaskFeeRuleVersionV4, ruleFour.Fee.FeeRuleVersion)
	require.NotEqual(t, ruleThree, taskParamsHashUncheckedForTest(t, taskParamsGoldenChainID, 1, ruleFour))

	seen := map[string]bool{hex.EncodeToString(taskParamsHashUncheckedForTest(t, taskParamsGoldenChainID, 1, ruleFour)): true}
	for path, mutate := range map[string]func(*TaskFeeParamsV1){
		"treasury_bps":               func(f *TaskFeeParamsV1) { f.TreasuryBps++ },
		"builder_bps":                func(f *TaskFeeParamsV1) { f.BuilderBps++ },
		"validator_bps":              func(f *TaskFeeParamsV1) { f.ValidatorBps++ },
		"verify_share_bps":           func(f *TaskFeeParamsV1) { f.VerifyShareBps++ },
		"royalty_cap_bps":            func(f *TaskFeeParamsV1) { f.RoyaltyCapBps++ },
		"fee_change_notice_blocks":   func(f *TaskFeeParamsV1) { f.FeeChangeNoticeBlocks++ },
		"slash_appeal_window_blocks": func(f *TaskFeeParamsV1) { f.SlashAppealWindowBlocks++ },
		"max_tee_attestation_bytes":  func(f *TaskFeeParamsV1) { f.MaxTeeAttestationBytes++ },
	} {
		mutated := ruleFour
		mutate(&mutated.Fee)
		hash := hex.EncodeToString(taskParamsHashUncheckedForTest(t, taskParamsGoldenChainID, 1, mutated))
		require.False(t, seen[hash], "%s is not framed", path)
		seen[hash] = true

		// The same field on a fee rule 3 body is not framed and is refused.
		ruleThreeMutated := base
		mutate(&ruleThreeMutated.Fee)
		require.Equal(t, ruleThree, taskParamsHashUncheckedForTest(t, taskParamsGoldenChainID, 1, ruleThreeMutated), path)
		require.Error(t, validateFeeParams(ruleThreeMutated.Fee, false), path)
	}
}

func TestFeeRule4ParamsValidation(t *testing.T) {
	base := DefaultTaskParamsV2()
	base.Fee.FeeRuleVersion = TaskFeeRuleVersionV3
	fee := base.WithFeeRuleV4().Fee
	require.NoError(t, validateFeeParams(fee, false))
	require.Equal(t, uint32(550), fee.TreasuryBps)
	require.Equal(t, uint32(25), fee.BuilderBps)
	require.Equal(t, uint32(25), fee.ValidatorBps)
	require.Equal(t, uint32(909), fee.VerifyShareBps)
	require.Equal(t, uint32(2000), fee.RoyaltyCapBps)
	require.Equal(t, uint32(16_384), fee.MaxTeeAttestationBytes)
	require.Equal(t, uint64(0), fee.SlashAppealWindowBlocks)

	for name, mutate := range map[string]func(*TaskFeeParamsV1){
		"maintenance":       func(f *TaskFeeParamsV1) { f.MaintenanceRateBps = 1 },
		"routing":           func(f *TaskFeeParamsV1) { f.RoutingFeeBps = 1 },
		"model revenue":     func(f *TaskFeeParamsV1) { f.ModelRevenueBps = 1 },
		"protocol over 100": func(f *TaskFeeParamsV1) { f.TreasuryBps = 9_980 },
		"verify share":      func(f *TaskFeeParamsV1) { f.VerifyShareBps = 10_001 },
		"royalty cap":       func(f *TaskFeeParamsV1) { f.RoyaltyCapBps = 10_001 },
		"appeal window":     func(f *TaskFeeParamsV1) { f.SlashAppealWindowBlocks = 1 },
		"tee cap":           func(f *TaskFeeParamsV1) { f.MaxTeeAttestationBytes = MaxTeeAttestationBytesHardCapV4 + 1 },
	} {
		bad := fee
		mutate(&bad)
		require.Error(t, validateFeeParams(bad, false), name)
	}
	// The Default constants are untouched: a default body is still fee rule 3
	// or older and carries none of the new fields.
	require.False(t, DefaultTaskParams().Fee.FeeRuleVersion == TaskFeeRuleVersionV4)
}

func taskParamsHashUncheckedForTest(t *testing.T, chainID string, version uint64, params TaskParamsV1) []byte {
	t.Helper()
	body := shared.NewCanonicalFrameBuilderV1().Field(CanonicalTaskParamsTypedFields(params)...).Build()
	digest, err := shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainTaskParamsV1)).
		Raw([]byte(chainID), shared.Uint64BE(version)).Nested(body).Sum()
	require.NoError(t, err)
	return digest
}

func taskParamsFieldMutations(t *testing.T, makeBase func() TaskParamsV1) map[string]TaskParamsV1 {
	t.Helper()
	var paths []string
	scratch := makeBase()
	walkTaskParamsLeaves(t, "params", reflect.ValueOf(&scratch).Elem(), func(path string, _ func()) {
		paths = append(paths, path)
	})
	mutations := make(map[string]TaskParamsV1, len(paths))
	for _, target := range paths {
		mutated := makeBase()
		applied := false
		walkTaskParamsLeaves(t, "params", reflect.ValueOf(&mutated).Elem(), func(path string, mutate func()) {
			if path == target && !applied {
				mutate()
				applied = true
			}
		})
		require.True(t, applied, "no mutation applied for %s", target)
		mutations[target] = mutated
	}
	return mutations
}

func walkTaskParamsLeaves(t *testing.T, path string, value reflect.Value, visit func(string, func())) {
	t.Helper()
	switch value.Kind() {
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			walkTaskParamsLeaves(t, path+"."+value.Type().Field(i).Name, value.Field(i), visit)
		}
	case reflect.Pointer:
		walkTaskParamsLeaves(t, path, value.Elem(), visit)
	case reflect.Int32, reflect.Int64:
		visit(path, func() { value.SetInt(value.Int() + 1) })
	case reflect.Uint32, reflect.Uint64:
		visit(path, func() { value.SetUint(value.Uint() + 1) })
	case reflect.Bool:
		visit(path, func() { value.SetBool(!value.Bool()) })
	case reflect.String:
		visit(path, func() {
			if strings.HasSuffix(path, ".AtomicUnits") {
				if value.String() == "0" {
					value.SetString("1")
				} else {
					value.SetString(value.String() + "0")
				}
				return
			}
			value.SetString(value.String() + "x")
		})
	case reflect.Slice:
		for i := 0; i < value.Len(); i++ {
			walkTaskParamsLeaves(t, path+"[item]", value.Index(i), visit)
		}
		visit(path+"[length]", func() {
			element := reflect.Zero(value.Type().Elem())
			if value.Len() != 0 {
				element = value.Index(0)
			}
			value.Set(reflect.Append(value, element))
		})
	default:
		t.Fatalf("unsupported params field %s kind %s", path, value.Kind())
	}
}

// flatEvidenceFieldsForTest is EvidenceLimitParamsV1 with both repeated fields
// written as a loose uint32_be count followed by sibling elements, i.e. without
// the REPEATED_V1 frame the canonical encoding requires. It
// exists only so the tests can
// show this shape is not what TaskParamsHashV1 commits to.
func TestTaskParamsUpdateClassifiers(t *testing.T) {
	current := DefaultTaskParams()
	next := current
	next.Weights.SelectedVerifierCount++
	field, changed := GenesisOnlyTaskParamsChanged(current, next)
	require.True(t, changed)
	require.Equal(t, "weights.selected_verifier_count", field)

	// Windows, TTLs and caps are frozen per Task and Session, so they are free to
	// change; only the EpochTaskSummary budgets, which one process accumulates over
	// several blocks, stay fixed.
	next = current
	next.Deadlines.RevealWindowBlocks++
	next.Session.SessionIdleTtlBlocks++
	next.Proposals.MaxCandidateUnionMembersPerStage++
	next.Cleanup.TaskTerminalSummaryRetentionBlocks++
	_, changed = RuntimeImmutableTaskParamsChanged(current, next)
	require.False(t, changed)

	next = current
	next.Cleanup.MaxEpochTaskSummaryBytes++
	group, changed := RuntimeImmutableTaskParamsChanged(current, next)
	require.True(t, changed)
	require.Equal(t, "cleanup.max_epoch_task_summary_bytes", group)

	next = current
	next.Generation.TopKMax++
	_, changed = RuntimeImmutableTaskParamsChanged(current, next)
	require.False(t, changed)

	next = current
	next.Dispatch.OrderFreshnessMarginBlocks++
	_, changed = RuntimeImmutableTaskParamsChanged(current, next)
	require.False(t, changed)

	next = current
	next.Evidence.MaxOutputMmrLeaves++
	field, changed = GenesisOnlyTaskParamsChanged(current, next)
	require.True(t, changed)
	require.Equal(t, "evidence.max_output_mmr_leaves", field)

}
