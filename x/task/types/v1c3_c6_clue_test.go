package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The C6 digest clue (BillingCheckVerdictV1 = 3, N-11) in the C3 panel
// judge: a valid reveal, judged on its metrics; any clue, even a unanimous
// one, sends the panel to the reference group; a member that revealed a clue
// is never a wrong voter on its billing check.
func TestV1PanelDigestClue(t *testing.T) {
	c := c3LogprobConfig()
	clue := BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB
	require.NoError(t, c.ValidateV1SampleShape(c3Sample(1_000, clue)))
	verdict, err := c.JudgeV1Sample(c3Sample(1_000, clue))
	require.NoError(t, err)
	require.Equal(t, vPass, verdict, "a clue is judged on its metrics, never a hard reject")
	agg := func(majority bool, samples ...V1Sample) V1PanelAggregate {
		return c.AggregateV1Panel(samples, verdictsOf(t, c, samples), majority)
	}
	for _, majority := range []bool{false, true} {
		samples := []V1Sample{c3Sample(1_000, clue), c3Sample(2_000, clue), c3Sample(3_000, clue)}
		if majority {
			samples[0].IsReference, samples[1].IsReference = true, true
		}
		out := agg(majority, samples...)
		require.False(t, out.Conclude, "a unanimous clue does not conclude (majority %v)", majority)
		require.Equal(t, ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_SPLIT_VERDICTS, out.ReferReason)
		out = agg(majority, c3Sample(1_000, c3Passed), c3Sample(2_000, c3Passed), c3Sample(3_000, clue))
		require.False(t, out.Conclude, "one clue sends the panel to the reference group (majority %v)", majority)
	}
	reference := c3Sample(1_000, c3Passed)
	require.False(t, c.V1ReferenceWrongVote(c3Sample(2_000, clue), reference), "a clue is not a wrong billing vote")
	require.True(t, c.V1ReferenceWrongVote(c3Sample(300_000, clue), reference), "a clue with deviating metrics still is")
	require.True(t, c.V1ReferenceWrongVote(c3Sample(2_000, c3Mismatch), reference))
}
