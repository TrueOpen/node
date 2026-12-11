package keeper

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

const (
	// adr0047RPCDisabledMessage is returned unconditionally by all 14 ADR-0047
	// MsgServer methods before reading or writing any state.
	adr0047RPCDisabledMessage = "ADR-0047 RPC disabled pending design finalization"

	// adr0047LiveHooksEnabled gates all ADR-0047 sublease, homogeneous-panel
	// gate, and in-flight work-unit mutations in pre-existing x/task live flows
	// so disabled ADR-0047 features perform zero state mutations and cannot
	// lock session funds or alter pre-ADR-0047 consensus execution.
	adr0047LiveHooksEnabled = false

	// EventTypeADR0047UpgradeRefundSkipped is emitted by CleanupDisabledADR0047State
	// whenever an unattributed, pruned, capped, or closed-shielded/isolated
	// PendingRevenueMicro share cannot be refunded directly during upgrade cleanup
	// (R3-node-04).
	EventTypeADR0047UpgradeRefundSkipped = "adr0047_upgrade_refund_skipped"
)

func emitADR0047RefundSkipped(sdkCtx sdk.Context, workerHex string, epoch uint64, sessionHex string, amount uint64, reason string) {
	sdkCtx.Logger().Warn("ADR-0047 upgrade cleanup skipped pending revenue refund",
		"worker", workerHex, "epoch", epoch, "session_id", sessionHex, "amount", amount, "reason", reason)
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		EventTypeADR0047UpgradeRefundSkipped,
		sdk.NewAttribute("worker", workerHex),
		sdk.NewAttribute("epoch", strconv.FormatUint(epoch, 10)),
		sdk.NewAttribute("session_id", sessionHex),
		sdk.NewAttribute("amount", strconv.FormatUint(amount, 10)),
		sdk.NewAttribute("reason", reason),
	))
}

func errADR0047RPCDisabled() error {
	return errorsmod.Wrap(types.ErrInvalidRequest, adr0047RPCDisabledMessage)
}

// CleanupDisabledADR0047State is an idempotent upgrade migration helper
// (v0.6.12-multimodal-asr, R2-node-03) that refunds any stranded
// WorkerEpochAudit.PendingRevenueMicro held in task_challenge_effect back to
// its originating session (or session owner if the session already closed) and
// clears all disabled ADR-0047 collections.
func (k Keeper) CleanupDisabledADR0047State(ctx context.Context) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	denom := k.hubKeeper.GetHubParams(sdkCtx).BusinessDenom

	// Map cert_digest_hex -> session_id from any stored SubLeaseAllocation rows.
	digestToSession := make(map[string][]byte)
	allocIter, err := k.SubLeaseAllocation.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	for ; allocIter.Valid(); allocIter.Next() {
		rec, valErr := allocIter.Value()
		if valErr != nil {
			_ = allocIter.Close()
			return valErr
		}
		if len(rec.CertDigest) == types.Hash32Len && len(rec.SessionId) == types.Hash32Len {
			digestToSession[hex.EncodeToString(rec.CertDigest)] = append([]byte(nil), rec.SessionId...)
		}
	}
	if err := allocIter.Close(); err != nil {
		return err
	}

	// Collect per-(worker_hex, epoch) channel settlements -> (session_id, settled_fee_micro).
	type channelShare struct {
		sessionID []byte
		settled   uint64
	}
	channelsByWorkerEpoch := make(map[string][]channelShare)
	curIter, err := k.VoucherChannelCursor.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	for ; curIter.Valid(); curIter.Next() {
		rec, valErr := curIter.Value()
		if valErr != nil {
			_ = curIter.Close()
			return valErr
		}
		if rec.SettledFeeMicro == 0 {
			continue
		}
		sid, ok := digestToSession[hex.EncodeToString(rec.SubLeaseDigest)]
		if !ok {
			sdkCtx.Logger().Warn("ADR-0047 upgrade cleanup found voucher cursor without matching sublease allocation",
				"worker", hex.EncodeToString(rec.WorkerOperator), "epoch", rec.Epoch,
				"sublease_digest", hex.EncodeToString(rec.SubLeaseDigest), "settled_fee_micro", rec.SettledFeeMicro)
			continue
		}
		weID := hex.EncodeToString(rec.WorkerOperator) + ":" + shared.NewAmount(rec.Epoch).AtomicUnits
		channelsByWorkerEpoch[weID] = append(channelsByWorkerEpoch[weID], channelShare{
			sessionID: sid,
			settled:   rec.SettledFeeMicro,
		})
	}
	if err := curIter.Close(); err != nil {
		return err
	}

	auditIter, err := k.WorkerEpochAudit.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	var pendingAudits []struct {
		worker []byte
		epoch  uint64
		amount uint64
	}
	var totalPendingAuditMicro uint64
	for ; auditIter.Valid(); auditIter.Next() {
		rec, valErr := auditIter.Value()
		if valErr != nil {
			_ = auditIter.Close()
			return valErr
		}
		if !rec.Finalized && rec.PendingRevenueMicro > 0 {
			pendingAudits = append(pendingAudits, struct {
				worker []byte
				epoch  uint64
				amount uint64
			}{
				worker: bytes.Clone(rec.WorkerOperator),
				epoch:  rec.Epoch,
				amount: rec.PendingRevenueMicro,
			})
			totalPendingAuditMicro = shared.SaturatingAddUint64(totalPendingAuditMicro, rec.PendingRevenueMicro)
		}
	}
	if err := auditIter.Close(); err != nil {
		return err
	}

	// Strictly cap cumulative refunds by BOTH the actual task_challenge_effect
	// module balance AND the total unfinalized ADR-0047 PendingRevenueMicro share
	// so non-ADR-0047 challenge funds can never be touched and unexpected balance
	// mismatches can never halt the upgrade (R3-node-04).
	var availablePool uint64
	if denom != "" {
		bal := k.bankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(types.ChallengeEffectModuleName), denom).Amount
		if bal.IsPositive() {
			if bal.IsUint64() {
				availablePool = min(bal.Uint64(), totalPendingAuditMicro)
			} else {
				availablePool = totalPendingAuditMicro
			}
		}
	}

	refundToSessionOrOwner := func(workerHex string, epoch uint64, sessionID []byte, requested uint64) {
		sessionHex := hex.EncodeToString(sessionID)
		if requested == 0 {
			return
		}
		if denom == "" {
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, requested, "empty_business_denom")
			return
		}
		if availablePool == 0 {
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, requested, "challenge_effect_balance_cap_reached")
			return
		}
		amount := requested
		if amount > availablePool {
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount-availablePool, "challenge_effect_balance_cap_reached")
			amount = availablePool
		}

		refundCacheCtx, commitRefund := sdkCtx.CacheContext()
		refundCtx := sdk.WrapSDKContext(refundCacheCtx)

		stream, sErr := k.ReadStream(refundCtx, sessionID)
		if sErr != nil {
			if errors.Is(sErr, collections.ErrNotFound) {
				emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "session_pruned")
				return
			}
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "read_stream_error")
			return
		}
		coins, cErr := k.sessionCoins(refundCtx, amount)
		if cErr != nil {
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "invalid_session_coins")
			return
		}
		if stream.Status != types.SessionStatus_SESSION_STATUS_CLOSED {
			curBal, pErr := shared.ParseAmount(stream.Balance)
			if pErr != nil {
				emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "invalid_stream_balance")
				return
			}
			nextBal, overflow := checkedAddUint64(curBal, amount)
			if overflow {
				emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "stream_balance_overflow")
				return
			}
			stream.Balance = shared.NewAmount(nextBal)
			if err := k.WriteStream(refundCtx, sessionID, stream); err != nil {
				emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "write_stream_error")
				return
			}
			if err := k.bankKeeper.SendCoinsFromModuleToModule(refundCtx, types.ChallengeEffectModuleName, shared.TaskEscrowModuleName, coins); err != nil {
				emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "escrow_transfer_error")
				return
			}
			commitRefund()
			availablePool -= amount
			return
		}

		// Session is already CLOSED: inspect RefundTarget and never send funds directly
		// to a restricted one-time isolated session owner account (R3-node-04).
		var targetAddress string
		if refund := stream.GetRefundTarget(); refund != nil {
			switch refund.Kind {
			case types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE:
				// A closed shielded session already consumed its reserved_close_leaf_slots
				// entry on close; leave funds intact in task_challenge_effect and emit skip event.
				emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "closed_shielded_session")
				return
			case types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT:
				targetAddress = refund.GetAccountAddress()
			default:
				emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "unsupported_refund_target_kind")
				return
			}
		} else {
			targetAddress = stream.OwnerUserAddress
		}

		targetRaw, _, addrErr := k.canonicalAddress("session refund target", targetAddress)
		if addrErr != nil {
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "invalid_refund_target_address")
			return
		}
		if isIso, isoErr := k.IsIsolatedOwnerAccount(refundCtx, sdk.AccAddress(targetRaw)); isoErr != nil || isIso {
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "restricted_isolated_owner_account")
			return
		}
		if err := k.bankKeeper.SendCoinsFromModuleToAccount(refundCtx, types.ChallengeEffectModuleName, sdk.AccAddress(targetRaw), coins); err != nil {
			emitADR0047RefundSkipped(sdkCtx, workerHex, epoch, sessionHex, amount, "account_transfer_error")
			return
		}
		commitRefund()
		availablePool -= amount
	}

	for _, item := range pendingAudits {
		remaining := item.amount
		workerHex := hex.EncodeToString(item.worker)
		weID := workerHex + ":" + shared.NewAmount(item.epoch).AtomicUnits
		for _, ch := range channelsByWorkerEpoch[weID] {
			if remaining == 0 {
				break
			}
			share := min(remaining, ch.settled)
			refundToSessionOrOwner(workerHex, item.epoch, ch.sessionID, share)
			remaining -= share
		}
		if remaining > 0 {
			emitADR0047RefundSkipped(sdkCtx, workerHex, item.epoch, "", remaining, "unattributed_pending_revenue")
		}
	}

	// Clear all 13 disabled ADR-0047 collections idempotently.
	if err := k.SubLeaseAllocation.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.SubLeaseSeqCursor.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.PreDispatchTicketClaim.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.PreDispatchTicketSeq.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.VoucherChannelCursor.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.WorkerEpochAudit.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.WorkerLateGraceUsed.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.ShardMicrobatchCursor.Clear(ctx, nil); err != nil {
		return err
	}
	if err := k.GlobalMicrobatchCursor.Remove(ctx); err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.PrevBlockTimestampMs.Remove(ctx); err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.BlockTimestampHorizon.Remove(ctx); err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.WorkerEpochAuditDueIndex.Clear(ctx, nil); err != nil {
		return err
	}
	return k.FivePartySegmentAudit.Clear(ctx, nil)
}

// 1. RegisterSubLeaseCert is disabled pending ADR-0047 design finalization.
func (m *msgServer) RegisterSubLeaseCert(_ context.Context, _ *types.MsgRegisterSubLeaseCert) (*types.MsgRegisterSubLeaseCertResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 2. TriggerSubLeaseTakeover is disabled pending ADR-0047 design finalization.
func (m *msgServer) TriggerSubLeaseTakeover(_ context.Context, _ *types.MsgTriggerSubLeaseTakeover) (*types.MsgTriggerSubLeaseTakeoverResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 3. ClaimPreDispatchTicket is disabled pending ADR-0047 design finalization.
func (m *msgServer) ClaimPreDispatchTicket(_ context.Context, _ *types.MsgClaimPreDispatchTicket) (*types.MsgClaimPreDispatchTicketResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 4. SettleCumulativeVoucher is disabled pending ADR-0047 design finalization.
func (m *msgServer) SettleCumulativeVoucher(_ context.Context, _ *types.MsgSettleCumulativeVoucher) (*types.MsgSettleCumulativeVoucherResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 5. SubmitEpochWorkOffsetProof is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitEpochWorkOffsetProof(_ context.Context, _ *types.MsgSubmitEpochWorkOffsetProof) (*types.MsgSubmitEpochWorkOffsetProofResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 6. AnchorGlobalMicrobatch is disabled pending ADR-0047 design finalization.
func (m *msgServer) AnchorGlobalMicrobatch(_ context.Context, _ *types.MsgAnchorGlobalMicrobatch) (*types.MsgAnchorGlobalMicrobatchResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 7. AnchorShardMicrobatchRange is disabled pending ADR-0047 design finalization.
func (m *msgServer) AnchorShardMicrobatchRange(_ context.Context, _ *types.MsgAnchorShardMicrobatchRange) (*types.MsgAnchorShardMicrobatchRangeResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 8. ExpireTaskOnChainHalt is disabled pending ADR-0047 design finalization.
func (m *msgServer) ExpireTaskOnChainHalt(_ context.Context, _ *types.MsgExpireTaskOnChainHalt) (*types.MsgExpireTaskOnChainHaltResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 9. CommitKeyCommittingOpening is disabled pending ADR-0047 design finalization.
func (m *msgServer) CommitKeyCommittingOpening(_ context.Context, _ *types.MsgCommitKeyCommittingOpening) (*types.MsgCommitKeyCommittingOpeningResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 10. SubmitOpeningDAReceipt is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitOpeningDAReceipt(_ context.Context, _ *types.MsgSubmitOpeningDAReceipt) (*types.MsgSubmitOpeningDAReceiptResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 11. SubmitProverCustodyAck is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitProverCustodyAck(_ context.Context, _ *types.MsgSubmitProverCustodyAck) (*types.MsgSubmitProverCustodyAckResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 12. SubmitDLEQFaultProof is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitDLEQFaultProof(_ context.Context, _ *types.MsgSubmitDLEQFaultProof) (*types.MsgSubmitDLEQFaultProofResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 13. ReportMalformedOpening is disabled pending ADR-0047 design finalization.
func (m *msgServer) ReportMalformedOpening(_ context.Context, _ *types.MsgReportMalformedOpening) (*types.MsgReportMalformedOpeningResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 14. SubmitMalformedOpeningVote is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitMalformedOpeningVote(_ context.Context, _ *types.MsgSubmitMalformedOpeningVote) (*types.MsgSubmitMalformedOpeningVoteResponse, error) {
	return nil, errADR0047RPCDisabled()
}
