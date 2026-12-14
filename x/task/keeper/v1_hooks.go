package keeper

import (
	"context"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1AuditHubKeeper is the part of the Hub the V1 audit draw reads and moves
// funds through. The real Hub keeper implements it; it is reached by type
// assertion, as ADR0047HubKeeper is, so the unit-test HubKeeper stubs of the
// pre-V1 paths need no new methods. A Hub keeper that does not implement it
// cannot run V1 tasks: the V1 switch is refused and every V1 hook is inert.
type V1AuditHubKeeper interface {
	// GetBeaconAtHeight returns the block beacon stored for height.
	GetBeaconAtHeight(ctx context.Context, height uint64) (hubtypes.BeaconState, error)
	// GetModelAuditConfig returns the model's audit configuration, if set.
	GetModelAuditConfig(ctx context.Context, modelID []byte) (hubtypes.ModelAuditConfigState, bool, error)
	// WorkerDeclaredInferenceModels lists the models the operator currently
	// declares inference capability for.
	WorkerDeclaredInferenceModels(ctx context.Context, operator string) ([][]byte, error)
	// TreasuryLedgerBalance is TreasuryState.balance.
	TreasuryLedgerBalance(ctx context.Context) (uint64, error)
	// DebitTreasuryToAuditPool moves amount from the Treasury module account
	// to the audit pool module account and lowers TreasuryState.balance by it.
	DebitTreasuryToAuditPool(ctx context.Context, amount, height uint64) error
	// V1BeaconFacts returns beacon.beacon_retention_blocks and
	// beacon.vrf_required_from_height of the current Hub parameters.
	V1BeaconFacts(ctx context.Context) (retentionBlocks, vrfRequiredFromHeight uint64, err error)
	// MaxWorkerQuotaPeriod is the highest settlement period any Worker quota
	// row carries. It is a full scan, used when the period schedule changes.
	MaxWorkerQuotaPeriod(ctx context.Context) (uint64, error)
}

func (k Keeper) v1Hub() (V1AuditHubKeeper, bool) {
	hub, ok := k.hubKeeper.(V1AuditHubKeeper)
	return hub, ok
}

// V1AuditHooks is the contract between the audit draw (C1) and the tasks that
// build on it: the consequences of a conclusion and the Worker escalation (C2)
// and the Verifier panel (C3). C1 ships the no-op implementation below, which
// makes the draw testable on its own; C2 and C3 bind theirs with SetV1AuditHooks.
//
// Every hook runs inside the state transition that calls it and shares its
// cache: an error aborts that one task's transition, never the block.
type V1AuditHooks interface {
	// ConsumeEscalationSlot is asked once per drawn task, after the billing
	// check and before the forced-audit flag. C2 answers true when the Worker
	// has an active escalation with drawn_orders < target_orders and
	// meta.record_height >= started_height; it then counts the order
	// (drawn_orders++) and returns its escalation id. A task that answers true
	// is audited with trigger ESCALATION.
	ConsumeEscalationSlot(ctx context.Context, meta types.TaskAuditMetaState) (escalationID uint64, consumed bool, err error)
	// OnTaskSampled is called in the block the draw selects a task. C3 assigns
	// the Verifier panel (or, when meta.forced_no_beacon is set, hands the task
	// to the reference verifier group) and returns the height the Worker's
	// upload window closes at; the no-op returns zero.
	OnTaskSampled(ctx context.Context, meta types.TaskAuditMetaState) (uploadDeadlineHeight uint64, err error)
	// OnAuditConcluded is called after a conclusion has been applied and the
	// task's funds have moved. It is called for every conclusion, including the
	// ones C1 applies itself (UNSELECTED_PASS, and the refund of an expired
	// billing hold). C2 hangs the gray window, escalation and penalties here.
	OnAuditConcluded(ctx context.Context, meta types.TaskAuditMetaState) error
	// OnRetroactiveOutage is called when MsgSetInfraOutage back-dates an outage:
	// blocks in [fromHeight, height) that were not yet counted as paused, added
	// of them, are now counted. C2 rolls back the late-submission transitions
	// those blocks triggered.
	OnRetroactiveOutage(ctx context.Context, fromHeight, height, added uint64) error
}

// noopV1AuditHooks is the stub C1 runs with until C2 and C3 bind their hooks:
// no escalation is ever active, a sampled task gets no panel and no upload
// deadline, and a conclusion has no consequence beyond the task's own funds.
type noopV1AuditHooks struct{}

func (noopV1AuditHooks) ConsumeEscalationSlot(context.Context, types.TaskAuditMetaState) (uint64, bool, error) {
	return 0, false, nil
}

func (noopV1AuditHooks) OnTaskSampled(context.Context, types.TaskAuditMetaState) (uint64, error) {
	return 0, nil
}

func (noopV1AuditHooks) OnAuditConcluded(context.Context, types.TaskAuditMetaState) error { return nil }

func (noopV1AuditHooks) OnRetroactiveOutage(context.Context, uint64, uint64, uint64) error {
	return nil
}

type v1HookSlot struct {
	hooks        V1AuditHooks
	paramsChecks []V1ParamsCheck
	// wired is set once the tasks that conclude an audit are bound.
	wired bool
}

// V1AuditConclusionHooks is implemented by the production audit hooks only:
// the set that gives every sampled task a conclusion (C2's consequences and
// C3's Verifier panel, including its deadlines). The no-op hooks do not
// implement it, and neither does a partial set such as C2's alone.
type V1AuditConclusionHooks interface {
	V1AuditHooks
	// ConcludesEverySampledTask marks the implementation; it does nothing.
	ConcludesEverySampledTask()
}

// MarkV1AuditWired declares that the hooks which give every sampled task a
// conclusion are bound. C3 calls it when it wires itself into the app, after
// SetV1AuditHooks. It is refused unless the bound hooks implement
// V1AuditConclusionHooks.
//
// Until then the V1 protocol cannot be switched on, by a parameter update or
// by a genesis: with the no-op hooks a sampled task is never concluded, its
// reservation stays in escrow, and its Worker's whole batch waits for it.
func (k Keeper) MarkV1AuditWired() error {
	if k.v1HookSlot == nil {
		panic("task keeper v1HookSlot is nil")
	}
	if _, ok := k.v1HookSlot.hooks.(V1AuditConclusionHooks); !ok {
		return errorsmod.Wrap(types.ErrV1AuditNotWired, "the bound V1 audit hooks do not conclude every sampled task")
	}
	k.v1HookSlot.wired = true
	return nil
}

// V1AuditWired reports whether MarkV1AuditWired succeeded and the hooks bound
// now still conclude every sampled task.
func (k Keeper) V1AuditWired() bool {
	if k.v1HookSlot == nil || !k.v1HookSlot.wired {
		return false
	}
	_, ok := k.v1HookSlot.hooks.(V1AuditConclusionHooks)
	return ok
}

// V1ParamsCheck is an extra rule a later V1 task places on a Task parameter
// body that switches the V1 protocol on. C3 registers the comparison C1 cannot
// make by itself: builder_silent_outage_threshold_blocks must be below its
// upload window.
type V1ParamsCheck func(params types.TaskParamsV1) error

// AddV1ParamsCheck registers a check on every Keeper copy sharing the slot.
func (k Keeper) AddV1ParamsCheck(check V1ParamsCheck) {
	if k.v1HookSlot == nil {
		panic("task keeper v1HookSlot is nil")
	}
	k.v1HookSlot.paramsChecks = append(k.v1HookSlot.paramsChecks, check)
}

// validateV1Switch checks a parameter body that has the V1 protocol on
// against the Hub and the validator set, and runs the registered checks.
// It is a no-op for a body that has it off.
func (k Keeper) validateV1Switch(ctx context.Context, params types.TaskParamsV1) error {
	return k.validateV1SwitchFacts(ctx, params, true)
}

// EnsureV1SwitchConsistent runs the V1 switch check of MsgUpdateTaskParams on
// the stored parameters, for the cross-module check that InitChain, node
// start and upgrade handlers run: a genesis or a migrated state cannot carry
// the V1 protocol on with Hub facts the switch would refuse. It is a no-op
// while the V1 protocol is off. The bonded-validator rule of
// min_distinct_vrf_proposers is left out: the validator set changes without
// any parameter change, the draw already counts two proposers whenever two
// validators are bonded, and a node must not refuse to start because a second
// validator joined.
func (k Keeper) EnsureV1SwitchConsistent(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if !params.Verification.V1ProtocolEnabled {
		return nil
	}
	return k.validateV1SwitchFacts(ctx, params, false)
}

// validateV1SwitchFacts is validateV1Switch; countValidators applies the
// bonded-validator rule.
func (k Keeper) validateV1SwitchFacts(ctx context.Context, params types.TaskParamsV1, countValidators bool) error {
	if !params.Verification.V1ProtocolEnabled {
		return nil
	}
	if !k.V1AuditWired() {
		return errorsmod.Wrap(types.ErrV1AuditNotWired, "the V1 protocol cannot be enabled before the audit conclusion hooks (C2, C3) are bound")
	}
	hub, ok := k.v1Hub()
	if !ok {
		return fmt.Errorf("the Hub keeper does not support the V1 audit draw")
	}
	retention, vrfFrom, err := hub.V1BeaconFacts(ctx)
	if err != nil {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	bonded := uint32(0)
	if countValidators {
		bonded, _ = k.v1BondedValidatorCount(ctx, 2)
	}
	if err := params.ValidateV1CrossModule(types.V1CrossModuleFacts{
		StakelessAdmission:    k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).DispatchWeight.StakelessAdmission,
		BeaconRetentionBlocks: retention, VrfRequiredFromHeight: vrfFrom, BondedValidators: bonded, CurrentHeight: height,
	}); err != nil {
		return err
	}
	if err := k.v1C2ValidateSwitch(ctx, params); err != nil {
		return err
	}
	if err := k.v1C3ValidateSwitch(ctx, params); err != nil {
		return err
	}
	if k.v1HookSlot != nil {
		for _, check := range k.v1HookSlot.paramsChecks {
			if err := check(params); err != nil {
				return err
			}
		}
	}
	return nil
}

func (k Keeper) v1Hooks() V1AuditHooks {
	if k.v1HookSlot == nil || k.v1HookSlot.hooks == nil {
		return noopV1AuditHooks{}
	}
	return k.v1HookSlot.hooks
}

// SetV1AuditHooks binds the hooks on every Keeper copy that shares the slot
// (the message server, the block hooks and the query server).
func (k Keeper) SetV1AuditHooks(hooks V1AuditHooks) {
	if k.v1HookSlot == nil {
		panic("task keeper v1HookSlot is nil")
	}
	k.v1HookSlot.hooks = hooks
}

// WithV1AuditHooks returns a Keeper copy bound to hooks without touching the
// slot other copies share; for unit tests.
func (k Keeper) WithV1AuditHooks(hooks V1AuditHooks) Keeper {
	k.v1HookSlot = &v1HookSlot{hooks: hooks}
	return k
}

// v1BondedValidatorCount counts bonded validators up to limit. ok is false
// when the staking keeper is unbound or cannot be iterated.
func (k Keeper) v1BondedValidatorCount(ctx context.Context, limit uint32) (count uint32, ok bool) {
	iterator, can := k.stakingKeeper.(interface {
		IterateLastValidatorPowers(ctx context.Context, handler func(operator sdk.ValAddress, power int64) (stop bool)) error
	})
	if k.stakingKeeper == nil || !can {
		return 0, false
	}
	if err := iterator.IterateLastValidatorPowers(ctx, func(_ sdk.ValAddress, power int64) bool {
		if power > 0 {
			count++
		}
		return count >= limit
	}); err != nil {
		return 0, false
	}
	return count, true
}
