package keeper

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

// subLeaseCertFromProto converts a wire SubLeaseCertV1 proto into dispatch.SubLeaseCert.
func subLeaseCertFromProto(p types.SubLeaseCertV1) (dispatch.SubLeaseCert, error) {
	if len(p.SessionId) != types.Hash32Len {
		return dispatch.SubLeaseCert{}, fmt.Errorf("sublease session_id must be 32 bytes")
	}
	var sid [32]byte
	copy(sid[:], p.SessionId)
	return dispatch.SubLeaseCert{
		ChainID:       p.ChainId,
		SessionID:     sid,
		NexusOperator: p.NexusOperatorAddress,
		EpochStart:    p.EpochStart,
		EpochEnd:      p.EpochEnd,
		SubLeaseSeq:   p.SubLeaseSeq,
		MaxCapMicro:   p.MaxCapMicro,
		SessionSig:    bytes.Clone(p.SessionSignature),
	}, nil
}

// preDispatchTicketFromProto converts PreDispatchTicketV1 into dispatch.PreDispatchTicket.
func preDispatchTicketFromProto(p types.PreDispatchTicketV1) (dispatch.PreDispatchTicket, error) {
	if len(p.SessionId) != types.Hash32Len || len(p.SubLeaseDigest) != types.Hash32Len || len(p.InputPromptHash) != types.Hash32Len {
		return dispatch.PreDispatchTicket{}, fmt.Errorf("pre-dispatch ticket requires 32-byte session_id, sub_lease_digest, and input_prompt_hash")
	}
	var sid, sld, iph [32]byte
	copy(sid[:], p.SessionId)
	copy(sld[:], p.SubLeaseDigest)
	copy(iph[:], p.InputPromptHash)
	return dispatch.PreDispatchTicket{
		ChainID:            p.ChainId,
		SessionID:          sid,
		SubLeaseDigest:     sld,
		NexusOperator:      p.NexusOperatorAddress,
		WorkerOperator:     p.WorkerOperatorAddress,
		TicketSeq:          p.TicketSeq,
		MaxFeeMicro:        p.MaxFeeMicro,
		MaxAuditWorkTokens: p.MaxAuditWorkTokens,
		IssuedHeight:       p.IssuedHeight,
		ExpiryHeight:       p.ExpiryHeight,
		InputPromptHash:    iph,
		NexusSig:           bytes.Clone(p.NexusSignature),
	}, nil
}

func (k Keeper) subLeaseAllocToDispatch(rec internaltypes.SubLeaseAllocationRecord) (dispatch.SubLeaseAllocation, error) {
	if len(rec.CertDigest) != types.Hash32Len {
		return dispatch.SubLeaseAllocation{}, fmt.Errorf("stored sublease cert_digest is not 32 bytes")
	}
	nexusAddr, err := k.sessionAddressFromStore("sublease nexus_operator", rec.NexusOperator)
	if err != nil {
		return dispatch.SubLeaseAllocation{}, err
	}
	var cd [32]byte
	copy(cd[:], rec.CertDigest)
	return dispatch.SubLeaseAllocation{
		CertDigest:     cd,
		NexusOperator:  nexusAddr,
		MaxCapMicro:    rec.MaxCapMicro,
		SettledMicro:   rec.SettledMicro,
		TakeoverHeight: rec.TakeoverHeight,
	}, nil
}

// ListSessionSubLeaseAllocations returns all stored SubLeaseAllocations for sessionID.
func (k Keeper) ListSessionSubLeaseAllocations(ctx context.Context, sessionID []byte) ([]dispatch.SubLeaseAllocation, []internaltypes.SubLeaseAllocationRecord, error) {
	if len(sessionID) != types.Hash32Len {
		return nil, nil, fmt.Errorf("session_id must be 32 bytes")
	}
	iter, err := k.SubLeaseAllocation.Iterate(ctx, collections.NewPrefixedPairRange[types.Hash32Key, types.Hash32Key](sessionID))
	if err != nil {
		return nil, nil, err
	}
	defer iter.Close()

	var allocs []dispatch.SubLeaseAllocation
	var records []internaltypes.SubLeaseAllocationRecord
	for ; iter.Valid(); iter.Next() {
		rec, err := iter.Value()
		if err != nil {
			return nil, nil, err
		}
		alloc, err := k.subLeaseAllocToDispatch(rec)
		if err != nil {
			return nil, nil, err
		}
		allocs = append(allocs, alloc)
		records = append(records, rec)
	}
	return allocs, records, nil
}

// SessionLockedSubLeaseCapAtHeight computes sum_{active + draining} UnsettledLockedCap
// for sessionID at currentHeight. Once a DRAINING sublease passes TakeoverHeight + 30 blocks,
// its unused cap (MaxCapMicro - SettledMicro) unlocks 100% automatically.
func (k Keeper) SessionLockedSubLeaseCapAtHeight(ctx context.Context, sessionID []byte, currentHeight uint64) (uint64, error) {
	allocs, _, err := k.ListSessionSubLeaseAllocations(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	var unsettledLocked uint64
	for _, alloc := range allocs {
		locked := alloc.LockedCapAtHeight(currentHeight)
		if locked <= alloc.SettledMicro {
			continue
		}
		rem := locked - alloc.SettledMicro
		next, addErr := dispatch.CheckedAddUint64(unsettledLocked, rem)
		if addErr != nil {
			return 0, dispatch.ErrSubLeaseCapExceeded
		}
		unsettledLocked = next
	}
	return unsettledLocked, nil
}

// RegisterSubLeaseCert validates and registers a 2-Epoch (120s) rolling SubLeaseCert
// signed by either a custodial (:3110) registered SessionKey / owner key or an x/shield
// privacy-isolated session key / one-time isolated owner key.
//
// Enforces:
//   - Valid compressed secp256k1 signature matching active SessionKey or OwnerUserAddress;
//   - 2-Epoch rolling window (EpochEnd - EpochStart <= 2) covering currentEpoch;
//   - Strictly monotonic sub_lease_seq per session;
//   - NexusOperator matches stream.BoundBuilder and holds an active Builder service key;
//   - sum_{active + draining} LockedCap + cert.MaxCapMicro <= session_escrow (via dispatch.ValidateSessionSubLeaseEscrow).
func (k Keeper) RegisterSubLeaseCert(
	ctx context.Context,
	certProto types.SubLeaseCertV1,
	sessionPubCompressed []byte,
) ([32]byte, dispatch.SubLeaseAllocation, error) {
	var zeroDigest [32]byte
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}
	cert, err := subLeaseCertFromProto(certProto)
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}
	if cert.ChainID != sdkCtx.ChainID() {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("sublease chain_id %q != %q", cert.ChainID, sdkCtx.ChainID())
	}

	// Verify compressed secp256k1 signature over TRUEOPEN_SUBLEASE_CERT_V1 FieldFrame digest.
	if err := cert.Verify(sessionPubCompressed); err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("verify sublease signature: %w", err)
	}
	digest, err := cert.Digest()
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}

	// Derive canonical 20-byte account address from signer's 33-byte compressed pubkey.
	_, signerAccAddr, err := types.ParseIsolatedOwnerPubKey(sessionPubCompressed)
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("sublease signer pubkey: %w", err)
	}

	stream, err := k.ReadStream(ctx, cert.SessionID[:])
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("load session stream: %w", err)
	}
	if stream.Status != types.SessionStatus_SESSION_STATUS_ACTIVE && stream.Status != types.SessionStatus_SESSION_STATUS_IDLE {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("session is not active")
	}
	if stream.PendingWithdrawKind == types.SessionWithdrawKindV1_SESSION_WITHDRAW_KIND_V1_CLOSE {
		return zeroDigest, dispatch.SubLeaseAllocation{}, types.ErrSessionWithdrawPending
	}

	ownerBytes, err := k.sessionAddressToStore("session owner", stream.OwnerUserAddress)
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}
	usedSessionKey := false
	if !bytes.Equal(signerAccAddr, ownerBytes) {
		// Check registered SessionKey (works identically for :3110 custodial sessions
		// and x/shield SHIELD_POOL / ACCOUNT isolated sessions).
		if stream.XSessionKey == nil || !bytes.Equal(signerAccAddr, stream.GetSessionKey()) {
			return zeroDigest, dispatch.SubLeaseAllocation{}, types.ErrSessionKeyInvalid.Wrap("sublease signer matches neither session owner nor registered session_key")
		}
		if height < stream.SessionKeySetHeight || height > stream.SessionKeyExpiryHeight {
			return zeroDigest, dispatch.SubLeaseAllocation{}, types.ErrSessionKeyExpired
		}
		spendCap, capErr := shared.ParseAmount(stream.SessionKeySpendCap)
		spent, spentErr := shared.ParseAmount(stream.SessionKeySpent)
		if capErr != nil || spentErr != nil {
			return zeroDigest, dispatch.SubLeaseAllocation{}, types.ErrSessionKeyInvalid
		}
		if spendCap != 0 {
			nextSpent, addErr := dispatch.CheckedAddUint64(spent, cert.MaxCapMicro)
			if addErr != nil || nextSpent > spendCap {
				return zeroDigest, dispatch.SubLeaseAllocation{}, types.ErrSessionKeySpendCapExceeded
			}
		}
		usedSessionKey = true
	}

	// Verify NexusOperator is canonical, matches BoundBuilder (if bound), and has active Builder authority.
	nexusBytes, canonicalNexus, err := k.canonicalAddress("nexus_operator_address", cert.NexusOperator)
	if err != nil || canonicalNexus != cert.NexusOperator {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("nexus_operator_address must be canonical")
	}
	if stream.BoundBuilder != "" && stream.BoundBuilder != canonicalNexus {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("sublease nexus %s does not match session bound_builder %s", canonicalNexus, stream.BoundBuilder)
	}
	if err := k.verifyActiveBuilderAuthority(ctx, canonicalNexus); err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}

	// Verify 2-Epoch (120s) rolling window covers current epoch.
	hubParams := k.hubKeeper.GetHubParams(sdkCtx)
	if hubParams.EpochLengthBlocks > 0 {
		currentEpoch := height / hubParams.EpochLengthBlocks
		if currentEpoch > cert.EpochEnd {
			return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("sublease expired at epoch %d (current=%d)", cert.EpochEnd, currentEpoch)
		}
		if cert.EpochStart > currentEpoch+1 {
			return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("sublease epoch_start %d is too far in the future (current=%d)", cert.EpochStart, currentEpoch)
		}
	}

	// Enforce strictly monotonic sub_lease_seq per session.
	var lastSeq uint64
	if prevSeq, seqErr := k.SubLeaseSeqCursor.Get(ctx, cert.SessionID[:]); seqErr == nil {
		lastSeq = prevSeq
	} else if !errors.Is(seqErr, collections.ErrNotFound) {
		return zeroDigest, dispatch.SubLeaseAllocation{}, seqErr
	}
	if cert.SubLeaseSeq <= lastSeq {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("sub_lease_seq must strictly increase: got %d <= %d", cert.SubLeaseSeq, lastSeq)
	}

	// Enforce sum_{active + draining} LockedCap + cert.MaxCapMicro <= session_escrow.
	// Note: stream.Balance has already had any settled voucher fees deducted, while
	// alloc.LockedCapAtHeight(height) includes alloc.SettledMicro for historical + active
	// subleases. Thus total historical settled + current stream available balance equals
	// the cumulative session escrow pool that ValidateSessionSubLeaseEscrow bounds against!
	balance, err := shared.ParseAmount(stream.Balance)
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}
	frozen, err := shared.ParseAmount(stream.FrozenTotal)
	if err != nil || frozen > balance {
		return zeroDigest, dispatch.SubLeaseAllocation{}, fmt.Errorf("invalid session frozen balance")
	}
	availableBalance := balance - frozen

	existing, _, err := k.ListSessionSubLeaseAllocations(ctx, cert.SessionID[:])
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}
	var cumulativeSettled uint64
	for _, a := range existing {
		next, addErr := dispatch.CheckedAddUint64(cumulativeSettled, a.SettledMicro)
		if addErr != nil {
			return zeroDigest, dispatch.SubLeaseAllocation{}, dispatch.ErrSubLeaseCapExceeded
		}
		cumulativeSettled = next
	}
	effectiveSessionEscrow, err := dispatch.CheckedAddUint64(availableBalance, cumulativeSettled)
	if err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, dispatch.ErrSubLeaseCapExceeded
	}
	if err := dispatch.ValidateSessionSubLeaseEscrow(existing, height, cert.MaxCapMicro, effectiveSessionEscrow); err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}

	rec := internaltypes.SubLeaseAllocationRecord{
		SessionId:              cert.SessionID[:],
		CertDigest:             digest[:],
		NexusOperator:          nexusBytes,
		EpochStart:             cert.EpochStart,
		EpochEnd:               cert.EpochEnd,
		SubLeaseSeq:            cert.SubLeaseSeq,
		MaxCapMicro:            cert.MaxCapMicro,
		SettledMicro:           0,
		TakeoverHeight:         0,
		AuthorizedBySessionKey: usedSessionKey,
	}
	if err := k.SubLeaseAllocation.Set(ctx, collections.Join(types.Hash32Key(cert.SessionID[:]), types.Hash32Key(digest[:])), rec); err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}
	if err := k.SubLeaseSeqCursor.Set(ctx, cert.SessionID[:], cert.SubLeaseSeq); err != nil {
		return zeroDigest, dispatch.SubLeaseAllocation{}, err
	}

	return digest, dispatch.SubLeaseAllocation{
		CertDigest:     digest,
		NexusOperator:  canonicalNexus,
		MaxCapMicro:    cert.MaxCapMicro,
		SettledMicro:   0,
		TakeoverHeight: 0,
	}, nil
}

// TriggerSessionSubLeaseTakeover freezes all ACTIVE SubLeaseAllocations bound to
// oldNexusOperator on sessionID into the 30-block (~20s) DRAINING state at takeoverHeight.
// If newNexusOperator is non-empty and differs from stream.BoundBuilder, it also updates
// stream.BoundBuilder to newNexusOperator.
func (k Keeper) TriggerSessionSubLeaseTakeover(
	ctx context.Context,
	sessionID []byte,
	oldNexusOperator string,
	newNexusOperator string,
	takeoverHeight uint64,
) (int, error) {
	if len(sessionID) != types.Hash32Len || takeoverHeight == 0 {
		return 0, fmt.Errorf("takeover requires 32-byte session_id and positive height")
	}
	var oldNexusBytes []byte
	if oldNexusOperator != "" {
		raw, _, err := k.canonicalAddress("old_nexus_operator", oldNexusOperator)
		if err != nil {
			return 0, err
		}
		oldNexusBytes = raw
	}
	if newNexusOperator != "" {
		if _, canonicalNew, err := k.canonicalAddress("new_nexus_operator", newNexusOperator); err != nil || canonicalNew != newNexusOperator {
			return 0, fmt.Errorf("new_nexus_operator must be canonical")
		}
		if err := k.verifyActiveBuilderAuthority(ctx, newNexusOperator); err != nil {
			return 0, err
		}
		stream, err := k.ReadStream(ctx, sessionID)
		if err != nil {
			return 0, err
		}
		if oldNexusBytes == nil && stream.BoundBuilder != "" {
			if raw, _, addrErr := k.canonicalAddress("bound_builder", stream.BoundBuilder); addrErr == nil {
				oldNexusBytes = raw
			}
		}
		if stream.BoundBuilder != newNexusOperator {
			prev := stream
			stream.BoundBuilder = newNexusOperator
			stream.BoundChangeHeight = takeoverHeight
			stream.LastActiveHeight = takeoverHeight
			if err := k.replaceStreamState(ctx, prev, stream); err != nil {
				return 0, err
			}
		}
	}

	_, records, err := k.ListSessionSubLeaseAllocations(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	transitioned := 0
	for _, rec := range records {
		if rec.TakeoverHeight != 0 {
			continue
		}
		if len(oldNexusBytes) > 0 && !bytes.Equal(rec.NexusOperator, oldNexusBytes) {
			continue
		}
		rec.TakeoverHeight = takeoverHeight
		key := collections.Join(types.Hash32Key(sessionID), types.Hash32Key(rec.CertDigest))
		if err := k.SubLeaseAllocation.Set(ctx, key, rec); err != nil {
			return 0, err
		}
		transitioned++
	}
	return transitioned, nil
}

// ClaimPreDispatchTicket allows a Worker to claim compensation under an ACTIVE or
// 30-block DRAINING SubLeaseCert using a Nexus-signed PreDispatchTicket.
//
// During DRAINING (TakeoverHeight > 0 && currentHeight < TakeoverHeight + 30):
//   - STRICTLY enforces ticket.IssuedHeight < alloc.TakeoverHeight (tail orders only!);
//   - Rejects any claim once currentHeight >= TakeoverHeight + 30 (RELEASED).
func (k Keeper) ClaimPreDispatchTicket(
	ctx context.Context,
	ticketProto types.PreDispatchTicketV1,
	claimedFeeMicro uint64,
) ([32]byte, error) {
	var zero [32]byte
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return zero, err
	}
	ticket, err := preDispatchTicketFromProto(ticketProto)
	if err != nil {
		return zero, err
	}
	if ticket.ChainID != sdkCtx.ChainID() {
		return zero, fmt.Errorf("ticket chain_id mismatch")
	}
	if claimedFeeMicro == 0 || claimedFeeMicro > ticket.MaxFeeMicro {
		return zero, fmt.Errorf("claimed_fee_micro %d outside (0, %d]", claimedFeeMicro, ticket.MaxFeeMicro)
	}
	if height < ticket.IssuedHeight || height > ticket.ExpiryHeight {
		return zero, fmt.Errorf("pre-dispatch ticket height %d outside [%d, %d]", height, ticket.IssuedHeight, ticket.ExpiryHeight)
	}

	nexusPub, err := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeBuilder, ticket.NexusOperator)
	if err != nil {
		return zero, fmt.Errorf("resolve nexus service key: %w", err)
	}
	if err := ticket.Verify(nexusPub); err != nil {
		return zero, fmt.Errorf("verify pre-dispatch ticket signature: %w", err)
	}
	ticketDigest, err := ticket.Digest()
	if err != nil {
		return zero, err
	}

	if has, err := k.PreDispatchTicketClaim.Has(ctx, ticketDigest[:]); err != nil {
		return zero, err
	} else if has {
		return zero, fmt.Errorf("pre-dispatch ticket %x already claimed", ticketDigest)
	}
	workerBytes, canonicalWorker, err := k.canonicalAddress("worker_operator_address", ticket.WorkerOperator)
	if err != nil || canonicalWorker != ticket.WorkerOperator {
		return zero, fmt.Errorf("worker_operator_address must be canonical")
	}
	seqKey := collections.Join3(types.Hash32Key(ticket.SubLeaseDigest[:]), types.AddrKey(workerBytes), ticket.TicketSeq)
	if has, err := k.PreDispatchTicketSeq.Has(ctx, seqKey); err != nil {
		return zero, err
	} else if has {
		return zero, fmt.Errorf("duplicate pre-dispatch ticket_seq %d", ticket.TicketSeq)
	}

	allocKey := collections.Join(types.Hash32Key(ticket.SessionID[:]), types.Hash32Key(ticket.SubLeaseDigest[:]))
	rec, err := k.SubLeaseAllocation.Get(ctx, allocKey)
	if err != nil {
		return zero, fmt.Errorf("sublease allocation not found: %w", err)
	}
	alloc, err := k.subLeaseAllocToDispatch(rec)
	if err != nil {
		return zero, err
	}
	if alloc.NexusOperator != ticket.NexusOperator {
		return zero, fmt.Errorf("ticket nexus %s != sublease nexus %s", ticket.NexusOperator, alloc.NexusOperator)
	}

	status := alloc.StatusAtHeight(height)
	switch status {
	case dispatch.SubLeaseStatusActive:
		// Live sublease: permitted.
	case dispatch.SubLeaseStatusDraining:
		// 30-block DRAINING window: ONLY tail tickets issued strictly before TakeoverHeight are permitted!
		if ticket.IssuedHeight >= alloc.TakeoverHeight {
			return zero, fmt.Errorf("pre-dispatch ticket issued_height %d >= takeover_height %d rejected during DRAINING",
				ticket.IssuedHeight, alloc.TakeoverHeight)
		}
	default:
		return zero, fmt.Errorf("sublease %x is RELEASED after 30-block DRAINING window; unused cap unlocked", ticket.SubLeaseDigest)
	}

	nextSettled, err := dispatch.CheckedAddUint64(rec.SettledMicro, claimedFeeMicro)
	if err != nil || nextSettled > rec.MaxCapMicro {
		return zero, fmt.Errorf("pre-dispatch claim exceeds sublease max_cap_micro (%d > %d)", nextSettled, rec.MaxCapMicro)
	}

	if err := k.debitSessionEscrowForADR0047(ctx, ticket.SessionID[:], claimedFeeMicro, rec.AuthorizedBySessionKey, height); err != nil {
		return zero, err
	}
	// Move claimed tail compensation to Hub Rewards and credit Worker's claimable task fee ledger.
	coins, err := k.sessionCoins(ctx, claimedFeeMicro)
	if err != nil {
		return zero, err
	}
	if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, shared.TaskEscrowModuleName, hubtypes.RewardsModuleName, coins); err != nil {
		return zero, err
	}
	if err := k.hubKeeper.CreditTaskSettlementEarnings(ctx, ticket.SessionID[:], ticketDigest[:], []hubtypes.TaskEarningsCredit{{
		Beneficiary: canonicalWorker,
		Amount:      shared.NewAmount(claimedFeeMicro),
	}}, height); err != nil {
		return zero, err
	}

	rec.SettledMicro = nextSettled
	if err := k.SubLeaseAllocation.Set(ctx, allocKey, rec); err != nil {
		return zero, err
	}
	if err := k.PreDispatchTicketSeq.Set(ctx, seqKey); err != nil {
		return zero, err
	}
	nexusBytes, _, _ := k.canonicalAddress("nexus_operator", ticket.NexusOperator)
	if err := k.PreDispatchTicketClaim.Set(ctx, ticketDigest[:], internaltypes.PreDispatchTicketClaimRecord{
		TicketDigest:    ticketDigest[:],
		SessionId:       ticket.SessionID[:],
		SubLeaseDigest:  ticket.SubLeaseDigest[:],
		NexusOperator:   nexusBytes,
		WorkerOperator:  workerBytes,
		TicketSeq:       ticket.TicketSeq,
		ClaimedFeeMicro: claimedFeeMicro,
		IssuedHeight:    ticket.IssuedHeight,
		ClaimedHeight:   height,
	}); err != nil {
		return zero, err
	}
	return ticketDigest, nil
}

func (k Keeper) debitSessionEscrowForADR0047(ctx context.Context, sessionID []byte, amountMicro uint64, usedSessionKey bool, height uint64) error {
	if amountMicro == 0 {
		return nil
	}
	stream, err := k.ReadStream(ctx, sessionID)
	if err != nil {
		return err
	}
	balance, err := shared.ParseAmount(stream.Balance)
	if err != nil {
		return err
	}
	frozen, err := shared.ParseAmount(stream.FrozenTotal)
	if err != nil || frozen > balance {
		return fmt.Errorf("invalid session frozen balance")
	}
	if balance-frozen < amountMicro {
		return fmt.Errorf("insufficient available session escrow: have %d need %d", balance-frozen, amountMicro)
	}
	if usedSessionKey {
		spent, err := shared.ParseAmount(stream.SessionKeySpent)
		if err != nil {
			return err
		}
		capAmt, err := shared.ParseAmount(stream.SessionKeySpendCap)
		if err != nil {
			return err
		}
		nextSpent, addErr := dispatch.CheckedAddUint64(spent, amountMicro)
		if addErr != nil || (capAmt != 0 && nextSpent > capAmt) {
			return types.ErrSessionKeySpendCapExceeded
		}
		stream.SessionKeySpent = shared.NewAmount(nextSpent)
	}
	prev := stream
	stream.Balance = shared.NewAmount(balance - amountMicro)
	stream.LastActiveHeight = height
	if stream.Status == types.SessionStatus_SESSION_STATUS_IDLE {
		stream.Status = types.SessionStatus_SESSION_STATUS_ACTIVE
	}
	return k.replaceStreamState(ctx, prev, stream)
}

func (k Keeper) verifyActiveBuilderAuthority(ctx context.Context, nexusOperator string) error {
	if auth, err := k.hubKeeper.GetBuilderDispatchAuthority(ctx, nexusOperator); err == nil {
		if auth.Binding.Status != hubtypes.ServiceKeyStatusActive {
			return fmt.Errorf("nexus %s builder service key is not ACTIVE", nexusOperator)
		}
		return nil
	}
	_, err := k.resolveCompressedServicePubKey(ctx, shared.ParticipantTypeBuilder, nexusOperator)
	return err
}

func (k Keeper) resolveCompressedServicePubKey(ctx context.Context, participantType string, operator string) ([]byte, error) {
	snap, err := k.hubKeeper.GetCurrentServiceKey(ctx, participantType, operator)
	if err != nil {
		return nil, err
	}
	if snap.Status != hubtypes.ServiceKeyStatusActive {
		return nil, fmt.Errorf("operator %s service key is not ACTIVE", operator)
	}
	return decodeServicePubKeyBytes(snap.ServicePubkey)
}
