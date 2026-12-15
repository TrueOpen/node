package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
)

func c3HubFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := initFixture(t)
	genesis := types.DefaultGenesis()
	genesis.Params = genesis.Params.WithV1C3Recommended()
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))
	operator := sdk.AccAddress(bytes.Repeat([]byte{0x3c}, 20)).String()
	require.NoError(t, f.keeper.WriteServiceBondValue(f.ctx, types.NewServiceBondKey(operator), types.ServiceBondState{
		OperatorAddress: operator, ActiveBond: 100, EffectiveActiveBond: 100, Status: types.ServiceBondStatus_SERVICE_BOND_STATUS_ACTIVE, BondVersion: 1,
	}))
	return f, operator
}

func c3At(f *fixture, height int64) sdk.Context {
	return sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(height)
}

func TestV1C3VerifierMessagesNeedTheV1Protocol(t *testing.T) {
	f, operator := c3HubFixture(t)
	off := v1HubServer(f, staticTaskSafetyWindows{V1MaxVerifierInflightCap: 64})
	_, err := off.SetVerifierCapacity(c3At(f, 10), &types.MsgSetVerifierCapacity{OperatorAddress: operator, MaxConcurrentVerifications: 4})
	require.ErrorContains(t, err, "not enabled")
	_, err = off.SetVerifierServicePause(c3At(f, 10), &types.MsgSetVerifierServicePause{OperatorAddress: operator, Paused: true})
	require.ErrorContains(t, err, "not enabled")
	bond, err := f.keeper.ReadServiceBondValue(f.ctx, types.NewServiceBondKey(operator))
	require.NoError(t, err)
	require.Zero(t, bond.MaxConcurrentVerifications)
	require.False(t, bond.VerifierPaused)
}

func TestV1C3VerifierCapacityPauseAndReactivation(t *testing.T) {
	f, operator := c3HubFixture(t)
	server := v1HubServer(f, staticTaskSafetyWindows{V1ProtocolEnabled: true, V1MaxVerifierInflightCap: 64})
	read := func() types.ServiceBondState {
		bond, err := f.keeper.ReadServiceBondValue(f.ctx, types.NewServiceBondKey(operator))
		require.NoError(t, err)
		return bond
	}
	_, err := server.SetVerifierCapacity(c3At(f, 10), &types.MsgSetVerifierCapacity{OperatorAddress: operator, MaxConcurrentVerifications: 65})
	require.Error(t, err, "above max_verifier_inflight_cap")
	_, err = server.SetVerifierCapacity(c3At(f, 10), &types.MsgSetVerifierCapacity{OperatorAddress: operator, MaxConcurrentVerifications: 0})
	require.Error(t, err)
	_, err = server.SetVerifierCapacity(c3At(f, 10), &types.MsgSetVerifierCapacity{OperatorAddress: operator, MaxConcurrentVerifications: 16})
	require.NoError(t, err)
	require.Equal(t, uint32(16), read().MaxConcurrentVerifications)

	_, err = server.SetVerifierServicePause(c3At(f, 100), &types.MsgSetVerifierServicePause{OperatorAddress: operator, Paused: true})
	require.NoError(t, err)
	require.True(t, read().VerifierPaused)
	_, err = server.SetVerifierServicePause(c3At(f, 100+int64(types.RecommendedVerifierPauseCooldownBlocks)-1), &types.MsgSetVerifierServicePause{OperatorAddress: operator})
	require.ErrorContains(t, err, "may resume from height")
	_, err = server.SetVerifierServicePause(c3At(f, 100+int64(types.RecommendedVerifierPauseCooldownBlocks)), &types.MsgSetVerifierServicePause{OperatorAddress: operator})
	require.NoError(t, err)
	require.False(t, read().VerifierPaused)

	_, err = server.ReactivateVerifier(c3At(f, 200), &types.MsgReactivateVerifier{OperatorAddress: operator})
	require.ErrorContains(t, err, "not suspended")
	require.NoError(t, f.keeper.SuspendV1Verifier(c3At(f, 200), operator, 500))
	require.NoError(t, f.keeper.SuspendV1Verifier(c3At(f, 200), operator, 300), "an earlier end never shortens a suspension")
	require.Equal(t, uint64(500), read().VerifierSuspendedUntilHeight)
	_, err = server.ReactivateVerifier(c3At(f, 499), &types.MsgReactivateVerifier{OperatorAddress: operator})
	require.ErrorContains(t, err, "runs until")
	_, err = server.ReactivateVerifier(c3At(f, 500), &types.MsgReactivateVerifier{OperatorAddress: operator})
	require.NoError(t, err)
	require.False(t, read().VerifierAutoSuspended)

	_, err = server.SwitchServiceRoleLock(c3At(f, 600), &types.MsgSwitchServiceRoleLock{OperatorAddress: operator, NewRole: types.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_UNSPECIFIED})
	require.Error(t, err)
	_, err = server.SwitchServiceRoleLock(c3At(f, 600), &types.MsgSwitchServiceRoleLock{OperatorAddress: operator, NewRole: types.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER})
	require.ErrorContains(t, err, "obligations view", "without the Task obligations view no role change is accepted")
}

// Hub schema 3 frames service fields 30-32; schema 2 frames them not at all
// and refuses them set.
func TestV1C3HubParamsSchemaThree(t *testing.T) {
	params := types.DefaultHubParams()
	require.NoError(t, params.Validate())
	hash2, err := types.HubParamsHash("c", 1, params)
	require.NoError(t, err)
	withFields := params
	withFields.Service.MaxOperatorsPerEntity = 32
	require.ErrorContains(t, withFields.Validate(), "schema_version 3")
	three := params.WithV1C3Recommended()
	require.NoError(t, three.Validate())
	hash3, err := types.HubParamsHash("c", 1, three)
	require.NoError(t, err)
	require.NotEqual(t, hash2, hash3)
	changed := three
	changed.Service.VerifierPauseCooldownBlocks++
	hash3b, err := types.HubParamsHash("c", 1, changed)
	require.NoError(t, err)
	require.NotEqual(t, hash3, hash3b, "field 31 is framed at schema 3")
	require.NoError(t, types.ValidateV1C3HubParamsForV1(three))
	require.Error(t, types.ValidateV1C3HubParamsForV1(params))
	bad := three
	bad.Service.MaxOperatorsPerEntity = 129
	require.Error(t, bad.Validate())
}
