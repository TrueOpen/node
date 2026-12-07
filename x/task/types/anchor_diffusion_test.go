package types_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// The fixture is Wire's testdata/v1/task/anchor_diffusion_v1.json, byte for
// byte (TestWireVectorCopiesAreReleaseBytes).
func loadDiffusionFixture(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/anchor_diffusion_v1.json")
	require.NoError(t, err)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc map[string]any
	require.NoError(t, decoder.Decode(&doc))
	return doc
}

func TestDiffusionSamplePositionsMatchTheWireVectors(t *testing.T) {
	doc := loadDiffusionFixture(t)
	cases := doc["sample_cases"].([]any)
	require.NotEmpty(t, cases)
	for _, raw := range cases {
		row := raw.(map[string]any)
		beacon, err := hex.DecodeString(row["sample_beacon_hex"].(string))
		require.NoError(t, err)
		taskID, err := hex.DecodeString(row["task_id_hex"].(string))
		require.NoError(t, err)
		got, err := types.DiffusionSamplePositions(beacon, taskID)
		require.NoError(t, err)
		want := row["positions"].([]any)
		require.Len(t, got, 2)
		for i := range got {
			require.Equal(t, want[i], strconv.FormatUint(got[i], 10), "%s position %d", row["name"], i)
		}
	}
	_, err := types.DiffusionSamplePositions(make([]byte, 31), make([]byte, 32))
	require.Error(t, err)
	_, err = types.DiffusionSamplePositions(make([]byte, 32), make([]byte, 33))
	require.Error(t, err)
}

// The fixed generation parameters of an image and a video order derive the
// digests Wire publishes: the task type names IMAGE_GENERATION and
// VIDEO_GENERATION are part of the canonical JSON.
func TestDiffusionGenerationParamsMatchTheWireVectors(t *testing.T) {
	doc := loadDiffusionFixture(t)
	seen := map[shared.TaskType]bool{}
	for _, raw := range doc["vectors"].([]any) {
		vector := raw.(map[string]any)
		if vector["domain"] != shared.DomainTaskGenerationParamsV1 {
			continue
		}
		var payload struct {
			DecodingParams struct {
				RepetitionPenaltyPpm uint32 `json:"repetition_penalty_ppm"`
				TopPPpm              uint32 `json:"top_p_ppm"`
			} `json:"decoding_params"`
			MaxOutputDuration  uint64 `json:"max_output_duration"`
			MaxOutputTokens    uint64 `json:"max_output_tokens"`
			ModelID            string `json:"model_id"`
			OutputBudgetBucket uint32 `json:"output_budget_bucket"`
			ProfileVersion     uint32 `json:"profile_version"`
			TaskType           string `json:"task_type"`
		}
		require.NoError(t, json.Unmarshal([]byte(vector["payload_utf8"].(string)), &payload))
		taskType := shared.TaskType(shared.TaskType_value["TASK_TYPE_"+payload.TaskType])
		require.NotZero(t, taskType)
		modelID, err := hex.DecodeString(payload.ModelID[2:])
		require.NoError(t, err)
		params := types.GenerationParamsV1{
			GenerationParamsSchemaVersion: 1, MaxOutputTokens: payload.MaxOutputTokens, MaxOutputDuration: payload.MaxOutputDuration,
			DecodingParams: types.DecodingParamsV1{TopPPpm: payload.DecodingParams.TopPPpm, RepetitionPenaltyPpm: payload.DecodingParams.RepetitionPenaltyPpm},
		}
		limits := types.DefaultTaskParams().Generation
		canonical, err := types.CanonicalGenerationParamsV1(modelID, payload.ProfileVersion, taskType, payload.OutputBudgetBucket, params, limits)
		require.NoError(t, err)
		require.Equal(t, vector["payload_utf8"], string(canonical))
		digest, err := types.GenerationParamsDigest(modelID, payload.ProfileVersion, taskType, payload.OutputBudgetBucket, params, limits)
		require.NoError(t, err)
		require.Equal(t, vector["digest_hex"], hex.EncodeToString(digest))
		seen[taskType] = true
	}
	require.True(t, seen[shared.TaskType_TASK_TYPE_IMAGE_GENERATION] && seen[shared.TaskType_TASK_TYPE_VIDEO_GENERATION])
}

// The fixed generation parameters of a speech order derive the digest Wire
// publishes in testdata/v1/task/anchor_speech_v1.json (a byte-for-byte copy,
// TestWireVectorCopiesAreReleaseBytes): the task type is written
// SPEECH_GENERATION. An order may name it; the reserved AUDIO_GENERATION has
// no canonical form and no order may name it.
func TestSpeechGenerationParamsMatchTheWireVector(t *testing.T) {
	raw, err := os.ReadFile("testdata/anchor_speech_v1.json")
	require.NoError(t, err)
	var doc struct {
		Vectors []struct {
			Domain      string `json:"domain"`
			PayloadUTF8 string `json:"payload_utf8"`
			DigestHex   string `json:"digest_hex"`
		} `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	seen := false
	for _, vector := range doc.Vectors {
		if vector.Domain != shared.DomainTaskGenerationParamsV1 {
			continue
		}
		var payload struct {
			MaxOutputDuration  uint64 `json:"max_output_duration"`
			MaxOutputTokens    uint64 `json:"max_output_tokens"`
			ModelID            string `json:"model_id"`
			OutputBudgetBucket uint32 `json:"output_budget_bucket"`
			ProfileVersion     uint32 `json:"profile_version"`
			TaskType           string `json:"task_type"`
		}
		require.NoError(t, json.Unmarshal([]byte(vector.PayloadUTF8), &payload))
		require.Equal(t, "SPEECH_GENERATION", payload.TaskType)
		modelID, err := hex.DecodeString(payload.ModelID[2:])
		require.NoError(t, err)
		params := types.GenerationParamsV1{
			GenerationParamsSchemaVersion: 1, MaxOutputTokens: payload.MaxOutputTokens, MaxOutputDuration: payload.MaxOutputDuration,
			DecodingParams: types.DecodingParamsV1{TopPPpm: 1000000, RepetitionPenaltyPpm: 1000000},
		}
		limits := types.DefaultTaskParams().Generation
		speech := shared.TaskType_TASK_TYPE_SPEECH_GENERATION
		canonical, err := types.CanonicalGenerationParamsV1(modelID, payload.ProfileVersion, speech, payload.OutputBudgetBucket, params, limits)
		require.NoError(t, err)
		require.Equal(t, vector.PayloadUTF8, string(canonical))
		digest, err := types.GenerationParamsDigest(modelID, payload.ProfileVersion, speech, payload.OutputBudgetBucket, params, limits)
		require.NoError(t, err)
		require.Equal(t, vector.DigestHex, hex.EncodeToString(digest))
		_, err = types.CanonicalGenerationParamsV1(modelID, payload.ProfileVersion, shared.TaskType_TASK_TYPE_AUDIO_GENERATION, payload.OutputBudgetBucket, params, limits)
		require.Error(t, err)
		seen = true
	}
	require.True(t, seen)
}
