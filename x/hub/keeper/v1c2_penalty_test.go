package keeper_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// A V1 cheat waterfall: the slash leaves the bond for the security fund,
// which pays the unpaid routing fee and the audit pool's subsidy first and
// keeps the rest; a replay moves nothing; the summary needs no fault row.
func TestV1PenaltyWaterfallConservesFunds(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	identity := hubIdentity(t, 232)
	operator := identity.Address
	const bond = uint64(1_000_000)
	registerCortexNodeIdentityForTest(t, f, operator, identity, bond, 2, 1)
	activateServiceBondForTest(t, f, operator, 1)
	_, _, err := f.keeper.BeginServiceUnstake(f.ctx, operator, 200_000, 10)
	require.NoError(t, err)

	base, err := f.keeper.V1BondSlashBase(f.ctx, operator)
	require.NoError(t, err)
	require.Equal(t, bond, base, "active plus unbonding")

	payee := hubIdentity(t, 233).Address
	taskID := bytes.Repeat([]byte{0xa7}, 32)
	request := types.V1WorkerPenaltyRequest{
		OperatorAddress: operator, TaskID: taskID, SourceID: bytes.Repeat([]byte{0xb7}, 32), Requested: 100_000, Height: 30,
		Destination: types.SlashDestination_SLASH_DESTINATION_V1_CHEAT_WATERFALL,
		Payouts:     []types.V1PenaltyPayout{{Beneficiary: payee, Amount: 2}, {ToAuditPool: true, Amount: 50}},
	}
	beforeBond := f.bank.moduleBalance(types.ServiceBondModuleName)
	result, err := f.keeper.ApplyV1WorkerPenalty(f.ctx, request)
	require.NoError(t, err)
	require.Equal(t, uint64(100_000), result.Applied)
	require.Equal(t, []uint64{2, 50}, result.PayoutsPaid)
	require.Equal(t, uint64(100_000-52), result.ToSecurityFund)
	require.Equal(t, beforeBond-100_000, f.bank.moduleBalance(types.ServiceBondModuleName))
	require.Equal(t, uint64(2), f.bank.moduleBalance(types.RewardsModuleName))
	require.Equal(t, uint64(50), f.bank.moduleBalance(types.AuditPoolModuleName))
	require.Equal(t, result.ToSecurityFund, f.bank.moduleBalance(types.SecurityFundModuleName))
	fund, err := f.keeper.SecurityFund.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(result.ToSecurityFund), fund.Balance, "the ledger equals the account")
	require.NoError(t, f.keeper.EnsureSlashSummaryInvariant(f.ctx))
	require.NoError(t, f.keeper.EnsureServiceBondInvariant(f.ctx))
	require.NoError(t, f.keeper.EnsureRewardsEarningsInvariant(f.ctx))

	replay, err := f.keeper.ApplyV1WorkerPenalty(f.ctx, request)
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	require.Equal(t, result.ToSecurityFund, f.bank.moduleBalance(types.SecurityFundModuleName))

	// A claw-back into the security fund takes no payouts.
	clawback := request
	clawback.SourceID = bytes.Repeat([]byte{0xb8}, 32)
	clawback.Destination = types.SlashDestination_SLASH_DESTINATION_SECURITY_FUND
	_, err = f.keeper.ApplyV1WorkerPenalty(f.ctx, clawback)
	require.Error(t, err)
	clawback.Payouts = nil
	clawback.Requested = 1_000
	claw, err := f.keeper.ApplyV1WorkerPenalty(f.ctx, clawback)
	require.NoError(t, err)
	require.Equal(t, uint64(1_000), claw.ToSecurityFund)
	bad := request
	bad.SourceID = bytes.Repeat([]byte{0xb9}, 32)
	bad.Destination = types.SlashDestination_SLASH_DESTINATION_TREASURY
	_, err = f.keeper.ApplyV1WorkerPenalty(f.ctx, bad)
	require.Error(t, err)

	exported, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, exported.Validate(), "a V1 penalty summary without a fault row exports and validates")

	// The summary uses its own source kind and Task removes it later.
	key := types.NewSlashSummaryKey(types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, request.SourceID, 0)
	summary, err := f.keeper.ReadSlashSummaryValue(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, types.SlashSourceKind_SLASH_SOURCE_KIND_V1_PENALTY, summary.SourceKind)
	_, err = f.keeper.ReadSlashSummaryValue(f.ctx, types.NewSlashSummaryKey(types.SlashSourceKind_SLASH_SOURCE_KIND_ROLE_FAULT, request.SourceID, 0))
	require.Error(t, err, "no role-fault namespace row")
	require.NoError(t, f.keeper.DeleteV1PenaltySummary(f.ctx, request.SourceID))
	_, err = f.keeper.ReadSlashSummaryValue(f.ctx, key)
	require.Error(t, err)
	require.NoError(t, f.keeper.EnsureSlashSummaryInvariant(f.ctx))

	require.NoError(t, f.keeper.SetV1Tombstone(f.ctx, operator, 40))
	tombstoned, err := f.keeper.IsTombstoned(f.ctx, operator)
	require.NoError(t, err)
	require.True(t, tombstoned)
}

func TestV1PendingCheatPauseReasonIsDefined(t *testing.T) {
	require.Equal(t, uint32(8), types.WorkerPauseReasonPendingCheat)
	require.Equal(t, uint32(1|2|4|8), types.WorkerPauseReasonsMask)
}
