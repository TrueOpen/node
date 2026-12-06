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
