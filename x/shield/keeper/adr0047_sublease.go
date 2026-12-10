package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"

	"github.com/TrueOpen/node/x/shield/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// RegisterShieldedSessionSubLeaseCert validates that certProto targets a registered
// x/shield privacy-isolated session and delegates 2-Epoch (120s) rolling SubLeaseCert
// signature/escrow enforcement to x/task.
func (k Keeper) RegisterShieldedSessionSubLeaseCert(
	ctx context.Context,
	certProto tasktypes.SubLeaseCertV1,
	isolatedSessionPubCompressed []byte,
) ([32]byte, dispatch.SubLeaseAllocation, error) {
	var zero [32]byte
	if len(certProto.SessionId) != types.Hash32Len {
		return zero, dispatch.SubLeaseAllocation{}, fmt.Errorf("shielded sublease session_id must be 32 bytes")
	}
	refundState, err := k.SessionRefundStates.Get(ctx, types.Hash32Key(certProto.SessionId))
	if errors.Is(err, collections.ErrNotFound) {
		return zero, dispatch.SubLeaseAllocation{}, fmt.Errorf("session %x is not a registered x/shield isolated session", certProto.SessionId)
	}
	if err != nil {
		return zero, dispatch.SubLeaseAllocation{}, err
	}
	if refundState.NextPayoutSeq == 0 {
		return zero, dispatch.SubLeaseAllocation{}, fmt.Errorf("shielded session %x refund state is inactive", certProto.SessionId)
	}
	ext, ok := k.taskKeeper.(types.ADR0047SubLeaseTaskKeeper)
	if !ok {
		return zero, dispatch.SubLeaseAllocation{}, fmt.Errorf("task keeper does not support ADR-0047 SubLeaseCert")
	}
	return ext.RegisterSubLeaseCert(ctx, certProto, isolatedSessionPubCompressed)
}

// TriggerShieldedSessionTakeover transitions an active x/shield privacy-isolated
// session's SubLeaseCert allocations on oldNexusOperator into the 30-block (~20s)
// DRAINING freeze while rebinding to newNexusOperator.
func (k Keeper) TriggerShieldedSessionTakeover(
	ctx context.Context,
	sessionID []byte,
	oldNexusOperator string,
	newNexusOperator string,
	takeoverHeight uint64,
) (int, error) {
	if len(sessionID) != types.Hash32Len {
		return 0, fmt.Errorf("shielded session_id must be 32 bytes")
	}
	refundState, err := k.SessionRefundStates.Get(ctx, types.Hash32Key(sessionID))
	if errors.Is(err, collections.ErrNotFound) {
		return 0, fmt.Errorf("session %x is not a registered x/shield isolated session", sessionID)
	}
	if err != nil {
		return 0, err
	}
	if refundState.NextPayoutSeq == 0 {
		return 0, fmt.Errorf("shielded session %x refund state is inactive", sessionID)
	}
	ext, ok := k.taskKeeper.(types.ADR0047SubLeaseTaskKeeper)
	if !ok {
		return 0, fmt.Errorf("task keeper does not support ADR-0047 SubLeaseCert takeover")
	}
	return ext.TriggerSessionSubLeaseTakeover(ctx, sessionID, oldNexusOperator, newNexusOperator, takeoverHeight)
}
