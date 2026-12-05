package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Anchor commitment audit, first slice of ADR-0040 (proposed). The Worker's
// InferReceipt carries a third evidence commitment (WORKER_ANCHOR_OPENING);
// when the round-1 Verifier assignment is finalized, the chain samples the
// positions to open from that assignment's selection beacon, the Worker
// records the opening hash, and a selected Verifier records the per-position
// verdicts. Sampling policy, escrow and slashing are not in this slice.
const (
	// anchorSamplePositionsV0 is the number of positions sampled per task.
	anchorSamplePositionsV0 = 2
	// anchorSampleDomainV0 separates the position draw from every other use of
	// the selection beacon.
	anchorSampleDomainV0 = "TRUEOPEN_ANCHOR_SAMPLE_V0"
	// maxAnchorOpeningURIBytes bounds the fetch hint recorded on chain.
	maxAnchorOpeningURIBytes = 512
	// maxAnchorVerdictReasonBytes bounds the informational diagnostic.
	maxAnchorVerdictReasonBytes = 256
	// tokenIDsRawOverheadBytes is the two u32 counts of the A-level artifact
	// pair (input_token_ids_raw and generated_token_ids_raw).
	tokenIDsRawOverheadBytes = 8
	// maxAnchorOpeningSizeBytes is a sanity ceiling, not the bound a Worker has
	// to plan for. How large an honest opening can get depends on the model
	// and on how many tokens a task may carry, which is a fact of the Profile's
	// registration, and a Worker must be able to stay under its bound by
	// refusing an order before it accepts it. A tight bound here would instead
	// refuse the opening after the task was sampled, which ends in a timeout
	// fault for an honest Worker. The ceiling only keeps absurd values out of
	// state; the per-Profile bound is applied where the registration is known.
	maxAnchorOpeningSizeBytes = uint64(1) << 40
	// maxAnchorProofSizeBytes bounds the proof package. Its size is fixed by
	// the proof system (a few hundred kilobytes), not by the task, so an honest
	// Worker cannot come near it.
	maxAnchorProofSizeBytes = uint64(256) << 20
)

// validAnchorMaterialURI reports whether uri is a location validators can be
// expected to fetch from: see shared.ValidateHTTPMaterialURL.
func validAnchorMaterialURI(uri string) bool {
	return shared.ValidateHTTPMaterialURL(uri, maxAnchorOpeningURIBytes)
}

// anchorDAEndpointProvider is implemented by the Hub keeper: the
// data-availability endpoint a Cortex operator's service descriptor publishes.
type anchorDAEndpointProvider interface {
	GetAnchorDAEndpoint(ctx context.Context, operatorAddress string) string
}

// anchorDAPrefix returns the Worker's published data-availability endpoint at
// this height, or "" when it has published none (or it is not a usable prefix).
func (k Keeper) anchorDAPrefix(ctx context.Context, worker string) string {
	provider, ok := k.hubKeeper.(anchorDAEndpointProvider)
	if !ok {
		return ""
	}
	prefix := provider.GetAnchorDAEndpoint(ctx, worker)
	if !shared.ValidateHTTPMaterialPrefix(prefix, maxAnchorOpeningURIBytes) {
		return ""
	}
	return prefix
}

// anchorLocationsUnderPrefix reports whether every location lies under the
// audit's frozen data-availability prefix. An audit without one (the Worker
// had published no endpoint when the task was sampled, or the audit predates
// the field) is not restricted.
func anchorLocationsUnderPrefix(state types.AnchorAuditState, locations ...string) bool {
	if state.DaUriPrefix == "" {
		return true
	}
	for _, location := range locations {
		if !strings.HasPrefix(location, state.DaUriPrefix) || len(location) == len(state.DaUriPrefix) {
			return false
		}
	}
	return true
}

func anchorCommitmentOf(receipt types.InferReceiptState) (types.EvidenceCommitmentV1, bool) {
	for _, item := range receipt.RequiredEvidenceCommitments {
		if item.EvidenceKind == shared.EvidenceKind_EVIDENCE_KIND_WORKER_ANCHOR_OPENING {
			return item, true
		}
	}
	return types.EvidenceCommitmentV1{}, false
}

// anchorRowsOf derives the committed row count (prompt + generated − 1) from
// the A-level token commitment size: the artifact pair encodes a u32 count and
// one u32 per token id for each sequence, so (size − 8) / 4 = L + G.
func anchorRowsOf(receipt types.InferReceiptState) (uint64, error) {
	for _, item := range receipt.RequiredEvidenceCommitments {
		if item.EvidenceKind != shared.EvidenceKind_EVIDENCE_KIND_WORKER_TOKEN_OPENING {
			continue
		}
		if item.EncodedSizeBytes < tokenIDsRawOverheadBytes+8 || (item.EncodedSizeBytes-tokenIDsRawOverheadBytes)%4 != 0 {
			return 0, fmt.Errorf("worker token evidence size %d is not a token id pair", item.EncodedSizeBytes)
		}
		total := (item.EncodedSizeBytes - tokenIDsRawOverheadBytes) / 4
		if total <= receipt.GeneratedTokenCount || total < 2 {
			return 0, fmt.Errorf("worker token evidence encodes %d ids, fewer than the %d generated", total, receipt.GeneratedTokenCount)
		}
		return total - 1, nil
	}
	return 0, errors.New("receipt has no worker token evidence commitment")
}

// anchorSamplePositions draws count distinct positions in [0, rows) from the
// beacon; the draw index keeps advancing past duplicates so the result is a
// deterministic function of (task, beacon, rows).
func anchorSamplePositions(taskID, beacon []byte, rows uint64, count int) []uint64 {
	seen := map[uint64]struct{}{}
	out := make([]uint64, 0, count)
	for i := uint32(0); len(out) < count && i < 64; i++ {
		h := sha256.New()
		h.Write([]byte(anchorSampleDomainV0))
		h.Write(taskID)
		h.Write(beacon)
		var idx [4]byte
		binary.BigEndian.PutUint32(idx[:], i)
		h.Write(idx[:])
		p := binary.BigEndian.Uint64(h.Sum(nil)[:8]) % rows
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for i := 1; i < len(out); i++ { // ascending for the on-chain record
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// sampleAnchorAudit writes the AnchorAuditState of a task whose receipt
// carries an anchor commitment, once its round-1 Verifier assignment is
// finalized. Tasks without the commitment, and later rounds, are ignored.
//
// It runs inside EndBlock, so it returns an error only for store failures
// (ADR-0040 v6): a receipt whose commitments cannot be sampled is recorded as
// a final REJECT (the Worker signed it), and missing facts skip the audit.
func (k Keeper) sampleAnchorAudit(ctx context.Context, assignment types.VerifierAssignmentState) error {
	if assignment.VerifyRound != 1 || len(assignment.TaskId) != types.Hash32Len {
		return nil
	}
	taskKey := types.NewTaskKey(assignment.TaskId)
	if has, err := k.AnchorAudit.Has(ctx, taskKey); err != nil || has {
		return err
	}
	receipt, err := k.ReadInferReceipt(ctx, taskKey)
	if err != nil {
		return nil // no accepted receipt: nothing to audit
	}
	if _, ok := anchorCommitmentOf(receipt); !ok {
		return nil
	}
	params, err := k.ParamsForTask(ctx, taskKey)
	if err != nil {
		sdk.UnwrapSDKContext(ctx).Logger().Error("anchor audit skipped: task params unavailable", "task", fmt.Sprintf("%x", assignment.TaskId), "err", err)
		return nil
	}
	// An audit of anchor commitment schema version 3 (diffusion step sampling)
	// always uses the Verifier panel, whatever the network's audit mode, so its
	// schedule is computed on the parameters read with the panel mode. The
	// receipt says which kind of audit this is: it was checked against the
	// locked Profile at admission, and only a version-3 receipt carries the
	// anchor commitment alone.
	diffusion := receiptIsDiffusion(receipt.RequiredEvidenceCommitments)
	if diffusion {
		params = diffusionPanelParams(params)
	}
	v := params.Verification
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	openDeadline, o1 := checkedHeightAdd(assignment.SelectionRandomnessHeight, v.AnchorOpenWindowBlocks)
	proofDeadline, o2 := checkedHeightAdd(openDeadline, v.AnchorProofWindowBlocks)
	if diffusion {
		// Version 3 has one submission: the opening stands for the proof, so
		// it may come up to the end of both windows.
		openDeadline = proofDeadline
	}
	// The audit mode is frozen with the task's parameters. A panel audit runs
	// longer than a validator vote: up to two rounds, the publication window
	// and a re-audit.
	verdictWindow := params.AnchorEffectiveVerdictWindowBlocks()
	verdictDeadline, o3 := checkedHeightAdd(proofDeadline, verdictWindow)
	if o1 || o2 || o3 {
		sdk.UnwrapSDKContext(ctx).Logger().Error("anchor audit skipped: deadline overflows", "task", fmt.Sprintf("%x", assignment.TaskId))
		return nil
	}
	verifiers := make([]string, 0, len(assignment.SelectedVerifiers))
	for _, sv := range assignment.SelectedVerifiers {
		verifiers = append(verifiers, sv.OperatorAddress)
	}
	draw := k.anchorAuditDraw(ctx, taskKey, receipt.WinnerWorker, assignment.SelectionRandomnessBeacon, params)
	state := types.AnchorAuditState{
		TaskId:            append([]byte(nil), assignment.TaskId...),
		Sampled:           true,
		SampleBeacon:      append([]byte(nil), assignment.SelectionRandomnessBeacon...),
		SampleHeight:      assignment.SelectionRandomnessHeight,
		WinnerWorker:      receipt.WinnerWorker,
		SelectedVerifiers: verifiers,
		// ADR-0040 v6: opening, proof and verdict deadlines; a PASS round settles no earlier than the last.
		OpeningDeadlineHeight: openDeadline,
		ProofDeadlineHeight:   proofDeadline,
		VerdictDeadlineHeight: verdictDeadline,
		// ADR-0040 v5/v6: audit probability from the Worker's bond, coin from the beacon, slash base fixed now.
		AuditRateBps: draw.rate, Selected: draw.selected, AuditBasis: draw.basis, SlashableBond: draw.bond,
		AuditMode: v.AnchorAuditMode,
	}
	if member, err := k.WorkerBatchTask.Get(ctx, taskKey); err == nil {
		state.SettlementPeriod = member.Period
	}
	if state.Selected {
		// Where this Worker serves its material from is fixed now, from what its
		// descriptor published before the draw: it cannot be chosen afterwards.
		state.DaUriPrefix = k.anchorDAPrefix(ctx, receipt.WinnerWorker)
	}
	if diffusion {
		return k.sampleDiffusionAnchorAudit(ctx, taskKey, state, assignment, receipt, v, openDeadline, proofDeadline, height)
	}
	rows, rowsErr := anchorRowsOf(receipt)
	if rowsErr != nil {
		// The receipt is admitted with a checked token commitment (ADR-0040 v6);
		// any older or otherwise unsampleable receipt is the Worker's own signed
		// fault: audit it, final REJECT, settled and slashed like a rejected proof.
		state.Selected = true
		state.ResultHeight = height
		state.TaskVerdict = types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT
		state.ResultSource = types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_INVALID_COMMITMENT
		state.ResultReason = truncateAnchorReason("receipt commitments cannot be sampled: " + rowsErr.Error())
		if err := k.AnchorAudit.Set(ctx, taskKey, state); err != nil {
			return err
		}
		return emitAnchorVerdictEvent(ctx, state)
	}
	// The sampling mode comes from the locked Profile: one step for anchor
	// commitment schema version 1, two steps for version 2.
	mode, modeKnown := k.anchorSamplingModeOf(ctx, taskKey)
	if !state.Selected {
		// An unselected task never enters either flow; its row is the same in
		// both modes apart from the recorded mode.
		if modeKnown {
			state.SamplingMode = mode
		}
		return k.AnchorAudit.Set(ctx, taskKey, state)
	}
	if !modeKnown {
		// Without the Profile the chain cannot tell which flow the Worker and the
		// validators are running. Guessing either way could cost an honest Worker
		// (a two-step audit with no list is a timeout fault) or void the audit, so
		// no row is written: the Verifier path goes on unaudited, the anchor-only
		// path fails and refunds the task without a fault.
		sdk.UnwrapSDKContext(ctx).Logger().Error("anchor audit skipped: the task's locked Profile is unavailable at sampling", "task", fmt.Sprintf("%x", assignment.TaskId))
		return nil
	}
	// The Worker prepares the opening until its proof deadline; orders
	// recorded meanwhile carry no speed value.
	k.notePerformance(ctx, "anchor preparation", func(ctx context.Context) error {
		return k.hubKeeper.NoteAnchorPrep(ctx, receipt.WinnerWorker, height, proofDeadline)
	})
	if mode != anchorSamplingModeTwoStep {
		state.Positions = anchorSamplePositions(assignment.TaskId, assignment.SelectionRandomnessBeacon, rows, anchorSamplePositionsV0)
		if isAnchorPanelAudit(state) && v.AnchorLateWindowBlocks != 0 {
			// With late submission the sweep watches the Worker's deadlines.
			if err := k.setAnchorPanelDue(ctx, taskKey, openDeadline+1); err != nil {
				return err
			}
		}
		return k.AnchorAudit.Set(ctx, taskKey, state)
	}
	// Two-step sampling: the first beacon selected the task and decides nothing
	// else. No position exists until the Worker's list is recorded and the
	// beacons after it are aggregated (anchor_two_step.go).
	state.SamplingMode = anchorSamplingModeTwoStep
	if !anchorTwoStepSelection(&state, params, height) {
		sdk.UnwrapSDKContext(ctx).Logger().Error("anchor audit skipped: two-step deadline overflows", "task", fmt.Sprintf("%x", assignment.TaskId))
		return nil
	}
	if err := k.AnchorAudit.Set(ctx, taskKey, state); err != nil {
		return err
	}
	if err := k.setAnchorSamplingDue(ctx, taskKey, anchorSamplingDueHeightOf(state)); err != nil {
		return err
	}
	return emitTypedEvent(ctx, &types.EventAnchorAuditSelected{
		TaskId: append([]byte(nil), state.TaskId...), WorkerOperatorAddress: state.WinnerWorker,
		SamplingMode: state.SamplingMode, ListDeadlineHeight: state.ListDeadlineHeight,
	})
}

// sampleDiffusionAnchorAudit finishes the sampling of an audit of anchor
// commitment schema version 3: one step, the two raw sample values of the
// step checker's derivation, and the panel's late-submission watch. The coin,
// the rate and the slashable bond were drawn as for every audit. The caller
// built the row with the panel audit mode.
func (k Keeper) sampleDiffusionAnchorAudit(
	ctx context.Context,
	taskKey types.TaskKey,
	state types.AnchorAuditState,
	assignment types.VerifierAssignmentState,
	receipt types.InferReceiptState,
	v types.VerificationParamsV1,
	openDeadline, proofDeadline, height uint64,
) error {
	state.SamplingMode = anchorSamplingModeOneStep
	if !state.Selected {
		return k.AnchorAudit.Set(ctx, taskKey, state)
	}
	positions, err := types.DiffusionSamplePositions(assignment.SelectionRandomnessBeacon, assignment.TaskId)
	if err != nil {
		// The beacon and the task id were checked to be 32 bytes before this
		// row was built; a failure here is the chain's own inconsistency, and
		// the audit then ends without a verdict instead of blaming the Worker.
		state.ResultHeight = height
		state.TaskVerdict = types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
		state.ResultSource = types.AnchorResultSourceV1_ANCHOR_RESULT_SOURCE_V1_TIMEOUT
		state.ResultReason = truncateAnchorReason("the chain could not derive the sample positions: " + err.Error())
		if err := k.AnchorAudit.Set(ctx, taskKey, state); err != nil {
			return err
		}
		return emitAnchorVerdictEvent(ctx, state)
	}
	state.Positions = positions
	// The Worker prepares the opening until its deadline; orders recorded
	// meanwhile carry no speed value.
	k.notePerformance(ctx, "anchor preparation", func(ctx context.Context) error {
		return k.hubKeeper.NoteAnchorPrep(ctx, receipt.WinnerWorker, height, proofDeadline)
	})
	if v.AnchorLateWindowBlocks != 0 {
		// With late submission the sweep watches the Worker's deadline.
		if err := k.setAnchorPanelDue(ctx, taskKey, openDeadline+1); err != nil {
			return err
		}
	}
	return k.AnchorAudit.Set(ctx, taskKey, state)
}

func truncateAnchorReason(reason string) string {
	if len(reason) > maxAnchorVerdictReasonBytes {
		return reason[:maxAnchorVerdictReasonBytes]
	}
	return reason
}

// validateAnchorTokenCommitment is the admission-time check of the token
// commitment that anchor sampling derives its row count from (ADR-0040 v6).
func validateAnchorTokenCommitment(receipt types.InferReceiptState) error {
	if _, ok := anchorCommitmentOf(receipt); !ok {
		return nil
	}
	_, err := anchorRowsOf(receipt)
	return err
}

// anchorWinner returns the Worker the audit belongs to: stored at sampling,
// else read from the live receipt (audits sampled before that field existed).
func (k Keeper) anchorWinner(ctx context.Context, taskKey types.TaskKey, state types.AnchorAuditState) (string, error) {
	if state.WinnerWorker != "" {
		return state.WinnerWorker, nil
	}
	receipt, err := k.ReadInferReceipt(ctx, taskKey)
	if err != nil {
		return "", errorsmod.Wrap(types.ErrInvalidAssignment, "accepted infer receipt is unavailable")
	}
	return receipt.WinnerWorker, nil
}

// anchorVerifiers returns the round-1 selected Verifiers of the audit: stored
// at sampling, else read from the live assignment.
func (k Keeper) anchorVerifiers(ctx context.Context, taskID []byte, state types.AnchorAuditState) ([]string, error) {
	if len(state.SelectedVerifiers) > 0 {
		return state.SelectedVerifiers, nil
	}
	assignment, err := k.ReadVerifierAssignment(ctx, types.NewVerifyRoundKey(taskID, 1))
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "round 1 verifier assignment is unavailable")
	}
	out := make([]string, 0, len(assignment.SelectedVerifiers))
	for _, selected := range assignment.SelectedVerifiers {
		out = append(out, selected.OperatorAddress)
	}
	return out, nil
}

func positionsEqual(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (m msgServer) SubmitAnchorOpening(ctx context.Context, req *types.MsgSubmitAnchorOpening) (*types.MsgSubmitAnchorOpeningResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "anchor opening request is required")
	}
	if len(req.TaskId) != types.Hash32Len || len(req.OpeningHash) != types.Hash32Len || bytes.Equal(req.OpeningHash, make([]byte, types.Hash32Len)) ||
		req.OpeningSizeBytes == 0 || len(req.Positions) == 0 {
		return nil, status.Error(codes.InvalidArgument, "anchor opening envelope is invalid")
	}
	if req.OpeningSizeBytes > maxAnchorOpeningSizeBytes {
		return nil, status.Errorf(codes.InvalidArgument, "anchor opening size exceeds the %d byte limit", maxAnchorOpeningSizeBytes)
	}
	if !validAnchorMaterialURI(req.OpeningUri) || !validAnchorMaterialURI(req.AnchorCommitUri) {
		return nil, status.Error(codes.InvalidArgument, "anchor opening locations must be http or https URLs")
	}
	if _, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	taskKey := types.NewTaskKey(req.TaskId)
	state, err := m.k.AnchorAudit.Get(ctx, taskKey)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "task has no anchor audit sample yet")
		}
		return nil, err
	}
	if !anchorSelected(state) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "task was not selected for anchor audit")
	}
	if state.ResultHeight != 0 {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor audit verdict is already final")
	}
	diffusion, err := m.k.anchorTaskIsDiffusion(ctx, taskKey, state)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, err.Error())
	}
	if !diffusion {
		// Versions 1 and 2 sample distinct rows in ascending order. Version 3
		// records the two raw sample values as drawn: they are matched one by
		// one below, and may repeat.
		for i := 1; i < len(req.Positions); i++ {
			if req.Positions[i] <= req.Positions[i-1] {
				return nil, status.Error(codes.InvalidArgument, "anchor opening positions must be strictly ascending")
			}
		}
	}
	if isAnchorTwoStep(state) && len(state.Positions) == 0 {
		// Two-step sampling: nothing can be opened before the draw, and the draw
		// follows the Worker's recorded commitment list.
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor positions have not been drawn yet")
	}
	late := anchorLateSubmissionOpen(state, height)
	if state.OpeningDeadlineHeight != 0 && height > state.OpeningDeadlineHeight && !late {
		return nil, errorsmod.Wrapf(types.ErrInvalidAssignment, "anchor opening deadline %d has passed", state.OpeningDeadlineHeight)
	}
	if !positionsEqual(state.Positions, req.Positions) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor opening positions do not match the sampled positions")
	}
	if !anchorLocationsUnderPrefix(state, req.OpeningUri, req.AnchorCommitUri) {
		return nil, errorsmod.Wrapf(types.ErrInvalidAssignment, "anchor opening locations must lie under the Worker's published data-availability endpoint %s", state.DaUriPrefix)
	}
	winner, err := m.k.anchorWinner(ctx, taskKey, state)
	if err != nil {
		return nil, err
	}
	// ADR-0040 v6: only the winner Worker's current service may record its own
	// opening and proof; a Builder cannot write either on the Worker's behalf.
	if err := m.k.RequireCurrentServiceSubmitter(ctx, shared.ParticipantTypeCortexNode, winner, req.SubmitterAddress); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "submitter is not the winner Worker's current service")
	}
	if len(state.OpeningHash) == types.Hash32Len {
		same := bytes.Equal(state.OpeningHash, req.OpeningHash) && state.OpeningSizeBytes == req.OpeningSizeBytes
		if !same {
			return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor opening already recorded with a different hash")
		}
		// The opening itself never changes. Waiting for a late submission, the
		// Worker may name new locations for it. A version-3 opening sent again
		// in the late window is the late proof itself, even at the same
		// locations: version 3 has no other message to submit.
		if !late || (!diffusion && state.OpeningUri == req.OpeningUri && state.AnchorCommitUri == req.AnchorCommitUri) {
			return &types.MsgSubmitAnchorOpeningResponse{Status: shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP}, nil
		}
	}
	state.OpeningHash = append([]byte(nil), req.OpeningHash...)
	state.OpeningSizeBytes = req.OpeningSizeBytes
	state.OpeningUri = req.OpeningUri
	state.AnchorCommitUri = req.AnchorCommitUri
	state.OpeningHeight = height
	if diffusion {
		// Version 3 has no separate proof: the accepted opening is recorded as
		// the proof too, and the panel starts from it as from any proof.
		if err := m.k.recordAnchorProof(ctx, taskKey, &state, winner, anchorProofRecord{
			Hash: req.OpeningHash, SizeBytes: req.OpeningSizeBytes, URI: req.OpeningUri,
		}, height, late); err != nil {
			return nil, err
		}
	}
	if err := m.k.AnchorAudit.Set(ctx, taskKey, state); err != nil {
		return nil, err
	}
	return &types.MsgSubmitAnchorOpeningResponse{Status: shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED}, nil
}

// anchorProofRecord is a Worker proof the audit records: from
// MsgSubmitAnchorProof, or the opening of a version-3 audit.
type anchorProofRecord struct {
	Hash              []byte
	SizeBytes         uint64
	URI               string
	EpochManifestHash []byte
	EpochManifestURI  string
}

// recordAnchorProof writes a Worker proof onto the audit and, for a panel
// audit, opens the panel round that judges it (with the late-submission step
// first when the proof is late). The caller stores the audit row.
func (k Keeper) recordAnchorProof(ctx context.Context, taskKey types.TaskKey, state *types.AnchorAuditState, winner string, proof anchorProofRecord, height uint64, late bool) error {
	previousProof := state.WorkerProofHash
	state.WorkerProofHash = append([]byte(nil), proof.Hash...)
	state.WorkerProofSizeBytes = proof.SizeBytes
	state.WorkerProofUri = proof.URI
	state.WorkerProofHeight = height
	state.EpochManifestHash = append([]byte(nil), proof.EpochManifestHash...)
	state.EpochManifestUri = proof.EpochManifestURI
	if !isAnchorPanelAudit(*state) {
		return nil
	}
	if err := k.setAnchorProofGroup(ctx, taskKey, previousProof, state.WorkerProofHash); err != nil {
		return err
	}
	// The recorded proof is what a panel judges: the first panel round opens
	// with it. A round that cannot be formed ends without a conclusion; it
	// never keeps the Worker's proof from being recorded.
	if err := emitTypedEvent(ctx, &types.EventAnchorProofRecorded{
		TaskId: append([]byte(nil), state.TaskId...), WorkerOperatorAddress: winner,
		ProofHash: append([]byte(nil), proof.Hash...), Height: height, AuditMode: state.AuditMode,
	}); err != nil {
		return err
	}
	if late {
		if err := k.acceptAnchorLateProof(ctx, taskKey, state, height); err != nil {
			return err
		}
	}
	return k.openAnchorPanelRound(ctx, taskKey, state, types.AnchorPanelRoundKindV1_ANCHOR_PANEL_ROUND_KIND_V1_INITIAL, height)
}

// SubmitAnchorProof records the Worker's proof package over its recorded
// opening (ADR-0040 v2: the Worker proves on its own CPU while serving; a
// Verifier checks the proof without the weights). First proof wins; the same
// proof again is a NOOP.
func (m msgServer) SubmitAnchorProof(ctx context.Context, req *types.MsgSubmitAnchorProof) (*types.MsgSubmitAnchorProofResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "anchor proof request is required")
	}
	if len(req.TaskId) != types.Hash32Len || len(req.OpeningHash) != types.Hash32Len || len(req.ProofHash) != types.Hash32Len ||
		bytes.Equal(req.ProofHash, make([]byte, types.Hash32Len)) || req.ProofSizeBytes == 0 ||
		len(req.EpochManifestHash) != types.Hash32Len || bytes.Equal(req.EpochManifestHash, make([]byte, types.Hash32Len)) {
		return nil, status.Error(codes.InvalidArgument, "anchor proof envelope is invalid")
	}
	if req.ProofSizeBytes > maxAnchorProofSizeBytes {
		return nil, status.Errorf(codes.InvalidArgument, "anchor proof size exceeds the %d byte limit", maxAnchorProofSizeBytes)
	}
	if !validAnchorMaterialURI(req.ProofUri) || !validAnchorMaterialURI(req.EpochManifestUri) {
		return nil, status.Error(codes.InvalidArgument, "anchor proof locations must be http or https URLs")
	}
	if _, _, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	taskKey := types.NewTaskKey(req.TaskId)
	state, err := m.k.AnchorAudit.Get(ctx, taskKey)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "task has no anchor audit sample")
		}
		return nil, err
	}
	if !anchorSelected(state) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "task was not selected for anchor audit")
	}
	if state.ResultHeight != 0 {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor audit verdict is already final")
	}
	if diffusion, err := m.k.anchorTaskIsDiffusion(ctx, taskKey, state); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, err.Error())
	} else if diffusion {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "an audit of anchor commitment schema version 3 records its proof with the opening")
	}
	late := anchorLateSubmissionOpen(state, height)
	if state.ProofDeadlineHeight != 0 && height > state.ProofDeadlineHeight && !late {
		return nil, errorsmod.Wrapf(types.ErrInvalidAssignment, "anchor proof deadline %d has passed", state.ProofDeadlineHeight)
	}
	if len(state.OpeningHash) != types.Hash32Len {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor opening has not been recorded")
	}
	if !bytes.Equal(state.OpeningHash, req.OpeningHash) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor proof names a different opening than the chain recorded")
	}
	if !anchorLocationsUnderPrefix(state, req.ProofUri, req.EpochManifestUri) {
		return nil, errorsmod.Wrapf(types.ErrInvalidAssignment, "anchor proof locations must lie under the Worker's published data-availability endpoint %s", state.DaUriPrefix)
	}
	winner, err := m.k.anchorWinner(ctx, taskKey, state)
	if err != nil {
		return nil, err
	}
	// ADR-0040 v6: only the winner Worker's current service may record its own
	// opening and proof; a Builder cannot write either on the Worker's behalf.
	if err := m.k.RequireCurrentServiceSubmitter(ctx, shared.ParticipantTypeCortexNode, winner, req.SubmitterAddress); err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "submitter is not the winner Worker's current service")
	}
	// Waiting for a late submission, the Worker records its proof again, the
	// same one or another over the same opening: that is the late submission.
	if len(state.WorkerProofHash) == types.Hash32Len && !late {
		if bytes.Equal(state.WorkerProofHash, req.ProofHash) && state.WorkerProofSizeBytes == req.ProofSizeBytes &&
			bytes.Equal(state.EpochManifestHash, req.EpochManifestHash) {
			return &types.MsgSubmitAnchorProofResponse{Status: shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP}, nil
		}
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor proof already recorded with a different hash")
	}
	if err := m.k.recordAnchorProof(ctx, taskKey, &state, winner, anchorProofRecord{
		Hash: req.ProofHash, SizeBytes: req.ProofSizeBytes, URI: req.ProofUri,
		EpochManifestHash: req.EpochManifestHash, EpochManifestURI: req.EpochManifestUri,
	}, height, late); err != nil {
		return nil, err
	}
	if err := m.k.AnchorAudit.Set(ctx, taskKey, state); err != nil {
		return nil, err
	}
	return &types.MsgSubmitAnchorProofResponse{Status: shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED}, nil
}

func anchorTaskVerdict(verdicts []types.AnchorPositionVerdictV1) types.AnchorVerdictV1 {
	out := types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS
	for _, v := range verdicts {
		switch v.Verdict {
		case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT:
			return types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT
		case types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT:
			out = types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT
		}
	}
	return out
}

func (m msgServer) SubmitAnchorAuditResult(ctx context.Context, req *types.MsgSubmitAnchorAuditResult) (*types.MsgSubmitAnchorAuditResultResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "anchor audit result request is required")
	}
	if len(req.TaskId) != types.Hash32Len || len(req.OpeningHash) != types.Hash32Len || len(req.Verdicts) == 0 ||
		(len(req.ProofHash) != 0 && len(req.ProofHash) != types.Hash32Len) {
		return nil, status.Error(codes.InvalidArgument, "anchor audit result envelope is invalid")
	}
	positions := make([]uint64, len(req.Verdicts))
	for i, v := range req.Verdicts {
		if v.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNSPECIFIED || v.Verdict == types.AnchorVerdictV1_ANCHOR_VERDICT_V1_UNAVAILABLE ||
			len(v.Reason) > maxAnchorVerdictReasonBytes {
			return nil, status.Error(codes.InvalidArgument, "anchor audit verdict is invalid")
		}
		positions[i] = v.Position
	}
	_, submitter, err := m.k.canonicalAddress("submitter_address", req.SubmitterAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	taskKey := types.NewTaskKey(req.TaskId)
	state, err := m.k.AnchorAudit.Get(ctx, taskKey)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "task has no anchor audit sample")
		}
		return nil, err
	}
	if !anchorSelected(state) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "task was not selected for anchor audit")
	}
	if len(state.OpeningHash) != types.Hash32Len {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "anchor opening has not been recorded")
	}
	if !bytes.Equal(state.OpeningHash, req.OpeningHash) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "audit result names a different opening than the chain recorded")
	}
	if !positionsEqual(state.Positions, positions) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "audit verdicts do not cover exactly the sampled positions")
	}
	// A result that names a proof must name the Worker's recorded proof: the
	// Verifier checked that package, not one of its own making.
	if len(req.ProofHash) == types.Hash32Len && len(state.WorkerProofHash) == types.Hash32Len && !bytes.Equal(req.ProofHash, state.WorkerProofHash) {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "audit result names a proof other than the Worker's recorded proof")
	}
	selected, err := m.k.anchorVerifiers(ctx, req.TaskId, state)
	if err != nil {
		return nil, err
	}
	var verifier string
	for _, operator := range selected {
		if m.k.RequireCurrentServiceSubmitter(ctx, shared.ParticipantTypeCortexNode, operator, submitter) == nil {
			verifier = operator
			break
		}
	}
	if verifier == "" {
		return nil, errorsmod.Wrap(types.ErrInvalidAssignment, "submitter is not a selected round 1 Verifier current service")
	}
	if state.ResultHeight != 0 {
		return &types.MsgSubmitAnchorAuditResultResponse{TaskVerdict: state.TaskVerdict, Status: shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP}, nil
	}
	// ADR-0040 v4: a Verifier's result is advisory. The verdict settlement acts on
	// comes from the consensus validators (SubmitAnchorValidatorVote) or the deadline.
	state.ResultVerifierOperatorAddress = verifier
	state.Verdicts = make([]types.AnchorPositionVerdictV1, len(req.Verdicts))
	for i, v := range req.Verdicts {
		state.Verdicts[i] = types.AnchorPositionVerdictV1{Position: v.Position, Verdict: v.Verdict, Reason: v.Reason}
	}
	state.ProofHash = append([]byte(nil), req.ProofHash...)
	if err := m.k.AnchorAudit.Set(ctx, taskKey, state); err != nil {
		return nil, err
	}
	return &types.MsgSubmitAnchorAuditResultResponse{TaskVerdict: anchorTaskVerdict(state.Verdicts), Status: shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED}, nil
}

func (q queryServer) AnchorAudit(ctx context.Context, req *types.QueryAnchorAuditRequest) (*types.QueryAnchorAuditResponse, error) {
	if req == nil || len(req.TaskId) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "task_id must be 32 bytes")
	}
	state, err := q.k.AnchorAudit.Get(ctx, types.NewTaskKey(req.TaskId))
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "no anchor audit for task")
		}
		return nil, err
	}
	return &types.QueryAnchorAuditResponse{Audit: state}, nil
}
