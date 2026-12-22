package keeper

import (
	"bytes"
	"context"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: the commit and reveal of a V1 panel seat. They reuse the
// existing verify commit and result messages (single and batched, the
// Verifier's own service address or a Task Builder relay); verify_round is 1
// and the result receipt is schema_version 4. A reveal binds its metrics, its
// billing check and the measured units through verifier_value_root
// (TRUEOPEN_V1_PANEL_RESULT_V1), which the existing commitment opens.

// v1PanelRound reports whether a commit or result targets a V1 panel.
func (k Keeper) v1PanelRound(ctx context.Context, taskID []byte, round uint32) bool {
	if round != 1 || len(taskID) != types.Hash32Len {
		return false
	}
	has, err := k.V1C3.Panel.Has(ctx, types.NewTaskKey(taskID))
	return err == nil && has
}

func (k Keeper) planV1PanelCommit(ctx context.Context, commit types.VerifyCommitV1, submitter string, builderRelay bool) (verifyCommitPlan, error) {
	var plan verifyCommitPlan
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return plan, err
	}
	if err := validateVerifyCommitEnvelope(sdkCtx.ChainID(), height, commit); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	if err := k.requireVerificationSubmitter(ctx, commit.TaskId, commit.VerifierOperatorAddress, submitter, builderRelay); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidSignature, err.Error())
	}
	digest, err := types.VerifyCommitSigningDigest(commit)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	commitKey, err := types.DeriveCommitKey(commit.ChainId, commit.TaskId, commit.VerifyRound, commit.VerifierOperatorAddress)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	operatorBytes, operator, err := k.canonicalAddress("verifier_operator_address", commit.VerifierOperatorAddress)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	taskKey := types.NewTaskKey(commit.TaskId)
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "task has no V1 panel")
	}
	vote, found, err := k.v1GetVote(ctx, commit.TaskId, operator)
	if err != nil {
		return plan, err
	}
	if !found {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "verifier holds no seat on this panel")
	}
	plan = verifyCommitPlan{key: types.NewCommitKey(commitKey[:]), keyBytes: commitKey[:], digest: digest[:], v1: true}
	if len(vote.CommitHash) != 0 {
		if bytes.Equal(vote.CommitHash, commit.CommitHash) {
			plan.isReplay = true
			return plan, nil
		}
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "conflicting verify commit replay")
	}
	if height > commit.ExpiryHeight {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "verify commit credential has expired")
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING || panel.EarlyRevealOpen {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "the panel is not accepting commits")
	}
	if vote.Missed || !v1IsOccupant(panel, vote) || vote.CommitDeadlineHeight == 0 || height > vote.CommitDeadlineHeight {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "the seat's commit window is closed")
	}
	if err := k.requireCurrentCortexAuthorization(ctx, sdkCtx, operatorBytes, operator, commit.ServiceAuthorizationNonce); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidSignature, err.Error())
	}
	if err := k.hubKeeper.VerifyCurrentCortexServiceDigest(ctx, operator, commit.ServiceSignature, digest[:], height); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidSignature, err.Error())
	}
	vote.CommitHash, vote.CommitHeight = v1CloneBytes(commit.CommitHash), height
	plan.v1Vote = vote
	return plan, nil
}

func (k Keeper) applyV1PanelCommit(ctx context.Context, plan verifyCommitPlan) error {
	if plan.isReplay {
		return nil
	}
	if err := k.v1SetVote(ctx, plan.v1Vote); err != nil {
		return err
	}
	taskKey := types.NewTaskKey(plan.v1Vote.TaskId)
	// Package B (audit round 1, 问题 5): the accepted commit proves the
	// material usable to this seat; its own open report is withdrawn, so a
	// later ruling cannot erase the commit.
	if err := k.v1WithdrawOpenReport(ctx, taskKey, plan.v1Vote.Verifier); err != nil {
		return err
	}
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	oldDue := panel.NextDueHeight
	if err := k.v1RefreshRevealOpen(ctx, &panel, height); err != nil {
		return err
	}
	return k.v1SavePanel(ctx, panel, oldDue)
}

// validateV1ResultEnvelope checks a schema_version 4 receipt.
func validateV1ResultEnvelope(chainID string, receipt types.ResultReceiptV3) error {
	if receipt.SchemaVersion != types.ResultReceiptSchemaVersionV1Panel || receipt.ChainId != chainID ||
		len(receipt.TaskId) != types.Hash32Len || receipt.VerifyRound != 1 ||
		len(receipt.GenerationParamsDigest) != types.Hash32Len || len(receipt.MetricRoot) != types.Hash32Len ||
		len(receipt.AggregateProofHash) != types.Hash32Len || len(receipt.VerifierEvidenceBundleHash) != types.Hash32Len ||
		len(receipt.Salt) != types.Hash32Len || isZeroHash32(receipt.Salt) || len(receipt.VerifierValueRoot) != types.Hash32Len ||
		len(receipt.VerifierEvidenceKeyCommitment) != types.Hash32Len || len(receipt.ServiceSignature) != 64 || receipt.ExpiryHeight == 0 {
		return fmt.Errorf("V1 panel result envelope is invalid")
	}
	if receipt.ProofVerdict != nil {
		pv := receipt.ProofVerdict
		if len(pv.OpeningHash) != 0 || len(pv.ProofHash) != 0 || pv.Verdict != 0 || len(pv.Verdicts) != 0 || pv.AbstainReason != 0 {
			return fmt.Errorf("a V1 panel reveal uses only fields 6 and 7 of proof_verdict")
		}
	}
	_, err := types.CanonicalOperatorAddressBytes("verifier_operator_address", receipt.VerifierOperatorAddress)
	return err
}

func v1ReceiptSample(receipt types.ResultReceiptV3) types.V1Sample {
	sample := types.V1Sample{MetricSummary: receipt.MetricSummary, BillingCheckVerdict: receipt.BillingCheckVerdict,
		VerifiedBillingUnits: receipt.VerifiedBillingUnits}
	if receipt.ProofVerdict != nil {
		sample.PrimaryMetrics = receipt.ProofVerdict.PrimaryMetricsFp_1E6
		sample.IsolatedPositionBreach = receipt.ProofVerdict.IsolatedPositionBreach
	}
	return sample
}

func (k Keeper) planV1PanelResult(ctx context.Context, receipt types.ResultReceiptV3, submitter string, builderRelay bool) (verifyResultPlan, error) {
	var plan verifyResultPlan
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return plan, err
	}
	if err := validateV1ResultEnvelope(sdkCtx.ChainID(), receipt); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	if err := k.requireVerificationSubmitter(ctx, receipt.TaskId, receipt.VerifierOperatorAddress, submitter, builderRelay); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidSignature, err.Error())
	}
	digest, err := types.ResultReceiptSigningDigest(receipt)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	commitKey, err := types.DeriveCommitKey(receipt.ChainId, receipt.TaskId, receipt.VerifyRound, receipt.VerifierOperatorAddress)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	operatorBytes, operator, err := k.canonicalAddress("verifier_operator_address", receipt.VerifierOperatorAddress)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	taskKey := types.NewTaskKey(receipt.TaskId)
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "task has no V1 panel")
	}
	vote, found, err := k.v1GetVote(ctx, receipt.TaskId, operator)
	if err != nil {
		return plan, err
	}
	if !found {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "verifier holds no seat on this panel")
	}
	plan = verifyResultPlan{key: types.NewCommitKey(commitKey[:]), digest: digest[:], round: receipt.VerifyRound, verifier: operator, v1: true}
	plan.state.CommitKey = commitKey[:]
	sample := v1ReceiptSample(receipt)
	if vote.Revealed {
		if vote.BillingCheckVerdict == sample.BillingCheckVerdict && vote.VerifiedBillingUnits == receipt.VerifiedBillingUnits {
			plan.isReplay = true
			return plan, nil
		}
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "conflicting verify result replay")
	}
	if height > receipt.ExpiryHeight {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "verify result credential has expired")
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING || !panel.EarlyRevealOpen || height > panel.VerifyDeadlineHeight {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "the panel is not accepting reveals")
	}
	if vote.Missed || len(vote.CommitHash) == 0 {
		return plan, errorsmod.Wrap(types.ErrCommitNotFound, "an accepted commit is required before the result")
	}
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return plan, err
	}
	taskAssignment, err := k.ReadTaskAssignment(ctx, taskKey)
	if err != nil || !bytes.Equal(taskAssignment.GenerationParamsDigest, receipt.GenerationParamsDigest) {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "generation_params_digest does not match task assignment")
	}
	cfg, err := k.v1PanelJudgeConfig(ctx, panel)
	if err != nil {
		return plan, err
	}
	if err := cfg.ValidateV1SampleShape(sample); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	outagePaused := false
	if sample.BillingCheckVerdict == types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB {
		// C6 (N-11), CHAINFIX1: a digest clue is the reading of a task whose
		// Task Builder suspected a mismatch and attested its digest; anywhere
		// else it is not a reading but a free pass to the reference group.
		meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
		if err != nil {
			return plan, errorsmod.Wrap(types.ErrInvariantBroken, "V1 task has no audit record")
		}
		if !v1DigestClueAdmissible(meta) {
			return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "a digest clue needs a SUSPECTED_MISMATCH task with an attested billing digest")
		}
		clock, found, err := k.v1Clock(ctx)
		if err != nil {
			return plan, err
		}
		outagePaused = found && v1ClockPaused(clock)
	}
	if cfg.Mode == types.V1JudgeLogprob {
		infer, err := k.ReadInferReceipt(ctx, taskKey)
		if err != nil {
			return plan, errorsmod.Wrap(types.ErrInvariantBroken, "accepted infer receipt is unavailable")
		}
		leaves := uint64(receipt.MetricSummary.FiniteCount) + uint64(receipt.MetricSummary.MissingComparedCount)
		if leaves != infer.GeneratedTokenCount || uint64(receipt.MetricLeafCount) != leaves {
			return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "metric leaf count does not match the accepted infer receipt")
		}
		if err := k.validateMetricSummaryAgainstFrozenProfile(sdkCtx, core, taskAssignment, receipt.MetricSummary); err != nil {
			return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
		}
	}
	valueRoot, err := types.V1PanelValueRoot(types.V1PanelResultInput{
		ChainID: receipt.ChainId, TaskID: receipt.TaskId, VerifyRound: receipt.VerifyRound, VerifierOperatorAddress: operator,
		MetricSummary: receipt.MetricSummary, PrimaryMetrics: sample.PrimaryMetrics, IsolatedPositionBreach: sample.IsolatedPositionBreach,
		BillingCheckVerdict: receipt.BillingCheckVerdict, VerifiedBillingUnits: receipt.VerifiedBillingUnits,
	})
	if err != nil || !bytes.Equal(valueRoot[:], receipt.VerifierValueRoot) {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "verifier_value_root does not bind the revealed V1 panel result")
	}
	commitment, err := types.ResultCommitmentHash(receipt.ChainId, receipt.TaskId, core.AcceptedTaskHash, receipt.VerifyRound,
		operator, receipt.VerifierValueRoot, receipt.Salt)
	if err != nil || !bytes.Equal(vote.CommitHash, commitment[:]) {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, "result receipt does not open the seat's commitment")
	}
	if err := k.requireCurrentCortexAuthorization(ctx, sdkCtx, operatorBytes, operator, receipt.ServiceAuthorizationNonce); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidSignature, err.Error())
	}
	if err := k.hubKeeper.VerifyCurrentCortexServiceDigest(ctx, operator, receipt.ServiceSignature, digest[:], height); err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidSignature, err.Error())
	}
	verdict, err := cfg.JudgeV1Sample(sample)
	if err != nil {
		return plan, errorsmod.Wrap(types.ErrInvalidV1PanelVote, err.Error())
	}
	vote.Revealed, vote.RevealHeight = true, height
	vote.MetricSummary, vote.PrimaryMetricsFp_1E6 = receipt.MetricSummary, append([]uint32(nil), sample.PrimaryMetrics...)
	vote.IsolatedPositionBreach, vote.BillingCheckVerdict = sample.IsolatedPositionBreach, receipt.BillingCheckVerdict
	vote.VerifiedBillingUnits, vote.SampleVerdict = receipt.VerifiedBillingUnits, verdict
	vote.OutagePausedAtReveal = outagePaused
	plan.v1Vote = vote
	return plan, nil
}

// v1DigestClueAdmissible reports whether a digest clue may be revealed (or
// confirmed by the reference group) on the task: its Task Builder attested a
// suspected mismatch with a non-zero 32-byte digest.
func v1DigestClueAdmissible(meta types.TaskAuditMetaState) bool {
	return meta.BillingAnomalyClass == types.BillingAnomalyClassV1_BILLING_ANOMALY_CLASS_V1_SUSPECTED_MISMATCH &&
		len(meta.AttestedBillingDigest) == types.Hash32Len && !bytes.Equal(meta.AttestedBillingDigest, make([]byte, types.Hash32Len))
}

func (k Keeper) applyV1PanelResult(ctx context.Context, plan verifyResultPlan) error {
	if plan.isReplay {
		return nil
	}
	vote := plan.v1Vote
	if err := k.v1ReleaseSeat(ctx, &vote); err != nil {
		return err
	}
	if err := k.v1SetVote(ctx, vote); err != nil {
		return err
	}
	taskKey := types.NewTaskKey(vote.TaskId)
	// A valid reveal clears the consecutive misses and proves the material
	// fetchable: no dispute can blame the Worker for it any more (C2).
	raw, err := k.v1C3AddrKey("verifier", vote.Verifier)
	if err != nil {
		return err
	}
	if standing, err := k.V1C3.Standing.Get(ctx, raw); err == nil && standing.ConsecutiveMisses != 0 {
		standing.ConsecutiveMisses = 0
		if err := k.V1C3.Standing.Set(ctx, raw, standing); err != nil {
			return err
		}
	}
	if err := k.V1MarkMaterialVerifiedFetched(ctx, taskKey); err != nil {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	return k.v1PanelMaybeResolve(ctx, taskKey, height, false)
}

// SubmitReferenceVerdict concludes a task with the reference group.
func (m msgServer) SubmitReferenceVerdict(ctx context.Context, req *types.MsgSubmitReferenceVerdict) (*types.MsgSubmitReferenceVerdictResponse, error) {
	if req == nil || len(req.TaskId) != types.Hash32Len {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}
	if len(req.EvidenceDigest) != 0 && len(req.EvidenceDigest) != types.Hash32Len {
		return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, "evidence_digest must be empty or Hash32")
	}
	operatorBytes, operator, err := m.k.canonicalAddress("reference_operator", req.ReferenceOperator)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	taskKey := types.NewTaskKey(req.TaskId)
	panel, err := m.k.V1C3.Panel.Get(ctx, taskKey)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, "task has no V1 panel")
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE || panel.MaterialLockedHeight == 0 {
		return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, "the task is not with the reference group on a locked material")
	}
	if v1StepSeedPending(panel) {
		return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, "the panel's step seed is not drawn yet")
	}
	ref, err := m.k.V1C3.Reference.Get(ctx, operatorBytes)
	if err != nil || !v1ReferenceCovers(ref, panel.ModelId, panel.RequiredEnvClassId) {
		resolvedBytes, resolvedOp, resolvedRef, ok := m.k.resolveReferenceOperatorByServiceSigner(ctx, operator)
		if !ok || !v1ReferenceCovers(resolvedRef, panel.ModelId, panel.RequiredEnvClassId) {
			return nil, status.Error(codes.PermissionDenied, "signer is not an active reference Verifier covering the task's model and environment class")
		}
		operatorBytes, operator, ref = resolvedBytes, resolvedOp, resolvedRef
	}
	cfg, err := m.k.v1PanelJudgeConfig(ctx, panel)
	if err != nil {
		return nil, err
	}
	if req.BillingCheckVerdict == types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB {
		// C6 (N-11): the reference group rules PASSED or MISMATCH; a clue
		// would leave the task without a ruling.
		return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, "a reference verdict rules PASSED or MISMATCH, never a digest clue")
	}
	meta, err := m.k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvariantBroken, "V1 task has no audit record")
	}
	switch req.DigestMismatchFinding {
	case types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_UNSPECIFIED:
	case types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_CONFIRMED, types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_NOT_CONFIRMED:
		if !v1DigestClueAdmissible(meta) {
			return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, "digest_mismatch_finding applies only to a SUSPECTED_MISMATCH task with an attested billing digest")
		}
	default:
		return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, "digest_mismatch_finding is not a known finding")
	}
	sample := types.V1Sample{
		MetricSummary: req.MetricSummary, PrimaryMetrics: req.StepPrimaryMetricsFp_1E6,
		IsolatedPositionBreach: req.IsolatedPositionBreach, BillingCheckVerdict: req.BillingCheckVerdict,
		VerifiedBillingUnits: req.VerifiedBillingUnits, IsReference: true,
	}
	verdict, err := cfg.JudgeV1Sample(sample)
	if err != nil {
		return nil, errorsmod.Wrap(types.ErrInvalidReferenceVerdict, err.Error())
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	// I4 item 4: everything above validated the verdict (metered); from here
	// the verdict concludes the panel: the wrong-vote and false-clue faults,
	// the seat and arbitration fees and the settlement. That work is bounded
	// (at most 5 vote rows, 6 fees) and runs under an infinite gas meter, as
	// the close of a panel by its last reveal does (v1PanelMaybeResolve).
	conclusion := types.V1ConclusionOf(verdict)
	if err := v1RunUnmetered(ctx, func(ctx context.Context) error {
		return m.k.v1ReferenceConclude(ctx, panel, meta, cfg, sample, req, operator, conclusion, height)
	}); err != nil {
		return nil, err
	}
	return &types.MsgSubmitReferenceVerdictResponse{Conclusion: conclusion, Status: shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED}, nil
}

// v1ReferenceConclude is the closing half of SubmitReferenceVerdict.
func (k Keeper) v1ReferenceConclude(ctx context.Context, panel types.V1PanelAssignmentState, meta types.TaskAuditMetaState, cfg types.V1JudgeConfig,
	sample types.V1Sample, req *types.MsgSubmitReferenceVerdict, operator string, conclusion types.AuditConclusionV1, height uint64,
) error {
	taskKey := types.NewTaskKey(panel.TaskId)
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	votes, err := k.v1PanelVotes(ctx, panel.TaskId)
	if err != nil {
		return err
	}
	// §3.3 第 1 条, §14: every revealed member whose metrics deviate from the
	// reference beyond the tolerance, or whose billing check or measured
	// units (beyond the units tolerance, H1) differ, is a wrong voter;
	// agreeing members are paid. The task bills the reference's units.
	//
	// CHAINFIX1: a non-reference member that revealed a digest clue the
	// reference group finds false (DIGEST_MISMATCH_FINDING_V1_NOT_CONFIRMED:
	// the digests match) reported a mismatch that is not there; like a false
	// WORKER_EVIDENCE_INVALID report (package B) it is charged one miss and
	// not paid, unless the holder ruled an infrastructure fault, the outage
	// clock was paused when it revealed, or the audit used outage extension.
	// A verdict without a finding (UNSPECIFIED) charges nobody (round 1 M1).
	var paid []types.V1PanelVoteState
	for _, vote := range votes {
		if !vote.Revealed {
			continue
		}
		if !vote.IsReference && cfg.V1ReferenceWrongVote(v1SampleOf(vote), sample) {
			if err := k.v1FaultWrongVote(ctx, vote.Verifier, panel.TaskId, vote.CommitHeight, params, height); err != nil {
				return err
			}
			continue
		}
		if !vote.IsReference && vote.BillingCheckVerdict == types.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_DIGEST_CLUE_REFER_ARB &&
			req.DigestMismatchFinding == types.DigestMismatchFindingV1_DIGEST_MISMATCH_FINDING_V1_NOT_CONFIRMED &&
			!panel.InfraOutageExcused && !vote.OutagePausedAtReveal && meta.OutageExtUsed == 0 {
			if _, err := k.v1FaultMiss(ctx, vote.Verifier, panel.TaskId, params, height, true); err != nil {
				return err
			}
			continue
		}
		paid = append(paid, vote)
	}
	return k.v1PanelConclude(ctx, panel, conclusion, paid, operator, req.VerifiedBillingUnits)
}

// resolveReferenceOperatorByServiceSigner resolves an active Cortex service
// address to its canonical reference Verifier operator and registry entry when
// the operator holds a live non-Worker service bond and an active V1C3
// reference registration.
func (k Keeper) resolveReferenceOperatorByServiceSigner(ctx context.Context, serviceAddress string) ([]byte, string, types.ReferenceVerifierState, bool) {
	resolver, ok := k.hubKeeper.(types.CortexServiceOperatorResolver)
	if !ok {
		return nil, "", types.ReferenceVerifierState{}, false
	}
	resolvedOp, role, ok := resolver.ResolveActiveCortexServiceOperator(ctx, serviceAddress)
	if !ok || role == hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER {
		return nil, "", types.ReferenceVerifierState{}, false
	}
	opBytes, canonicalOp, err := k.canonicalAddress("reference_operator", resolvedOp)
	if err != nil {
		return nil, "", types.ReferenceVerifierState{}, false
	}
	ref, err := k.V1C3.Reference.Get(ctx, opBytes)
	if err != nil || !ref.Active {
		return nil, "", types.ReferenceVerifierState{}, false
	}
	return opBytes, canonicalOp, ref, true
}

// IsActiveV1ReferenceSigner reports whether signer is an active registered V1
// reference Verifier operator with a live non-Worker service bond, or the
// current active Cortex service address bound to such a reference operator.
func (k Keeper) IsActiveV1ReferenceSigner(ctx context.Context, signer string) bool {
	raw, operator, err := k.canonicalAddress("reference_operator", signer)
	if err != nil {
		return false
	}
	if ref, err := k.V1C3.Reference.Get(ctx, raw); err == nil && v1ReferenceEntryActive(ref) {
		if k.hasLiveReferenceVerifierBond(ctx, operator) {
			return true
		}
	}
	_, _, ref, ok := k.resolveReferenceOperatorByServiceSigner(ctx, operator)
	return ok && v1ReferenceEntryActive(ref)
}

func v1ReferenceEntryActive(ref types.ReferenceVerifierState) bool {
	return ref.Active && len(ref.ModelIds) > 0 && len(ref.EnvClassIds) > 0
}

func (k Keeper) hasLiveReferenceVerifierBond(ctx context.Context, operator string) bool {
	hub, err := k.v1C3Hub()
	if err != nil {
		return false
	}
	bond, exists, err := hub.V1VerifierBond(ctx, operator)
	if err != nil || !exists || bond.ActiveBond == 0 || !hubtypes.IsLiveServiceBondStatus(bond.Status) {
		return false
	}
	return bond.RoleLock != hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER
}
