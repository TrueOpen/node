package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C1: genesis. Primary rows are exported; the two due indexes,
// the draw queue and the collecting-height index are rebuilt from them on
// import and cross-checked against the rows that count them.

func (k Keeper) v1Address(raw types.AddrKey) (string, error) {
	return k.addressCodec.BytesToString(raw)
}

func v1CollectMap[K, V any](ctx context.Context, store collections.Map[K, V], visit func(K, V) error) error {
	iter, err := store.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		kv, err := iter.KeyValue()
		if err != nil {
			return err
		}
		if err := visit(kv.Key, kv.Value); err != nil {
			return err
		}
	}
	return nil
}

func (k Keeper) exportV1Genesis(ctx context.Context, genesis *types.GenesisState) error {
	if schedule, err := k.V1.PeriodBase.Get(ctx); err == nil {
		genesis.SettlementPeriodBase = &schedule
	} else if !errIsNotFound(err) {
		return err
	}
	if clock, found, err := k.v1Clock(ctx); err != nil {
		return err
	} else if found {
		genesis.OutagePauseClock = &clock
	}
	if ledger, err := k.V1.PoolLedger.Get(ctx); err == nil {
		genesis.AuditPoolLedger = &ledger
	} else if !errIsNotFound(err) {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.Arrears, func(_ uint64, row types.VerifierArrearsState) error {
		genesis.VerifierArrears = append(genesis.VerifierArrears, row)
		return nil
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.ArrearsQuarantine, func(_ uint64, row types.VerifierArrearsState) error {
		genesis.QuarantinedVerifierArrears = append(genesis.QuarantinedVerifierArrears, row)
		return nil
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.AuditMeta, func(_ types.TaskKey, row types.TaskAuditMetaState) error {
		genesis.TaskAuditMetas = append(genesis.TaskAuditMetas, row)
		return nil
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.DrawHeight, func(_ uint64, row types.DrawHeightSeedState) error {
		genesis.DrawHeightStates = append(genesis.DrawHeightStates, row)
		return nil
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.WorkerFloor, func(key collections.Pair[types.AddrKey, uint64], value uint64) error {
		worker, err := k.v1Address(key.K1())
		genesis.WorkerPeriodFloors = append(genesis.WorkerPeriodFloors, types.WorkerPeriodFloorState{
			Worker: worker, Period: key.K2(), FloorAmount: shared.NewAmount(value)})
		return err
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.WorkerSeq, func(key collections.Pair[types.AddrKey, uint64], value uint64) error {
		worker, err := k.v1Address(key.K1())
		genesis.WorkerPeriodDispatchSeqs = append(genesis.WorkerPeriodDispatchSeqs, types.WorkerPeriodDispatchSeqState{
			Worker: worker, Period: key.K2(), LastSeq: value})
		return err
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.WorkerSlowCnt, func(key collections.Pair[types.AddrKey, uint64], value uint32) error {
		worker, err := k.v1Address(key.K1())
		genesis.WorkerPeriodSlowUncheckedCounts = append(genesis.WorkerPeriodSlowUncheckedCounts, types.WorkerPeriodSlowUncheckedState{
			Worker: worker, Period: key.K2(), Count: value})
		return err
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.BuilderOpsCnt, func(key collections.Pair[types.AddrKey, uint64], value uint64) error {
		builder, err := k.v1Address(key.K1())
		genesis.BuilderPeriodOpsForceCounts = append(genesis.BuilderPeriodOpsForceCounts, types.BuilderPeriodOpsForceState{
			Builder: builder, Period: key.K2(), Count: value})
		return err
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.Fenwick, func(key collections.Triple[types.AddrKey, uint64, uint32], node types.WorkerPeriodFenwickNodeState) error {
		worker, err := k.v1Address(key.K1())
		genesis.WorkerPeriodFenwicks = append(genesis.WorkerPeriodFenwicks, types.WorkerPeriodFenwickNodeState{
			Worker: worker, Period: key.K2(), TreeIndex: key.K3(), ReceiptCount: node.ReceiptCount, GrossRevenue: node.GrossRevenue})
		return err
	}); err != nil {
		return err
	}
	if err := v1CollectMap(ctx, k.V1.BuilderHeartbeat, func(key types.AddrKey, value uint64) error {
		builder, err := k.v1Address(key)
		genesis.BuilderHeartbeats = append(genesis.BuilderHeartbeats, types.BuilderHeartbeatState{Builder: builder, LastHeartbeatHeight: value})
		return err
	}); err != nil {
		return err
	}
	iter, err := k.V1.PruneDue.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		key, err := iter.Key()
		if err != nil {
			return err
		}
		actor, builder := key.K2(), false
		if v1IsBuilderPruneActor(actor) {
			actor, builder = actor[1:], true
		}
		address, err := k.v1Address(actor)
		if err != nil {
			return err
		}
		genesis.WorkerPeriodPruneDues = append(genesis.WorkerPeriodPruneDues, types.WorkerPeriodPruneDueState{
			DueHeight: key.K1(), Worker: address, Period: key.K3(), Builder: builder})
	}
	// C2: consequences and the Worker-side state machine.
	if err := k.exportV1C2Genesis(ctx, genesis); err != nil {
		return err
	}
	// C3: the Verifier panel and the reference group.
	if err := k.exportV1C3Genesis(ctx, genesis); err != nil {
		return err
	}
	// C5: the probe refusal ledgers and the probe root holds.
	if err := k.exportV1C5Genesis(ctx, genesis); err != nil {
		return err
	}
	// Package B: material reports and manual outage declaration rows.
	return k.exportV1PBGenesis(ctx, genesis)
}

func (k Keeper) initV1Genesis(ctx context.Context, genesis types.GenesisState) error {
	if err := types.ValidateV1Genesis(genesis); err != nil {
		return err
	}
	if genesis.Params.Verification.V1ProtocolEnabled && !k.V1AuditWired() {
		return errorsmod.Wrap(types.ErrV1AuditNotWired, "a genesis cannot start with the V1 protocol enabled before the audit conclusion hooks (C2, C3) are bound")
	}
	if genesis.SettlementPeriodBase != nil {
		if err := k.V1.PeriodBase.Set(ctx, *genesis.SettlementPeriodBase); err != nil {
			return err
		}
	} else if err := k.v1EnsurePeriodSchedule(ctx, genesis.Params); err != nil {
		return err
	}
	if genesis.OutagePauseClock != nil {
		if err := k.V1.OutageClock.Set(ctx, *genesis.OutagePauseClock); err != nil {
			return err
		}
	}
	if genesis.AuditPoolLedger != nil {
		if err := k.V1.PoolLedger.Set(ctx, *genesis.AuditPoolLedger); err != nil {
			return err
		}
	}
	for _, row := range genesis.VerifierArrears {
		if err := k.V1.Arrears.Set(ctx, row.Seq, row); err != nil {
			return err
		}
	}
	for _, row := range genesis.QuarantinedVerifierArrears {
		if err := k.V1.ArrearsQuarantine.Set(ctx, row.Seq, row); err != nil {
			return err
		}
		if err := k.V1.ArrearsRetryDue.Set(ctx, collections.Join(row.QuarantineRetryHeight, row.Seq)); err != nil {
			return err
		}
	}
	pending := make(map[uint64]uint64)
	for _, meta := range genesis.TaskAuditMetas {
		taskKey := types.NewTaskKey(meta.TaskId)
		if err := k.V1.AuditMeta.Set(ctx, taskKey, meta); err != nil {
			return err
		}
		// A quarantined task is out of its queue; it is listed instead.
		quarantined := meta.QuarantinedQueue
		if quarantined != types.V1QueueKindV1_V1_QUEUE_KIND_V1_UNSPECIFIED {
			if err := k.V1.Quarantine.Set(ctx, v1QuarantineKey(meta.QuarantineRetryHeight, quarantined, taskKey)); err != nil {
				return err
			}
		}
		if meta.BillingStatus == types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_UNCHECKED_SLOW && meta.SlowDueHeight != 0 &&
			quarantined != types.V1QueueKindV1_V1_QUEUE_KIND_V1_SLOW_RECEIPT {
			if err := k.V1.SlowReceiptDue.Set(ctx, types.NewDeadlineIndexKey(meta.SlowDueHeight, taskKey)); err != nil {
				return err
			}
		}
		if meta.SettlementHeldForBilling && quarantined != types.V1QueueKindV1_V1_QUEUE_KIND_V1_BILLING_HOLD {
			if err := k.V1.BillingHoldDue.Set(ctx, types.NewDeadlineIndexKey(meta.HoldExpireHeight, taskKey)); err != nil {
				return err
			}
		}
		if meta.ReceiptHeight != 0 && meta.AnchorHeight != 0 && meta.DrawHeight == 0 && meta.ForceClosedHeight == 0 {
			// A task closed in quarantine before its draw has left its draw
			// height. A task quarantined from the draw still counts on its draw
			// height, which keeps the seed for its retry.
			if quarantined != types.V1QueueKindV1_V1_QUEUE_KIND_V1_DRAW {
				if err := k.V1.PendingDraw.Set(ctx, types.NewDeadlineIndexKey(meta.AnchorHeight, taskKey)); err != nil {
					return err
				}
			}
			pending[meta.AnchorHeight]++
		}
	}
	for _, state := range genesis.DrawHeightStates {
		if state.PendingCount != pending[state.AnchorHeight] {
			return fmt.Errorf("draw height %d counts %d pending tasks, the audit records queue %d",
				state.AnchorHeight, state.PendingCount, pending[state.AnchorHeight])
		}
		delete(pending, state.AnchorHeight)
		if err := k.V1.DrawHeight.Set(ctx, state.AnchorHeight, state); err != nil {
			return err
		}
		if state.Status == types.DrawSeedStatusV1_DRAW_SEED_STATUS_V1_COLLECTING {
			if err := k.V1.CollectingHeights.Set(ctx, state.AnchorHeight); err != nil {
				return err
			}
		}
	}
	if len(pending) != 0 {
		return fmt.Errorf("%d anchor heights have queued tasks and no draw height state", len(pending))
	}
	actor := func(field, address string) (types.AddrKey, error) { return k.sessionAddressToStore(field, address) }
	for _, row := range genesis.WorkerPeriodFloors {
		key, err := actor("worker", row.Worker)
		if err != nil {
			return err
		}
		floor, err := shared.ParseAmount(row.FloorAmount)
		if err != nil {
			return err
		}
		if err := k.V1.WorkerFloor.Set(ctx, v1ActorPeriodKey(key, row.Period), floor); err != nil {
			return err
		}
	}
	for _, row := range genesis.WorkerPeriodDispatchSeqs {
		key, err := actor("worker", row.Worker)
		if err != nil {
			return err
		}
		if err := k.V1.WorkerSeq.Set(ctx, v1ActorPeriodKey(key, row.Period), row.LastSeq); err != nil {
			return err
		}
	}
	for _, row := range genesis.WorkerPeriodSlowUncheckedCounts {
		key, err := actor("worker", row.Worker)
		if err != nil {
			return err
		}
		if err := k.V1.WorkerSlowCnt.Set(ctx, v1ActorPeriodKey(key, row.Period), row.Count); err != nil {
			return err
		}
	}
	for _, row := range genesis.BuilderPeriodOpsForceCounts {
		key, err := actor("builder", row.Builder)
		if err != nil {
			return err
		}
		if err := k.V1.BuilderOpsCnt.Set(ctx, v1ActorPeriodKey(key, row.Period), row.Count); err != nil {
			return err
		}
	}
	for _, row := range genesis.WorkerPeriodFenwicks {
		key, err := actor("worker", row.Worker)
		if err != nil {
			return err
		}
		if err := k.V1.Fenwick.Set(ctx, collections.Join3(types.AddrKey(key), row.Period, row.TreeIndex),
			types.WorkerPeriodFenwickNodeState{ReceiptCount: row.ReceiptCount, GrossRevenue: row.GrossRevenue}); err != nil {
			return err
		}
	}
	for _, row := range genesis.WorkerPeriodPruneDues {
		key, err := actor("worker", row.Worker)
		if err != nil {
			return err
		}
		if row.Builder {
			key = v1BuilderPruneActor(key)
		}
		if err := k.V1.PruneDue.Set(ctx, collections.Join3(row.DueHeight, types.AddrKey(key), row.Period)); err != nil {
			return err
		}
	}
	if genesis.AuditPoolLedger != nil {
		// The ledger and the pool account must agree from the first block.
		if err := k.EnsureAuditPoolCustodyInvariant(ctx, true); err != nil {
			return err
		}
	}
	for _, row := range genesis.BuilderHeartbeats {
		key, err := actor("builder", row.Builder)
		if err != nil {
			return err
		}
		if err := k.V1.BuilderHeartbeat.Set(ctx, key, row.LastHeartbeatHeight); err != nil {
			return err
		}
	}
	// C2: consequences and the Worker-side state machine.
	if err := k.initV1C2Genesis(ctx, genesis); err != nil {
		return err
	}
	// C3: the Verifier panel and the reference group.
	if err := k.initV1C3Genesis(ctx, genesis); err != nil {
		return err
	}
	// C5: the probe refusal ledgers and the probe root holds.
	if err := k.initV1C5Genesis(ctx, genesis); err != nil {
		return err
	}
	// Package B: material reports and manual outage declaration rows.
	return k.initV1PBGenesis(ctx, genesis)
}

// EnsureAuditPoolCustodyInvariant checks that the audit pool ledger equals the
// bank balance of the audit pool module account and that arrears_total is the
// sum of the arrears rows. With withRows false only the O(1) custody equation
// is checked.
func (k Keeper) EnsureAuditPoolCustodyInvariant(ctx context.Context, withRows bool) error {
	_, balance, arrears, err := k.v1PoolLedger(ctx)
	if err != nil {
		return err
	}
	denom := k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).BusinessDenom
	if denom != "" {
		actual := k.bankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(types.AuditPoolModuleName), denom).Amount
		if actual.IsNil() {
			actual = sdkmath.ZeroInt()
		}
		if !actual.Equal(sdkmath.NewIntFromUint64(balance)) {
			return errorsmod.Wrapf(types.ErrInvariantBroken, "audit pool balance %s does not match its ledger %d", actual, balance)
		}
	}
	if !withRows {
		return nil
	}
	sum := uint64(0)
	if err := v1CollectMap(ctx, k.V1.Arrears, func(_ uint64, row types.VerifierArrearsState) error {
		net, err := shared.ParseAmount(row.NetDue)
		if err != nil {
			return err
		}
		maint, err := shared.ParseAmount(row.MaintDue)
		if err != nil {
			return err
		}
		sum += net + maint
		return nil
	}); err != nil {
		return err
	}
	if sum != arrears {
		return errorsmod.Wrapf(types.ErrInvariantBroken, "verifier arrears rows sum to %d, the ledger records %d", sum, arrears)
	}
	ledger, _, _, err := k.v1PoolLedger(ctx)
	if err != nil {
		return err
	}
	quarantined, err := shared.ParseAmount(v1AmountOrZero(ledger.QuarantinedTotal))
	if err != nil {
		return err
	}
	held := uint64(0)
	if err := v1CollectMap(ctx, k.V1.ArrearsQuarantine, func(_ uint64, row types.VerifierArrearsState) error {
		net, err := shared.ParseAmount(row.NetDue)
		if err != nil {
			return err
		}
		maint, err := shared.ParseAmount(row.MaintDue)
		if err != nil {
			return err
		}
		held += net + maint
		return nil
	}); err != nil {
		return err
	}
	if held != quarantined {
		return errorsmod.Wrapf(types.ErrInvariantBroken, "quarantined arrears rows sum to %d, the ledger records %d", held, quarantined)
	}
	return nil
}

// ensureAuditPoolCustodyIfPresent is the registered form of the custody
// invariant: it has nothing to check before the ledger exists.
func (k Keeper) ensureAuditPoolCustodyIfPresent(ctx context.Context) error {
	if has, err := k.V1.PoolLedger.Has(ctx); err != nil || !has {
		return err
	}
	return k.EnsureAuditPoolCustodyInvariant(ctx, false)
}
