package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C2: the consequences of an audit conclusion and the
// Worker-side state machine.
//
// C2 binds itself into the C1 audit draw through V1AuditHooks
// (NewV1ConsequenceHooks). It owns the Worker side of a sampled task: the
// material windows (upload, re-upload, late submission), the material lock and
// its disputes, the gray window, gray review and gray watch, the escalation
// after a hard reject, sporadic hits, the transition cheat ladder, and the
// pending cheat effects held through the 24-hour publication window. The
// Verifier panel and the reference group are C3's; C2 reaches them through
// V1PanelHooks and ships an inert stand-in (NoopV1PanelHooks) so that it can be
// run and tested on its own. Binding C2 does not make the V1 protocol
// switchable: C3 still has to call MarkV1AuditWired.

// V1ConsequenceHubKeeper is the part of the Hub the C2 consequences move funds
// and bonds through. The real Hub keeper implements it; it is reached by type
// assertion, like V1AuditHubKeeper.
type V1ConsequenceHubKeeper interface {
	ApplyV1WorkerPenalty(ctx context.Context, req hubtypes.V1WorkerPenaltyRequest) (hubtypes.V1WorkerPenaltyResult, error)
	V1BondSlashBase(ctx context.Context, operatorAddress string) (uint64, error)
	SetV1Tombstone(ctx context.Context, operatorAddress string, height uint64) error
	CreditSecurityFund(ctx context.Context, amount uint64) error
	V1ServiceFacts(ctx context.Context) (unbondingPeriod uint64, stopDispatchOnUnbond, unbondRequiresNoOpenTasks, minValidatorSeparation bool, err error)
	DeleteV1PenaltySummary(ctx context.Context, sourceID []byte) error
}

func (k Keeper) v1C2Hub() (V1ConsequenceHubKeeper, bool) {
	hub, ok := k.hubKeeper.(V1ConsequenceHubKeeper)
	return hub, ok
}

// V1MaterialWindows are the C3 windows the Worker-side material state machine
// counts in.
type V1MaterialWindows struct {
	Upload, Reupload, Verify, Reference uint64
}

// V1PanelHooks is the contract between C2 and the Verifier panel (C3). C3
// implements it with its own parameters (VerificationParamsV1 88-93) and state
// (V1PanelAssignmentState); NoopV1PanelHooks stands in until then.
type V1PanelHooks interface {
	// MaterialWindows returns the upload, re-upload, verify and reference
	// windows of a task frozen on params.
	MaterialWindows(params types.TaskParamsV1) V1MaterialWindows
	// OnTaskSampled assigns the panel of a task the draw selected (or hands it
	// to the reference group when meta.forced_no_beacon is set).
	OnTaskSampled(ctx context.Context, meta types.TaskAuditMetaState) error
	// OnMaterialLocked opens (or reopens) the panel's verify window on a
	// locked material; verifyDeadline is the height C2 reports in its event.
	OnMaterialLocked(ctx context.Context, meta types.TaskAuditMetaState, lock types.MaterialLockState, verifyDeadline uint64) error
	// InReferenceStage reports whether the task is with the reference group
	// (V1PanelAssignmentState.awaiting_reference_arb).
	InReferenceStage(ctx context.Context, taskKey types.TaskKey) (bool, error)
	// OnFalseMaterialReport records a single missed vote of a Verifier whose
	// "material unavailable" report the Task Builder found false, and wakes a
	// substitute.
	OnFalseMaterialReport(ctx context.Context, taskKey types.TaskKey, verifier string) error
	// OnMaterialInfraOutage stops the Verifier-side clock of a task whose
	// material the Task Builder found unreachable for infrastructure reasons.
	OnMaterialInfraOutage(ctx context.Context, taskKey types.TaskKey) error
	// OnAuditClosed releases the panel of a concluded task.
	OnAuditClosed(ctx context.Context, meta types.TaskAuditMetaState) error
	// DataUnavailableReporter resolves the signer of a V1
	// MsgReportDataUnavailable on a task whose material is locked (package B,
	// 第 9 项): in the panel stage a seat occupant that has not committed,
	// before its commit deadline, signing with its current service address;
	// in the reference stage a reference Verifier covering the task, before
	// the reference deadline. Anyone else is refused.
	DataUnavailableReporter(ctx context.Context, taskKey types.TaskKey, submitter string, height uint64) (V1DataUnavailableReporter, error)
	// OnWorkerEvidenceInvalid hands a task in the panel stage to the
	// reference group: the seat of reporter found the Worker's evidence in the
	// locked material inconsistent (WORKER_EVIDENCE_INVALID). The reporter
	// keeps its in-flight slot until the task concludes.
	OnWorkerEvidenceInvalid(ctx context.Context, taskKey types.TaskKey, reporter string) error
	// OnMaterialRecalled freezes the panel while the Worker owes a re-upload
	// after a corrupt-material ruling (package B, audit round 1 问题 2): no
	// commit deadline runs out until OnMaterialLocked reopens the panel.
	OnMaterialRecalled(ctx context.Context, taskKey types.TaskKey) error
}

// V1DataUnavailableReporter is who reports a V1 task's material unusable and
// in which stage.
type V1DataUnavailableReporter struct {
	// Operator is the reporting Verifier's operator address.
	Operator string
	Stage    types.V1DataUnavailableStageV1
	// ReferenceSeat is set for a reference Verifier holding a panel seat
	// (panel stage only): it is never charged a miss.
	ReferenceSeat bool
	// PanelExcused is whether the panel is excused when the report is made.
	PanelExcused bool
}

// Stand-in values of the C3 windows, the C3 design's Recommended* values. They
// are used only by NoopV1PanelHooks.
const (
	v1StubUploadWindowBlocks    = types.V1C3UploadWindowBlocks
	v1StubReuploadWindowBlocks  = types.V1C3ReuploadWindowBlocks
	v1StubVerifyWindowBlocks    = types.V1C3VerifyWindowBlocks
	v1StubReferenceWindowBlocks = types.V1C3ReferenceWindowBlocks
)

// NoopV1PanelHooks is the inert stand-in for C3: no panel is assigned, the
// windows are the C3 design's recommended values, no task is ever in the
// reference stage.
type NoopV1PanelHooks struct{}

func (NoopV1PanelHooks) MaterialWindows(types.TaskParamsV1) V1MaterialWindows {
	return V1MaterialWindows{Upload: v1StubUploadWindowBlocks, Reupload: v1StubReuploadWindowBlocks,
		Verify: v1StubVerifyWindowBlocks, Reference: v1StubReferenceWindowBlocks}
}
func (NoopV1PanelHooks) OnTaskSampled(context.Context, types.TaskAuditMetaState) error { return nil }
func (NoopV1PanelHooks) OnMaterialLocked(context.Context, types.TaskAuditMetaState, types.MaterialLockState, uint64) error {
	return nil
}
func (NoopV1PanelHooks) InReferenceStage(context.Context, types.TaskKey) (bool, error) {
	return false, nil
}
func (NoopV1PanelHooks) OnFalseMaterialReport(context.Context, types.TaskKey, string) error {
	return nil
}
func (NoopV1PanelHooks) OnMaterialInfraOutage(context.Context, types.TaskKey) error { return nil }
func (NoopV1PanelHooks) OnAuditClosed(context.Context, types.TaskAuditMetaState) error {
	return nil
}

// DataUnavailableReporter refuses every signer: without a panel no one
// holds a seat.
func (NoopV1PanelHooks) DataUnavailableReporter(context.Context, types.TaskKey, string, uint64) (V1DataUnavailableReporter, error) {
	return V1DataUnavailableReporter{}, status.Error(codes.PermissionDenied, "the task has no Verifier panel")
}
func (NoopV1PanelHooks) OnWorkerEvidenceInvalid(context.Context, types.TaskKey, string) error {
	return status.Error(codes.FailedPrecondition, "the task has no Verifier panel")
}
func (NoopV1PanelHooks) OnMaterialRecalled(context.Context, types.TaskKey) error { return nil }

// v1ConsequenceHooks is C2's implementation of the C1 hooks.
type v1ConsequenceHooks struct {
	k     Keeper
	panel V1PanelHooks
}

// V1ConsequenceHooks is the C1 hook set with C2's consequences. It does not
// implement V1AuditConclusionHooks: C3 wraps it (embedding keeps V1Panel) and
// marks the complete set.
type V1ConsequenceHooks interface {
	V1AuditHooks
	V1Panel() V1PanelHooks
}

// NewV1ConsequenceHooks returns the C1 hooks with C2's consequences, handing
// the Verifier panel to panel (NoopV1PanelHooks until C3 is bound).
func NewV1ConsequenceHooks(k Keeper, panel V1PanelHooks) V1ConsequenceHooks {
	if panel == nil {
		panel = NoopV1PanelHooks{}
	}
	return v1ConsequenceHooks{k: k, panel: panel}
}

func (h v1ConsequenceHooks) ConsumeEscalationSlot(ctx context.Context, meta types.TaskAuditMetaState) (uint64, bool, error) {
	return h.k.v1ConsumeEscalationSlot(ctx, meta)
}

func (h v1ConsequenceHooks) OnTaskSampled(ctx context.Context, meta types.TaskAuditMetaState) (uint64, error) {
	deadline, err := h.k.v1OpenMaterialWindow(ctx, meta, h.panel)
	if err != nil {
		return 0, err
	}
	// C5: the probe gate and the probe roots of the task outlast its life cap.
	if err := h.k.v1C5OnTaskSampled(ctx, meta); err != nil {
		return 0, err
	}
	if err := h.panel.OnTaskSampled(ctx, meta); err != nil {
		return 0, err
	}
	return deadline, nil
}

func (h v1ConsequenceHooks) OnAuditConcluded(ctx context.Context, meta types.TaskAuditMetaState) error {
	if err := h.k.v1OnConclusion(ctx, meta); err != nil {
		return err
	}
	if meta.Sampled {
		return h.panel.OnAuditClosed(ctx, meta)
	}
	return nil
}

func (h v1ConsequenceHooks) OnRetroactiveOutage(ctx context.Context, fromHeight, height, added uint64) error {
	return h.k.v1OnRetroactiveOutage(ctx, fromHeight, height, added)
}

// V1Panel returns the panel hooks C2 hands the Verifier side to. A hook set
// that wraps C2's (as C3's will) exposes it through embedding.
func (h v1ConsequenceHooks) V1Panel() V1PanelHooks { return h.panel }

// v1PanelOf returns the bound C2 panel hooks, or the stand-in.
func (k Keeper) v1PanelOf() V1PanelHooks {
	if hooks, ok := k.v1Hooks().(interface{ V1Panel() V1PanelHooks }); ok {
		return hooks.V1Panel()
	}
	return NoopV1PanelHooks{}
}

// ---- small helpers ----------------------------------------------------------

func (k Keeper) v1Seq(ctx context.Context) (types.V1ConsequenceSeqState, error) {
	seq, err := k.V1C2.Seq.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return seq, err
	}
	if seq.NextIncidentSeq == 0 {
		seq.NextIncidentSeq = 1
	}
	if seq.NextEscalationSeq == 0 {
		seq.NextEscalationSeq = 1
	}
	if seq.NextPendingCheatSeq == 0 {
		seq.NextPendingCheatSeq = 1
	}
	if seq.NextProbeRootSeq == 0 {
		seq.NextProbeRootSeq = 1
	}
	if seq.NextReviewSeq == 0 {
		seq.NextReviewSeq = 1
	}
	return seq, nil
}

// v1NextSeq takes the next value of one of the C2 sequences.
func (k Keeper) v1NextSeq(ctx context.Context, field func(*types.V1ConsequenceSeqState) *uint64) (uint64, error) {
	seq, err := k.v1Seq(ctx)
	if err != nil {
		return 0, err
	}
	slot := field(&seq)
	value := *slot
	if value == ^uint64(0) {
		return 0, errorsmod.Wrap(types.ErrInvariantBroken, "V1 sequence exhausted")
	}
	*slot = value + 1
	return value, k.V1C2.Seq.Set(ctx, seq)
}

func (k Keeper) v1WorkerKey(worker string) (types.AddrKey, error) {
	key, err := k.sessionAddressToStore("worker_operator_address", worker)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, fmt.Sprintf("worker %q is not a canonical address", worker))
	}
	return key, nil
}

func v1ModelPair(worker types.AddrKey, modelID []byte) collections.Pair[types.AddrKey, types.Hash32Key] {
	return collections.Join(worker, types.Hash32Key(modelID))
}

// v1TaskFacts returns the session and model of a task.
func (k Keeper) v1TaskFacts(ctx context.Context, taskKey types.TaskKey) (sessionID, modelID []byte, err error) {
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return nil, nil, errorsmod.Wrap(types.ErrInvariantBroken, "V1 task core is unavailable")
	}
	return core.SessionId, core.ModelId, nil
}

func v1SaturatingAdd(a, b uint64) uint64 {
	if sum, overflow := checkedAddUint64(a, b); !overflow {
		return sum
	}
	return ^uint64(0)
}

// v1DueHead collects, in key order, up to limit keys of a deadline index whose
// first component is at most height. clone copies a key out of the iterator.
func v1DueHead[K any](ctx context.Context, iterate func(context.Context) (collections.KeySetIterator[K], error), first func(K) uint64,
	clone func(K) K, height uint64, limit int,
) ([]K, error) {
	iter, err := iterate(ctx)
	if err != nil {
		return nil, err
	}
	var due []K
	for ; iter.Valid() && len(due) < limit; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return nil, err
		}
		if first(key) > height {
			break
		}
		due = append(due, clone(key))
	}
	return due, iter.Close()
}

func v1CloneBytes(b []byte) []byte { return append([]byte(nil), b...) }

// v1ValidateModelAuditConfigsForV1 checks every model audit configuration
// against the rules that hold while the V1 protocol is on (CHAINFIX1): a step
// slot's hard_reject_min at most 1e6, and no v1_audit_material_supported on a
// model whose profiles accept media input. It runs when MsgUpdateTaskParams
// switches the protocol on, never on the start-up, InitChain or upgrade path
// (round 1 H1): a profile any model proposer registers later must not stop
// the network from starting. While the protocol is on, SetModelAuditConfig
// and the profile registration keep the rules, and the V1 dispatch refuses a
// media-input task whatever the flag says.
func (k Keeper) v1ValidateModelAuditConfigsForV1(ctx context.Context) error {
	hub, ok := k.hubKeeper.(interface {
		V1ModelAuditConfigs(ctx context.Context) ([]hubtypes.ModelAuditConfigState, error)
		ValidateV1AuditMaterialSupport(ctx context.Context, config hubtypes.ModelAuditConfigState) error
	})
	if !ok {
		return fmt.Errorf("the Hub keeper does not check model audit configurations")
	}
	list, err := hub.V1ModelAuditConfigs(ctx)
	if err != nil {
		return err
	}
	for _, config := range list {
		if err := config.ValidateForV1(); err != nil {
			return fmt.Errorf("model %x audit configuration: %w", config.ModelId, err)
		}
		if err := hub.ValidateV1AuditMaterialSupport(ctx, config); err != nil {
			return fmt.Errorf("model %x audit configuration: %w", config.ModelId, err)
		}
	}
	return nil
}

// v1C2ValidateSwitch is the C2 part of the V1 switch check (§4.2): the Hub
// must support V1 penalties, keep a penalised bond in until the publication
// window of its batch ends, and every model's gray configuration must fit the
// false-trigger budgets of the new parameters.
func (k Keeper) v1C2ValidateSwitch(ctx context.Context, params types.TaskParamsV1) error {
	hub, ok := k.v1C2Hub()
	if !ok {
		return fmt.Errorf("the Hub keeper does not support V1 penalties")
	}
	unbonding, stopDispatch, requireNoOpen, separation, err := hub.V1ServiceFacts(ctx)
	if err != nil {
		return err
	}
	cover, overflow := checkedHeightAdd(params.Verification.BatchSettlementPeriodBlocks, params.Verification.BatchPublicationWindowBlocks)
	if overflow || unbonding < cover {
		return fmt.Errorf("Hub service.service_unbonding_period_blocks must cover the settlement period and the publication window")
	}
	if !stopDispatch || !requireNoOpen || !separation {
		return fmt.Errorf("Hub service.stop_dispatch_on_unbond_request, unbond_requires_no_open_tasks and min_validator_separation must be true")
	}
	configs, ok := k.hubKeeper.(interface {
		V1ModelAuditConfigs(ctx context.Context) ([]hubtypes.ModelAuditConfigState, error)
	})
	if !ok {
		return fmt.Errorf("the Hub keeper does not list model audit configurations")
	}
	list, err := configs.V1ModelAuditConfigs(ctx)
	if err != nil {
		return err
	}
	for _, config := range list {
		rates := params.Verification.V1EffectiveGrayRates(config.GrayRateHonestBps, config.GrayWindowTriggerCount,
			config.GrayProbeTriggerCount, config.GrayWatchTriggerCount)
		if err := params.Verification.ValidateV1GrayRates(rates); err != nil {
			return fmt.Errorf("model %x audit configuration: %w", config.ModelId, err)
		}
	}
	return nil
}
