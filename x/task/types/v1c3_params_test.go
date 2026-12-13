package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

func TestV1C3RecommendedParametersAreValidAndDefaultsUnset(t *testing.T) {
	require.True(t, DefaultTaskParams().v1C3FieldsUnset(), "no Default* value changes")
	params := DefaultTaskParams().WithV1Recommended(2)
	require.NoError(t, params.Validate())
	v := params.Verification
	require.Equal(t, RecommendedMinIndependentVerifiersPure, v.MinIndependentVerifiersPure)
	require.Equal(t, RecommendedMinAvailEntityShareBpsPure, v.MinAvailEntityShareBpsPure)
	require.Equal(t, v.VerifierWrongVoteSlashTier1Bps, v.ResultRevealMissingSlashBps, "R3-01")
	floor, ok := v.V1AuditLifecycleFloor()
	require.True(t, ok)
	require.Equal(t, uint64(192_825), floor, "R4-3: 225 + 2,400 + 150 + 172,800 + 2,400 + 450 + 14,400")
	require.GreaterOrEqual(t, v.MaxAuditLifecycleBlocks, floor)
	require.NoError(t, ValidateV1C3Lifecycle(params))
}

func TestV1C3ParamRanges(t *testing.T) {
	cases := map[string]func(*TaskParamsV1){
		"pure threshold below 7":              func(p *TaskParamsV1) { p.Verification.MinIndependentVerifiersPure = 6 },
		"no backups":                          func(p *TaskParamsV1) { p.Verification.BackupVerifierCount = 0 },
		"three backups":                       func(p *TaskParamsV1) { p.Verification.BackupVerifierCount = 3 },
		"upload window 9":                     func(p *TaskParamsV1) { p.Verification.UploadWindowBlocks = 9 },
		"verify window 29":                    func(p *TaskParamsV1) { p.Verification.VerifyWindowBlocks = 29 },
		"primary commit past verify - 20":     func(p *TaskParamsV1) { p.Verification.PrimaryCommitWindowBlocks = 2_381 },
		"backup commit past the rest":         func(p *TaskParamsV1) { p.Verification.BackupCommitWindowBlocks = 1_191 },
		"reference window 9":                  func(p *TaskParamsV1) { p.Verification.ReferenceWindowBlocks = 9 },
		"reference fee 0":                     func(p *TaskParamsV1) { p.Verification.ReferenceArbFeeBpsOfPanel = 0 },
		"inflight cap 0":                      func(p *TaskParamsV1) { p.Verification.MaxVerifierInflightCap = 0 },
		"default concurrency above cap":       func(p *TaskParamsV1) { p.Verification.DefaultVerifierMaxConcurrent = 65 },
		"pause floor 1":                       func(p *TaskParamsV1) { p.Verification.MinRefBacklogPauseFloor = 1 },
		"grace 0":                             func(p *TaskParamsV1) { p.Verification.PausePropagationGraceBlocks = 0 },
		"grace 21":                            func(p *TaskParamsV1) { p.Verification.PausePropagationGraceBlocks = 21 },
		"wrong vote tier 1 at 100%":           func(p *TaskParamsV1) { p.Verification.VerifierWrongVoteSlashTier1Bps = 10_000 },
		"wrong vote window below the period":  func(p *TaskParamsV1) { p.Verification.VerifierWrongVoteWindowBlocks = 1 },
		"no free missed period":               func(p *TaskParamsV1) { p.Verification.VerifierMissFreePeriods = 0 },
		"miss slash 0":                        func(p *TaskParamsV1) { p.Verification.VerifierMissSlashBps = 0 },
		"miss suspend 99":                     func(p *TaskParamsV1) { p.Verification.VerifierMissSuspendBlocks = 99 },
		"consecutive evict 0":                 func(p *TaskParamsV1) { p.Verification.VerifierConsecutiveMissEvict = 0 },
		"idle share 9.99%":                    func(p *TaskParamsV1) { p.Verification.MinAvailEntityShareBpsPure = 999 },
		"reveal-missing slash differs":        func(p *TaskParamsV1) { p.Verification.ResultRevealMissingSlashBps = 1_000 },
		"life cap below the full worst path":  func(p *TaskParamsV1) { p.Verification.MaxAuditLifecycleBlocks = 192_824 },
		"silent threshold at the upload line": func(p *TaskParamsV1) { p.Verification.BuilderSilentOutageThresholdBlocks = 225 },
	}
	for name, mutate := range cases {
		params := DefaultTaskParams().WithV1Recommended(2)
		mutate(&params)
		require.Errorf(t, params.Validate(), name)
	}
	// The same values are accepted with the switch off (only enabled bodies are
	// range-checked), and a schema 2 body may not carry any C3 field.
	off := DefaultTaskParams().WithV1Recommended(2)
	off.Verification.V1ProtocolEnabled = false
	off.Verification.MinIndependentVerifiersPure = 6
	require.NoError(t, off.Validate())
	legacy := DefaultTaskParams()
	legacy.Verification.UploadWindowBlocks = 225
	require.ErrorContains(t, legacy.Validate(), "schema_version")
}

func TestV1C3FieldsAreFramedFromSchemaVersionThreeOnly(t *testing.T) {
	base := DefaultTaskParams()
	before := v1C3FieldCount(base)
	require.Zero(t, before)
	params := DefaultTaskParams().WithV1Recommended(2)
	hashOf := func(p TaskParamsV1) []byte {
		h, err := TaskParamsHashV1("c", 1, p)
		require.NoError(t, err)
		return h
	}
	h1 := hashOf(params)
	params.Verification.MinAvailEntityShareBpsPure++
	require.NotEqual(t, h1, hashOf(params), "field 190 is framed at schema 3")
	params.Verification.MinAvailEntityShareBpsPure--
	params.Verification.VerifierConsecutiveMissEvict++
	require.NotEqual(t, h1, hashOf(params), "field 105 is framed at schema 3")
	_ = shared.Uint32BE
}

func v1C3FieldCount(p TaskParamsV1) int {
	if p.v1C3FieldsUnset() {
		return 0
	}
	return 1
}
