package keeper

import (
	"context"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

type c3ServiceBinding struct {
	operator string
	active   bool
}

type c3ServiceResolverHubStub struct {
	c3HubStub
	byService map[string]c3ServiceBinding
}

func (s c3ServiceResolverHubStub) ResolveActiveCortexServiceOperator(
	ctx context.Context,
	serviceAddress string,
) (string, hubtypes.ServiceRoleLockV1, bool) {
	b, ok := s.byService[serviceAddress]
	if !ok || !b.active || b.operator == "" {
		return "", 0, false
	}
	bond, exists, err := s.V1VerifierBond(ctx, b.operator)
	if err != nil || !exists || bond.ActiveBond == 0 || !hubtypes.IsLiveServiceBondStatus(bond.Status) {
		return "", 0, false
	}
	return b.operator, bond.RoleLock, true
}

func setupV1C3WithDualAddressReference(
	t *testing.T,
	refOperator string,
	refService string,
	roleLock hubtypes.ServiceRoleLockV1,
	serviceActive bool,
) (*v1C3Fixture, []string, *c3ServiceResolverHubStub) {
	t.Helper()
	f := newV1C3Fixture(t)
	f.addRow(refOperator, roleLock, 2_000)
	f.addReference(t, refOperator)

	outlier := c3Pass()
	outlier.mean = 400_000
	results := [3]c3Result{c3Pass(), c3Pass(), outlier}
	primaries := threePanel(t, f, results)
	for i, verifier := range primaries {
		require.NoError(t, f.reveal(t, verifier, results[i], uint64(30+i)))
	}
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)

	resolver := &c3ServiceResolverHubStub{
		c3HubStub: f.keeper.hubKeeper.(c3HubStub),
		byService: map[string]c3ServiceBinding{
			refService: {operator: refOperator, active: serviceActive},
		},
	}
	k := f.keeper
	k.hubKeeper = resolver
	require.NoError(t, k.WireV1Audit())
	f.keeper = k
	f.server = msgServer{k: k}
	return f, primaries, resolver
}

func TestSubmitReferenceVerdictDualAddressOperatorAndServiceSigner(t *testing.T) {
	refOperator := c3Addr(0xe1)
	refService := c3Addr(0xf1)
	require.NotEqual(t, refOperator, refService)

	// 1. Hot CurrentServiceAddress signs MsgSubmitReferenceVerdict on behalf of refOperator:
	// resolves to canonical refOperator, concludes panel, attributes EventV1PanelConcluded to refOperator,
	// and rejects any duplicate submission from either refOperator or refService.
	f, primaries, _ := setupV1C3WithDualAddressReference(
		t,
		refOperator,
		refService,
		hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER,
		true,
	)
	ref := c3Pass()
	ctx40 := f.at(40)
	resp, err := f.server.SubmitReferenceVerdict(ctx40, &types.MsgSubmitReferenceVerdict{
		TaskId:               f.taskID,
		ReferenceOperator:    refService,
		MetricSummary:        ref.summary(),
		BillingCheckVerdict:  ref.billing,
		VerifiedBillingUnits: ref.units,
	})
	require.NoError(t, err)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, resp.Conclusion)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
	penalties := f.penalties(t)
	require.Len(t, penalties, 1)
	require.Equal(t, primaries[2], penalties[0].Verifier)

	// Verify EventV1PanelConcluded records the canonical OperatorAddress rather than the hot service address.
	sdkCtx40 := sdk.UnwrapSDKContext(ctx40)
	foundConcluded := false
	for _, ev := range sdkCtx40.EventManager().Events() {
		if ev.Type == "task.v1.EventV1PanelConcluded" {
			for _, attr := range ev.Attributes {
				if attr.Key == "reference_operator" {
					require.Contains(t, attr.Value, refOperator)
					require.NotContains(t, attr.Value, refService)
					foundConcluded = true
				}
			}
		}
	}
	require.True(t, foundConcluded, "EventV1PanelConcluded must record canonical reference_operator")

	// Duplicate submissions (whether signed by refOperator or refService) are rejected once concluded.
	_, err = f.server.SubmitReferenceVerdict(f.at(41), &types.MsgSubmitReferenceVerdict{
		TaskId:               f.taskID,
		ReferenceOperator:    refOperator,
		MetricSummary:        ref.summary(),
		BillingCheckVerdict:  ref.billing,
		VerifiedBillingUnits: ref.units,
	})
	require.Error(t, err)
	_, err = f.server.SubmitReferenceVerdict(f.at(41), &types.MsgSubmitReferenceVerdict{
		TaskId:               f.taskID,
		ReferenceOperator:    refService,
		MetricSummary:        ref.summary(),
		BillingCheckVerdict:  ref.billing,
		VerifiedBillingUnits: ref.units,
	})
	require.Error(t, err)

	// 2. Direct OperatorAddress signing continues to work under dual-address separation.
	fOp, _, _ := setupV1C3WithDualAddressReference(
		t,
		refOperator,
		refService,
		hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_UNSPECIFIED,
		true,
	)
	_, err = fOp.server.SubmitReferenceVerdict(fOp.at(40), &types.MsgSubmitReferenceVerdict{
		TaskId:               fOp.taskID,
		ReferenceOperator:    refOperator,
		MetricSummary:        ref.summary(),
		BillingCheckVerdict:  ref.billing,
		VerifiedBillingUnits: ref.units,
	})
	require.NoError(t, err)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, fOp.meta(t).Conclusion)

	// 3. Inactive service key, unbonded operator, Worker-locked operator, or non-reference service address are rejected.
	fInactive, _, _ := setupV1C3WithDualAddressReference(
		t,
		refOperator,
		refService,
		hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER,
		false,
	)
	_, err = fInactive.server.SubmitReferenceVerdict(fInactive.at(40), &types.MsgSubmitReferenceVerdict{
		TaskId:               fInactive.taskID,
		ReferenceOperator:    refService,
		MetricSummary:        ref.summary(),
		BillingCheckVerdict:  ref.billing,
		VerifiedBillingUnits: ref.units,
	})
	require.ErrorContains(t, err, "not an active reference Verifier")

	fWorkerLocked, _, resolverWL := setupV1C3WithDualAddressReference(
		t,
		refOperator,
		refService,
		hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER,
		true,
	)
	row := resolverWL.c3.rows[refOperator]
	row.RoleLock = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER
	resolverWL.c3.rows[refOperator] = row
	_, err = fWorkerLocked.server.SubmitReferenceVerdict(fWorkerLocked.at(40), &types.MsgSubmitReferenceVerdict{
		TaskId:               fWorkerLocked.taskID,
		ReferenceOperator:    refService,
		MetricSummary:        ref.summary(),
		BillingCheckVerdict:  ref.billing,
		VerifiedBillingUnits: ref.units,
	})
	require.ErrorContains(t, err, "not an active reference Verifier")
}
