package app

import (
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"

	shared "github.com/TrueOpen/node/x/shared/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

var msgSetWithdrawAddressTypeURL = sdk.MsgTypeURL(&distrtypes.MsgSetWithdrawAddress{})

// msgSubmitEvidenceTypeURL is closed because the evidence module has no handler
// for submitted evidence: double signs come from CometBFT with the block.
const msgSubmitEvidenceTypeURL = "/cosmos.evidence.v1beta1.MsgSubmitEvidence"

// distributionWithdrawClosedCircuit blocks /cosmos.distribution.v1beta1.MsgSetWithdrawAddress
// at the MsgServiceRouter execution boundary for both direct transactions and
// governance proposals (including any pre-upgrade queued proposals), and
// MsgSubmitEvidence.
type distributionWithdrawClosedCircuit struct{}

func (distributionWithdrawClosedCircuit) IsAllowed(_ context.Context, typeURL string) (bool, error) {
	switch typeURL {
	case msgSetWithdrawAddressTypeURL, msgSubmitEvidenceTypeURL:
		return false, fmt.Errorf("%s is disabled", typeURL)
	}
	return true, nil
}

// installIsolatedOwnerBankRestriction registers a bank-layer SendRestrictionFn
// enforcing that registered one-time isolated session owner accounts:
//   - may only debit funds to the fee_collector module account (transaction fees)
//     or via x/task's scoped terminal session close sweep into task_escrow,
//     blocking MsgSend, MultiSend, escrow/bond/challenge funding, and any other debit;
//   - may never receive incoming transfers after atomic creation (admin_reserve is
//     transferred before the address is recorded in IsolatedOwnerAccounts).
func (app *App) installIsolatedOwnerBankRestriction() {
	feeCollectorAddr := app.AuthKeeper.GetModuleAddress(authtypes.FeeCollectorName)
	if len(feeCollectorAddr) == 0 {
		panic("fee_collector module address is required for isolated owner bank guard")
	}
	taskEscrowAddr := app.AuthKeeper.GetModuleAddress(shared.TaskEscrowModuleName)
	if len(taskEscrowAddr) == 0 {
		panic("task_escrow module address is required for isolated owner bank guard")
	}
	app.BankKeeper.AppendSendRestriction(func(ctx context.Context, fromAddr, toAddr sdk.AccAddress, _ sdk.Coins) (sdk.AccAddress, error) {
		fromIsolated, err := app.TaskKeeper.IsIsolatedOwnerAccount(ctx, fromAddr)
		if err != nil {
			return nil, err
		}
		if fromIsolated && !toAddr.Equals(feeCollectorAddr) && !taskkeeper.IsIsolatedReserveSweepAllowed(ctx, fromAddr, toAddr, taskEscrowAddr) {
			return nil, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated session owner accounts may only pay transaction fees")
		}
		toIsolated, err := app.TaskKeeper.IsIsolatedOwnerAccount(ctx, toAddr)
		if err != nil {
			return nil, err
		}
		if toIsolated {
			return nil, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("isolated session owner accounts cannot receive transfers")
		}
		return toAddr, nil
	})
}

type distributionWithdrawAddrChecker struct {
	distr   distrkeeper.Keeper
	staking *stakingkeeper.Keeper
}

// ProvideDistributionWithdrawAddrChecker exposes a bounded validator-set lookup
// of x/distribution withdraw addresses to x/task so CreateIsolatedSession never
// performs an unbounded scan over arbitrary DelegatorWithdrawAddr entries.
func ProvideDistributionWithdrawAddrChecker(distr distrkeeper.Keeper, staking *stakingkeeper.Keeper) tasktypes.DistributionWithdrawAddrChecker {
	return distributionWithdrawAddrChecker{distr: distr, staking: staking}
}

func (c distributionWithdrawAddrChecker) IsDistributionWithdrawAddress(ctx context.Context, addr sdk.AccAddress) (bool, error) {
	if len(addr) == 0 || c.staking == nil {
		return false, nil
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if gm := sdkCtx.GasMeter(); gm != nil && gm.Limit() != 0 && gm.GasRemaining() < 1024 {
		gm.ConsumeGas(1024, "iterator_open_guard")
	}
	validators, err := c.staking.GetAllValidators(ctx)
	if err != nil {
		return false, err
	}
	for _, val := range validators {
		valAddr, err := sdk.ValAddressFromBech32(val.OperatorAddress)
		if err != nil {
			continue
		}
		delAddr := sdk.AccAddress(valAddr)
		if delAddr.Equals(addr) {
			return true, nil
		}
		withdrawAddr, err := c.distr.GetDelegatorWithdrawAddr(ctx, delAddr)
		if err != nil {
			return false, err
		}
		if withdrawAddr.Equals(addr) {
			return true, nil
		}
	}
	return false, nil
}

type isolatedOwnerAnteGuard struct {
	task taskkeeper.Keeper
}

func newIsolatedOwnerAnteGuard(task taskkeeper.Keeper) sdk.AnteDecorator {
	return isolatedOwnerAnteGuard{task: task}
}

// AnteHandle rejects MsgSetWithdrawAddress unconditionally at O(1) ante time,
// closing both permissionless DelegatorWithdrawAddr table bloat and mempool
// front-running against MsgCreateIsolatedSession.
func (g isolatedOwnerAnteGuard) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	for _, msg := range tx.GetMsgs() {
		if _, ok := msg.(*distrtypes.MsgSetWithdrawAddress); ok {
			return ctx, tasktypes.ErrIsolatedOwnerAccountRestricted.Wrap("MsgSetWithdrawAddress is disabled")
		}
	}
	return next(ctx, tx, simulate)
}
