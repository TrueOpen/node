package types

import (
	"bytes"
	"encoding/hex"
	"math"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// C6 audit round 2, ruling 4: only speech generation and speech transcription
// bill milliseconds.
func TestIsV1SpeechTaskType(t *testing.T) {
	for taskType := range shared.TaskType_name {
		want := shared.TaskType(taskType) == shared.TaskType_TASK_TYPE_SPEECH_GENERATION ||
			shared.TaskType(taskType) == shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION
		require.Equal(t, want, IsV1SpeechTaskType(shared.TaskType(taskType)), shared.TaskType(taskType).String())
	}
}

// A speech task settled at its full receipt duration is paid the order's work
// units exactly; a smaller settled duration pays floor(W * settled / receipt),
// never more than W.
func TestV1SpeechPayableWorkUnits(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		work, receipt, settled uint64
		want                   uint64
	}{
		{"full receipt pays W", 640, 30_000, 30_000, 640},
		{"half", 640, 30_000, 15_000, 320},
		{"floor", 640, 30_000, 29_999, 639},
		{"tiny share floors to zero", 640, 30_000, 1, 0},
		{"zero settled", 640, 30_000, 0, 0},
		{"zero receipt settled at zero", 640, 0, 0, 0},
		{"no overflow at the top", math.MaxUint64, math.MaxUint64, math.MaxUint64 - 1, math.MaxUint64 - 1},
		{"no overflow, W max", math.MaxUint64, 3, 2, math.MaxUint64 / 3 * 2},
	} {
		got, err := V1SpeechPayableWorkUnits(tc.work, tc.receipt, tc.settled)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, got, tc.name)
		require.LessOrEqual(t, got, tc.work, tc.name)
	}
	_, err := V1SpeechPayableWorkUnits(640, 30_000, 30_001)
	require.ErrorContains(t, err, "exceeds the receipt duration")
}

func TestV1SpeechMaxBillingDurationParam(t *testing.T) {
	recommended := DefaultTaskParams().WithV1Recommended(2)
	recommended.Verification.BatchSettlementPeriodBlocks = 1_000
	require.Equal(t, RecommendedSpeechMaxBillingDurationMs, recommended.Verification.SpeechMaxBillingDurationMs)
	require.Equal(t, uint64(3_600_000), RecommendedSpeechMaxBillingDurationMs)
	require.NoError(t, recommended.Validate())
	for _, tc := range []struct {
		value   uint64
		wantErr bool
	}{{999, true}, {1_000, false}, {86_400_000, false}, {86_400_001, true}, {0, true}} {
		p := recommended
		p.Verification.SpeechMaxBillingDurationMs = tc.value
		if tc.wantErr {
			require.ErrorContains(t, p.Validate(), "speech_max_billing_duration_ms", "%d", tc.value)
		} else {
			require.NoError(t, p.Validate(), "%d", tc.value)
		}
	}
	// With the switch off a schema version 3 body is free of the range.
	off := recommended
	off.Verification.V1ProtocolEnabled = false
	off.Verification.SpeechMaxBillingDurationMs = 0
	require.NoError(t, off.validateV1C1Params())
	// Below schema version 3 the field cannot be framed, so it must stay zero.
	for _, base := range []TaskParamsV1{DefaultTaskParams(), DefaultTaskParamsV2()} {
		base.Verification.SpeechMaxBillingDurationMs = 1_000
		require.ErrorContains(t, base.Validate(), "require schema_version 3")
	}
	// A frozen body without the field reads the Recommended bound.
	legacy := recommended
	legacy.Verification.SpeechMaxBillingDurationMs = 0
	require.Equal(t, RecommendedSpeechMaxBillingDurationMs, V1SpeechMaxBillingDurationMs(legacy))
	require.Equal(t, uint64(5_000), V1SpeechMaxBillingDurationMs(func() TaskParamsV1 {
		p := recommended
		p.Verification.SpeechMaxBillingDurationMs = 5_000
		return p
	}()))
}

// Field 127 is framed in a schema version 3 body, right after 126, and in no
// body below it.
func TestV1SpeechMaxBillingDurationIsFramedAtSchemaThree(t *testing.T) {
	hash := func(p TaskParamsV1) string {
		body := shared.NewCanonicalFrameBuilderV1().Field(CanonicalTaskParamsTypedFields(p)...).Build()
		require.NoError(t, body.Err())
		digest, err := shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainTaskParamsV1)).Raw([]byte("c"), shared.Uint64BE(1)).Nested(body).Sum()
		require.NoError(t, err)
		return hex.EncodeToString(digest)
	}
	for _, base := range []TaskParamsV1{DefaultTaskParams(), DefaultTaskParamsV2()} {
		before := hash(base)
		base.Verification.SpeechMaxBillingDurationMs = 1
		require.Equal(t, before, hash(base), "schema %d must not frame field 127", base.SchemaVersion)
	}
	v3 := DefaultTaskParams().WithV1Recommended(2)
	mutated := v3
	mutated.Verification.SpeechMaxBillingDurationMs++
	require.NotEqual(t, hash(v3), hash(mutated))

	fields := v1VerificationCanonicalFields(v3.Verification)
	toleranceAt := -1
	tolerance := shared.RawCanonicalFieldV1(shared.Uint32BE(v3.Verification.AudioDurationHeaderToleranceBps))
	speech := shared.RawCanonicalFieldV1(shared.Uint64BE(v3.Verification.SpeechMaxBillingDurationMs))
	for index := 0; index+1 < len(fields); index++ {
		if reflect.DeepEqual(fields[index], tolerance) && reflect.DeepEqual(fields[index+1], speech) {
			toleranceAt = index
		}
	}
	require.GreaterOrEqual(t, toleranceAt, 0, "field 127 follows field 126 in the frame")
}

// The genesis check of a receipt bounds a V1 speech receipt by its frozen
// speech_max_billing_duration_ms and every other receipt, as before, by
// max_output_tokens.
func TestV1SpeechReceiptGenesisBound(t *testing.T) {
	taskID := bytes.Repeat([]byte{0x11}, Hash32Len)
	tid := hex.EncodeToString(taskID)
	worker := "worker-operator"
	receipt := func(count uint64) InferReceiptState {
		h := bytes.Repeat([]byte{0x22}, Hash32Len)
		return InferReceiptState{
			TaskId: taskID, WinnerWorker: worker, InferReceiptHash: h, OutputHash: h, InferReceiptSigningDigest: h,
			SignatureDigest: h, GenerationParamsDigest: h, GeneratedTokenCount: count, OutputLeafCount: 1, ReceiptHeight: 10,
		}
	}
	assignments := map[string]TaskAssignmentState{tid: {TaskId: taskID, WinnerWorker: worker}}
	budgets := []TaskBudgetState{{TaskId: taskID, MaxOutputTokens: 640}}
	v1On := DefaultTaskParams().WithV1Recommended(2)
	v1Off := DefaultTaskParams()
	lookup := func(p TaskParamsV1) func([]byte) (TaskParamsV1, error) {
		return func([]byte) (TaskParamsV1, error) { return p, nil }
	}
	check := func(taskType shared.TaskType, params TaskParamsV1, count uint64) error {
		cores := map[string]TaskCoreState{tid: {TaskId: taskID, TaskType: taskType}}
		return validateInferReceipts([]InferReceiptState{receipt(count)}, assignments, budgets, 16, cores, lookup(params))
	}
	for _, speech := range []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_GENERATION, shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION} {
		// V1 on: milliseconds, bounded by the parameter, above max_output_tokens.
		require.NoError(t, check(speech, v1On, 30_000))
		require.NoError(t, check(speech, v1On, RecommendedSpeechMaxBillingDurationMs))
		require.ErrorContains(t, check(speech, v1On, RecommendedSpeechMaxBillingDurationMs+1), "speech duration")
		require.ErrorContains(t, check(speech, v1On, 0), "speech duration")
		// V1 off: unchanged, the max_output_tokens bound.
		require.NoError(t, check(speech, v1Off, 640))
		require.ErrorContains(t, check(speech, v1Off, 641), "exceeds its frozen Task budget")
	}
	// A text task keeps the max_output_tokens bound with V1 on.
	require.NoError(t, check(shared.TaskType_TASK_TYPE_CHAT, v1On, 640))
	require.ErrorContains(t, check(shared.TaskType_TASK_TYPE_CHAT, v1On, 641), "exceeds its frozen Task budget")
}
