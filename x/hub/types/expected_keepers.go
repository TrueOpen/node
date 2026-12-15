package types

import (
	"context"

	shared "github.com/TrueOpen/node/x/shared/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// BankKeeper is the concrete custody boundary required by Hub-owned rewards,
// bonds, challenge effects, emission and treasury accounts.
type BankKeeper interface {
	GetBalance(ctx context.Context, addr sdk.AccAddress, denom string) sdk.Coin
	SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, moduleName string, amt sdk.Coins) error
	SendCoinsFromModuleToAccount(ctx context.Context, moduleName string, to sdk.AccAddress, amt sdk.Coins) error
	SendCoinsFromModuleToModule(ctx context.Context, fromModule, toModule string, amt sdk.Coins) error
	// GetSupply is the authoritative left-hand side of I-BRIDGE-2
	// (the bridge protocol). The bridge recomputes the identity
	// against the bank
	// rather than trusting its own cumulative counters, so a mint or burn that
	// escaped the decorated path shows up as a broken invariant instead of a
	// self-consistent lie.
	GetSupply(ctx context.Context, denom string) sdk.Coin
}

// AuthKeeper resolves account public keys for detached message signatures.
type AuthKeeper interface {
	GetAccount(context.Context, sdk.AccAddress) sdk.AccountI
}

// FreezeSignalTaskValidator exposes the Task-owned final-failure feed without
// allowing Hub to read Task collections directly. Every call visits at most
// Limit index rows and resumes strictly after LastIndexKey.
type FreezeSignalTaskValidator interface {
	ScanFreezeSignalFailures(context.Context, FreezeSignalFailureScanRequest) (FreezeSignalFailureScanResult, error)
}

// RoleFaultConsumerGate is the Task-owned finality authority used by the Hub
// RoleFault prune sweep. A true result means the task reached finality, every
// challenge/economic-effect consumer is closed, and the retained failure row
// matches this exact task/evidence scope.

type RoleFaultConsumerGate interface {
	RoleFaultConsumersClosed(ctx context.Context, taskID, evidenceDigest, faultID []byte) (bool, error)
}

// AnchorTwoStepParamsGate is the Task-owned fact the Hub needs before it
// admits a Profile version whose anchor audit uses two-step sampling: whether
// the current Task parameters carry the list window and the beacon count that
// flow runs on. The Task keeper implements it.
type AnchorTwoStepParamsGate interface {
	AnchorTwoStepSamplingConfigured(ctx context.Context) (bool, error)
}

type FreezeSignalFailureScanRequest struct {
	ModelID               []byte
	ProfileVersion        uint32
	RiskWindowStartHeight uint64
	RiskWindowEndHeight   uint64
	LastIndexKey          []byte
	Limit                 uint32
}

// FreezeFailureClass is the closed cross-module projection of the Task failure
// classes consumed by EmergencyFreeze. Values intentionally match the frozen
// task.v1.TaskFailureClass numbers.
type FreezeFailureClass uint32

const (
	FreezeFailureClassInsufficientVerifier  FreezeFailureClass = 2
	FreezeFailureClassMetricThresholdBreach FreezeFailureClass = 3
	FreezeFailureClassObjectiveFault        FreezeFailureClass = 4
	FreezeFailureClassSchemaFault           FreezeFailureClass = 5
	FreezeFailureClassWorkerEvidenceFault   FreezeFailureClass = 6
)

type FreezeSignalFailure struct {
	TaskID         []byte
	SettlementID   []byte
	FinalityHeight uint64
	FailureClass   FreezeFailureClass
	EvidenceDigest []byte
	IncludedInRoot bool
}

type FreezeSignalFailureScanResult struct {
	Failures     []FreezeSignalFailure
	LastIndexKey []byte
	Visited      uint32
	Done         bool
}

// ValidatorSnapshotProvider resolves immutable validator-set facts captured at
// freeze-signal OPEN time. The vote lookup starts from the validator operator
// signer and returns its historical consensus identity and voting power.
type ValidatorSnapshotProvider interface {
	HistoricalEntries(ctx context.Context) (uint32, error)
	CaptureValidatorSetSnapshot(ctx sdk.Context, height uint64) (ValidatorSnapshot, error)
	GetValidatorSnapshotMemberBySigner(ctx sdk.Context, snapshot ValidatorSnapshot, signerAddress string) (ValidatorSnapshotMember, bool, error)
}

type ValidatorSnapshot struct {
	Height           uint64
	ValidatorSetHash []byte
	TotalVotingPower uint64
}

type ValidatorSnapshotMember struct {
	ConsensusAddress []byte
	SignerAddress    string
	VotingPower      uint64
}

// TaskSafetyWindowProvider exposes current and still-referenced Task clocks for
// Hub governance, without scanning the live Task or Session objects.
type TaskSafetyWindowProvider interface {
	GetTaskSafetyWindows(context.Context) (TaskSafetyWindows, error)
}

// WorkerCandidateWeightProvider reads Task-owned policy only when an epoch activates.
type WorkerCandidateWeightProvider interface {
	GetWorkerCandidateWeightPolicy(context.Context, uint64) (shared.WorkerCandidateWeightPolicy, error)
}

// ConsensusIdentityChecker reports whether an account, a service address or a
// service public key belongs to block production: a bonded consensus
// validator's operator account, a validator consensus key, or an address
// registered to cast a validator's audit vote. Panel audit must stay separate
// from those identities.
type ConsensusIdentityChecker interface {
	IsConsensusIdentity(ctx context.Context, operator, service sdk.AccAddress, servicePubkey []byte) (bool, error)
}

// WorkerSettlementView exposes the Task-owned facts the Worker bond rules
// need: the length of a settlement period (zero when batches are off) and
// whether an operator still has a task without a final verdict, an unsettled
// batch or an audit waiting for a late submission.
type WorkerSettlementView interface {
	WorkerQuotaPeriodBlocks(ctx context.Context) (uint64, error)
	WorkerHasOpenObligations(ctx context.Context, operatorAddress string) (bool, error)
}

// IsolatedOwnerChecker reports whether an account is a registered one-time
// isolated session owner account. Isolated owner accounts are restricted to
// paying transaction fees for their session and must not register as Hub
// operators, service keys, or bridge signers.
type IsolatedOwnerChecker interface {
	IsIsolatedOwnerAccount(ctx context.Context, addr sdk.AccAddress) (bool, error)
}

type TaskSafetyWindows struct {
	ChallengeResolveWindowBlocks uint64
	EvidenceResponseWindowBlocks uint64
	VerifyOpenDeadlineBlocks     uint64
	SelfRescueMarginBlocks       uint64
	MinimumBuilderSetLeadBlocks  uint64
	// V1ProtocolEnabled and V1MaxVrfWaitBlocks carry the Task V1 switch of the
	// parameters in force, for the two-way check against the Hub parameters.
	V1ProtocolEnabled  bool
	V1MaxVrfWaitBlocks uint64
	// V1 protocol, C2: the settlement period and publication window the Hub
	// unbonding period must cover, and the gray sizes a model audit
	// configuration is checked against.
	V1BatchSettlementPeriodBlocks  uint64
	V1BatchPublicationWindowBlocks uint64
	V1GrayWindowSize               uint32
	V1GrayProbeOrders              uint32
	V1GrayWatchMaxBatches          uint32
	V1MaxGrayFalseTriggerPpm       uint32
	V1DefaultGrayRateHonestBps     uint32
	V1DefaultGrayWindowTrigger     uint32
	V1DefaultGrayProbeTrigger      uint32
	V1DefaultGrayWatchTrigger      uint32
	// V1 protocol, C3: the cap a Verifier's declared in-flight count is
	// checked against.
	V1MaxVerifierInflightCap uint32
}

type MsgServerDependencies struct {
	FreezeTaskValidator           FreezeSignalTaskValidator
	ValidatorSnapshotProvider     ValidatorSnapshotProvider
	TaskSafetyWindowProvider      TaskSafetyWindowProvider
	RoleFaultConsumerGate         RoleFaultConsumerGate
	WorkerCandidateWeightProvider WorkerCandidateWeightProvider
	// ConsensusIdentityChecker is optional: a chain without it refuses audit
	// capability declarations and is otherwise unchanged.
	ConsensusIdentityChecker ConsensusIdentityChecker
	// WorkerSettlementView is optional: without it the quota query reports no
	// period and unbonding withdrawals keep today's conditions.
	WorkerSettlementView WorkerSettlementView
	// IsolatedOwnerChecker is optional in direct keeper fixtures and required in
	// full app wiring so isolated owner accounts cannot take on Hub roles.
	IsolatedOwnerChecker IsolatedOwnerChecker
}
