package keeper

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
)

func TestDepositShieldRequiresActiveCircuit(t *testing.T) {
	env := newShieldTestEnv(t)
	ms := NewMsgServerImpl(env.k)
	addrCodec := env.k.AddressCodec()

	depositorRaw := bytes.Repeat([]byte{0x31}, 20)
	depositorBech32, err := addrCodec.BytesToString(depositorRaw)
	require.NoError(t, err)
	const initialBalance = uint64(50_000_000)
	env.bank.setBalance(sdk.AccAddress(depositorRaw), initialBalance)

	params, err := env.k.Params.Get(env.ctx)
	require.NoError(t, err)
	require.False(t, params.ShieldPaused)

	// 1. No circuits registered (shield_paused = false, circuits = []) -> deposit must be rejected.
	_, err = ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: deterministicCommitment(1),
	})
	require.ErrorIs(t, err, types.ErrCircuitNotActive)
	require.Equal(t, initialBalance, env.bank.balance(sdk.AccAddress(depositorRaw)))

	// 2. Non-withdrawal circuit alone (e.g. MERGE_SPLIT only) -> deposit must still be rejected.
	mergeRec, _ := makeSyntheticCircuit(t, 3, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT, 2, 2)
	require.NoError(t, env.k.RegisterCircuit(env.ctx, mergeRec))

	_, err = ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: deterministicCommitment(2),
	})
	require.ErrorIs(t, err, types.ErrCircuitNotActive)

	// 3. Withdrawal-capable circuit registered for a future height -> deposit rejected before activation height.
	futureRec, _ := makeSyntheticCircuit(t, 4, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW, 1, 1)
	futureRec.ActivatedHeight = uint64(env.ctx.BlockHeight()) + 50
	require.NoError(t, env.k.RegisterCircuit(env.ctx, futureRec))

	_, err = ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: deterministicCommitment(3),
	})
	require.ErrorIs(t, err, types.ErrCircuitNotActive)

	// 4. Register an active UNIVERSAL_JOIN_SPLIT circuit at current height -> deposit succeeds.
	activeRec, _ := makeSyntheticCircuit(t, 5, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, 2, 2)
	activeRec.ActivatedHeight = uint64(env.ctx.BlockHeight())
	require.NoError(t, env.k.RegisterCircuit(env.ctx, activeRec))

	depResp, err := ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: deterministicCommitment(4),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(0), depResp.LeafIndex)

	// 5. Transitioning the active withdrawal-capable circuit to WITHDRAW_ONLY blocks new deposits.
	_, err = ms.UpdateShieldCircuitStatus(env.ctx, &types.MsgUpdateShieldCircuitStatus{
		Authority:      env.authority,
		CircuitVersion: 5,
		Status:         types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
	})
	require.NoError(t, err)

	_, err = ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: deterministicCommitment(5),
	})
	require.ErrorIs(t, err, types.ErrCircuitNotActive)
}

func TestValidateGenesisOperationalSafety(t *testing.T) {
	// DefaultParams() must remain untouched for historical consensus compatibility.
	require.False(t, types.DefaultParams().ShieldPaused)

	gs := *types.DefaultGenesis()
	require.ErrorIs(t, types.ValidateGenesisOperationalSafety(gs), types.ErrCircuitNotActive)

	pausedGS := gs
	pausedGS.Params.ShieldPaused = true
	require.NoError(t, types.ValidateGenesisOperationalSafety(pausedGS))

	mergeOnlyGS := gs
	mergeRec, _ := makeSyntheticCircuit(t, 3, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT, 2, 2)
	mergeOnlyGS.Circuits = []types.ShieldCircuitRecordV1{mergeRec}
	require.ErrorIs(t, types.ValidateGenesisOperationalSafety(mergeOnlyGS), types.ErrCircuitNotActive)

	withdrawOnlyGS := gs
	withdrawRec, _ := makeSyntheticCircuit(t, 4, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW, 1, 1)
	withdrawRec.Status = types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY
	withdrawOnlyGS.Circuits = []types.ShieldCircuitRecordV1{withdrawRec}
	require.ErrorIs(t, types.ValidateGenesisOperationalSafety(withdrawOnlyGS), types.ErrCircuitNotActive)

	activeGS := gs
	activeRec, _ := makeSyntheticCircuit(t, 5, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, 2, 2)
	activeGS.Circuits = []types.ShieldCircuitRecordV1{activeRec}
	require.NoError(t, types.ValidateGenesisOperationalSafety(activeGS))
}
