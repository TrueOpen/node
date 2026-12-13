package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

const (
	InvariantParameterVersions = "parameter_versions"
	InvariantValueEvidence     = "value_evidence"
	InvariantDispatchIndexes   = "dispatch_indexes"
	// InvariantEscrowReserved checks escrow custody against funded Session balances in O(1).
	InvariantEscrowReserved = "escrow_reserved"
	// InvariantEscrowReservedLedger reconstructs the running escrow balance total
	// from all Stream primaries during diagnostic checks (genesis, startup, export).
	InvariantEscrowReservedLedger = "escrow_reserved_ledger"

	// InvariantSessionOpenPending is the second one:
	//
	//	StreamState.open_pending_count == count(TaskBudgetState
	//	    where budget_status = RESERVED and the budget belongs to that session)
	//
	// The session binding is not duplicated on TaskBudgetState (it is keyed by
	// task_id alone), so it is resolved through the single authoritative
	// TaskCoreState.session_id.
	InvariantSessionOpenPending = "session_open_pending_count"

	// InvariantDeadlineIndexNonZeroHeight covers every height-keyed Task deadline
	// index.
	InvariantDeadlineIndexNonZeroHeight = "deadline_index_nonzero_height"

	// InvariantAuditPoolCustody checks, in O(1), that the audit pool module
	// account holds exactly what the audit pool ledger records (V1 protocol).
	// It passes trivially on a chain whose ledger does not exist.
	InvariantAuditPoolCustody = "audit_pool_custody"
)

// The fresh V1 store has no migration surface. The former
// store_schema_current invariant read StateVersionState + StoreMigrationState,
// both of which are deleted collections, so it is gone rather than stubbed.

type InvariantCheck struct {
	Name, Description string
	Check             func(context.Context) error
}

func (k Keeper) InvariantChecks() []InvariantCheck {
	return []InvariantCheck{
		{InvariantParameterVersions, "fixed object versions, history and derived counts/time indexes agree", k.EnsureParamsVersionInvariant},
		{InvariantValueEvidence, "compact value receipts and window indexes agree with accepted task authority", k.EnsureValueEvidenceInvariant},
		{InvariantDispatchIndexes, "dispatch primaries, open indexes, replay scopes and retention are bidirectional", k.EnsureDispatchInvariant},
		{InvariantEscrowReserved, "task escrow balance equals the tracked running sum of Session balances", k.EnsureEscrowReservedCustodyInvariant},
		{InvariantEscrowReservedLedger, "tracked escrow balance total equals a full recount of Session balances", k.EnsureEscrowReservedInvariant},
		{InvariantSessionOpenPending, "every stream open_pending_count equals its RESERVED task budget count", k.EnsureSessionOpenPendingInvariant},
		{InvariantDeadlineIndexNonZeroHeight, "no deadline index row sits at height 0", k.EnsureDeadlineIndexNonZeroHeightInvariant},
		{InvariantAuditPoolCustody, "audit pool account balance equals the audit pool ledger", k.ensureAuditPoolCustodyIfPresent},
	}
}

// EnsureDeadlineIndexNonZeroHeightInvariant asserts the one property of the
// deadline indexes that no correct writer can ever violate: addDeadlineIndex
// refuses height 0, because a row at height 0 is due at every height and the
// sweep would re-select it for the life of the chain. A review found sixteen Genesis
// rebuild sites that bypassed that floor.
//
// Deliberately narrow. "The row's Task primary still exists" is the other
// tempting assertion, but this list is registered with x/crisis and can halt the
// chain, and the ordering between retiring an index row and removing a compacted
// primary is a per-path lifecycle detail rather than a stated contract rule. An
// invariant that halts on an inferred property is worse than no invariant.
func (k Keeper) EnsureDeadlineIndexNonZeroHeightInvariant(ctx context.Context) error {
	sets := []struct {
		name string
		set  collections.KeySet[types.DeadlineIndexKey]
	}{
		{"value_evidence_window_close", k.ValueEvidenceWindowCloseIndex},
		{"infer_deadline_index", k.InferDeadlineIndex},
		{"verify_open_deadline_index", k.VerifyOpenDeadlineIndex},
		{"commit_deadline_index", k.CommitDeadlineIndex},
		{"reveal_deadline_index", k.RevealDeadlineIndex},
		{"verify_deadline_index", k.VerifyDeadlineIndex},
		{"settlement_deadline_index", k.SettlementDeadlineIndex},
		{"challenge_window_close_index", k.ChallengeWindowCloseIndex},
		{"evidence_cleanup_index", k.EvidenceCleanupIndex},
		{"task_terminal_summary_prune_index", k.TaskTerminalSummaryPruneIndex},
	}
	for _, entry := range sets {
		iter, err := entry.set.Iterate(ctx, nil)
		if err != nil {
			return err
		}
		for ; iter.Valid(); iter.Next() {
			key, err := iter.Key()
			if err != nil {
				iter.Close()
				return err
			}
			if key.K1() == 0 {
				iter.Close()
				return errorsmod.Wrapf(types.ErrInvariantBroken,
					"%s holds a row at height 0, which is due at every height", entry.name)
			}
		}
		if err := iter.Close(); err != nil {
			return err
		}
	}
	return nil
}

// EnsureCurrentStoreSchema is retained as the module bootstrap hook only. Fresh
// genesis has no schema/migration state to compare against, so the check now
// only asserts that the module has been initialized at all.
func (k Keeper) EnsureCurrentStoreSchema(ctx context.Context) error {
	if _, err := k.Params.Get(ctx); err != nil {
		return errorsmod.Wrap(types.ErrInvariantBroken, "task params are missing; the store was never initialized from genesis")
	}
	return nil
}

// reservedTaskBudgetTotals walks TaskBudget once and returns both the global
// RESERVED total and the per-session RESERVED row count.
//
// The per-session map is keyed by hex32(session_id), not by the raw store key: a
// []byte cannot be a Go map key, and the hex form is also what the invariant
// messages below print. It is an in-memory aggregation key only — nothing here
// reaches the store with it.
type reservedSessionTotals struct {
	count  uint32
	amount uint64
}

func (k Keeper) reservedTaskBudgetTotals(ctx context.Context) (uint64, map[string]reservedSessionTotals, error) {
	total := uint64(0)
	perSession := map[string]reservedSessionTotals{}

	iter, err := k.TaskBudget.Iterate(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		taskKey, err := iter.Key()
		if err != nil {
			return 0, nil, err
		}
		state, err := iter.Value()
		if err != nil {
			return 0, nil, err
		}
		if state.BudgetStatus != types.TaskBudgetStatus_TASK_BUDGET_STATUS_RESERVED {
			continue
		}
		reserved, err := shared.ParseAmount(state.ReservedAmount)
		if err != nil {
			return 0, nil, errorsmod.Wrapf(types.ErrInvariantBroken, "task %s reserved_amount is not canonical", hex32(taskKey))
		}
		next, overflow := checkedAddUint64(total, reserved)
		if overflow {
			return 0, nil, errorsmod.Wrap(types.ErrInvariantBroken, "reserved task budget total overflow")
		}
		total = next

		core, err := k.TaskCore.Get(ctx, taskKey)
		if err != nil {
			return 0, nil, errorsmod.Wrapf(types.ErrInvariantBroken, "task %s has a RESERVED budget without a TaskCore row", hex32(taskKey))
		}
		sessionKey, err := sessionStoreKey(core.SessionId)
		if err != nil {
			return 0, nil, err
		}
		sessionHex := hex32(sessionKey)
		if perSession[sessionHex].count == ^uint32(0) {
			return 0, nil, errorsmod.Wrap(types.ErrInvariantBroken, "session RESERVED budget count overflow")
		}
		entry := perSession[sessionHex]
		entry.count++
		entry.amount, overflow = checkedAddUint64(entry.amount, reserved)
		if overflow {
			return 0, nil, errorsmod.Wrap(types.ErrInvariantBroken, "Session reserved amount overflows")
		}
		perSession[sessionHex] = entry
	}
	return total, perSession, nil
}

func (k Keeper) adjustEscrowBalanceTotalIfTracked(ctx context.Context, oldBalance, newBalance uint64) error {
	if oldBalance == newBalance {
		return nil
	}
	has, err := k.EscrowBalanceTotal.Has(ctx)
	if err != nil || !has {
		return err
	}
	cur, err := k.EscrowBalanceTotal.Get(ctx)
	if err != nil {
		return err
	}
	if cur < oldBalance {
		return errorsmod.Wrapf(types.ErrInvariantBroken, "escrow_balance_total %d underflows old stream balance %d", cur, oldBalance)
	}
	next, overflow := checkedAddUint64(cur-oldBalance, newBalance)
	if overflow {
		return errorsmod.Wrap(types.ErrInvariantBroken, "escrow_balance_total overflows")
	}
	return k.EscrowBalanceTotal.Set(ctx, next)
}

func (k Keeper) recomputeEscrowStreamTotal(ctx context.Context) (uint64, error) {
	var total uint64
	iter, err := k.Stream.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		stored, err := iter.Value()
		if err != nil {
			return 0, err
		}
		stream, err := k.ProjectStreamStore(stored)
		if err != nil {
			return 0, err
		}
		balance, err := shared.ParseAmount(stream.Balance)
		if err != nil {
			return 0, err
		}
		next, overflow := checkedAddUint64(total, balance)
		if overflow {
			return 0, errorsmod.Wrap(types.ErrInvariantBroken, "Session balance total overflows")
		}
		total = next
	}
	return total, nil
}

// RebuildEscrowBalanceTotal deterministically recounts all Stream balances and
// stores the running EscrowBalanceTotal singleton (called by InitGenesis and
// chain upgrade handlers; R2-node-06).
func (k Keeper) RebuildEscrowBalanceTotal(ctx context.Context) (uint64, error) {
	return k.rebuildEscrowBalanceTotal(ctx)
}

func (k Keeper) rebuildEscrowBalanceTotal(ctx context.Context) (uint64, error) {
	total, err := k.recomputeEscrowStreamTotal(ctx)
	if err != nil {
		return 0, err
	}
	if err := k.EscrowBalanceTotal.Set(ctx, total); err != nil {
		return 0, err
	}
	return total, nil
}

func (k Keeper) readEscrowBalanceTotalReadOnly(ctx context.Context) (uint64, error) {
	total, err := k.EscrowBalanceTotal.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return total, err
}

func (k Keeper) ensureEscrowBankMatchesTotal(ctx context.Context, total uint64) error {
	denom := k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).BusinessDenom
	if denom == "" {
		return errorsmod.Wrap(types.ErrInvariantBroken, "business denom is unavailable")
	}
	actual := k.bankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(shared.TaskEscrowModuleName), denom).Amount
	if !actual.Equal(sdkmath.NewIntFromUint64(total)) {
		return errorsmod.Wrapf(types.ErrInvariantBroken, "task escrow balance %s does not match the RESERVED task budget total %d", actual, total)
	}
	return nil
}

// EnsureEscrowReservedCustodyInvariant checks the escrow funding equation in O(1)
// per block against the incrementally maintained EscrowBalanceTotal singleton.
// It is strictly read-only (never mutates KVStore; R2-node-06): if the counter
// key is deleted while escrow holds funds, total=0 mismatches actual>0 and fails closed.
func (k Keeper) EnsureEscrowReservedCustodyInvariant(ctx context.Context) error {
	total, err := k.readEscrowBalanceTotalReadOnly(ctx)
	if err != nil {
		return err
	}
	return k.ensureEscrowBankMatchesTotal(ctx, total)
}

// EnsureEscrowReservedInvariant recounts all Stream balances (for diagnostic,
// startup, import/export, and direct unit-test checks) and verifies agreement
// with both EscrowBalanceTotal (when initialized) and the task_escrow module account.
func (k Keeper) EnsureEscrowReservedInvariant(ctx context.Context) error {
	total, err := k.recomputeEscrowStreamTotal(ctx)
	if err != nil {
		return err
	}
	if has, err := k.EscrowBalanceTotal.Has(ctx); err != nil {
		return err
	} else if has {
		tracked, err := k.EscrowBalanceTotal.Get(ctx)
		if err != nil {
			return err
		}
		if tracked != total {
			return errorsmod.Wrapf(types.ErrInvariantBroken, "tracked escrow_balance_total %d disagrees with Stream balance sum %d", tracked, total)
		}
	}
	return k.ensureEscrowBankMatchesTotal(ctx, total)
}

// EnsureSessionOpenPendingInvariant checks the session open-pending equation. It is bidirectional: a
// stream whose counter disagrees with its RESERVED rows fails, and a RESERVED
// budget whose session has no stream row fails too (that combination is what
// would let a CLOSED session leave frozen funds behind).
func (k Keeper) EnsureSessionOpenPendingInvariant(ctx context.Context) error {
	_, perSession, err := k.reservedTaskBudgetTotals(ctx)
	if err != nil {
		return err
	}

	iter, err := k.Stream.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		sessionKey, err := iter.Key()
		if err != nil {
			return err
		}
		stored, err := iter.Value()
		if err != nil {
			return err
		}
		stream, err := k.ProjectStreamStore(stored)
		if err != nil {
			return err
		}
		sessionHex := hex32(sessionKey)
		reservedRows := perSession[sessionHex]
		frozen, err := shared.ParseAmount(stream.FrozenTotal)
		if err != nil || frozen != reservedRows.amount {
			return errorsmod.Wrapf(types.ErrInvariantBroken, "Session %s frozen_total does not match RESERVED budgets", sessionHex)
		}
		if stream.OpenPendingCount != reservedRows.count {
			return errorsmod.Wrapf(types.ErrInvariantBroken,
				"session %s open_pending_count %d does not match its %d RESERVED task budgets",
				sessionHex, stream.OpenPendingCount, reservedRows.count)
		}
		// IDLE/CLOSED requires open_pending_count == 0.
		if stream.OpenPendingCount != 0 && stream.Status != types.SessionStatus_SESSION_STATUS_ACTIVE {
			return errorsmod.Wrapf(types.ErrInvariantBroken,
				"session %s is %s with %d in-flight orders", sessionHex, stream.Status, stream.OpenPendingCount)
		}
		delete(perSession, sessionHex)
	}
	for sessionHex, reservedRows := range perSession {
		return errorsmod.Wrapf(types.ErrInvariantBroken,
			"session %s has %d RESERVED task budgets but no stream row", sessionHex, reservedRows.count)
	}
	return nil
}
