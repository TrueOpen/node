package types

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	shared "github.com/TrueOpen/node/x/shared/types"
)

type JailStatus string
type ModelStatus = ModelProfileStatus

type ProfileStateSnapshot struct {
	ModelID                   []byte
	ProfileVersion            uint32
	Status                    ModelProfileStatus
	TaskTypes                 []shared.TaskType
	ResourceTier              uint32
	MinStake                  uint64
	ChallengeOpenWindowBlocks uint64
	StatusSource              ProfileStatusSource
	ExecutionSnapshot         shared.ProfileExecutionSnapshot
	ExecutionSnapshotHash     []byte
	PricingProfile            shared.PricingProfile
	RefPrice                  uint64
	// CreatedHeight and PreviousProfileVersion are read by fee rule 4
	// admission to hold a raised royalty back for the fee change notice.
	CreatedHeight          uint64
	PreviousProfileVersion uint32
}

type HubParamsSnapshot struct {
	// DispatchWeight is the live parameter group; dispatch reads the rule and
	// admission mode frozen in its snapshot instead.
	DispatchWeight                        DispatchWeightParamsV1
	EpochLengthBlocks                     uint64
	DeltaWBlocks                          uint64
	ServiceUnbondingPeriodBlocks          uint64
	UnbondingSlashSafetyMarginBlocks      uint64
	ObjectiveForgerySlashBps              uint32
	CandidateSlotHardCapacity             uint32
	OpenVerifyBuilderProposalWindowBlocks uint64
	BuilderSetUpdateLeadBlocks            uint64
	SettlementBuilderGraceBlocks          uint64
	FreezeFailureIndexRetentionBlocks     uint64
	MaxQueryPageTokenBytes                uint32
	MaxQueryPageLimit                     uint32
	MaxQueryResponseBytes                 uint64
	MaxEndblockVisitedItemsTotal          uint32
	BusinessDenom                         string
	// MinValidatorSeparation keeps block-producer identities off Verifier panels.
	MinValidatorSeparation bool
	// WorkerQuota carries the Worker bond rules a dispatch record applies.
	WorkerQuota WorkerQuotaTerms
}

type EndBlockBudgetSnapshot struct {
	Height         uint64
	RemainingItems uint64
	RemainingBytes uint64
}

type CortexNodeSnapshot struct {
	OperatorAddress           string
	ServiceAuthorizationNonce uint64
	ServiceKeyStatus          ServiceKeyStatus
	PendingStageDutyCount     uint32
}

type ModelCapabilitySnapshot struct {
	OperatorAddress        string
	ModelID                []byte
	InferenceCapability    bool
	VerificationCapability bool
	CapabilityVersion      uint64
	// AuditCapability is the declared Verifier-panel capability. It is usable
	// from AuditEffectiveFromEpoch on; zero means no waiting epoch is recorded.
	AuditCapability         bool
	AuditEffectiveFromEpoch uint64
}

type ModelSupportSnapshot struct {
	OperatorAddress            string
	ModelID                    []byte
	DeclaredSupport            bool
	SupportActive              bool
	SuspendReason              ModelSupportSuspendReason
	ActivationKind             ModelSupportActivationKind
	FirstActivationDuty        shared.Duty
	FirstSupportTaskID         []byte
	FirstSupportOrderValue     uint64
	P30CutoffEpoch             uint64
	P30Bootstrap               bool
	SupportFreshUntilEpoch     uint64
	ActiveSupportStakeSnapshot uint64
	SupportVersion             uint64
}

// Reasons a Worker's dispatch is paused, as bits of
// ServiceBondState.pause_reasons.
const (
	// WorkerPauseReasonLateSubmission: an anchor audit of the Worker waits for
	// its late submission.
	WorkerPauseReasonLateSubmission = uint32(1)
	// WorkerPauseReasonPendingCheat (V1 protocol, C2): a confirmed cheat or an
	// undelivered audit material of the Worker waits for its publication
	// window, or the stop it was charged with has not run out.
	WorkerPauseReasonPendingCheat = uint32(8)
	// WorkerPauseReasonsMask covers every defined reason (late submission,
	// unbonding, jailed, pending cheat).
	WorkerPauseReasonsMask = uint32(1 | 2 | 4 | 8)
)

type ServiceBondSnapshot struct {
	OperatorAddress       string
	Status                ServiceBondStatus
	Amount                sdk.Coin
	ActiveBond            uint64
	EffectiveActiveBond   uint64
	AvailableBond         uint64
	RequiredTaskLiability uint64
	ReservedLiability     uint64
	BondVersion           uint64
	EffectiveEpoch        uint64
	PendingUnbonding      uint64
	// DispatchPaused mirrors the bond: a paused Worker takes no new order.
	DispatchPaused bool
	PauseReasons   uint32
	// ActiveTaskLiabilityCount is the node's in-flight duties, the bound on a
	// node without a bond under stakeless admission.
	ActiveTaskLiabilityCount uint32
}

type CurrentServiceKeySnapshot struct {
	ParticipantType            string
	OperatorAddress            string
	ServiceAddress             string
	ServicePubkey              string
	AuthorizationNonce         uint64
	Status                     ServiceKeyStatus
	PreviousServicePubkey      []byte
	PreviousAuthorizationNonce uint64
	PreviousRetiredHeight      uint64
	RevokedHeight              uint64
	// PreviousRevoked is set for a Task Builder whose previous generation was
	// retired by a revocation rather than by an ordinary rotation (C4 code
	// audit round 1 M2): a rotation folds a revoke height into
	// PreviousRetiredHeight, which then lies before the activation height of
	// the current key. Proof-only consumers that must not trust a revoked
	// generation (the material self-rescue) refuse it.
	PreviousRevoked bool
}

type RoleScoringSnapshot struct {
	PerformanceScorePpm uint64
	PerformanceVersion  uint64
	JailCount           uint64
}

type FrozenFactLiabilityRequest struct {
	TaskID                    []byte
	CandidatePoolSnapshotID   []byte
	OperatorAddress           string
	Duty                      shared.Duty
	OrderValue                uint64
	Slot                      uint32
	SlotVersion               uint64
	RequiredTaskLiability     uint64
	ActiveBondSnapshot        uint64
	AvailableBondSnapshot     uint64
	MinStakeSnapshot          uint64
	BondVersionSnapshot       uint64
	CapabilityVersionSnapshot uint64
	SupportVersionSnapshot    uint64
	ModelID                   []byte
	ProfileVersion            uint32
	Height                    uint64
	// AuditPanel marks the Verifier duty of an anchor-audit panel member: the
	// reservation then requires the operator's audit capability where a
	// verification round requires its verification capability. Everything else
	// about the reservation is the same.
	AuditPanel bool
}

// TaskLiabilityReservationSnapshot is the read-only economic basis exposed to
// Task when it freezes a round-2 slash plan. It deliberately omits Hub store
// keys, versions and candidate metadata.
type TaskLiabilityReservationSnapshot struct {
	TaskID          []byte
	OperatorAddress string
	Duty            shared.Duty
	ReservedAmount  uint64
	Status          LiabilityStatus
}

// TaskSupportCompletionFact is the internal Task-to-Hub proof that one
// protocol-assigned duty reached fault-free finality. Hub verifies the matching
// RELEASED liability and derives the support mutation, P30 cutoff and events.
// RewardBucket remains explicit because the protocol does not freeze a numeric
// resource-tier-to-bucket mapping.
type TaskSupportCompletionFact struct {
	TaskID          []byte
	OperatorAddress string
	ModelID         []byte
	ProfileVersion  uint32
	Duty            shared.Duty
	RewardBucket    RewardBucket
	OrderValue      uint64
	Height          uint64
}

type TaskRoleFaultFact struct {
	SessionID            []byte
	TaskID               []byte
	OperatorAddress      string
	Duty                 shared.Duty
	FaultType            string
	ClassificationSource shared.FailureClassificationSource
	EvidenceDigest       []byte
	SlashBps             uint32
	Height               uint64
	// RequestedAmount is the absolute slash of an anchor fault (ADR-0040 v6),
	// computed by Task from the bond fixed at sampling; ignored otherwise.
	RequestedAmount uint64
	// DutyAssignedHeight is the height at which the duty the fault is about
	// was assigned, or zero when Task does not know it. A verifier_miss or
	// commit_no_result on a duty assigned at or before the start of the
	// operator's current miss episode is recorded without raising the jail
	// again: it was already held when the first miss happened (one overload,
	// one jail).
	DutyAssignedHeight uint64
	// DutyMissHeight is the deadline the duty was missed at (the commit
	// deadline for verifier_miss, the reveal deadline for commit_no_result),
	// or zero when Task does not know it. A duty-miss fault that raises the
	// jail starts its episode there, not at the (later) height the fault is
	// applied, so seats taken after the miss are not covered.
	DutyMissHeight uint64
}

// ServiceBondFacts is the raw bond of one operator at the current epoch.
type ServiceBondFacts struct {
	ActiveBond       uint64
	EffectiveBond    uint64
	PendingUnbonding uint64
	Found            bool
}

// RoundEconomicEffectApplyRequest is the Task-owned frozen effect plus the
// minimum Hub execution scope. Task persists the effect and cursor; Hub owns
// only service slashing and custody moves involving the challenge-effect pool.
type RoundEconomicEffectApplyRequest struct {
	SessionID            []byte
	TaskID               []byte
	RoundID              []byte
	VerifyRound          uint32
	Duty                 shared.Duty
	Effect               shared.RoundEconomicEffectV1
	EffectPoolBalance    shared.Amount
	EvidenceDigest       []byte
	ValueEvidenceFaultID []byte
	Height               uint64
}

// RoundEconomicEffectApplyReceipt reports the actual custody result. Pool
// credit/debit are mutually exclusive and EffectPoolBalance is the resulting
// cursor balance for an APPLIED mutation. A NOOP replay has zero pool delta and
// echoes the caller's already-persisted balance.
type RoundEconomicEffectApplyReceipt struct {
	EffectIndex       uint32
	EffectKind        shared.RoundEconomicEffectKindV1
	RequestedAmount   shared.Amount
	AppliedAmount     shared.Amount
	UnfilledAmount    shared.Amount
	EffectPoolCredit  shared.Amount
	EffectPoolDebit   shared.Amount
	EffectPoolBalance shared.Amount
	SlashSummaryID    []byte
	Status            shared.MutationStatusV1
}

type BeaconSnapshot struct {
	Height      int64
	Randomness  []byte
	SourceTag   string
	ProofDigest []byte
}

type TaskEarningsCredit struct {
	Beneficiary string
	Amount      shared.Amount
}

// HubKeeper is the single Task-to-Hub owner boundary for the fresh v0.3 state.
type HubKeeper interface {
	GetBuilderDispatchAuthority(context.Context, string) (DispatchBuilderAuthority, error)
	GetBuilderVrfKeyForEpoch(context.Context, string, uint64) ([]byte, error)
	GetDispatchServiceProofKey(context.Context, shared.ParticipantType, string) (CurrentServiceKeySnapshot, error)
	GetNodeJailStatus(ctx sdk.Context, addr sdk.AccAddress, duty string) JailStatus
	GetNodeTombstone(ctx sdk.Context, addr sdk.AccAddress) bool
	GetCortexNode(ctx sdk.Context, addr sdk.AccAddress) (CortexNodeSnapshot, bool)
	GetModelCapability(ctx sdk.Context, provider sdk.AccAddress, modelID []byte) (ModelCapabilitySnapshot, bool)
	GetModelSupport(ctx sdk.Context, provider sdk.AccAddress, modelID []byte) (ModelSupportSnapshot, bool)

	GetCandidatePoolSnapshot(ctx sdk.Context, snapshotID []byte) (CandidatePoolSnapshotState, bool)
	CurrentActiveCandidatePool(ctx context.Context) (CandidatePoolSnapshotState, error)
	ResolveCandidatePoolMember(ctx context.Context, snapshotID []byte, slot uint32) (CandidatePoolMemberState, CandidateSlotBindingState, error)
	CandidatePoolSegmentBitmap(ctx context.Context, snapshotID []byte, segmentIndex uint32) ([]byte, error)
	GetCandidatePoolLayout(ctx context.Context, snapshotID []byte) (slotCapacity, segmentBytes, segmentCount uint32, ok bool)
	HasCandidatePoolTaskRef(ctx context.Context, taskID, snapshotID []byte) (bool, error)
	AcquireCandidatePoolTaskRef(ctx context.Context, taskID, snapshotID []byte, height uint64) (bool, error)
	ReleaseCandidatePoolTaskRef(ctx context.Context, taskID, snapshotID []byte, height uint64) (bool, error)

	GetModelStatus(ctx sdk.Context, modelID []byte) ModelStatus
	// GetModelProposerAddress returns the address that registered the model,
	// the payee of the model revenue of a task admitted now.
	GetModelProposerAddress(ctx sdk.Context, modelID []byte) (string, error)
	GetProfileState(ctx sdk.Context, modelID []byte, profileVersion uint32) (ProfileStateSnapshot, bool)
	IsProfileFrozen(ctx sdk.Context, modelID []byte, profileVersion uint32) bool
	IsFreezeFailureWindowProtected(ctx context.Context, modelID []byte, profileVersion uint32, finalityHeight uint64) (bool, error)
	GetHubParams(ctx sdk.Context) HubParamsSnapshot
	GetEndBlockBudget(ctx context.Context, height uint64) (EndBlockBudgetSnapshot, error)
	ConsumeEndBlockBudget(ctx context.Context, height, visitedItems, serializedBytes uint64) error

	// GetServiceBond computes the duty's reservation under the admission mode
	// frozen in the snapshot the duty was drawn from.
	GetServiceBond(ctx sdk.Context, cortexNode sdk.AccAddress, orderValue uint64, stakeless bool) (ServiceBondSnapshot, bool)
	RecordDispatchAttempts(ctx context.Context, fact DispatchAttemptsFact) error
	RecordDispatchIneligible(ctx context.Context, operator string, bucketID []byte, height uint64) error
	RecordInferTimeoutReject(ctx context.Context, operator string, bucketID []byte, height uint64) error
	RecordVerifierWindow(ctx context.Context, fact VerifierWindowFact) error
	RecordSettlementPerformance(ctx context.Context, fact SettlementPerformanceFact) error
	NoteAnchorPrep(ctx context.Context, operator string, from, until uint64) error
	GetServiceBondFacts(ctx sdk.Context, operatorAddress string) ServiceBondFacts
	GetRoleScoringSnapshot(ctx sdk.Context, roleAddress sdk.AccAddress, role string) (RoleScoringSnapshot, error)
	ReserveTaskLiabilityFromFrozenFact(ctx context.Context, req FrozenFactLiabilityRequest) (TaskLiabilityReservationState, error)
	GetTaskLiabilityReservation(ctx context.Context, taskID []byte, duty shared.Duty, operatorAddress string) (TaskLiabilityReservationSnapshot, error)
	RecordTaskSupportCompletion(ctx context.Context, fact TaskSupportCompletionFact) error
	ApplyTaskRoleFault(ctx context.Context, fact TaskRoleFaultFact) (RoleFaultState, error)
	ApplyVerifierValueEvidenceFault(ctx context.Context, fact shared.VerifierValueEvidenceFactV1, faultID []byte) (RoleFaultState, error)
	RecordVerifierValueEvidence(ctx context.Context, fact shared.VerifierValueEvidenceFactV1) (RoleFaultState, error)
	ReadRoleFaultValue(ctx context.Context, faultID shared.Hash32Key) (RoleFaultState, error)
	ApplyWorkerObjectiveEvidence(ctx context.Context, fact shared.WorkerObjectiveEvidenceFactV1) (RoleFaultState, error)
	ApplyRoundEconomicEffect(ctx context.Context, req RoundEconomicEffectApplyRequest) (RoundEconomicEffectApplyReceipt, error)
	ReleaseTaskLiabilities(ctx context.Context, sessionID, taskID string, height uint64) error
	ReserveWorkerQuota(ctx context.Context, operatorAddress string, period, value, height uint64) error
	RecordWorkerQuotaUsage(ctx context.Context, operatorAddress string, period, value, height uint64) error
	WorkerQuotaUsedUp(ctx context.Context, operatorAddress string, period, value, height uint64) (bool, error)
	SettleWorkerQuota(ctx context.Context, operatorAddress string, period, reserved, actual, height uint64) error
	DeleteOneRoundSlashSummary(ctx context.Context, taskID, roundID []byte) (bool, error)
	HasTaskRoleFaults(ctx context.Context, taskID []byte) (bool, error)
	DeleteOneClosedTaskLiability(ctx context.Context, taskID string) (bool, error)

	GetCurrentServiceKey(ctx context.Context, participantType, operatorAddress string) (CurrentServiceKeySnapshot, error)
	GetBuilderEvidenceProofKey(ctx context.Context, operatorAddress string, authorizationNonce uint64, sessionID, taskID []byte) (CurrentServiceKeySnapshot, error)
	GetWorkerEvidenceProofKey(ctx context.Context, sessionIDHex, taskIDHex, operatorAddress string) (CurrentServiceKeySnapshot, error)
	ReadBusObjectiveEvidenceResponsibility(ctx context.Context, operatorAddress string, sessionID, taskID []byte) (shared.BusObjectiveEvidenceResponsibilityReceiptV1, error)
	ReserveServiceKeyResponsibility(ctx context.Context, responsibility ServiceKeyResponsibilityState) error
	ReleaseServiceKeyResponsibility(ctx context.Context, participantType, operatorAddress, responsibilityID string) error
	ReleaseServiceKeyResponsibilities(ctx context.Context, sessionID, taskID string) error
	AcquireBusObjectiveEvidenceResponsibility(ctx context.Context, locator shared.BusObjectiveEvidenceResponsibilityV1) (shared.BusObjectiveEvidenceResponsibilityReceiptV1, error)
	ReleaseBusObjectiveEvidenceResponsibility(ctx context.Context, locator shared.BusObjectiveEvidenceResponsibilityV1) (shared.BusObjectiveEvidenceResponsibilityReceiptV1, error)
	AcquirePendingStageDuty(ctx context.Context, operatorAddress string) error
	// ReleaseTaskLiability releases one operator's reserved liability for a
	// task before the task settles. Releasing a reservation that is already
	// released, or that does not exist, changes nothing.
	ReleaseTaskLiability(ctx context.Context, taskID []byte, duty shared.Duty, operatorAddress string, height uint64) error
	// ReleaseTaskLiabilityWithoutCredit releases a reservation like
	// ReleaseTaskLiability without counting it as a discharged duty: neither
	// the jail-clear count nor penalty recovery advances.
	ReleaseTaskLiabilityWithoutCredit(ctx context.Context, taskID []byte, duty shared.Duty, operatorAddress string, height uint64) error
	// SetWorkerDispatchPause sets or clears one pause reason on the operator's
	// service bond; it reports the reasons standing afterwards and whether
	// anything changed.
	SetWorkerDispatchPause(ctx context.Context, operatorAddress string, reason uint32, paused bool) (uint32, bool, error)
	ReleasePendingStageDuty(ctx context.Context, operatorAddress string) error
	VerifyCurrentCortexServiceDigest(ctx context.Context, operatorAddress string, signature, signingDigest []byte, height uint64) error

	GetBuilderSetForHeight(ctx sdk.Context, height uint64) (BuilderSetState, error)
	GetBuilderSetByID(ctx sdk.Context, builderSetID string) (BuilderSetState, error)
	HasBuilderSetTaskRef(ctx context.Context, taskID []byte, builderSetID string) (bool, error)
	AcquireBuilderSetTaskRef(ctx context.Context, taskID []byte, builderSetID string, builderSetHash []byte, height uint64) (bool, error)
	ReleaseBuilderSetTaskRef(ctx context.Context, taskID []byte, builderSetID string, builderSetHash []byte, height uint64) (bool, error)
	GetBlockAnchorHash(ctx context.Context, height uint64) ([]byte, error)

	GetBeaconForDomain(ctx sdk.Context, domain string, height int64) (BeaconSnapshot, bool)
	AcquireBeaconConsumerRef(ctx context.Context, height uint64, kind BeaconConsumerKind, consumerID string) error
	ReleaseBeaconConsumerRef(ctx context.Context, height uint64, kind BeaconConsumerKind, consumerID string) error
	ResolveEffectiveParameterBucket(ctx context.Context, kind shared.BucketKind, bucketKey string, height uint64) (ParameterBucketVersionState, error)
	GetParameterBucketVersion(ctx context.Context, kind shared.BucketKind, bucketKey string, version uint64) (ParameterBucketVersionState, error)
	AcquireParameterBucketTaskRef(ctx context.Context, kind shared.BucketKind, bucketKey string, version, height uint64) error
	ReleaseParameterBucketTaskRef(ctx context.Context, kind shared.BucketKind, bucketKey string, version, height uint64) error

	CreditTaskSettlementEarnings(ctx context.Context, sessionID, taskID []byte, credits []TaskEarningsCredit, height uint64) error
	PayDispatchCompensation(ctx context.Context, builder, worker string, sessionID, taskID []byte, requested, height uint64) (uint64, error)
	ApplyDispatchFault(ctx context.Context, request DispatchFaultRequest) (DispatchFaultState, bool, error)
	RestoreDispatchFaultPruneIndex(ctx context.Context, retention uint64) error
	CreditTaskMaintenance(ctx context.Context, settlementID []byte, amount shared.Amount, height uint64) error
	RecordProfilePriceSample(ctx context.Context, sample shared.ProfilePriceSampleV1) error
	ApplyBuilderObjectiveEvidence(ctx context.Context, fact shared.BuilderObjectiveEvidenceFactV2) (shared.BuilderObjectiveEvidenceReceiptV2, error)
}
