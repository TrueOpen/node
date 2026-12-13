package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

func v1C2Recommended(t *testing.T) TaskParamsV1 {
	t.Helper()
	params := DefaultTaskParams().WithV1Recommended(2)
	require.NoError(t, params.Validate())
	return params
}

func TestV1C2RecommendedParametersAreValidAndDefaultsUnset(t *testing.T) {
	require.True(t, DefaultTaskParams().v1C2FieldsUnset(), "no Default* value changes")
	params := v1C2Recommended(t)
	v := params.Verification
	require.Equal(t, RecommendedMaxAuditLifecycleBlocks, v.MaxAuditLifecycleBlocks)
	require.Less(t, v.MaxAuditLifecycleBlocks, params.Cleanup.TaskTerminalSummaryRetentionBlocks)
	require.Equal(t, RecommendedProbeRootCadenceBlocks, v.ProbeRootCadenceBlocks)
	require.NoError(t, v.ValidateV1GrayRates(v.V1EffectiveGrayRates(0, 0, 0, 0)))
}

func TestV1C2ParamRanges(t *testing.T) {
	cases := map[string]func(*TaskParamsV1){
		"window size below 100":             func(p *TaskParamsV1) { p.Verification.GrayWindowSize = 99 },
		"window trigger too low":            func(p *TaskParamsV1) { p.Verification.DefaultGrayWindowTriggerCount = 8 },
		"watch trigger too low":             func(p *TaskParamsV1) { p.Verification.DefaultGrayWatchTriggerCount = 6 },
		"probe trigger too low":             func(p *TaskParamsV1) { p.Verification.DefaultGrayProbeTriggerCount = 2 },
		"honest rate 3% at the 2% triggers": func(p *TaskParamsV1) { p.Verification.DefaultGrayRateHonestBps = 300 },
		"cadence above 5":                   func(p *TaskParamsV1) { p.Verification.ProbeRootCadenceBlocks = 6 },
		"ttl below two cadences":            func(p *TaskParamsV1) { p.Verification.ProbeRootTtlBlocks = 9 },
		"ladder not increasing":             func(p *TaskParamsV1) { p.Verification.TransitionCheatSlashTier2Bps = 500 },
		"ladder tier 3 below 100%":          func(p *TaskParamsV1) { p.Verification.TransitionCheatSlashTier3Bps = 9_999 },
		"stops not increasing":              func(p *TaskParamsV1) { p.Verification.TransitionCheatJailTier2Blocks = 100 },
		"sporadic threshold 1":              func(p *TaskParamsV1) { p.Verification.SporadicHitCheatThreshold = 1 },
		"no escalation orders":              func(p *TaskParamsV1) { p.Verification.EscalationOrders = 0 },
		"no publication window":             func(p *TaskParamsV1) { p.Verification.BatchPublicationWindowBlocks = 0 },
		"late window off":                   func(p *TaskParamsV1) { p.Verification.AnchorLateWindowBlocks = 0 },
		"no free late period":               func(p *TaskParamsV1) { p.Verification.AnchorTimeoutFreeCount = 0 },
		"late slash zero":                   func(p *TaskParamsV1) { p.Verification.AnchorTimeoutSlashBps = 0 },
		"late rolling window short":         func(p *TaskParamsV1) { p.Verification.AnchorTimeoutRollingWindowBlocks = 10 },
		"brake off":                         func(p *TaskParamsV1) { p.Verification.AnchorBrakeMinCases = 0 },
		"life cap below the late path":      func(p *TaskParamsV1) { p.Verification.MaxAuditLifecycleBlocks = 100_000 },
		"life cap past the retention": func(p *TaskParamsV1) {
			p.Verification.MaxAuditLifecycleBlocks = p.Cleanup.TaskTerminalSummaryRetentionBlocks
		},
		"cheat window short":       func(p *TaskParamsV1) { p.Verification.CheatRollingWindowBlocks = 10 },
		"review authority invalid": func(p *TaskParamsV1) { p.Verification.CheatReviewAuthority = "not-an-address" },
		"prune limit zero":         func(p *TaskParamsV1) { p.Cleanup.MaxProbeRootPrunePerBlock = 0 },
		"material expiry 0%":       func(p *TaskParamsV1) { p.Verification.LateUnsubmittedSlashTier1Bps = 0 },
	}
	for name, mutate := range cases {
		params := v1C2Recommended(t)
		mutate(&params)
		require.Errorf(t, params.Validate(), name)
	}
	// Positive cases: a 3% rate with triggers raised to fit, and a review
	// authority.
	params := v1C2Recommended(t)
	params.Verification.DefaultGrayRateHonestBps = 300
	params.Verification.DefaultGrayWindowTriggerCount = 12
	params.Verification.DefaultGrayProbeTriggerCount = 4
	params.Verification.DefaultGrayWatchTriggerCount = 9
	require.NoError(t, params.Validate())
	params.Verification.CheatReviewAuthority = "cosmos1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5lzv7xu"
	require.NoError(t, params.Validate())
	// A body below schema version 3 cannot carry C2 fields.
	old := DefaultTaskParams()
	old.Verification.GrayWindowSize = 100
	require.Error(t, old.Validate())
}

func TestV1C2FieldsAreFramedFromSchemaVersionThreeOnly(t *testing.T) {
	hash := func(p TaskParamsV1) string {
		body := shared.NewCanonicalFrameBuilderV1().Field(CanonicalTaskParamsTypedFields(p)...).Build()
		require.NoError(t, body.Err())
		digest, err := shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainTaskParamsV1)).Raw([]byte("c"), shared.Uint64BE(1)).Nested(body).Sum()
		require.NoError(t, err)
		return string(digest)
	}
	params := v1C2Recommended(t)
	before := hash(params)
	for name, mutate := range map[string]func(*TaskParamsV1){
		"gray window":   func(p *TaskParamsV1) { p.Verification.GrayWindowSize = 101 },
		"life cap":      func(p *TaskParamsV1) { p.Verification.MaxAuditLifecycleBlocks++ },
		"authority":     func(p *TaskParamsV1) { p.Verification.CheatReviewAuthority = "x" },
		"probe prune":   func(p *TaskParamsV1) { p.Cleanup.MaxProbeRootPrunePerBlock++ },
		"ledger prune":  func(p *TaskParamsV1) { p.Cleanup.MaxV1FaultLedgerPrunePerBlock++ },
		"refusal limit": func(p *TaskParamsV1) { p.Verification.ProbeRefusalThreshold++ },
	} {
		changed := params
		mutate(&changed)
		require.NotEqualf(t, before, hash(changed), name)
	}
}
