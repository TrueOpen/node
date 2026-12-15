package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C2: consequences of a conclusion and the Worker-side state
// machine. Like the C1 fields, every C2 field is zero in DefaultTaskParams and
// framed only from schema version 3 on; the Recommended* values below are what
// a genesis file or a governance proposal writes. No Default* constant changes.
const (
	RecommendedGrayWindowSize                = uint32(100)
	RecommendedDefaultGrayRateHonestBps      = uint32(200)
	RecommendedDefaultGrayWindowTriggerCount = uint32(9)
	RecommendedMaxGrayFalseTriggerPpm        = uint32(100)
	RecommendedGrayProbeOrders               = uint32(20)
	RecommendedDefaultGrayProbeTriggerCount  = uint32(3)
	RecommendedGrayReviewMaxBlocks           = uint64(259_200)
	RecommendedGrayWatchBlocks               = uint64(5_184_000)
	RecommendedGrayWatchProbeRateBps         = uint32(500)
	RecommendedGrayWatchMaxBatches           = uint32(7_500)
	RecommendedDefaultGrayWatchTriggerCount  = uint32(7)
	RecommendedEscalationOrders              = uint32(20)
	RecommendedEscalationWindowBlocks        = uint64(172_800)
	RecommendedEscalationSupplementBlocks    = uint64(86_400)
	RecommendedSporadicHitCheatThreshold     = uint32(2)
	RecommendedCheatRollingWindowBlocks      = uint64(5_184_000)
	RecommendedTransitionCheatSlashTier1Bps  = uint32(500)
	RecommendedTransitionCheatSlashTier2Bps  = uint32(2_000)
	RecommendedTransitionCheatSlashTier3Bps  = uint32(10_000)
	RecommendedTransitionCheatJailTier1      = uint64(172_800)
	RecommendedTransitionCheatJailTier2      = uint64(1_209_600)
	RecommendedLateUnsubmittedSlashTier1Bps  = uint32(5_000)
	RecommendedLateUnsubmittedWindowBlocks   = uint64(5_184_000)
	RecommendedBatchPublicationWindowBlocks  = uint64(172_800)
	RecommendedProbeRootCadenceBlocks        = uint64(5)
	RecommendedProbeRootTTLBlocks            = uint64(600)
	RecommendedProbeRefusalWindowBlocks      = uint64(172_800)
	RecommendedProbeRefusalThreshold         = uint32(3)
	RecommendedMaxAuditLifecycleBlocks       = uint64(195_000)
	RecommendedMaxProbeRootPrunePerBlock     = uint32(32)
	RecommendedMaxWorkerBatchPrunePerBlock   = uint32(64)
	RecommendedMaxV1FaultLedgerPrunePerBlock = uint32(64)

	// The C3 windows (VerificationParamsV1 88-93 in the C3 design) at their
	// Recommended values. Until C3 adds those parameters C2 uses these values
	// for the Worker-side windows and for the life cap check; C3 then reads
	// its own parameters.
	V1C3UploadWindowBlocks    = uint64(225)
	V1C3ReuploadWindowBlocks  = uint64(150)
	V1C3VerifyWindowBlocks    = uint64(2_400)
	V1C3ReferenceWindowBlocks = uint64(450)

	// Existing parameters the V1 protocol calibrates (§4.2). Their Default*
	// values are unchanged.
	RecommendedV1AnchorLateWindowBlocks            = uint64(172_800)
	RecommendedV1AnchorTimeoutFreeCount            = uint32(2)
	RecommendedV1AnchorTimeoutRollingWindowBlocks  = uint64(1_209_600)
	RecommendedV1AnchorTimeoutSlashBps             = uint32(500)
	RecommendedV1TaskTerminalSummaryRetentionBlock = uint64(259_200)

	// Fixed C2 bounds of the parameter checks.
	v1GrayWindowSizeMinimum       = uint32(100)
	v1GrayWindowSizeMaximum       = uint32(10_000)
	v1GrayFalseTriggerPpmMaximum  = uint32(1_000)
	v1GrayProbeOrdersMinimum      = uint32(5)
	v1GrayProbeOrdersMaximum      = uint32(200)
	v1ShortWindowMinimum          = uint64(100)
	v1GrayReviewMaxBlocksMinimum  = uint64(1_000)
	v1GrayReviewMaxBlocksMaximum  = uint64(5_184_000)
	v1GrayWatchBlocksMaximum      = uint64(31_536_000)
	v1GrayWatchMaxBatchesMinimum  = uint32(10)
	v1GrayWatchMaxBatchesMaximum  = uint32(100_000)
	v1EscalationOrdersMaximum     = uint32(200)
	v1PhaseBlocksMaximum          = uint64(5_184_000)
	v1SporadicThresholdMinimum    = uint32(2)
	v1SporadicThresholdMaximum    = uint32(10)
	v1YearBlocks                  = uint64(31_536_000)
	v1ProbeRootCadenceMaximum     = uint64(5)
	v1ProbeRootTTLMaximum         = uint64(172_800)
	v1ProbeRefusalThresholdMin    = uint32(2)
	v1ProbeRefusalThresholdMax    = uint32(20)
	v1C2PruneMinimum              = uint32(8)
	v1C2PruneMaximum              = uint32(1_024)
	v1AnchorTimeoutFreeCountMax   = uint32(10)
	v1AnchorBrakeMultipleMinimum  = uint32(1_000)
	v1AnchorBrakeBaselineMinimum  = uint32(1)
	V1CheatReviewReasonMaxBytes   = 512
	V1MaxPendingCheatEffectsPerTx = 64
	V1MaxMaterialItemsPerTx       = 256
	V1MaxProbeMerkleProofDepth    = 32
	// V1MaxPendingEffectsPerBlock bounds the pending effects EndBlock executes
	// per block.
	V1MaxPendingEffectsPerBlock = 64
	// V1C2DueItemsPerBlock bounds each of the C2 deadline queues per block.
	V1C2DueItemsPerBlock = 256
	// V1LateLedgerEntriesMax bounds the late periods and undelivered materials
	// kept per Worker; entries older than their windows are dropped first.
	V1LateLedgerEntriesMax = 64
	// V1HitEntriesMax bounds the sporadic hits and cheat history kept per
	// Worker.
	V1HitEntriesMax = 64
)

// withV1C2Recommended sets every C2 field to its Recommended value and
// calibrates the existing parameters the V1 protocol relies on. It is part of
// WithV1Recommended.
func (p TaskParamsV1) withV1C2Recommended() TaskParamsV1 {
	v := &p.Verification
	v.GrayWindowSize = RecommendedGrayWindowSize
	v.DefaultGrayRateHonestBps = RecommendedDefaultGrayRateHonestBps
	v.DefaultGrayWindowTriggerCount = RecommendedDefaultGrayWindowTriggerCount
	v.MaxGrayFalseTriggerPpm = RecommendedMaxGrayFalseTriggerPpm
	v.GrayProbeOrders = RecommendedGrayProbeOrders
	v.DefaultGrayProbeTriggerCount = RecommendedDefaultGrayProbeTriggerCount
	v.GrayReviewMaxBlocks = RecommendedGrayReviewMaxBlocks
	v.GrayWatchBlocks = RecommendedGrayWatchBlocks
	v.GrayWatchProbeRateBps = RecommendedGrayWatchProbeRateBps
	v.GrayWatchMaxBatches = RecommendedGrayWatchMaxBatches
	v.DefaultGrayWatchTriggerCount = RecommendedDefaultGrayWatchTriggerCount
	v.EscalationOrders = RecommendedEscalationOrders
	v.EscalationWindowBlocks = RecommendedEscalationWindowBlocks
	v.EscalationSupplementBlocks = RecommendedEscalationSupplementBlocks
	v.SporadicHitCheatThreshold = RecommendedSporadicHitCheatThreshold
	v.CheatRollingWindowBlocks = RecommendedCheatRollingWindowBlocks
	v.TransitionCheatSlashTier1Bps = RecommendedTransitionCheatSlashTier1Bps
	v.TransitionCheatSlashTier2Bps = RecommendedTransitionCheatSlashTier2Bps
	v.TransitionCheatSlashTier3Bps = RecommendedTransitionCheatSlashTier3Bps
	v.TransitionCheatJailTier1Blocks = RecommendedTransitionCheatJailTier1
	v.TransitionCheatJailTier2Blocks = RecommendedTransitionCheatJailTier2
	v.LateUnsubmittedSlashTier1Bps = RecommendedLateUnsubmittedSlashTier1Bps
	v.LateUnsubmittedWindowBlocks = RecommendedLateUnsubmittedWindowBlocks
	v.BatchPublicationWindowBlocks = RecommendedBatchPublicationWindowBlocks
	v.ProbeRootCadenceBlocks = RecommendedProbeRootCadenceBlocks
	v.ProbeRootTtlBlocks = RecommendedProbeRootTTLBlocks
	v.ProbeRefusalWindowBlocks = RecommendedProbeRefusalWindowBlocks
	v.ProbeRefusalThreshold = RecommendedProbeRefusalThreshold
	v.MaxAuditLifecycleBlocks = RecommendedMaxAuditLifecycleBlocks
	p.Cleanup.MaxProbeRootPrunePerBlock = RecommendedMaxProbeRootPrunePerBlock
	p.Cleanup.MaxWorkerBatchPrunePerBlock = RecommendedMaxWorkerBatchPrunePerBlock
	p.Cleanup.MaxV1FaultLedgerPrunePerBlock = RecommendedMaxV1FaultLedgerPrunePerBlock
	// §4.2 calibration of existing parameters.
	v.AnchorLateWindowBlocks = RecommendedV1AnchorLateWindowBlocks
	v.AnchorTimeoutFreeCount = RecommendedV1AnchorTimeoutFreeCount
	v.AnchorTimeoutRollingWindowBlocks = RecommendedV1AnchorTimeoutRollingWindowBlocks
	v.AnchorTimeoutSlashBps = RecommendedV1AnchorTimeoutSlashBps
	if v.AnchorBrakeMinCases == 0 {
		v.AnchorBrakeMinCases = RecommendedAnchorBrakeMinCases
		v.AnchorBrakeMultipleX1000 = RecommendedAnchorBrakeMultipleX1000
		v.AnchorBrakeBaselinePeriods = RecommendedAnchorBrakeBaselinePeriods
	}
	if p.Cleanup.TaskTerminalSummaryRetentionBlocks < RecommendedV1TaskTerminalSummaryRetentionBlock {
		p.Cleanup.TaskTerminalSummaryRetentionBlocks = RecommendedV1TaskTerminalSummaryRetentionBlock
	}
	return p
}

// v1C2FieldsUnset reports whether every C2 field holds its proto zero value.
func (p TaskParamsV1) v1C2FieldsUnset() bool {
	v := p.Verification
	return v.GrayWindowSize == 0 && v.DefaultGrayRateHonestBps == 0 && v.DefaultGrayWindowTriggerCount == 0 &&
		v.MaxGrayFalseTriggerPpm == 0 && v.GrayProbeOrders == 0 && v.DefaultGrayProbeTriggerCount == 0 &&
		v.GrayReviewMaxBlocks == 0 && v.GrayWatchBlocks == 0 && v.GrayWatchProbeRateBps == 0 &&
		v.GrayWatchMaxBatches == 0 && v.DefaultGrayWatchTriggerCount == 0 && v.EscalationOrders == 0 &&
		v.EscalationWindowBlocks == 0 && v.EscalationSupplementBlocks == 0 && v.SporadicHitCheatThreshold == 0 &&
		v.CheatRollingWindowBlocks == 0 && v.TransitionCheatSlashTier1Bps == 0 && v.TransitionCheatSlashTier2Bps == 0 &&
		v.TransitionCheatSlashTier3Bps == 0 && v.TransitionCheatJailTier1Blocks == 0 && v.TransitionCheatJailTier2Blocks == 0 &&
		v.LateUnsubmittedSlashTier1Bps == 0 && v.LateUnsubmittedWindowBlocks == 0 && v.BatchPublicationWindowBlocks == 0 &&
		v.ProbeRootCadenceBlocks == 0 && v.ProbeRootTtlBlocks == 0 && v.ProbeRefusalWindowBlocks == 0 &&
		v.ProbeRefusalThreshold == 0 && v.CheatReviewAuthority == "" && v.MaxAuditLifecycleBlocks == 0 &&
		p.Cleanup.MaxProbeRootPrunePerBlock == 0 && p.Cleanup.MaxWorkerBatchPrunePerBlock == 0 &&
		p.Cleanup.MaxV1FaultLedgerPrunePerBlock == 0
}

// V1GrayRates is the gray configuration in force for one model: the model's
// own values where it sets them, the global defaults otherwise.
type V1GrayRates struct {
	HonestBps          uint32
	WindowTriggerCount uint32
	ProbeTriggerCount  uint32
	WatchTriggerCount  uint32
}

// V1EffectiveGrayRates merges a model's overrides (zero = inherit) with the
// global defaults.
func (v VerificationParamsV1) V1EffectiveGrayRates(honestBps, window, probe, watch uint32) V1GrayRates {
	pick := func(model, global uint32) uint32 {
		if model != 0 {
			return model
		}
		return global
	}
	return V1GrayRates{
		HonestBps:          pick(honestBps, v.DefaultGrayRateHonestBps),
		WindowTriggerCount: pick(window, v.DefaultGrayWindowTriggerCount),
		ProbeTriggerCount:  pick(probe, v.DefaultGrayProbeTriggerCount),
		WatchTriggerCount:  pick(watch, v.DefaultGrayWatchTriggerCount),
	}
}

// ValidateV1GrayRates checks one gray configuration against the binomial
// false-trigger budgets (§3.3): the gray window at max_gray_false_trigger_ppm,
// the gray review at 1,000 ppm, and the whole 30-day gray watch at
// max_gray_false_trigger_ppm over gray_watch_max_batches batches.
func (v VerificationParamsV1) ValidateV1GrayRates(r V1GrayRates) error {
	return shared.ValidateV1GrayTriggers(v.GrayWindowSize, v.GrayProbeOrders, v.GrayWatchMaxBatches, v.MaxGrayFalseTriggerPpm,
		r.HonestBps, r.WindowTriggerCount, r.ProbeTriggerCount, r.WatchTriggerCount)
}

// v1GrayProbeOrdersFloor is the smallest gray_probe_orders the other
// parameters admit (CHAINFIX1): the fixed floor, and above both default
// trigger counts of the gray review and the gray watch, which must stay below
// gray_probe_orders (ValidateV1GrayTriggers). The fixed floor alone named 5
// while the Recommended watch trigger of 7 needs 8, so the range check and the
// trigger check disagreed; the floor is now the one the parameters can reach.
// A model's own trigger counts are checked against gray_probe_orders by the
// same rule when its audit configuration is set.
func (v VerificationParamsV1) v1GrayProbeOrdersFloor() uint32 {
	floor := uint64(v1GrayProbeOrdersMinimum)
	floor = max(floor, uint64(v.DefaultGrayProbeTriggerCount)+1, uint64(v.DefaultGrayWatchTriggerCount)+1)
	if floor > uint64(v1GrayProbeOrdersMaximum) {
		// No gray_probe_orders fits: report the range up to its maximum so
		// the check fails with the reachable interval empty.
		return v1GrayProbeOrdersMaximum + 1
	}
	return uint32(floor)
}

// validateV1C2Params checks the C2 fields and the existing parameters the V1
// protocol calibrates. Below schema version 3 every C2 field must be unset;
// the ranges apply once the switch is on.
func (p TaskParamsV1) validateV1C2Params() error {
	if p.SchemaVersion < TaskParamsSchemaVersionV3 {
		if !p.v1C2FieldsUnset() {
			return fmt.Errorf("V1 protocol parameters require schema_version %d", TaskParamsSchemaVersionV3)
		}
		return nil
	}
	v := p.Verification
	if v.CheatReviewAuthority != "" {
		if _, err := shared.CanonicalBech32Address("verification.cheat_review_authority", v.CheatReviewAuthority); err != nil {
			return err
		}
	}
	for _, item := range []struct {
		name  string
		value uint32
	}{
		{"verification.default_gray_rate_honest_bps", v.DefaultGrayRateHonestBps},
		{"verification.gray_watch_probe_rate_bps", v.GrayWatchProbeRateBps},
		{"verification.transition_cheat_slash_tier1_bps", v.TransitionCheatSlashTier1Bps},
		{"verification.transition_cheat_slash_tier2_bps", v.TransitionCheatSlashTier2Bps},
		{"verification.transition_cheat_slash_tier3_bps", v.TransitionCheatSlashTier3Bps},
		{"verification.late_unsubmitted_slash_tier1_bps", v.LateUnsubmittedSlashTier1Bps},
	} {
		if item.value > BasisPointsMaximum {
			return fmt.Errorf("%s must be <= %d", item.name, BasisPointsMaximum)
		}
	}
	if !v.V1ProtocolEnabled {
		return nil
	}
	inRange32 := func(name string, value, lo, hi uint32) error {
		if value < lo || value > hi {
			return fmt.Errorf("%s must be in [%d, %d]", name, lo, hi)
		}
		return nil
	}
	inRange64 := func(name string, value, lo, hi uint64) error {
		if value < lo || value > hi {
			return fmt.Errorf("%s must be in [%d, %d]", name, lo, hi)
		}
		return nil
	}
	period := v.BatchSettlementPeriodBlocks
	for _, check := range []error{
		inRange32("verification.gray_window_size", v.GrayWindowSize, v1GrayWindowSizeMinimum, v1GrayWindowSizeMaximum),
		inRange32("verification.max_gray_false_trigger_ppm", v.MaxGrayFalseTriggerPpm, 1, v1GrayFalseTriggerPpmMaximum),
		inRange32("verification.gray_probe_orders", v.GrayProbeOrders, v.v1GrayProbeOrdersFloor(), v1GrayProbeOrdersMaximum),
		inRange64("verification.gray_review_max_blocks", v.GrayReviewMaxBlocks, v1GrayReviewMaxBlocksMinimum, v1GrayReviewMaxBlocksMaximum),
		inRange64("verification.gray_watch_blocks", v.GrayWatchBlocks, v1GrayReviewMaxBlocksMinimum, v1GrayWatchBlocksMaximum),
		inRange32("verification.gray_watch_probe_rate_bps", v.GrayWatchProbeRateBps, 1, BasisPointsMaximum),
		inRange32("verification.gray_watch_max_batches", v.GrayWatchMaxBatches, v1GrayWatchMaxBatchesMinimum, v1GrayWatchMaxBatchesMaximum),
		inRange32("verification.escalation_orders", v.EscalationOrders, 1, v1EscalationOrdersMaximum),
		inRange64("verification.escalation_window_blocks", v.EscalationWindowBlocks, v1ShortWindowMinimum, v1PhaseBlocksMaximum),
		inRange64("verification.escalation_supplement_blocks", v.EscalationSupplementBlocks, v1ShortWindowMinimum, v1PhaseBlocksMaximum),
		inRange32("verification.sporadic_hit_cheat_threshold", v.SporadicHitCheatThreshold, v1SporadicThresholdMinimum, v1SporadicThresholdMaximum),
		inRange64("verification.cheat_rolling_window_blocks", v.CheatRollingWindowBlocks, period, v1YearBlocks),
		inRange32("verification.late_unsubmitted_slash_tier1_bps", v.LateUnsubmittedSlashTier1Bps, 1, BasisPointsMaximum),
		inRange64("verification.late_unsubmitted_window_blocks", v.LateUnsubmittedWindowBlocks, period, v1YearBlocks),
		inRange64("verification.batch_publication_window_blocks", v.BatchPublicationWindowBlocks, v1ShortWindowMinimum, v1PhaseBlocksMaximum),
		inRange64("verification.probe_root_cadence_blocks", v.ProbeRootCadenceBlocks, 1, v1ProbeRootCadenceMaximum),
		inRange64("verification.probe_root_ttl_blocks", v.ProbeRootTtlBlocks, 2*v.ProbeRootCadenceBlocks, v1ProbeRootTTLMaximum),
		inRange64("verification.probe_refusal_window_blocks", v.ProbeRefusalWindowBlocks, v1ShortWindowMinimum, v1PhaseBlocksMaximum),
		inRange32("verification.probe_refusal_threshold", v.ProbeRefusalThreshold, v1ProbeRefusalThresholdMin, v1ProbeRefusalThresholdMax),
		inRange32("cleanup.max_probe_root_prune_per_block", p.Cleanup.MaxProbeRootPrunePerBlock, v1C2PruneMinimum, v1C2PruneMaximum),
		inRange32("cleanup.max_worker_batch_prune_per_block", p.Cleanup.MaxWorkerBatchPrunePerBlock, v1C2PruneMinimum, v1C2PruneMaximum),
		inRange32("cleanup.max_v1_fault_ledger_prune_per_block", p.Cleanup.MaxV1FaultLedgerPrunePerBlock, v1C2PruneMinimum, v1C2PruneMaximum),
		// §4.2: existing parameters the V1 protocol relies on.
		inRange32("verification.anchor_timeout_free_count", v.AnchorTimeoutFreeCount, 1, v1AnchorTimeoutFreeCountMax),
		inRange32("verification.anchor_timeout_slash_bps", v.AnchorTimeoutSlashBps, 1, BasisPointsMaximum),
		inRange32("verification.anchor_brake_min_cases", v.AnchorBrakeMinCases, 1, ^uint32(0)),
		inRange32("verification.anchor_brake_multiple_x1000", v.AnchorBrakeMultipleX1000, v1AnchorBrakeMultipleMinimum, ^uint32(0)),
		inRange32("verification.anchor_brake_baseline_periods", v.AnchorBrakeBaselinePeriods, v1AnchorBrakeBaselineMinimum, MaxAnchorBrakeBaselinePeriods),
	} {
		if check != nil {
			return check
		}
	}
	// Transition ladder: 1 <= tier1 < tier2 < tier3 == 10000; the stops grow.
	if v.TransitionCheatSlashTier1Bps == 0 || v.TransitionCheatSlashTier1Bps >= v.TransitionCheatSlashTier2Bps ||
		v.TransitionCheatSlashTier2Bps >= v.TransitionCheatSlashTier3Bps || v.TransitionCheatSlashTier3Bps != BasisPointsMaximum {
		return fmt.Errorf("verification.transition_cheat_slash_tier*_bps must satisfy 1 <= tier1 < tier2 < tier3 == %d", BasisPointsMaximum)
	}
	if v.TransitionCheatJailTier1Blocks < v1ShortWindowMinimum || v.TransitionCheatJailTier1Blocks > v.TransitionCheatJailTier2Blocks ||
		v.TransitionCheatJailTier2Blocks > v1YearBlocks {
		return fmt.Errorf("verification.transition_cheat_jail_tier*_blocks must satisfy %d <= tier1 <= tier2 <= %d", v1ShortWindowMinimum, v1YearBlocks)
	}
	if v.AnchorLateWindowBlocks == 0 {
		return fmt.Errorf("verification.v1_protocol_enabled requires verification.anchor_late_window_blocks > 0")
	}
	if v.AnchorTimeoutRollingWindowBlocks < period {
		return fmt.Errorf("verification.anchor_timeout_rolling_window_blocks must be at least verification.batch_settlement_period_blocks")
	}
	// The life cap must cover the worst audit path (§6.1 第 3、4 条):
	// upload + re-upload + 2 verify + reference + outage cap + late window
	// (192,825 at the Recommended values).
	// C3: the windows are VerificationParamsV1 88-93 (ValidateV1C3Lifecycle
	// checks the same sum).
	floor, overflow := shared.CheckedSumUint64(v.UploadWindowBlocks, v.ReuploadWindowBlocks, v.VerifyWindowBlocks, v.VerifyWindowBlocks,
		v.ReferenceWindowBlocks, v.OutageExtensionMaxBlocks, v.AnchorLateWindowBlocks)
	if overflow || v.MaxAuditLifecycleBlocks < floor {
		return fmt.Errorf("verification.max_audit_lifecycle_blocks must cover the worst audit path of %d blocks", floor)
	}
	if v.MaxAuditLifecycleBlocks >= p.Cleanup.TaskTerminalSummaryRetentionBlocks {
		return fmt.Errorf("verification.max_audit_lifecycle_blocks must be below cleanup.task_terminal_summary_retention_blocks")
	}
	return v.ValidateV1GrayRates(v.V1EffectiveGrayRates(0, 0, 0, 0))
}

// v1C2VerificationCanonicalFields frames VerificationParamsV1 fields 58-85.
func v1C2VerificationCanonicalFields(v VerificationParamsV1) []shared.CanonicalFieldV1 {
	return shared.RawCanonicalFieldsV1(
		shared.Uint32BE(v.GrayWindowSize),
		shared.Uint32BE(v.DefaultGrayRateHonestBps),
		shared.Uint32BE(v.DefaultGrayWindowTriggerCount),
		shared.Uint32BE(v.MaxGrayFalseTriggerPpm),
		shared.Uint32BE(v.GrayProbeOrders),
		shared.Uint32BE(v.DefaultGrayProbeTriggerCount),
		shared.Uint64BE(v.GrayReviewMaxBlocks),
		shared.Uint64BE(v.GrayWatchBlocks),
		shared.Uint32BE(v.GrayWatchProbeRateBps),
		shared.Uint32BE(v.GrayWatchMaxBatches),
		shared.Uint32BE(v.DefaultGrayWatchTriggerCount),
		shared.Uint32BE(v.EscalationOrders),
		shared.Uint64BE(v.EscalationWindowBlocks),
		shared.Uint64BE(v.EscalationSupplementBlocks),
		shared.Uint32BE(v.SporadicHitCheatThreshold),
		shared.Uint64BE(v.CheatRollingWindowBlocks),
		shared.Uint32BE(v.TransitionCheatSlashTier1Bps),
		shared.Uint32BE(v.TransitionCheatSlashTier2Bps),
		shared.Uint32BE(v.TransitionCheatSlashTier3Bps),
		shared.Uint64BE(v.TransitionCheatJailTier1Blocks),
		shared.Uint64BE(v.TransitionCheatJailTier2Blocks),
		shared.Uint32BE(v.LateUnsubmittedSlashTier1Bps),
		shared.Uint64BE(v.LateUnsubmittedWindowBlocks),
		shared.Uint64BE(v.BatchPublicationWindowBlocks),
		shared.Uint64BE(v.ProbeRootCadenceBlocks),
		shared.Uint64BE(v.ProbeRootTtlBlocks),
		shared.Uint64BE(v.ProbeRefusalWindowBlocks),
		shared.Uint32BE(v.ProbeRefusalThreshold),
	)
}

// v1C2VerificationTailCanonicalFields frames VerificationParamsV1 fields 170
// and 171, after field 152.
func v1C2VerificationTailCanonicalFields(v VerificationParamsV1) []shared.CanonicalFieldV1 {
	return shared.RawCanonicalFieldsV1(
		[]byte(v.CheatReviewAuthority),
		shared.Uint64BE(v.MaxAuditLifecycleBlocks),
	)
}

// v1C2CleanupCanonicalFields frames TaskCleanupParamsV1 fields 9-11.
func v1C2CleanupCanonicalFields(p TaskCleanupParamsV1) []shared.CanonicalFieldV1 {
	return shared.RawCanonicalFieldsV1(
		shared.Uint32BE(p.MaxProbeRootPrunePerBlock),
		shared.Uint32BE(p.MaxWorkerBatchPrunePerBlock),
		shared.Uint32BE(p.MaxV1FaultLedgerPrunePerBlock),
	)
}
