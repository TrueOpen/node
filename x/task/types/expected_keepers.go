package types

import (
	"context"

	"cosmossdk.io/core/address"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// StakingKeeper is the consensus validator set that anchor audit votes are
// weighed against (ADR-0040 v4): a vote counts with the validator's last
// recorded power, and a verdict is final at two thirds of the last total power.
type StakingKeeper interface {
	GetValidator(ctx context.Context, addr sdk.ValAddress) (stakingtypes.Validator, error)
	GetValidatorByConsAddr(ctx context.Context, consAddr sdk.ConsAddress) (stakingtypes.Validator, error)
	GetLastValidatorPower(ctx context.Context, operator sdk.ValAddress) (int64, error)
	GetLastTotalPower(ctx context.Context) (math.Int, error)
	ValidatorAddressCodec() address.Codec
}

// HubKeeper is the only dependency task may hold for hub state access.
type HubKeeper = hubtypes.HubKeeper

// AuthKeeper resolves and initializes account public keys for user, isolated
// session owner, and coordinator signatures.
type AuthKeeper interface {
	GetAccount(context.Context, sdk.AccAddress) sdk.AccountI
	NewAccountWithAddress(context.Context, sdk.AccAddress) sdk.AccountI
	SetAccount(context.Context, sdk.AccountI)
}

// BankKeeper is the Task escrow and isolated session funding boundary.
type BankKeeper interface {
	GetBalance(context.Context, sdk.AccAddress, string) sdk.Coin
	BlockedAddr(sdk.AccAddress) bool
	SendCoins(context.Context, sdk.AccAddress, sdk.AccAddress, sdk.Coins) error
	SendCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins) error
	SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins) error
	SendCoinsFromModuleToModule(context.Context, string, string, sdk.Coins) error
}

// BeaconVRFRequirement is the Hub fact two-step anchor sampling reads when a
// position draw finds no usable beacons: whether the chain requires the
// proposer-VRF beacon at a height (beacon.vrf_required_from_height is set and
// reached). The Hub keeper implements it; the Task keeper reads it through its
// HubKeeper, without making it part of that interface.
type BeaconVRFRequirement interface {
	BeaconSentinelRequiredAtHeight(ctx context.Context, height uint64) (bool, error)
}

// HubParticipantAddressChecker reports whether an account address is already
// bound to a Hub operator, service bond, active/pending service key, VRF key,
// earnings ledger entry, or validator bridge signer. The Hub keeper implements
// it; the Task keeper consults it through its HubKeeper without expanding
// HubKeeper itself.
type HubParticipantAddressChecker interface {
	IsRegisteredParticipantOrServiceAddress(ctx context.Context, addr sdk.AccAddress) (bool, error)
}

// DistributionWithdrawAddrChecker reports whether an account address is
// referenced in x/distribution's custom delegator withdraw address mapping
// (either as delegator or as withdraw destination). Supplied by app wiring so
// isolated session owner creation checks distribution role collisions inside
// message execution under full gas metering.
type DistributionWithdrawAddrChecker interface {
	IsDistributionWithdrawAddress(ctx context.Context, addr sdk.AccAddress) (bool, error)
}

// ShieldRefundHook connects x/task session withdrawals and closes for
// SHIELD_POOL-funded isolated sessions back to x/shield without x/task
// importing x/shield.
type ShieldRefundHook interface {
	ReserveShieldPartialWithdrawSlot(ctx context.Context) error
	ReleaseShieldPartialWithdrawSlot(ctx context.Context) error
	OnShieldSessionRefund(ctx context.Context, sessionID []byte, refundOwnerBinding []byte, amount uint64, isFinalClose bool) error
}

// ShieldedSessionCreateRequest carries validated shielded session creation
// inputs from x/shield into x/task.
type ShieldedSessionCreateRequest struct {
	OwnerPubkey         []byte
	OwnerProofSignature []byte
	InitialBuilder      string
	SessionKey          *SessionKeyGrantV1
	InitialDeposit      shared.Amount
	AdminReserve        shared.Amount
	RefundOwnerBinding  []byte
}

// ShieldedSessionCreateResult returns the created shielded isolated session identity.
type ShieldedSessionCreateResult struct {
	SessionID    []byte
	OwnerAddress string
	SessionNonce uint64
}

// ModelCandidateSlotIndex exposes per-model supported candidate-pool slots
// from Hub's ModelSupportByModelIndex + OperatorCandidateSlot reverse index
// so eligibility freezing inspects only operators supporting the task's model
// rather than scanning the entire global candidate pool (P-02).
type ModelCandidateSlotIndex interface {
	ModelSupportedCandidatePoolSlots(ctx context.Context, snapshotID, modelID []byte) ([]uint32, error)
}

// CortexServiceOperatorResolver resolves an active Cortex service address to
// its bound operator address and live service bond role lock. Implemented by
// the Hub keeper and consulted optionally by the Task keeper without expanding
// legacy HubKeeper unit-test stubs.
type CortexServiceOperatorResolver interface {
	ResolveActiveCortexServiceOperator(ctx context.Context, serviceAddress string) (operatorAddress string, role hubtypes.ServiceRoleLockV1, ok bool)
}

// ADR0047HubKeeper exposes optional ADR-0047 capabilities implemented by the
// production Hub keeper (homogeneous env_class_id & track/quantization ProfileVersion
// from_height gates, staked Pool-P Prover pool lookup, 60% in-flight verify work
// capacity, and 25% deterrent bond slashing + jailing) without breaking legacy
// unit-test HubKeeper stubs.
type ADR0047HubKeeper interface {
	GetOperatorADR0047Capability(ctx context.Context, operatorAddress string) (hubtypes.OperatorADR0047Capability, bool, error)
	SetOperatorADR0047Capability(ctx context.Context, cap hubtypes.OperatorADR0047Capability) error
	GetProfileADR0047Gate(ctx context.Context, modelID []byte, profileVersion uint32) (hubtypes.ProfileADR0047Gate, bool, error)
	SetProfileADR0047Gate(ctx context.Context, gate hubtypes.ProfileADR0047Gate) error
	CheckProfileADR0047Admission(ctx context.Context, modelID []byte, profileVersion uint32, currentHeight uint64) error
	CheckOperatorADR0047ProfileEligibility(ctx context.Context, operatorAddress string, modelID []byte, profileVersion uint32, workerEnvClassID string, candidateVerifyWorkUnits uint64, currentHeight uint64) error
	AdjustVerifierInFlightWorkUnits(ctx context.Context, operatorAddress string, delta int64) error
	EligibleStakedProverPool(ctx context.Context, minBondMicro uint64) ([]hubtypes.ProverCandidateMember, error)
	ApplyADR0047Slash(ctx context.Context, operatorAddress string, duty shared.Duty, slashBps uint32, jail bool, sourceTag string, sourceDigest []byte, height uint64) (uint64, bool, error)
}
