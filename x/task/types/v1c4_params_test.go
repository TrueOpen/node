package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestV1C4InlineParametersRecommendedRangesAndDefaults(t *testing.T) {
	require.True(t, DefaultTaskParams().v1C4FieldsUnset(), "no Default* value changes")
	params := DefaultTaskParams().WithV1Recommended(2)
	require.NoError(t, params.Validate())
	require.Equal(t, uint64(2097152), params.Verification.InlineOutputMaxBytes)
	require.Equal(t, uint64(8388608), params.Verification.InlineInputMaxBytes)

	enabled := params
	enabled.Verification.V1ProtocolEnabled = true
	require.NoError(t, enabled.Validate())
	for name, mutate := range map[string]func(*TaskParamsV1){
		"output below 64 KiB": func(p *TaskParamsV1) { p.Verification.InlineOutputMaxBytes = 65_535 },
		"output above 16 MiB": func(p *TaskParamsV1) { p.Verification.InlineOutputMaxBytes = 16_777_217 },
		"input below 64 KiB":  func(p *TaskParamsV1) { p.Verification.InlineInputMaxBytes = 65_535 },
		"input above 64 MiB":  func(p *TaskParamsV1) { p.Verification.InlineInputMaxBytes = 67_108_865 },
		"output unset":        func(p *TaskParamsV1) { p.Verification.InlineOutputMaxBytes = 0 },
	} {
		p := enabled
		mutate(&p)
		require.Error(t, p.Validate(), name)
	}
	for name, mutate := range map[string]func(*TaskParamsV1){
		"output at 64 KiB": func(p *TaskParamsV1) { p.Verification.InlineOutputMaxBytes = 65_536 },
		"output at 16 MiB": func(p *TaskParamsV1) { p.Verification.InlineOutputMaxBytes = 16_777_216 },
		"input at 64 MiB":  func(p *TaskParamsV1) { p.Verification.InlineInputMaxBytes = 67_108_864 },
	} {
		p := enabled
		mutate(&p)
		require.NoError(t, p.Validate(), name)
	}
	// A body below schema version 3 cannot carry them.
	old := DefaultTaskParams()
	old.Verification.InlineInputMaxBytes = RecommendedInlineInputMaxBytes
	require.Error(t, old.Validate())
	// They are framed: changing one changes the parameter commitment.
	changed := params
	changed.Verification.InlineOutputMaxBytes++
	require.NotEqual(t, CanonicalTaskParamsTypedFields(params), CanonicalTaskParamsTypedFields(changed))
	changed = params
	changed.Verification.InlineInputMaxBytes++
	require.NotEqual(t, CanonicalTaskParamsTypedFields(params), CanonicalTaskParamsTypedFields(changed))
}
