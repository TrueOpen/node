package keeper

import (
	"bytes"
	"context"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

type dispatchOrderAdmission struct {
	order      types.TaskOrderV3
	taskID     [32]byte
	taskHash   [32]byte
	stream     types.StreamState
	profile    hubtypes.ProfileStateSnapshot
	builderSet hubtypes.BuilderSetState
	core       types.TaskCoreState
	assignment types.TaskAssignmentState
	selection  types.TaskBuilderSelectionState
	budget     types.TaskBudgetState
	delegated  bool
	nextSpent  uint64
	// signed is the order as signed and signer the address recovered from its
	// signature; the input token attestation must come from the same key.
	signed types.SignedOrderV2
	signer []byte
}

// prepareDispatchOrder validates user authority and derives every Task-owned fact
// without writes. Takeover shares user authorization, without creating Task facts.
func (k Keeper) prepareDispatchOrder(ctx context.Context, signed types.SignedOrderV2, builder string, params types.TaskParamsV1, height uint64) (dispatchOrderAdmission, error) {
	result, err := k.authorizeSessionOrder(ctx, signed, height)
	if err != nil {
		return result, err
	}
	sessionParams, err := k.ParamsForSession(ctx, signed.Order.SessionId)
	if err != nil {
		return result, err
	}
	if err := dispatch.ValidateOrderLifetime(signed.Order.EarliestSubmitHeight, signed.Order.OrderExpireHeight, sessionParams.Dispatch.MaxOrderLifetimeBlocks); err != nil {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_SIGNATURE_INVALID, err)
	}
	if signed.Order.OrderExpireHeight-signed.Order.EarliestSubmitHeight < sessionParams.Dispatch.RecordDeadlineBlocks {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_SIGNATURE_INVALID, fmt.Errorf("order lifetime does not cover its frozen recording span"))
	}
	order, taskID, taskHash, stream := result.order, result.taskID, result.taskHash, result.stream
	owner, delegated, nextSpent := stream.OwnerUserAddress, result.delegated, result.nextSpent
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	hubParams := k.hubKeeper.GetHubParams(sdkCtx)
	if height < order.EarliestSubmitHeight {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_TICKET_INVALID, fmt.Errorf("order admission is before earliest_submit_height"))
	}
	set, err := k.hubKeeper.GetBuilderSetForHeight(sdkCtx, height)
	if err != nil {
		return result, err
	}
	if set.BuilderSetId != order.BuilderSetId || !bytes.Equal(set.BuilderSetHash, order.BuilderSetHash) || set.BodyStatus != shared.StoredBodyStatus_STORED_BODY_STATUS_ACTIVE {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_BUILDER_SET_CHANGED, fmt.Errorf("signed order does not bind the current BuilderSet"))
	}
	builders, err := orderedTaskBuilders(set, builder)
	if err != nil {
		return result, err
	}
	profile, found := k.hubKeeper.GetProfileState(sdkCtx, order.ModelId, order.ProfileVersion)
	if !found || !isParentModelOpenForProfile(k.hubKeeper.GetModelStatus(sdkCtx, order.ModelId)) ||
		(profile.Status != hubtypes.ModelStatusRegistered && profile.Status != hubtypes.ModelStatusActive) ||
		!profileAllowsTaskType(profile.ExecutionSnapshot.RuntimeClass, profile.TaskTypes, order.TaskType) {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_PROFILE_UNAVAILABLE, fmt.Errorf("model profile is unavailable for this task type"))
	}
	if err := validateExecutionProfile(profile); err != nil {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_VERIFICATION_PROFILE_UNSUPPORTED, err)
	}
	if adr0047LiveHooksEnabled {
		if ext, ok := k.hubKeeper.(types.ADR0047HubKeeper); ok {
			if err := ext.CheckProfileADR0047Admission(sdkCtx, order.ModelId, order.ProfileVersion, height); err != nil {
				return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_PROFILE_UNAVAILABLE, err)
			}
		}
	}
	if shared.IsDiffusionRuntimeClass(profile.ExecutionSnapshot.RuntimeClass) {
		// Its audit always uses the Verifier panel, so the task must be
		// admitted only on a body that can run one, whatever the network's
		// audit mode.
		if err := validateDiffusionPanelParams(params); err != nil {
			return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_VERIFICATION_PROFILE_UNSUPPORTED, err)
		}
	}
	if order.GenerationParams.MaxOutputTokens > params.Generation.MaxOutputTokens {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_AMOUNT_INVALID, fmt.Errorf("max_output_tokens exceeds the registered Task limit"))
	}
	generationDigest, err := types.GenerationParamsDigest(order.ModelId, order.ProfileVersion, order.TaskType, order.OutputBudgetBucket, order.GenerationParams, params.Generation)
	if err != nil {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_AMOUNT_INVALID, err)
	}
	feeRule4 := params.Fee.FeeRuleVersion == types.TaskFeeRuleVersionV4
	if params.Fee.FeeRuleVersion != types.TaskFeeRuleVersionV3 && !feeRule4 {
		return result, fmt.Errorf("unsupported Task fee rule version")
	}
	var costs types.TaskOrderCostsV1
	var royaltyBps uint32
	if feeRule4 {
		// Fee rule 4: the user pays the list price only. Every share, the
		// verify share included, is taken out of it, so nothing is reserved on
		// top and order_value is worker_max.
		if royaltyBps, err = k.feeRuleV4RoyaltyBps(sdkCtx, params.Fee, profile, height); err != nil {
			return result, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
		}
		costs, err = types.TaskOrderCosts(order, 0, 0, 0)
		if err != nil {
			return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_AMOUNT_INVALID, err)
		}
		workerMax, err := shared.ParseAmount(costs.WorkerMax)
		if err != nil {
			return result, err
		}
		builderMax, royaltyMax, err := types.FeeRuleV4Maxima(workerMax, params.Fee, royaltyBps)
		if err != nil {
			return result, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
		}
		costs.RoutingFeeMax, costs.ModelRevenueMax = shared.NewAmount(builderMax), shared.NewAmount(royaltyMax)
	} else {
		costs, err = types.TaskOrderCosts(order, profile.PricingProfile.VerifyRatioBps, params.Fee.RoutingFeeBps, params.Fee.ModelRevenueBps)
		if err != nil {
			return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_AMOUNT_INVALID, err)
		}
	}
	orderValue := costs.OrderValue
	orderValueNumber, err := shared.ParseAmount(orderValue)
	if err != nil {
		return result, err
	}
	if orderValueNumber < profile.PricingProfile.MinOrderValue {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_ORDER_AMOUNT_INVALID, fmt.Errorf("order_value is below the profile minimum"))
	}
	bucket, err := k.hubKeeper.GetParameterBucketVersion(ctx, shared.BucketKind_BUCKET_KIND_TIMEOUT, hubtypes.DefaultParameterBucketKey, order.TimeoutBucketVersion)
	if err != nil || bucket.Version != order.TimeoutBucketVersion || bucket.EffectiveHeight > height {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_TICKET_INVALID, fmt.Errorf("timeout bucket version is unavailable"))
	}
	inferTimeout, found := timeoutForWorkUnits(bucket.TimeoutEntries.Entries, order.GenerationParams.MaxOutputTokens)
	if !found {
		return result, rejectDispatch(types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_TICKET_INVALID, fmt.Errorf("timeout bucket has no entry for the requested work"))
	}
	selectedHash, err := types.SelectedTaskBuildersHash(sdkCtx.ChainID(), taskID[:], set.BuilderSetId, set.BuilderSetHash, builders)
	if err != nil {
		return result, err
	}
	openingHash, err := types.AcceptedTaskOrderOpeningHash(order, generationDigest)
	if err != nil {
		return result, err
	}
	// The model revenue payee is the registrant at admission: a later change
	// to the registration does not move the revenue of a task admitted now.
	// The model is registered (checked above), so a missing registrant is an
	// invariant break that fails the whole Msg rather than a refusal.
	modelRevenuePayee, err := k.hubKeeper.GetModelProposerAddress(sdkCtx, order.ModelId)
	if err != nil {
		return result, errorsmod.Wrap(types.ErrInvariantBroken, err.Error())
	}
	if feeRule4 && profile.PricingProfile.RoyaltyPayee != "" {
		// Fee rule 4: the profile may name its own royalty payee.
		modelRevenuePayee = profile.PricingProfile.RoyaltyPayee
	}
	result = dispatchOrderAdmission{
		order: order, taskID: taskID, taskHash: taskHash, stream: stream, profile: profile, builderSet: set, delegated: delegated, nextSpent: nextSpent,
		signed: result.signed, signer: result.signer,
		core: types.TaskCoreState{
			TaskId: taskID[:], UserAddress: owner, SessionId: bytes.Clone(order.SessionId), OrderSequence: order.OrderSequence,
			AcceptedTaskHash: taskHash[:], AcceptedInputHash: bytes.Clone(order.InputHash), AcceptedOrderOpeningHash: openingHash[:],
			ModelId: bytes.Clone(order.ModelId), ProfileVersion: order.ProfileVersion, TaskType: order.TaskType, OrderValue: orderValue,
			TaskPhase: types.TaskPhase_TASK_PHASE_INFER_PENDING, AssignmentStatus: types.AssignmentStatus_ASSIGNMENT_STATUS_WORKER_RECORDED,
			ReceiptStatus: types.ReceiptStatus_RECEIPT_STATUS_NONE, VerificationStatus: types.VerificationStatus_VERIFICATION_STATUS_NONE,
			SettlementStatus: types.SettlementStatus_SETTLEMENT_STATUS_NONE, FinalityStatus: shared.TaskFinalityStatusV1_TASK_FINALITY_STATUS_V1_PENDING,
			CreatedHeight: height, UpdatedHeight: height, EvidenceRetentionBlocksSnapshot: params.Evidence.MaxEvidenceRetentionBlocks,
			ObjectiveForgerySlashBpsSnapshot: hubParams.ObjectiveForgerySlashBps,
		},
		assignment: types.TaskAssignmentState{
			TaskId: taskID[:], RecordHeight: height, WinnerConfirmHeight: height,
			MinStakeSnapshot: shared.NewAmount(profile.MinStake), ProfileExecutionSnapshotHash: bytes.Clone(profile.ExecutionSnapshotHash),
			JudgmentFunctionVersion:  profile.ExecutionSnapshot.VerificationProfile.JudgmentFunctionVersion,
			EvidenceSchemaHash:       bytes.Clone(profile.ExecutionSnapshot.VerificationProfile.EvidenceSchemaHash),
			CanonicalEncodingVersion: profile.ExecutionSnapshot.VerificationProfile.CanonicalEncodingVersion,
			GenerationParamsDigest:   bytes.Clone(generationDigest), MetricAggregateProofVersion: profile.ExecutionSnapshot.VerificationProfile.MetricAggregateProofVersion,
			InferTimeoutBlocks: inferTimeout, ChallengeOpenWindowBlocksSnapshot: profile.ChallengeOpenWindowBlocks,
			WorkerInferTimeoutSlashBps: params.Verification.WorkerInferTimeoutSlashBps, ResultRevealMissingSlashBps: params.Verification.ResultRevealMissingSlashBps,
		},
		selection: types.TaskBuilderSelectionState{
			TaskId: taskID[:], BuilderSetId: set.BuilderSetId, BuilderSetHash: bytes.Clone(set.BuilderSetHash),
			SelectedTaskBuilders: builders, SelectedTaskBuilderCount: uint32(len(builders)), SelectedTaskBuildersHash: selectedHash,
			CreatedHeight: height, BodyStatus: shared.StoredBodyStatus_STORED_BODY_STATUS_ACTIVE, BuilderFaultSlashBpsSnapshot: params.Verification.BuilderFaultSlashBps,
		},
		budget: types.TaskBudgetState{
			TaskId: taskID[:], FeeRuleVersion: params.Fee.FeeRuleVersion, OriginalReservedAmount: order.MaxFee, ReservedAmount: order.MaxFee,
			TxFeeReserveRemaining: order.TxFeeReserve, PriceBid: order.PriceBid, WorkerMax: costs.WorkerMax, VerifyMax: costs.VerifyMax,
			VerifyRatioBpsSnapshot: profile.PricingProfile.VerifyRatioBps, MaxOutputTokens: order.GenerationParams.MaxOutputTokens,
			MaintenanceRateBpsSnapshot: params.Fee.MaintenanceRateBps, FeePolicyVersionSnapshot: params.Fee.FeePolicyVersion,
			MaxReimbursableFeePerGasSnapshot: types.FeePerGasRateV1{Numerator: params.Fee.MaxReimbursableFeePerGasNumerator, Denominator: params.Fee.MaxReimbursableFeePerGasDenominator},
			MaxReimbursementPerTxSnapshot:    params.Fee.MaxReimbursementPerTx, MaxReimbursementPerTaskSnapshot: params.Fee.MaxReimbursementPerTask,
			GasReimbursedTotal: shared.NewAmount(0), BudgetStatus: types.TaskBudgetStatus_TASK_BUDGET_STATUS_RESERVED,
			// The recording Builder is the routing fee payee, so a session that a
			// takeover moves to another Builder pays each task's fee to the Builder
			// that recorded that task.
			RoutingFeeBpsSnapshot: params.Fee.RoutingFeeBps, ModelRevenueBpsSnapshot: params.Fee.ModelRevenueBps,
			RoutingFeeMax: costs.RoutingFeeMax, ModelRevenueMax: costs.ModelRevenueMax,
			RoutingFeePayee: builder, ModelRevenuePayee: modelRevenuePayee,
		},
	}
	if feeRule4 {
		// The rates in force at admission are frozen into the task: a later
		// governance change (after its notice) only reaches tasks admitted
		// after it. The verify ratio snapshot carries the verify share of the
		// compute part; the profile's verify_ratio_bps is not used.
		budget := &result.budget
		budget.VerifyRatioBpsSnapshot = params.Fee.VerifyShareBps
		budget.MaintenanceRateBpsSnapshot = 0
		budget.RoutingFeeBpsSnapshot = params.Fee.BuilderBps
		budget.ModelRevenueBpsSnapshot = royaltyBps
		budget.TreasuryBpsSnapshot = params.Fee.TreasuryBps
		budget.ValidatorBpsSnapshot = params.Fee.ValidatorBps
	}
	return result, nil
}

// feeRuleV4RoyaltyBps is the author royalty a fee rule 4 task is admitted
// under: the profile's royalty_bps, at most royalty_cap_bps. A profile version
// that raises the royalty over its predecessor's applies the raise only once
// fee_change_notice_blocks have passed since it was registered; until then the
// predecessor's royalty applies, so users get the same notice of a royalty
// increase as of a governance fee change.
func (k Keeper) feeRuleV4RoyaltyBps(ctx sdk.Context, fee types.TaskFeeParamsV1, profile hubtypes.ProfileStateSnapshot, height uint64) (uint32, error) {
	royalty := min(profile.PricingProfile.RoyaltyBps, fee.RoyaltyCapBps)
	if royalty == 0 || profile.PreviousProfileVersion == 0 || fee.FeeChangeNoticeBlocks == 0 {
		return royalty, nil
	}
	effective, overflow := checkedHeightAdd(profile.CreatedHeight, fee.FeeChangeNoticeBlocks)
	if !overflow && height >= effective {
		return royalty, nil
	}
	previous, found := k.hubKeeper.GetProfileState(ctx, profile.ModelID, profile.PreviousProfileVersion)
	if !found {
		// The predecessor is gone: no royalty a user could have seen, so none
		// is charged until the notice has passed.
		return 0, nil
	}
	return min(royalty, previous.PricingProfile.RoyaltyBps), nil
}

func orderedTaskBuilders(set hubtypes.BuilderSetState, dispatchBuilder string) ([]string, error) {
	if set.ActiveBuilderCount == 0 || uint32(len(set.ActiveBuilders)) != set.ActiveBuilderCount {
		return nil, fmt.Errorf("BuilderSet membership is invalid")
	}
	first := -1
	seen := make(map[string]bool, len(set.ActiveBuilders))
	for i, operator := range set.ActiveBuilders {
		if _, err := types.CanonicalOperatorAddressBytes("BuilderSet operator", operator); err != nil {
			return nil, err
		}
		if seen[operator] {
			return nil, fmt.Errorf("BuilderSet contains a duplicate operator")
		}
		seen[operator] = true
		if operator == dispatchBuilder {
			first = i
		}
	}
	if first < 0 {
		return nil, fmt.Errorf("dispatch Builder is outside the current BuilderSet")
	}
	builders := make([]string, 0, len(set.ActiveBuilders))
	builders = append(builders, set.ActiveBuilders[first:]...)
	builders = append(builders, set.ActiveBuilders[:first]...)
	return builders, nil
}

// profileAllowsTaskType reports whether a profile serves the order's task
// type: one the profile declares and its runtime class executes - text and
// chat for a text profile, image, video and speech generation for a diffusion
// one.
func profileAllowsTaskType(runtimeClass string, allowed []shared.TaskType, taskType shared.TaskType) bool {
	if taskType == shared.TaskType_TASK_TYPE_AUDIO_GENERATION || taskType == shared.TaskType_TASK_TYPE_UNSPECIFIED {
		return false
	}
	for _, candidate := range allowed {
		if candidate == taskType {
			switch runtimeClass {
			case shared.TrackSpeechTranscribeV1:
				return taskType == shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION ||
					taskType == shared.TaskType_TASK_TYPE_SPEECH_GENERATION ||
					taskType == shared.TaskType_TASK_TYPE_MULTIMODAL ||
					taskType == shared.TaskType_TASK_TYPE_TEXT_GENERATION
			case shared.TrackSLP9VL:
				return taskType == shared.TaskType_TASK_TYPE_TEXT_GENERATION ||
					taskType == shared.TaskType_TASK_TYPE_CHAT ||
					taskType == shared.TaskType_TASK_TYPE_MULTIMODAL
			case shared.TrackSLP9Enc:
				return taskType == shared.TaskType_TASK_TYPE_EMBEDDING ||
					taskType == shared.TaskType_TASK_TYPE_CLASSIFICATION ||
					taskType == shared.TaskType_TASK_TYPE_TEXT_GENERATION ||
					taskType == shared.TaskType_TASK_TYPE_CHAT
			}
			if shared.IsDiffusionRuntimeClass(runtimeClass) {
				return shared.IsDiffusionTaskType(taskType)
			}
			return taskType == shared.TaskType_TASK_TYPE_TEXT_GENERATION || taskType == shared.TaskType_TASK_TYPE_CHAT
		}
	}
	return false
}

func validateExecutionProfile(profile hubtypes.ProfileStateSnapshot) error {
	verification := profile.ExecutionSnapshot.VerificationProfile
	batch := profile.ExecutionSnapshot.BatchVerification
	if shared.IsDiffusionRuntimeClass(profile.ExecutionSnapshot.RuntimeClass) {
		// The Hub registered the profile under the diffusion/multimodal rules; the
		// executor checks again what it relies on: the identifiers, the one
		// version-3 anchor requirement and no batch verification.
		if _, ok := shared.DiffusionAnchorRequirement(verification.EvidenceSchema); !ok ||
			len(profile.ExecutionSnapshotHash) != types.Hash32Len || len(verification.EvidenceSchemaHash) != types.Hash32Len ||
			!shared.IsDiffusionJudgmentFunctionVersion(verification.JudgmentFunctionVersion) ||
			verification.CanonicalEncodingVersion != shared.RawFileCanonicalEncodingVersionV1 ||
			verification.MetricAggregateProofVersion != "" ||
			verification.VerificationMode != shared.VerificationMode_VERIFICATION_MODE_SINGLE_SAMPLE || batch.Enabled {
			return fmt.Errorf("verification profile is unsupported by the Task executor")
		}
		return nil
	}
	if len(profile.ExecutionSnapshotHash) != types.Hash32Len || len(verification.EvidenceSchemaHash) != types.Hash32Len ||
		!shared.IsTextRuntimeClass(profile.ExecutionSnapshot.RuntimeClass) ||
		!shared.IsTextVerificationVersions(verification.JudgmentFunctionVersion, verification.MetricAggregateProofVersion) ||
		verification.CanonicalEncodingVersion != shared.CanonicalEncodingVersionV1 ||
		verification.VerificationMode != shared.VerificationMode_VERIFICATION_MODE_SINGLE_SAMPLE ||
		verification.TokenScope != shared.TokenScope_TOKEN_SCOPE_ALL_GENERATED_OUTPUT_TOKENS || batch.Enabled {
		return fmt.Errorf("verification profile is unsupported by the Task executor")
	}
	return nil
}
