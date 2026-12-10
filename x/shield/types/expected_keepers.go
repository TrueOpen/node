package types

import (
	"context"

	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// AuthKeeper defines the expected x/auth interface.
type AuthKeeper interface {
	GetAccount(context.Context, sdk.AccAddress) sdk.AccountI
	GetModuleAddress(string) sdk.AccAddress
	GetModuleAccount(context.Context, string) sdk.ModuleAccountI
}

// BankKeeper defines the expected x/bank interface.
type BankKeeper interface {
	SendCoinsFromAccountToModule(ctx context.Context, senderAddr sdk.AccAddress, recipientModule string, amt sdk.Coins) error
	SendCoinsFromModuleToAccount(ctx context.Context, senderModule string, recipientAddr sdk.AccAddress, amt sdk.Coins) error
	SendCoinsFromModuleToModule(ctx context.Context, senderModule, recipientModule string, amt sdk.Coins) error
	GetBalance(ctx context.Context, addr sdk.AccAddress, denom string) sdk.Coin
	BlockedAddr(addr sdk.AccAddress) bool
}

// HubKeeper reuses Hub's published interface.
type HubKeeper = hubtypes.HubKeeper

// ShieldedSessionCreateRequest aliases the Task-owned session creation input.
type ShieldedSessionCreateRequest = tasktypes.ShieldedSessionCreateRequest

// ShieldedSessionCreateResult aliases the Task-owned session creation output.
type ShieldedSessionCreateResult = tasktypes.ShieldedSessionCreateResult

// TaskKeeper defines the Task-owned session hooks consumed by x/shield.
type TaskKeeper interface {
	ValidateCreateShieldedIsolatedSession(ctx context.Context, req ShieldedSessionCreateRequest) (initialBuilderBytes []byte, ownerAddr string, err error)
	CreateShieldedIsolatedSession(ctx context.Context, req ShieldedSessionCreateRequest) (ShieldedSessionCreateResult, error)
	GetShieldedSessionForDeposit(ctx context.Context, sessionID []byte, depositAmount shared.Amount) (refundOwnerBinding []byte, err error)
	DepositShieldedIsolatedSession(ctx context.Context, sessionID []byte, depositAmount shared.Amount) (newBalance shared.Amount, err error)
}

// ADR0047SubLeaseTaskKeeper exposes ADR-0047 rolling 120s SubLeaseCert and
// 30-block DRAINING takeover hooks implemented by the production Task keeper
// for privacy-isolated SHIELD_POOL sessions.
type ADR0047SubLeaseTaskKeeper interface {
	RegisterSubLeaseCert(ctx context.Context, certProto tasktypes.SubLeaseCertV1, sessionPubCompressed []byte) ([32]byte, dispatch.SubLeaseAllocation, error)
	TriggerSessionSubLeaseTakeover(ctx context.Context, sessionID []byte, oldNexusOperator string, newNexusOperator string, takeoverHeight uint64) (int, error)
	SessionLockedSubLeaseCapAtHeight(ctx context.Context, sessionID []byte, currentHeight uint64) (uint64, error)
}
