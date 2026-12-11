package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/hkdf"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

const (
	// MalformedOpeningDataFaultExitCode is go_verifier / prover exit code 30 (DATA_FAULT).
	MalformedOpeningDataFaultExitCode uint32 = 30
)

// FivePartyParticipantCandidate describes a staked Prover or Panel Verifier
// candidate for the H+2 joint 5-party VRF draw.
type FivePartyParticipantCandidate struct {
	Slot            uint32
	OperatorAddress string
	Weight          uint64
	BondMicro       uint64
	PubKey33        []byte
	EnvClassID      string
}

// FivePartyAuditView exposes the decoded H+2 5-party segment audit state.
type FivePartyAuditView struct {
	TaskID                  [32]byte
	SegmentDigest           [32]byte
	WorkerOperator          string
	Selection               dispatch.JointFivePartySelection
	PartyOperators          [dispatch.FivePartyCount]string
	PartyPubKeys            [dispatch.FivePartyCount][]byte
	DrawHeight              uint64
	PrimaryTakeoverHeight   uint64
	ProofDeadlineHeight     uint64
	OpeningCommitted        bool
	KCTag                   [32]byte
	CiphertextSHA256        [32]byte
	PanelDAQuorumMet        bool
	WorkerTimeoutDischarged bool
	P1CustodyAcked          bool
	P2CustodyAcked          bool
	MalformedReported       bool
	ProverBaseFeeMicro      uint64
	Resolved                bool
	Resolution              string
}

// ActiveProverOperatorAtHeight returns P1 before PrimaryTakeoverHeight (0.5 * T_proof),
// and enables P2 backup automatic takeover/race once height >= PrimaryTakeoverHeight.
func (v FivePartyAuditView) ActiveProverOperatorsAtHeight(height uint64) (primary string, backupActive bool, backup string) {
	return v.PartyOperators[dispatch.PartyIndexPrimaryProv],
		height >= v.PrimaryTakeoverHeight,
		v.PartyOperators[dispatch.PartyIndexBackupProv]
}

// DrawJointFivePartyAtHPlus2 executes the H+2 beacon joint VRF draw of staked
// Primary/Backup Provers {P1, P2} (requiring ProverBond >= $2,000 = 2_000_000_000 micro)
// and staked 3-Verifier Panel {V1, V2, V3} (optionally filtered by homogeneous requiredEnvClassID),
// locking all 5 registered 33-byte compressed secp256k1 HPKE/service public keys.
func (k Keeper) DrawJointFivePartyAtHPlus2(
	ctx context.Context,
	taskID [32]byte,
	segmentDigest [32]byte,
	workerOperator string,
	workerSlot *uint32,
	beaconHPlus2 [32]byte,
	proverCandidates []FivePartyParticipantCandidate,
	verifierCandidates []FivePartyParticipantCandidate,
	requiredEnvClassID string,
	proofWindowBlocks uint64,
	proverBaseFeeMicro uint64,
) (FivePartyAuditView, error) {
	var view FivePartyAuditView
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return view, err
	}
	workerRaw, canonicalWorker, err := k.canonicalAddress("worker_operator_address", workerOperator)
	if err != nil || canonicalWorker != workerOperator {
		return view, fmt.Errorf("worker_operator_address must be canonical")
	}

	// If proverCandidates not explicitly passed, load from Hub's staked Pool-P registry.
	if len(proverCandidates) == 0 {
		if ext, ok := k.hubKeeper.(types.ADR0047HubKeeper); ok {
			hubProvers, pErr := ext.EligibleStakedProverPool(ctx, hubtypes.MinimumProverBondMicro)
			if pErr != nil {
				return view, pErr
			}
			for _, hp := range hubProvers {
				proverCandidates = append(proverCandidates, FivePartyParticipantCandidate{
					Slot:            hp.Slot,
					OperatorAddress: hp.OperatorAddress,
					Weight:          hp.Weight,
					BondMicro:       hp.ProverBondMicro,
					PubKey33:        hp.HPKEPubKey,
				})
			}
		}
	}

	proverBySlot := make(map[uint32]FivePartyParticipantCandidate, len(proverCandidates))
	weightedProvers := make([]dispatch.WeightedMember, 0, len(proverCandidates))
	for _, pc := range proverCandidates {
		if pc.OperatorAddress == canonicalWorker || pc.Weight == 0 {
			continue
		}
		if pc.BondMicro < hubtypes.MinimumProverBondMicro {
			// Pool-P hard gate: ProverBond >= $2,000 (2,000,000,000 micro).
			continue
		}
		if len(pc.PubKey33) != 33 {
			continue
		}
		if _, _, aErr := k.canonicalAddress("prover_operator", pc.OperatorAddress); aErr != nil {
			continue
		}
		proverBySlot[pc.Slot] = pc
		weightedProvers = append(weightedProvers, dispatch.WeightedMember{Slot: pc.Slot, Weight: pc.Weight})
	}

	verifierBySlot := make(map[uint32]FivePartyParticipantCandidate, len(verifierCandidates))
	envPool := make([]dispatch.EnvClassMember, 0, len(verifierCandidates))
	for _, vc := range verifierCandidates {
		if vc.OperatorAddress == canonicalWorker || vc.Weight == 0 || len(vc.PubKey33) != 33 {
			continue
		}
		if _, _, aErr := k.canonicalAddress("verifier_operator", vc.OperatorAddress); aErr != nil {
			continue
		}
		verifierBySlot[vc.Slot] = vc
		envPool = append(envPool, dispatch.EnvClassMember{
			Slot:       vc.Slot,
			Weight:     vc.Weight,
			EnvClassID: vc.EnvClassID,
		})
	}
	weightedVerifiers := dispatch.FilterHomogeneousPanelPool(envPool, requiredEnvClassID)

	sel, err := dispatch.DrawJointFiveParty(
		sdkCtx.ChainID(),
		beaconHPlus2,
		segmentDigest,
		workerSlot,
		weightedProvers,
		weightedVerifiers,
	)
	if err != nil {
		return view, err
	}

	if proofWindowBlocks < 2 {
		proofWindowBlocks = 240 // ~120s default proof budget
	}
	halfWindow := (proofWindowBlocks + 1) / 2 // ceil(0.5 * T_proof)

	slots := sel.Slots()
	partyRawAddrs := make([][]byte, dispatch.FivePartyCount)
	partyPubs := make([][]byte, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		var cand FivePartyParticipantCandidate
		var ok bool
		if i < 2 {
			cand, ok = proverBySlot[slots[i]]
		} else {
			cand, ok = verifierBySlot[slots[i]]
		}
		if !ok {
			return view, fmt.Errorf("drawn party %d slot %d missing from candidate map", i, slots[i])
		}
		rawAddr, _, _ := k.canonicalAddress("party_operator", cand.OperatorAddress)
		partyRawAddrs[i] = rawAddr
		partyPubs[i] = bytes.Clone(cand.PubKey33)
		view.PartyOperators[i] = cand.OperatorAddress
		view.PartyPubKeys[i] = bytes.Clone(cand.PubKey33)
	}

	rec := internaltypes.FivePartySegmentAuditRecord{
		TaskId:                taskID[:],
		SegmentDigest:         segmentDigest[:],
		WorkerOperator:        workerRaw,
		PrimaryProverSlot:     sel.PrimaryProver,
		BackupProverSlot:      sel.BackupProver,
		VerifierSlots:         []uint32{sel.Verifiers[0], sel.Verifiers[1], sel.Verifiers[2]},
		PartyOperators:        partyRawAddrs,
		PartyPubKeys:          partyPubs,
		DrawHeight:            height,
		PrimaryTakeoverHeight: height + halfWindow,
		ProofDeadlineHeight:   height + proofWindowBlocks,
		ProverBaseFeeMicro:    proverBaseFeeMicro,
	}
	key := collections.Join(types.Hash32Key(taskID[:]), types.Hash32Key(segmentDigest[:]))
	if err := k.FivePartySegmentAudit.Set(ctx, key, rec); err != nil {
		return view, err
	}

	view.TaskID = taskID
	view.SegmentDigest = segmentDigest
	view.WorkerOperator = canonicalWorker
	view.Selection = sel
	view.DrawHeight = height
	view.PrimaryTakeoverHeight = rec.PrimaryTakeoverHeight
	view.ProofDeadlineHeight = rec.ProofDeadlineHeight
	view.ProverBaseFeeMicro = proverBaseFeeMicro
	return view, nil
}

// GetFivePartySegmentAudit loads the decoded FivePartyAuditView for (taskID, segmentDigest).
func (k Keeper) GetFivePartySegmentAudit(ctx context.Context, taskID, segmentDigest [32]byte) (FivePartyAuditView, internaltypes.FivePartySegmentAuditRecord, error) {
	var view FivePartyAuditView
	key := collections.Join(types.Hash32Key(taskID[:]), types.Hash32Key(segmentDigest[:]))
	rec, err := k.FivePartySegmentAudit.Get(ctx, key)
	if err != nil {
		return view, rec, err
	}
	workerAddr, err := k.sessionAddressFromStore("worker_operator", rec.WorkerOperator)
	if err != nil {
		return view, rec, err
	}
	view.TaskID = taskID
	view.SegmentDigest = segmentDigest
	view.WorkerOperator = workerAddr
	view.Selection = dispatch.JointFivePartySelection{
		PrimaryProver: rec.PrimaryProverSlot,
		BackupProver:  rec.BackupProverSlot,
	}
	if len(rec.VerifierSlots) == 3 {
		view.Selection.Verifiers = [3]uint32{rec.VerifierSlots[0], rec.VerifierSlots[1], rec.VerifierSlots[2]}
	}
	for i := 0; i < dispatch.FivePartyCount && i < len(rec.PartyOperators) && i < len(rec.PartyPubKeys); i++ {
		addr, aErr := k.sessionAddressFromStore("party_operator", rec.PartyOperators[i])
		if aErr != nil {
			return view, rec, aErr
		}
		view.PartyOperators[i] = addr
		view.PartyPubKeys[i] = bytes.Clone(rec.PartyPubKeys[i])
	}
	view.DrawHeight = rec.DrawHeight
	view.PrimaryTakeoverHeight = rec.PrimaryTakeoverHeight
	view.ProofDeadlineHeight = rec.ProofDeadlineHeight
	view.OpeningCommitted = rec.OpeningCommitted
	copy(view.KCTag[:], rec.KcTag)
	copy(view.CiphertextSHA256[:], rec.CiphertextSha256)
	view.PanelDAQuorumMet = rec.PanelDaQuorumMet
	view.WorkerTimeoutDischarged = rec.WorkerTimeoutDischarged
	view.P1CustodyAcked = rec.P1CustodyAcked
	view.P2CustodyAcked = rec.P2CustodyAcked
	view.MalformedReported = rec.MalformedReported
	view.ProverBaseFeeMicro = rec.ProverBaseFeeMicro
	view.Resolved = rec.Resolved
	view.Resolution = rec.Resolution
	return view, rec, nil
}

// CommitKeyCommittingOpeningHeader records the Worker's on-chain KC_tag,
// CiphertextSHA256, and 5 deterministic HPKE wraps for {P1, P2, V1, V2, V3}.
func (k Keeper) CommitKeyCommittingOpeningHeader(ctx context.Context, hdr types.KeyCommittingOpeningHeaderV1) error {
	if len(hdr.TaskId) != 32 || len(hdr.SegmentDigest) != 32 || len(hdr.KcTag) != 32 || len(hdr.CiphertextSha256) != 32 {
		return fmt.Errorf("opening header requires 32-byte task_id, segment_digest, kc_tag, and ciphertext_sha256")
	}
	if len(hdr.Recipients) != dispatch.FivePartyCount {
		return fmt.Errorf("opening header requires exactly %d recipient wraps, got %d", dispatch.FivePartyCount, len(hdr.Recipients))
	}
	var tid, sd [32]byte
	copy(tid[:], hdr.TaskId)
	copy(sd[:], hdr.SegmentDigest)
	_, rec, err := k.GetFivePartySegmentAudit(ctx, tid, sd)
	if err != nil {
		return err
	}
	if rec.OpeningCommitted {
		return fmt.Errorf("opening header already committed for segment %x", sd)
	}
	ephPubs := make([][]byte, dispatch.FivePartyCount)
	wrapped := make([][]byte, dispatch.FivePartyCount)
	for i, r := range hdr.Recipients {
		if len(r.EphemeralPubKey) != 33 || len(r.WrappedCek) != 32 {
			return fmt.Errorf("recipient[%d] requires 33-byte ephemeral_pub_key and 32-byte wrapped_cek", i)
		}
		ephPubs[i] = bytes.Clone(r.EphemeralPubKey)
		wrapped[i] = bytes.Clone(r.WrappedCek)
	}
	rec.KcTag = bytes.Clone(hdr.KcTag)
	rec.CiphertextSha256 = bytes.Clone(hdr.CiphertextSha256)
	rec.WrappedEphemeralPubs = ephPubs
	rec.WrappedCeks = wrapped
	rec.OpeningCommitted = true
	return k.FivePartySegmentAudit.Set(ctx, collections.Join(types.Hash32Key(tid[:]), types.Hash32Key(sd[:])), rec)
}

// RecordOpeningDAReceipt verifies >= 2/3 staked H+2 Panel {V1, V2, V3} signatures
// via dispatch.OpeningDAReceipt.VerifyQuorum. Once verified, it immediately
// discharges the Worker from any subsequent timeout liability caused by Prover downtime!
func (k Keeper) RecordOpeningDAReceipt(ctx context.Context, receiptProto types.OpeningDAReceiptV1) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if len(receiptProto.TaskId) != 32 || len(receiptProto.SegmentDigest) != 32 ||
		len(receiptProto.CiphertextSha256) != 32 || len(receiptProto.KcTag) != 32 {
		return fmt.Errorf("opening DA receipt requires 32-byte task_id, segment_digest, ciphertext_sha256, and kc_tag")
	}
	var tid, sd, csha, kct [32]byte
	copy(tid[:], receiptProto.TaskId)
	copy(sd[:], receiptProto.SegmentDigest)
	copy(csha[:], receiptProto.CiphertextSha256)
	copy(kct[:], receiptProto.KcTag)

	view, rec, err := k.GetFivePartySegmentAudit(ctx, tid, sd)
	if err != nil {
		return err
	}
	if !rec.OpeningCommitted {
		return fmt.Errorf("opening header must be committed before recording OpeningDAReceipt")
	}
	if !bytes.Equal(rec.KcTag, kct[:]) || !bytes.Equal(rec.CiphertextSha256, csha[:]) {
		return fmt.Errorf("opening DA receipt kc_tag or ciphertext_sha256 does not match committed header")
	}

	votes := make([]dispatch.PanelCustodyVote, len(receiptProto.Votes))
	for i, v := range receiptProto.Votes {
		if v.VerifierIndex >= 3 {
			return fmt.Errorf("invalid panel verifier_index %d (must be 0, 1, or 2)", v.VerifierIndex)
		}
		votes[i] = dispatch.PanelCustodyVote{
			VerifierIndex: uint8(v.VerifierIndex),
			Signature:     bytes.Clone(v.Signature),
		}
	}
	da := dispatch.OpeningDAReceipt{
		ChainID:          sdkCtx.ChainID(),
		TaskID:           tid,
		SegmentDigest:    sd,
		CiphertextSHA256: csha,
		KCTag:            kct,
		Votes:            votes,
	}
	panelPubs := [3][]byte{
		view.PartyPubKeys[dispatch.PartyIndexVerifier1],
		view.PartyPubKeys[dispatch.PartyIndexVerifier2],
		view.PartyPubKeys[dispatch.PartyIndexVerifier3],
	}
	if err := da.VerifyQuorum(panelPubs); err != nil {
		return err
	}

	rec.PanelDaQuorumMet = true
	rec.WorkerTimeoutDischarged = true
	return k.FivePartySegmentAudit.Set(ctx, collections.Join(types.Hash32Key(tid[:]), types.Hash32Key(sd[:])), rec)
}

// RecordProverCustodyAck verifies an explicit Prover custody acknowledgment
// signed by P1 (or P2 when ack.IsBackupProver == true).
func (k Keeper) RecordProverCustodyAck(ctx context.Context, ack dispatch.ProverCustodyAck) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if ack.ChainID != sdkCtx.ChainID() {
		return fmt.Errorf("prover custody ack chain_id mismatch")
	}
	view, rec, err := k.GetFivePartySegmentAudit(ctx, ack.TaskID, ack.SegmentDigest)
	if err != nil {
		return err
	}
	if !rec.OpeningCommitted {
		return fmt.Errorf("opening header not committed")
	}
	if !bytes.Equal(rec.KcTag, ack.KCTag[:]) || !bytes.Equal(rec.CiphertextSha256, ack.CiphertextSHA256[:]) {
		return fmt.Errorf("prover custody ack kc_tag or ciphertext_sha256 mismatch")
	}
	partyIdx := dispatch.PartyIndexPrimaryProv
	if ack.IsBackupProver {
		partyIdx = dispatch.PartyIndexBackupProv
	}
	if err := ack.Verify(view.PartyPubKeys[partyIdx]); err != nil {
		return fmt.Errorf("invalid prover custody ack signature: %w", err)
	}
	if ack.IsBackupProver {
		rec.P2CustodyAcked = true
	} else {
		rec.P1CustodyAcked = true
	}
	return k.FivePartySegmentAudit.Set(ctx, collections.Join(types.Hash32Key(ack.TaskID[:]), types.Hash32Key(ack.SegmentDigest[:])), rec)
}

// ApplyProverMissSlash enforces the ADR-0047 Prover anti-framing invariant:
// ProverMissSlash on P1 may ONLY trigger after P1 has signed ProverCustodyAck
// OR >= 2/3 staked Panel {V1, V2, V3} signed OpeningDAReceipt (proving data availability),
// AND no valid DLEQ fault or MalformedOpeningReport is pending/resolved!
func (k Keeper) ApplyProverMissSlash(
	ctx context.Context,
	taskID, segmentDigest [32]byte,
	proverMissSlashBps uint32,
) (slashedMicro uint64, err error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	view, rec, err := k.GetFivePartySegmentAudit(ctx, taskID, segmentDigest)
	if err != nil {
		return 0, err
	}
	if rec.Resolved {
		return 0, fmt.Errorf("segment audit already resolved (%s)", rec.Resolution)
	}
	if rec.MalformedReported {
		return 0, fmt.Errorf("cannot slash Prover while MalformedOpeningReport is awaiting Panel adjudication")
	}
	if height <= rec.PrimaryTakeoverHeight {
		return 0, fmt.Errorf("primary Prover P1 window (until height %d) has not elapsed", rec.PrimaryTakeoverHeight)
	}
	// Hard anti-framing gate: P1 must have acknowledged custody OR >= 2/3 Panel confirmed DA delivery!
	if !rec.P1CustodyAcked && !rec.PanelDaQuorumMet {
		return 0, fmt.Errorf("ProverMissSlash rejected: neither P1 ProverCustodyAck nor >= 2/3 Panel OpeningDAReceipt exists")
	}
	if proverMissSlashBps == 0 {
		proverMissSlashBps = 500 // 5% miss slash default
	}
	p1Addr := view.PartyOperators[dispatch.PartyIndexPrimaryProv]
	if ext, ok := k.hubKeeper.(types.ADR0047HubKeeper); ok {
		slashed, _, slashErr := ext.ApplyADR0047Slash(ctx, p1Addr, shared.DutyVerifier, proverMissSlashBps, true, "PROVER_MISS_SLASH", segmentDigest[:], height)
		return slashed, slashErr
	}
	return 0, nil
}

// AdjudicateDLEQDecryptionFault verifies a 96-byte Chaum-Pedersen DLEQ decryption
// fault proof against the Worker's committed KeyCommittingOpeningHeader:
//   - If the Worker fed a fake wrapped key / mismatched KC_tag to party_index:
//     slashes Worker 25% (2500 bps) + Jail immediately, Prover has 0% liability!
//   - If a malicious Prover/Verifier submits DLEQ against an honest Worker:
//     deterministically returns dispatch.ErrNoDecryptionFault and rejects!
func (k Keeper) AdjudicateDLEQDecryptionFault(
	ctx context.Context,
	report types.DLEQFaultProofReportV1,
	ciphertext []byte,
) (slashedWorkerMicro uint64, err error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	if len(report.TaskId) != 32 || len(report.SegmentDigest) != 32 {
		return 0, fmt.Errorf("DLEQ report requires 32-byte task_id and segment_digest")
	}
	if len(report.DleqProof) != dispatch.DLEQFaultProofWireSize {
		return 0, fmt.Errorf("%w: expected 96-byte DLEQ proof, got %d", dispatch.ErrDLEQInvalid, len(report.DleqProof))
	}
	if report.PartyIndex >= dispatch.FivePartyCount {
		return 0, fmt.Errorf("%w: party_index %d >= 5", dispatch.ErrDLEQInvalid, report.PartyIndex)
	}

	var tid, sd [32]byte
	copy(tid[:], report.TaskId)
	copy(sd[:], report.SegmentDigest)
	view, rec, err := k.GetFivePartySegmentAudit(ctx, tid, sd)
	if err != nil {
		return 0, err
	}
	if rec.Resolved {
		return 0, fmt.Errorf("segment audit already resolved (%s)", rec.Resolution)
	}
	if !rec.OpeningCommitted {
		return 0, fmt.Errorf("opening header is not committed")
	}
	if report.ReporterOperatorAddress != view.PartyOperators[report.PartyIndex] {
		return 0, fmt.Errorf("reporter %s does not match drawn party[%d] (%s)",
			report.ReporterOperatorAddress, report.PartyIndex, view.PartyOperators[report.PartyIndex])
	}
	actualCipherSHA := sha256.Sum256(ciphertext)
	if !bytes.Equal(actualCipherSHA[:], rec.CiphertextSha256) {
		return 0, fmt.Errorf("supplied ciphertext SHA-256 does not match committed ciphertext_sha256")
	}

	var env dispatch.KeyCommittingOpeningEnvelope
	env.SegmentDigest = sd
	copy(env.KCTag[:], rec.KcTag)
	copy(env.CiphertextSHA256[:], rec.CiphertextSha256)
	env.Ciphertext = ciphertext
	for i := 0; i < dispatch.FivePartyCount; i++ {
		copy(env.Recipients[i].EphemeralPubKey[:], rec.WrappedEphemeralPubs[i])
		copy(env.Recipients[i].WrappedCEK[:], rec.WrappedCeks[i])
	}

	var proof96 [dispatch.DLEQFaultProofWireSize]byte
	copy(proof96[:], report.DleqProof)

	if err := dispatch.VerifyDLEQDecryptionFault(env, int(report.PartyIndex), view.PartyPubKeys[report.PartyIndex], proof96); err != nil {
		return 0, err
	}

	// Objective decryption fault proven in zero knowledge!
	// Slash Worker 25% (2500 bps) + Jail; Prover incurs zero liability.
	slashed, _, err := k.applyADR0047DeterrentSlashAndJail(ctx, view.WorkerOperator, shared.DutyWorker, "DLEQ_DECRYPTION_FAULT", proof96[:32], height)
	if err != nil {
		return 0, err
	}
	rec.Resolved = true
	rec.Resolution = "WORKER_SLASHED_DLEQ_FAULT"
	if err := k.FivePartySegmentAudit.Set(ctx, collections.Join(types.Hash32Key(tid[:]), types.Hash32Key(sd[:])), rec); err != nil {
		return 0, err
	}
	return slashed, nil
}

var secp256k1GeneratorCompressed = func() []byte {
	var one secp.ModNScalar
	one.SetInt(1)
	return secp.NewPrivateKey(&one).PubKey().SerializeCompressed()
}()

func verifyHeaderOnlyDLEQDecryptionFault(
	segmentDigest [32]byte,
	partyIdx int,
	recipientPubCompressed []byte,
	ephPubCompressed []byte,
	wrappedCEK []byte,
	committedKCTag []byte,
	committedCiphertextSHA256 []byte,
	proof [dispatch.DLEQFaultProofWireSize]byte,
) error {
	if partyIdx < 0 || partyIdx >= dispatch.FivePartyCount {
		return fmt.Errorf("%w: invalid party index %d", dispatch.ErrDLEQInvalid, partyIdx)
	}
	if len(recipientPubCompressed) != 33 || len(ephPubCompressed) != 33 || len(wrappedCEK) != 32 ||
		len(committedKCTag) != 32 || len(committedCiphertextSHA256) != 32 {
		return fmt.Errorf("%w: malformed committed header or key lengths", dispatch.ErrDLEQInvalid)
	}
	recipientPub, err := secp.ParsePubKey(recipientPubCompressed)
	if err != nil {
		return fmt.Errorf("%w: parse recipient pubkey: %v", dispatch.ErrDLEQInvalid, err)
	}
	ephPub, err := secp.ParsePubKey(ephPubCompressed)
	if err != nil {
		return fmt.Errorf("%w: parse ephemeral pubkey: %v", dispatch.ErrDLEQInvalid, err)
	}

	var sharedComp [33]byte
	if (proof[32] & 0x80) != 0 {
		sharedComp[0] = 0x03
	} else {
		sharedComp[0] = 0x02
	}
	copy(sharedComp[1:33], proof[0:32])
	sharedPt, err := secp.ParsePubKey(sharedComp[:])
	if err != nil {
		return fmt.Errorf("%w: invalid shared curve point: %v", dispatch.ErrDLEQInvalid, err)
	}

	var chalBytes [32]byte
	copy(chalBytes[:], proof[32:64])
	chalBytes[0] &= 0x7f
	var cScalar, zScalar secp.ModNScalar
	if overflow := cScalar.SetByteSlice(chalBytes[:]); overflow {
		return fmt.Errorf("%w: challenge scalar overflow", dispatch.ErrDLEQInvalid)
	}
	if overflow := zScalar.SetByteSlice(proof[64:96]); overflow || zScalar.IsZero() {
		return fmt.Errorf("%w: invalid response scalar z", dispatch.ErrDLEQInvalid)
	}

	var negC secp.ModNScalar
	negC.Set(&cScalar)
	negC.Negate()

	var zGJ, pkJ, cPKJ, a1J secp.JacobianPoint
	secp.ScalarBaseMultNonConst(&zScalar, &zGJ)
	recipientPub.AsJacobian(&pkJ)
	secp.ScalarMultNonConst(&negC, &pkJ, &cPKJ)
	secp.AddNonConst(&zGJ, &cPKJ, &a1J)
	a1J.ToAffine()
	if (a1J.X.IsZero() && a1J.Y.IsZero()) || a1J.Z.IsZero() {
		return fmt.Errorf("%w: A1 at infinity", dispatch.ErrDLEQInvalid)
	}
	a1 := secp.NewPublicKey(&a1J.X, &a1J.Y)

	var rJ, sJ, zRJ, cSJ, a2J secp.JacobianPoint
	ephPub.AsJacobian(&rJ)
	sharedPt.AsJacobian(&sJ)
	secp.ScalarMultNonConst(&zScalar, &rJ, &zRJ)
	secp.ScalarMultNonConst(&negC, &sJ, &cSJ)
	secp.AddNonConst(&zRJ, &cSJ, &a2J)
	a2J.ToAffine()
	if (a2J.X.IsZero() && a2J.Y.IsZero()) || a2J.Z.IsZero() {
		return fmt.Errorf("%w: A2 at infinity", dispatch.ErrDLEQInvalid)
	}
	a2 := secp.NewPublicKey(&a2J.X, &a2J.Y)

	expectedChal := dispatch.HashFields(
		dispatch.DomainDLEQProofV2,
		secp256k1GeneratorCompressed,
		segmentDigest[:],
		[]byte{byte(partyIdx)},
		recipientPub.SerializeCompressed(),
		ephPub.SerializeCompressed(),
		sharedPt.SerializeCompressed(),
		a1.SerializeCompressed(),
		a2.SerializeCompressed(),
	)
	expectedChal[0] &= 0x7f
	if expectedChal != chalBytes {
		return fmt.Errorf("%w: challenge mismatch", dispatch.ErrDLEQInvalid)
	}

	info := make([]byte, 0, len(dispatch.DomainHPKEWrapV1)+33+33+1)
	info = append(info, []byte(dispatch.DomainHPKEWrapV1)...)
	info = append(info, ephPubCompressed...)
	info = append(info, recipientPubCompressed...)
	info = append(info, byte(partyIdx))
	pad := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, sharedPt.SerializeCompressed(), nil, info), pad); err != nil {
		return err
	}
	var candidateCEK [32]byte
	for b := 0; b < 32; b++ {
		candidateCEK[b] = wrappedCEK[b] ^ pad[b]
	}

	kcMsg := make([]byte, 0, len(dispatch.DomainKeyCommittingTagV1)+32)
	kcMsg = append(kcMsg, []byte(dispatch.DomainKeyCommittingTagV1)...)
	kcMsg = append(kcMsg, committedCiphertextSHA256...)
	expectedKCTag := dispatch.BLAKE3Keyed(candidateCEK, kcMsg)

	ephPriv, ephErr := dispatch.DerivePartyEphemeralKey(candidateCEK, partyIdx)
	if ephErr == nil &&
		bytes.Equal(expectedKCTag[:], committedKCTag) &&
		bytes.Equal(ephPriv.PubKey().SerializeCompressed(), ephPubCompressed) {
		return dispatch.ErrNoDecryptionFault
	}
	return nil
}

// AdjudicateDLEQDecryptionFaultHeaderOnly verifies a 96-byte Chaum-Pedersen DLEQ
// decryption fault proof purely against the on-chain committed KeyCommittingOpeningHeader
// (used by MsgSubmitDLEQFaultProof so multi-MB opening ciphertexts never traverse L5 tx payloads).
func (k Keeper) AdjudicateDLEQDecryptionFaultHeaderOnly(
	ctx context.Context,
	report types.DLEQFaultProofReportV1,
) (slashedWorkerMicro uint64, err error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, err
	}
	if len(report.TaskId) != 32 || len(report.SegmentDigest) != 32 {
		return 0, fmt.Errorf("DLEQ report requires 32-byte task_id and segment_digest")
	}
	if len(report.DleqProof) != dispatch.DLEQFaultProofWireSize {
		return 0, fmt.Errorf("%w: expected 96-byte DLEQ proof, got %d", dispatch.ErrDLEQInvalid, len(report.DleqProof))
	}
	if report.PartyIndex >= dispatch.FivePartyCount {
		return 0, fmt.Errorf("%w: party_index %d >= 5", dispatch.ErrDLEQInvalid, report.PartyIndex)
	}

	var tid, sd [32]byte
	copy(tid[:], report.TaskId)
	copy(sd[:], report.SegmentDigest)
	view, rec, err := k.GetFivePartySegmentAudit(ctx, tid, sd)
	if err != nil {
		return 0, err
	}
	if rec.Resolved {
		return 0, fmt.Errorf("segment audit already resolved (%s)", rec.Resolution)
	}
	if !rec.OpeningCommitted {
		return 0, fmt.Errorf("opening header is not committed")
	}
	if report.ReporterOperatorAddress != view.PartyOperators[report.PartyIndex] {
		return 0, fmt.Errorf("reporter %s does not match drawn party[%d] (%s)",
			report.ReporterOperatorAddress, report.PartyIndex, view.PartyOperators[report.PartyIndex])
	}

	var proof96 [dispatch.DLEQFaultProofWireSize]byte
	copy(proof96[:], report.DleqProof)
	pIdx := int(report.PartyIndex)
	if err := verifyHeaderOnlyDLEQDecryptionFault(
		sd,
		pIdx,
		view.PartyPubKeys[pIdx],
		rec.WrappedEphemeralPubs[pIdx],
		rec.WrappedCeks[pIdx],
		rec.KcTag,
		rec.CiphertextSha256,
		proof96,
	); err != nil {
		return 0, err
	}

	slashed, _, err := k.applyADR0047DeterrentSlashAndJail(ctx, view.WorkerOperator, shared.DutyWorker, "DLEQ_DECRYPTION_FAULT", proof96[:32], height)
	if err != nil {
		return 0, err
	}
	rec.Resolved = true
	rec.Resolution = "WORKER_SLASHED_DLEQ_FAULT"
	if err := k.FivePartySegmentAudit.Set(ctx, collections.Join(types.Hash32Key(tid[:]), types.Hash32Key(sd[:])), rec); err != nil {
		return 0, err
	}
	return slashed, nil
}

// ReportMalformedOpening allows P1 or P2 to report DATA_FAULT (exit code 30) on
// an opening whose KC_tag decrypted cleanly to malformed/corrupt payload bytes,
// waking the staked {V1, V2, V3} Panel to run <0.5s CPU `go_verifier --check-opening-only`.
func (k Keeper) ReportMalformedOpening(ctx context.Context, report types.MalformedOpeningReportV1) error {
	if len(report.TaskId) != 32 || len(report.SegmentDigest) != 32 {
		return fmt.Errorf("malformed opening report requires 32-byte task_id and segment_digest")
	}
	if report.FaultExitCode != MalformedOpeningDataFaultExitCode {
		return fmt.Errorf("malformed opening report requires DATA_FAULT exit code %d, got %d",
			MalformedOpeningDataFaultExitCode, report.FaultExitCode)
	}
	var tid, sd [32]byte
	copy(tid[:], report.TaskId)
	copy(sd[:], report.SegmentDigest)
	view, rec, err := k.GetFivePartySegmentAudit(ctx, tid, sd)
	if err != nil {
		return err
	}
	if rec.Resolved {
		return fmt.Errorf("segment audit already resolved")
	}
	if !rec.OpeningCommitted {
		return fmt.Errorf("opening header not committed")
	}
	isP1 := report.ProverOperatorAddress == view.PartyOperators[dispatch.PartyIndexPrimaryProv]
	isP2 := report.ProverOperatorAddress == view.PartyOperators[dispatch.PartyIndexBackupProv]
	if !isP1 && !isP2 {
		return fmt.Errorf("reporter %s is neither P1 nor P2 for segment %x", report.ProverOperatorAddress, sd)
	}
	proverRaw, _, err := k.canonicalAddress("prover_operator_address", report.ProverOperatorAddress)
	if err != nil {
		return err
	}
	rec.MalformedReported = true
	rec.MalformedReporter = proverRaw
	rec.MalformedFaultOffset = report.FaultOffset
	rec.MalformedExitCode = report.FaultExitCode
	return k.FivePartySegmentAudit.Set(ctx, collections.Join(types.Hash32Key(tid[:]), types.Hash32Key(sd[:])), rec)
}

// MalformedOpeningVoteSigningDigest computes the domain-separated signing digest
// for a staked Panel Verifier's <0.5s `go_verifier --check-opening-only` vote.
func MalformedOpeningVoteSigningDigest(chainID string, taskID, segmentDigest [32]byte, verifierIndex uint32, isDataFault bool) [32]byte {
	flag := []byte{0}
	if isDataFault {
		flag = []byte{1}
	}
	return dispatch.HashFields(
		dispatch.DomainMalformedOpeningV1,
		[]byte(chainID),
		taskID[:],
		segmentDigest[:],
		dispatch.Uint32(verifierIndex),
		flag,
	)
}

// SubmitMalformedOpeningPanelVote records one staked H+2 Panel member's
// `go_verifier --check-opening-only` objective vote:
//   - Once >= 2/3 (>= 2 of 3) vote DATA_FAULT: slashes Worker 25% (2500 bps) + Jail
//     AND pays the reporting Prover its base work-hour fee (ProverBaseFeeMicro)!
//   - Once >= 2/3 vote valid (isDataFault == false): dismisses the false report
//     and re-enables Prover proof delivery liability.
func (k Keeper) SubmitMalformedOpeningPanelVote(
	ctx context.Context,
	taskID, segmentDigest [32]byte,
	verifierIndex uint32,
	isDataFault bool,
	verifierSig []byte,
) (resolved bool, slashedWorkerMicro uint64, proverPaidMicro uint64, err error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return false, 0, 0, err
	}
	if verifierIndex >= 3 {
		return false, 0, 0, fmt.Errorf("verifier_index %d must be 0, 1, or 2", verifierIndex)
	}
	view, rec, err := k.GetFivePartySegmentAudit(ctx, taskID, segmentDigest)
	if err != nil {
		return false, 0, 0, err
	}
	if rec.Resolved {
		return true, 0, 0, nil
	}
	if !rec.MalformedReported {
		return false, 0, 0, fmt.Errorf("no MalformedOpeningReport is active for segment %x", segmentDigest)
	}

	partyIdx := dispatch.PartyIndexVerifier1 + int(verifierIndex)
	digest := MalformedOpeningVoteSigningDigest(sdkCtx.ChainID(), taskID, segmentDigest, verifierIndex, isDataFault)
	if err := dispatch.VerifyDigestSignature(view.PartyPubKeys[partyIdx], digest[:], verifierSig); err != nil {
		return false, 0, 0, fmt.Errorf("panel verifier %d invalid signature: %w", verifierIndex, err)
	}

	for _, existing := range rec.MalformedDataFaultVoters {
		if existing == verifierIndex {
			return false, 0, 0, fmt.Errorf("panel verifier %d already voted", verifierIndex)
		}
	}
	for _, existing := range rec.MalformedValidVoters {
		if existing == verifierIndex {
			return false, 0, 0, fmt.Errorf("panel verifier %d already voted", verifierIndex)
		}
	}

	if isDataFault {
		rec.MalformedDataFaultVoters = append(rec.MalformedDataFaultVoters, verifierIndex)
	} else {
		rec.MalformedValidVoters = append(rec.MalformedValidVoters, verifierIndex)
	}

	key := collections.Join(types.Hash32Key(taskID[:]), types.Hash32Key(segmentDigest[:]))
	if len(rec.MalformedDataFaultVoters) >= 2 {
		// >= 2/3 Panel confirmed DATA_FAULT (exit 30)!
		// 1. Slash Worker 25% (2500 bps) + Jail.
		slashed, _, slashErr := k.applyADR0047DeterrentSlashAndJail(ctx, view.WorkerOperator, shared.DutyWorker, "MALFORMED_OPENING_DATA_FAULT", digest[:], height)
		if slashErr != nil {
			return false, 0, 0, slashErr
		}
		// 2. Pay reporting Prover its base compute fee (ProverBaseFeeMicro).
		var paid uint64
		if rec.ProverBaseFeeMicro > 0 {
			proverAddr, aErr := k.sessionAddressFromStore("malformed_reporter", rec.MalformedReporter)
			if aErr != nil {
				return false, 0, 0, aErr
			}
			coins, cErr := k.sessionCoins(ctx, rec.ProverBaseFeeMicro)
			if cErr != nil {
				return false, 0, 0, cErr
			}
			// Fund from task_challenge_effect (or task_escrow if task-backed) into Hub Rewards.
			funded := false
			for _, srcMod := range []string{types.ChallengeEffectModuleName, shared.TaskEscrowModuleName} {
				if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, srcMod, hubtypes.RewardsModuleName, coins); err == nil {
					funded = true
					break
				}
			}
			if !funded {
				return false, 0, 0, fmt.Errorf("insufficient escrow/holding module balance to pay ProverBaseFeeMicro %d", rec.ProverBaseFeeMicro)
			}
			if err := k.hubKeeper.CreditTaskSettlementEarnings(ctx, taskID[:], segmentDigest[:], []hubtypes.TaskEarningsCredit{{
				Beneficiary: proverAddr,
				Amount:      shared.NewAmount(rec.ProverBaseFeeMicro),
			}}, height); err != nil {
				return false, 0, 0, err
			}
			paid = rec.ProverBaseFeeMicro
		}
		rec.Resolved = true
		rec.Resolution = "WORKER_SLASHED_MALFORMED_DATA_FAULT"
		if err := k.FivePartySegmentAudit.Set(ctx, key, rec); err != nil {
			return false, 0, 0, err
		}
		return true, slashed, paid, nil
	}

	if len(rec.MalformedValidVoters) >= 2 {
		// >= 2/3 Panel found the opening valid: dismiss false Prover report so Prover remains liable!
		rec.MalformedReported = false
		rec.MalformedReporter = nil
		rec.MalformedDataFaultVoters = nil
		rec.MalformedValidVoters = nil
		if err := k.FivePartySegmentAudit.Set(ctx, key, rec); err != nil {
			return false, 0, 0, err
		}
		return false, 0, 0, nil
	}

	return false, 0, 0, k.FivePartySegmentAudit.Set(ctx, key, rec)
}

// SubmitMalformedOpeningVoteByOperator records an on-chain tx-authenticated Panel Verifier's
// <0.5s `--check-opening-only` verdict (used by MsgSubmitMalformedOpeningVote).
func (k Keeper) SubmitMalformedOpeningVoteByOperator(
	ctx context.Context,
	verifierOperator string,
	taskID, segmentDigest [32]byte,
	isDataFault bool,
) (finalized bool, confirmedMalformed bool, slashedWorkerMicro uint64, proverPaidMicro uint64, err error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return false, false, 0, 0, err
	}
	if _, canonicalVerifier, aErr := k.canonicalAddress("verifier_operator_address", verifierOperator); aErr != nil || canonicalVerifier != verifierOperator {
		return false, false, 0, 0, fmt.Errorf("verifier_operator_address must be canonical")
	}
	view, rec, err := k.GetFivePartySegmentAudit(ctx, taskID, segmentDigest)
	if err != nil {
		return false, false, 0, 0, err
	}
	if rec.Resolved {
		return true, rec.Resolution == "WORKER_SLASHED_MALFORMED_DATA_FAULT", 0, 0, nil
	}
	if !rec.MalformedReported {
		return false, false, 0, 0, fmt.Errorf("no MalformedOpeningReport is active for segment %x", segmentDigest)
	}

	verifierIndex := -1
	for idx := 0; idx < 3; idx++ {
		if view.PartyOperators[dispatch.PartyIndexVerifier1+idx] == verifierOperator {
			verifierIndex = idx
			break
		}
	}
	if verifierIndex < 0 {
		return false, false, 0, 0, fmt.Errorf("operator %s is not a drawn H+2 panel verifier for segment %x", verifierOperator, segmentDigest)
	}
	vIdx := uint32(verifierIndex)

	for _, existing := range rec.MalformedDataFaultVoters {
		if existing == vIdx {
			return false, false, 0, 0, fmt.Errorf("panel verifier %d already voted", vIdx)
		}
	}
	for _, existing := range rec.MalformedValidVoters {
		if existing == vIdx {
			return false, false, 0, 0, fmt.Errorf("panel verifier %d already voted", vIdx)
		}
	}

	if isDataFault {
		rec.MalformedDataFaultVoters = append(rec.MalformedDataFaultVoters, vIdx)
	} else {
		rec.MalformedValidVoters = append(rec.MalformedValidVoters, vIdx)
	}

	key := collections.Join(types.Hash32Key(taskID[:]), types.Hash32Key(segmentDigest[:]))
	if len(rec.MalformedDataFaultVoters) >= 2 {
		digest := MalformedOpeningVoteSigningDigest(sdkCtx.ChainID(), taskID, segmentDigest, vIdx, true)
		slashed, _, slashErr := k.applyADR0047DeterrentSlashAndJail(ctx, view.WorkerOperator, shared.DutyWorker, "MALFORMED_OPENING_DATA_FAULT", digest[:], height)
		if slashErr != nil {
			return false, false, 0, 0, slashErr
		}
		var paid uint64
		if rec.ProverBaseFeeMicro > 0 {
			proverAddr, aErr := k.sessionAddressFromStore("malformed_reporter", rec.MalformedReporter)
			if aErr != nil {
				return false, false, 0, 0, aErr
			}
			coins, cErr := k.sessionCoins(ctx, rec.ProverBaseFeeMicro)
			if cErr != nil {
				return false, false, 0, 0, cErr
			}
			funded := false
			for _, srcMod := range []string{types.ChallengeEffectModuleName, shared.TaskEscrowModuleName} {
				if err := k.bankKeeper.SendCoinsFromModuleToModule(ctx, srcMod, hubtypes.RewardsModuleName, coins); err == nil {
					funded = true
					break
				}
			}
			if !funded {
				return false, false, 0, 0, fmt.Errorf("insufficient escrow/holding module balance to pay ProverBaseFeeMicro %d", rec.ProverBaseFeeMicro)
			}
			if err := k.hubKeeper.CreditTaskSettlementEarnings(ctx, taskID[:], segmentDigest[:], []hubtypes.TaskEarningsCredit{{
				Beneficiary: proverAddr,
				Amount:      shared.NewAmount(rec.ProverBaseFeeMicro),
			}}, height); err != nil {
				return false, false, 0, 0, err
			}
			paid = rec.ProverBaseFeeMicro
		}
		rec.Resolved = true
		rec.Resolution = "WORKER_SLASHED_MALFORMED_DATA_FAULT"
		if err := k.FivePartySegmentAudit.Set(ctx, key, rec); err != nil {
			return false, false, 0, 0, err
		}
		return true, true, slashed, paid, nil
	}

	if len(rec.MalformedValidVoters) >= 2 {
		rec.MalformedReported = false
		rec.MalformedReporter = nil
		rec.MalformedDataFaultVoters = nil
		rec.MalformedValidVoters = nil
		if err := k.FivePartySegmentAudit.Set(ctx, key, rec); err != nil {
			return false, false, 0, 0, err
		}
		return true, false, 0, 0, nil
	}

	return false, false, 0, 0, k.FivePartySegmentAudit.Set(ctx, key, rec)
}
