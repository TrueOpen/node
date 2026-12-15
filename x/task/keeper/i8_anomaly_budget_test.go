package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// i8UseAnomalyBudget makes the task's frozen profile name the anomaly-budget
// selectors (the stored snapshot hash is kept, as compareLogprob does), and
// the task assignment the matching aggregation.
func i8UseAnomalyBudget(t *testing.T, f *v1C3Fixture) {
	t.Helper()
	hub := f.keeper.hubKeeper.(c3HubStub).v1HubStub.anchorOnlyHubStub.anchorHubStub.verificationHubStub
	vp := &hub.profile.ExecutionSnapshot.VerificationProfile
	vp.JudgmentFunctionVersion = shared.JudgmentFunctionVersionAnomalyBudgetV1
	vp.MetricAggregateProofVersion = shared.MetricAggregateProofVersionAnomalyBudgetV1
	a, err := f.keeper.ReadTaskAssignment(f.ctx, f.taskKey)
	require.NoError(t, err)
	a.MetricAggregateProofVersion = shared.MetricAggregateProofVersionAnomalyBudgetV1
	require.NoError(t, f.keeper.WriteTaskAssignment(f.ctx, f.taskKey, a))
}

func i8VoteVerdict(t *testing.T, f *v1C3Fixture, verifier string) types.V1SampleVerdictV1 {
	t.Helper()
	votes, err := f.keeper.v1PanelVotes(f.ctx, f.taskID)
	require.NoError(t, err)
	for _, v := range votes {
		if v.Verifier == verifier {
			require.True(t, v.Revealed, verifier)
			return v.SampleVerdict
		}
	}
	t.Fatalf("no vote of %s", verifier)
	return 0
}

// I8: the panel judges by the frozen profile's judgment function. Under the
// anomaly-budget selectors a summary outside the budget's range (an uncapped
// mean, M1) is refused at reveal, and 9 missing of 10 positions (over
// t(10) = 8, H1) is a hard reject; under the V1 selectors the same 9 missing
// positions are GRAY, as before.
func TestI8PanelJudgesByTheProfileJudgment(t *testing.T) {
	for _, budget := range []bool{false, true} {
		f := newV1C3Fixture(t)
		f.allowPurePanels(t)
		for tag := byte(0xb1); tag <= 0xb8; tag++ {
			f.addVerifier(t, c3Addr(tag))
		}
		f.sampleAndLock(t)
		if budget {
			i8UseAnomalyBudget(t, f)
		}
		cfg, err := f.keeper.v1PanelJudgeConfig(f.ctx, f.panel(t))
		require.NoError(t, err)
		require.Equal(t, budget, cfg.AnomalyBudget)

		primaries := f.panel(t).PrimaryVerifiers
		uncapped := c3Pass()
		uncapped.mean = 1_000_001
		missing := c3Pass()
		missing.mean, missing.missing = 0, 9
		results := []c3Result{uncapped, missing, missing}
		for i, verifier := range primaries {
			require.NoError(t, f.commit(t, verifier, results[i], uint64(20+i)))
		}
		err = f.reveal(t, primaries[0], uncapped, 30)
		if budget {
			require.ErrorContains(t, err, "caps the mean")
		} else {
			require.NoError(t, err)
			require.Equal(t, types.V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT, i8VoteVerdict(t, f, primaries[0]))
		}
		require.NoError(t, f.reveal(t, primaries[1], missing, 31))
		want := types.V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_GRAY
		if budget {
			want = types.V1SampleVerdictV1_V1_SAMPLE_VERDICT_V1_HARD_REJECT
		}
		require.Equal(t, want, i8VoteVerdict(t, f, primaries[1]), "budget=%v", budget)
	}
}
