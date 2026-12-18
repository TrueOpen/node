package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C1: audit draw and tiered audit rate.
//
// None of the values below is a Default*: DefaultTaskParams keeps every V1
// field at zero and stays a schema version 1 body, so its commitment is
// unchanged. The Recommended* values are what a genesis file or a governance
// proposal writes into a schema version 3 body.

// TaskParamsSchemaVersionV3 additionally frames the V1 protocol fields of
// VerificationParamsV1 (44-57, 126, 127, 150-152), TaskCleanupParamsV1 (8, 12) and
// BatchParamsV1 (5, 6) in TRUEOPEN_TASK_PARAMS_V1.
const TaskParamsSchemaVersionV3 = uint32(3)

// Recommended V1 protocol values at 0.5 s blocks.
const (
	RecommendedMaxVRFWaitBlocks                   = uint64(300)
	RecommendedMinDistinctVRFProposers            = uint32(2)
	RecommendedSlowReceiptCheckWindowBlocks       = uint64(20)
	RecommendedMaxUnattestedSlowReceiptsPerPeriod = uint32(16)
	RecommendedMaxDrawsPerBlock                   = uint32(2048)
	RecommendedTier2AuditRateBps                  = uint32(2500)
	RecommendedTier3AuditRateBps                  = uint32(500)
	RecommendedDefaultFloorTierAmount             = uint64(100_000_000)
	RecommendedAuditPoolNetworkFeeShareBps        = uint32(2000)
	RecommendedAuditPoolTargetReserve             = uint64(5_000_000_000)
	RecommendedAuditPoolAutoTopupMaxPerBlock      = uint64(500_000_000)
	RecommendedBuilderSilentOutageThresholdBlocks = uint64(40)
	RecommendedOutageExtensionMaxBlocks           = uint64(14_400)
	RecommendedAudioDurationHeaderToleranceBps    = uint32(200)
	RecommendedBuilderHeartbeatIntervalBlocks     = uint64(15)
	RecommendedBillingAttestMaxHoldBlocks         = uint64(172_800)
	RecommendedAuditPoolTreasuryMinReserve        = uint64(10_000_000_000)
	RecommendedMaxBatchReceiptItems               = uint32(128)
	RecommendedMaxBatchReceiptBytes               = uint64(1_048_576)
	RecommendedMaxFenwickPruneNodesPerBlock       = uint32(512)
	RecommendedMaxArrearsPayoutsPerBlock          = uint32(64)
	RecommendedV1BatchSettlementPeriodBlocks      = uint64(172_800)
	V1OutageRetroactiveMaxBlocks                  = uint64(300)
	V1OutageBitmapWords                           = 5
	V1FenwickLevels                               = 24
	V1FenwickCapacity                             = uint32(1) << V1FenwickLevels
	V1MaxInfraOutageReasonBytes                   = 256
	v1MaxVRFWaitBlocksMinimum                     = uint64(10)
	v1MaxVRFWaitBlocksMaximum                     = uint64(10_000)
	v1SlowReceiptCheckWindowMinimum               = uint64(4)
	v1SlowReceiptCheckWindowMaximum               = uint64(200)
	v1MaxUnattestedSlowReceiptsMaximum            = uint32(1_000)
	v1MaxDrawsPerBlockMinimum                     = uint32(16)
	v1MaxDrawsPerBlockMaximum                     = uint32(10_000)
	v1OutageExtensionMinimum                      = uint64(100)
	v1OutageExtensionMaximum                      = uint64(1_000_000)
	v1AudioDurationToleranceMinBps                = uint32(10)
	v1AudioDurationToleranceMaxBps                = uint32(2_000)
	v1SpeechMaxBillingDurationMinimumMs           = uint64(1_000)
	v1SpeechMaxBillingDurationMaximumMs           = uint64(86_400_000)
	v1HeartbeatIntervalMinimum                    = uint64(5)
	v1HeartbeatIntervalMaximum                    = uint64(200)
	v1BillingHoldMinimum                          = uint64(1_000)
	v1BillingHoldMaximum                          = uint64(1_209_600)
	v1MaxBatchReceiptItemsMaximum                 = uint32(10_000)
	v1MaxBatchReceiptBytesMinimum                 = uint64(4_096)
	v1MaxBatchReceiptBytesMaximum                 = uint64(4_194_304)
	v1MaxFenwickPruneMinimum                      = uint32(32)
	v1MaxFenwickPruneMaximum                      = uint32(10_000)
	v1MaxArrearsPayoutsMinimum                    = uint32(8)
	v1MaxArrearsPayoutsMaximum                    = uint32(1_024)
	v1SilentOutageThresholdMaximum                = uint64(100_000)
	// V1QueueFailureQuarantineThreshold is the number of blocks an item of a
	// V1 block queue may fail in before it is moved to quarantine.
	V1QueueFailureQuarantineThreshold = uint32(16)
	V1DueItemsPerBlock                = 512
	// V1QuarantineItemsPerBlock bounds the quarantine step: items sent back
	// to their queue or closed at the end of their lifecycle, per block. A
	// close is a full settlement, so the bound is kept well below the queues'.
	V1QuarantineItemsPerBlock = uint32(64)
	// V1QuarantineBackoffBaseBlocks is the wait of an item's first quarantine
	// before it is sent back to its queue; every further quarantine waits
	// twice as long, up to V1QuarantineBackoffMaxBlocks (about a day).
	V1QuarantineBackoffBaseBlocks = uint64(256)
	V1QuarantineBackoffMaxBlocks  = uint64(172_800)
	// V1QuarantineLifecycleBlocks is the fallback of the quarantine
	// lifecycle for a parameter body without max_audit_lifecycle_blocks (C2);
	// a V1 body always sets it, and the parameter is what applies.
	V1QuarantineLifecycleBlocks = uint64(195_000)
)

// V1 protocol, C6: the bound of a speech receipt's duration (tag 127). A V1
// SPEECH_GENERATION or SPEECH_TRANSCRIPTION receipt states the audio duration
// in milliseconds in generated_token_count; RecommendedSpeechMaxBillingDurationMs
// (one hour) is the value WithV1Recommended writes.
const RecommendedSpeechMaxBillingDurationMs = uint64(3_600_000)

// V1QuarantineBackoff is the wait of an item's count-th quarantine.
func V1QuarantineBackoff(count uint32) uint64 {
	if count <= 1 {
		return V1QuarantineBackoffBaseBlocks
	}
	wait := V1QuarantineBackoffBaseBlocks
	for i := uint32(1); i < count && wait < V1QuarantineBackoffMaxBlocks; i++ {
		wait *= 2
	}
	return min(wait, V1QuarantineBackoffMaxBlocks)
}

// WithV1Recommended returns the body with every C1 field at its Recommended
// value, the V1 protocol switched on and the schema version raised to 3. It
// changes nothing else; in particular it does not touch a Default* constant.
// distinctProposers is 2, or 1 on a chain with a single bonded validator.
func (p TaskParamsV1) WithV1Recommended(distinctProposers uint32) TaskParamsV1 {
	if p.SchemaVersion < TaskParamsSchemaVersionV2 {
		// A schema version 1 body has no isolated-session group; from version 2
		// on the group is framed, so it takes its (disabled) default.
		p.IsolatedSession = DefaultIsolatedSessionParamsV1()
	}
	if p.SchemaVersion < TaskParamsSchemaVersionV3 {
		p.SchemaVersion = TaskParamsSchemaVersionV3
	}
	v := &p.Verification
	v.V1ProtocolEnabled = true
	v.MaxVrfWaitBlocks = RecommendedMaxVRFWaitBlocks
	v.MinDistinctVrfProposers = distinctProposers
	v.SlowReceiptCheckWindowBlocks = RecommendedSlowReceiptCheckWindowBlocks
	v.MaxUnattestedSlowReceiptsPerPeriod = RecommendedMaxUnattestedSlowReceiptsPerPeriod
	v.MaxDrawsPerBlock = RecommendedMaxDrawsPerBlock
	v.Tier2AuditRateBps = RecommendedTier2AuditRateBps
	v.Tier3AuditRateBps = RecommendedTier3AuditRateBps
	v.DefaultFloorTierAmount = v1AmountPtr(RecommendedDefaultFloorTierAmount)
	v.AuditPoolNetworkFeeShareBps = RecommendedAuditPoolNetworkFeeShareBps
	v.AuditPoolTargetReserve = v1AmountPtr(RecommendedAuditPoolTargetReserve)
	v.AuditPoolAutoTopupMaxPerBlock = v1AmountPtr(RecommendedAuditPoolAutoTopupMaxPerBlock)
	v.BuilderSilentOutageThresholdBlocks = RecommendedBuilderSilentOutageThresholdBlocks
	v.OutageExtensionMaxBlocks = RecommendedOutageExtensionMaxBlocks
	v.AudioDurationHeaderToleranceBps = RecommendedAudioDurationHeaderToleranceBps
	v.SpeechMaxBillingDurationMs = RecommendedSpeechMaxBillingDurationMs
	v.BuilderHeartbeatIntervalBlocks = RecommendedBuilderHeartbeatIntervalBlocks
	v.BillingAttestMaxHoldBlocks = RecommendedBillingAttestMaxHoldBlocks
	v.AuditPoolTreasuryMinReserve = v1AmountPtr(RecommendedAuditPoolTreasuryMinReserve)
	if v.BatchSettlementPeriodBlocks == 0 {
		v.BatchSettlementPeriodBlocks = RecommendedV1BatchSettlementPeriodBlocks
	}
	p.Batch.MaxBatchReceiptItems = RecommendedMaxBatchReceiptItems
	p.Batch.MaxBatchReceiptBytes = RecommendedMaxBatchReceiptBytes
	p.Cleanup.MaxFenwickPruneNodesPerBlock = RecommendedMaxFenwickPruneNodesPerBlock
	p.Cleanup.MaxArrearsPayoutsPerBlock = RecommendedMaxArrearsPayoutsPerBlock
	return p.withV1C2Recommended().withV1C3Recommended().withV1C4Recommended()
}

func v1AmountPtr(value uint64) *shared.Amount {
	amount := shared.NewAmount(value)
	return &amount
}

// V1Amount reads a V1 amount parameter. An unset one, which only a body with
// the V1 protocol off can carry, reads as zero.
func V1Amount(amount *shared.Amount) shared.Amount {
	if amount == nil {
		return shared.NewAmount(0)
	}
	return *amount
}

// v1FieldsUnset reports whether every C1 field holds its proto zero value.
func (p TaskParamsV1) v1FieldsUnset() bool {
	v := p.Verification
	return !v.V1ProtocolEnabled && v.MaxVrfWaitBlocks == 0 && v.MinDistinctVrfProposers == 0 &&
		v.SlowReceiptCheckWindowBlocks == 0 && v.MaxUnattestedSlowReceiptsPerPeriod == 0 && v.MaxDrawsPerBlock == 0 &&
		v.Tier2AuditRateBps == 0 && v.Tier3AuditRateBps == 0 && v.DefaultFloorTierAmount == nil &&
		v.AuditPoolNetworkFeeShareBps == 0 && v.AuditPoolTargetReserve == nil &&
		v.AuditPoolAutoTopupMaxPerBlock == nil && v.BuilderSilentOutageThresholdBlocks == 0 &&
		v.OutageExtensionMaxBlocks == 0 && v.AudioDurationHeaderToleranceBps == 0 && v.SpeechMaxBillingDurationMs == 0 &&
		v.BuilderHeartbeatIntervalBlocks == 0 && v.BillingAttestMaxHoldBlocks == 0 &&
		v.AuditPoolTreasuryMinReserve == nil &&
		p.Batch.MaxBatchReceiptItems == 0 && p.Batch.MaxBatchReceiptBytes == 0 &&
		p.Cleanup.MaxFenwickPruneNodesPerBlock == 0 && p.Cleanup.MaxArrearsPayoutsPerBlock == 0
}

// validateV1Params checks the C1 fields. A body below schema version 3 cannot
// frame them, so it must leave all of them unset; a schema version 3 body must
// carry canonical amounts, and every range applies once the switch is on.
func (p TaskParamsV1) validateV1Params() error {
	if err := p.validateV1C1Params(); err != nil {
		return err
	}
	if err := p.validateV1C2Params(); err != nil {
		return err
	}
	if err := p.validateV1C3Params(); err != nil {
		return err
	}
	return p.validateV1C4Params()
}

// validateV1C1Params checks the C1 fields.
func (p TaskParamsV1) validateV1C1Params() error {
	if p.SchemaVersion < TaskParamsSchemaVersionV3 {
		if !p.v1FieldsUnset() {
			return fmt.Errorf("V1 protocol parameters require schema_version %d", TaskParamsSchemaVersionV3)
		}
		return nil
	}
	v := p.Verification
	for _, item := range []struct {
		name   string
		amount *shared.Amount
	}{
		{"verification.default_floor_tier_amount", v.DefaultFloorTierAmount},
		{"verification.audit_pool_target_reserve", v.AuditPoolTargetReserve},
		{"verification.audit_pool_auto_topup_max_per_block", v.AuditPoolAutoTopupMaxPerBlock},
		{"verification.audit_pool_treasury_min_reserve", v.AuditPoolTreasuryMinReserve},
	} {
		// A schema version 3 body frames the four amounts, so it states each
		// of them, zero included.
		if item.amount == nil {
			return fmt.Errorf("%s is required at schema_version %d", item.name, TaskParamsSchemaVersionV3)
		}
		if _, err := shared.ParseAmount(*item.amount); err != nil {
			return fmt.Errorf("%s: %w", item.name, err)
		}
	}
	for _, item := range []struct {
		name  string
		value uint32
	}{
		{"verification.tier2_audit_rate_bps", v.Tier2AuditRateBps},
		{"verification.tier3_audit_rate_bps", v.Tier3AuditRateBps},
		{"verification.audit_pool_network_fee_share_bps", v.AuditPoolNetworkFeeShareBps},
		{"verification.audio_duration_header_tolerance_bps", v.AudioDurationHeaderToleranceBps},
	} {
		if item.value > BasisPointsMaximum {
			return fmt.Errorf("%s must be <= %d", item.name, BasisPointsMaximum)
		}
	}
	if !v.V1ProtocolEnabled {
		return nil
	}
	if v.BatchSettlementPeriodBlocks == 0 {
		return fmt.Errorf("verification.v1_protocol_enabled requires verification.batch_settlement_period_blocks > 0")
	}
	if p.Fee.FeeRuleVersion != TaskFeeRuleVersionV3 && p.Fee.FeeRuleVersion != TaskFeeRuleVersionV4 {
		return fmt.Errorf("verification.v1_protocol_enabled requires fee.fee_rule_version %d or %d", TaskFeeRuleVersionV3, TaskFeeRuleVersionV4)
	}
	if v.MaxVrfWaitBlocks < v1MaxVRFWaitBlocksMinimum || v.MaxVrfWaitBlocks > v1MaxVRFWaitBlocksMaximum {
		return fmt.Errorf("verification.max_vrf_wait_blocks must be in [%d, %d]", v1MaxVRFWaitBlocksMinimum, v1MaxVRFWaitBlocksMaximum)
	}
	if v.MinDistinctVrfProposers != 1 && v.MinDistinctVrfProposers != 2 {
		return fmt.Errorf("verification.min_distinct_vrf_proposers must be 1 or 2")
	}
	if v.SlowReceiptCheckWindowBlocks < v1SlowReceiptCheckWindowMinimum || v.SlowReceiptCheckWindowBlocks > v1SlowReceiptCheckWindowMaximum {
		return fmt.Errorf("verification.slow_receipt_check_window_blocks must be in [%d, %d]", v1SlowReceiptCheckWindowMinimum, v1SlowReceiptCheckWindowMaximum)
	}
	if v.MaxUnattestedSlowReceiptsPerPeriod == 0 || v.MaxUnattestedSlowReceiptsPerPeriod > v1MaxUnattestedSlowReceiptsMaximum {
		return fmt.Errorf("verification.max_unattested_slow_receipts_per_period must be in [1, %d]", v1MaxUnattestedSlowReceiptsMaximum)
	}
	if v.MaxDrawsPerBlock < v1MaxDrawsPerBlockMinimum || v.MaxDrawsPerBlock > v1MaxDrawsPerBlockMaximum {
		return fmt.Errorf("verification.max_draws_per_block must be in [%d, %d]", v1MaxDrawsPerBlockMinimum, v1MaxDrawsPerBlockMaximum)
	}
	if v.Tier3AuditRateBps == 0 {
		return fmt.Errorf("verification.tier3_audit_rate_bps must be in [1, %d]", BasisPointsMaximum)
	}
	if v.Tier2AuditRateBps < v.Tier3AuditRateBps {
		return fmt.Errorf("verification.tier2_audit_rate_bps must be at least verification.tier3_audit_rate_bps")
	}
	for _, item := range []struct {
		name   string
		amount *shared.Amount
	}{
		{"verification.default_floor_tier_amount", v.DefaultFloorTierAmount},
		{"verification.audit_pool_target_reserve", v.AuditPoolTargetReserve},
		{"verification.audit_pool_auto_topup_max_per_block", v.AuditPoolAutoTopupMaxPerBlock},
	} {
		if value, _ := shared.ParseAmount(*item.amount); value == 0 {
			return fmt.Errorf("%s must be greater than 0", item.name)
		}
	}
	if v.BuilderHeartbeatIntervalBlocks < v1HeartbeatIntervalMinimum || v.BuilderHeartbeatIntervalBlocks > v1HeartbeatIntervalMaximum {
		return fmt.Errorf("verification.builder_heartbeat_interval_blocks must be in [%d, %d]", v1HeartbeatIntervalMinimum, v1HeartbeatIntervalMaximum)
	}
	// The silence threshold must outlast two missed heartbeats, or a quiet
	// network would pause the outage clock by itself.
	if v.BuilderSilentOutageThresholdBlocks <= 2*v.BuilderHeartbeatIntervalBlocks ||
		v.BuilderSilentOutageThresholdBlocks > v1SilentOutageThresholdMaximum {
		return fmt.Errorf("verification.builder_silent_outage_threshold_blocks must be greater than twice verification.builder_heartbeat_interval_blocks and at most %d",
			v1SilentOutageThresholdMaximum)
	}
	if v.OutageExtensionMaxBlocks < v1OutageExtensionMinimum || v.OutageExtensionMaxBlocks > v1OutageExtensionMaximum {
		return fmt.Errorf("verification.outage_extension_max_blocks must be in [%d, %d]", v1OutageExtensionMinimum, v1OutageExtensionMaximum)
	}
	if v.AudioDurationHeaderToleranceBps < v1AudioDurationToleranceMinBps || v.AudioDurationHeaderToleranceBps > v1AudioDurationToleranceMaxBps {
		return fmt.Errorf("verification.audio_duration_header_tolerance_bps must be in [%d, %d]",
			v1AudioDurationToleranceMinBps, v1AudioDurationToleranceMaxBps)
	}
	if v.SpeechMaxBillingDurationMs < v1SpeechMaxBillingDurationMinimumMs || v.SpeechMaxBillingDurationMs > v1SpeechMaxBillingDurationMaximumMs {
		return fmt.Errorf("verification.speech_max_billing_duration_ms must be in [%d, %d]",
			v1SpeechMaxBillingDurationMinimumMs, v1SpeechMaxBillingDurationMaximumMs)
	}
	if v.BillingAttestMaxHoldBlocks < v1BillingHoldMinimum || v.BillingAttestMaxHoldBlocks > v1BillingHoldMaximum {
		return fmt.Errorf("verification.billing_attest_max_hold_blocks must be in [%d, %d]", v1BillingHoldMinimum, v1BillingHoldMaximum)
	}
	if p.Batch.MaxBatchReceiptItems == 0 || p.Batch.MaxBatchReceiptItems > v1MaxBatchReceiptItemsMaximum {
		return fmt.Errorf("batch.max_batch_receipt_items must be in [1, %d]", v1MaxBatchReceiptItemsMaximum)
	}
	if p.Batch.MaxBatchReceiptBytes < v1MaxBatchReceiptBytesMinimum || p.Batch.MaxBatchReceiptBytes > v1MaxBatchReceiptBytesMaximum {
		return fmt.Errorf("batch.max_batch_receipt_bytes must be in [%d, %d]", v1MaxBatchReceiptBytesMinimum, v1MaxBatchReceiptBytesMaximum)
	}
	if p.Cleanup.MaxFenwickPruneNodesPerBlock < v1MaxFenwickPruneMinimum || p.Cleanup.MaxFenwickPruneNodesPerBlock > v1MaxFenwickPruneMaximum {
		return fmt.Errorf("cleanup.max_fenwick_prune_nodes_per_block must be in [%d, %d]", v1MaxFenwickPruneMinimum, v1MaxFenwickPruneMaximum)
	}
	if p.Cleanup.MaxArrearsPayoutsPerBlock < v1MaxArrearsPayoutsMinimum || p.Cleanup.MaxArrearsPayoutsPerBlock > v1MaxArrearsPayoutsMaximum {
		return fmt.Errorf("cleanup.max_arrears_payouts_per_block must be in [%d, %d]", v1MaxArrearsPayoutsMinimum, v1MaxArrearsPayoutsMaximum)
	}
	return nil
}

// V1CrossModuleFacts are the Hub and staking facts the V1 switch is checked
// against, in both directions: when the Task parameters change and when the
// Hub parameters change.
type V1CrossModuleFacts struct {
	StakelessAdmission    bool
	BeaconRetentionBlocks uint64
	VrfRequiredFromHeight uint64
	BondedValidators      uint32
	CurrentHeight         uint64
}

// ValidateV1CrossModule enforces the rules of the V1 switch that involve
// another module. It is a no-op while the switch is off.
func (p TaskParamsV1) ValidateV1CrossModule(facts V1CrossModuleFacts) error {
	v := p.Verification
	if !v.V1ProtocolEnabled {
		return nil
	}
	// Every V1 penalty is a share of the Worker's bond, so admission without a
	// bond is closed while the V1 protocol is on.
	if facts.StakelessAdmission {
		return fmt.Errorf("verification.v1_protocol_enabled requires Hub dispatch_weight.stakeless_admission to be false")
	}
	wait, overflow := shared.CheckedHeightAddV1(v.MaxVrfWaitBlocks, 2)
	if overflow || facts.BeaconRetentionBlocks <= wait {
		return fmt.Errorf("Hub beacon.beacon_retention_blocks must exceed verification.max_vrf_wait_blocks + 2")
	}
	// The draw reads proposer VRF beacons: they must already be required.
	if facts.VrfRequiredFromHeight == 0 || facts.VrfRequiredFromHeight > facts.CurrentHeight+1 {
		return fmt.Errorf("verification.v1_protocol_enabled requires Hub beacon.vrf_required_from_height to be in force")
	}
	if facts.BondedValidators >= 2 && v.MinDistinctVrfProposers != 2 {
		return fmt.Errorf("verification.min_distinct_vrf_proposers must be 2 when two or more validators are bonded")
	}
	return nil
}

// v1VerificationCanonicalFields frames VerificationParamsV1 fields 44-57, 58-85
// (C2), 126 and 127 (C6) and 150-152 in field-number order. Fields the later V1 tasks add between 57
// and 150 are inserted here, in field-number order, by those tasks.
func v1VerificationCanonicalFields(v VerificationParamsV1) []shared.CanonicalFieldV1 {
	fields := shared.RawCanonicalFieldsV1(
		shared.BoolByte(v.V1ProtocolEnabled),
		shared.Uint64BE(v.MaxVrfWaitBlocks),
		shared.Uint32BE(v.MinDistinctVrfProposers),
		shared.Uint64BE(v.SlowReceiptCheckWindowBlocks),
		shared.Uint32BE(v.MaxUnattestedSlowReceiptsPerPeriod),
		shared.Uint32BE(v.MaxDrawsPerBlock),
		shared.Uint32BE(v.Tier2AuditRateBps),
		shared.Uint32BE(v.Tier3AuditRateBps),
	)
	fields = append(fields, canonicalTaskParamsAmountFields(V1Amount(v.DefaultFloorTierAmount))...)
	fields = append(fields, shared.RawCanonicalFieldV1(shared.Uint32BE(v.AuditPoolNetworkFeeShareBps)))
	fields = append(fields, canonicalTaskParamsAmountFields(V1Amount(v.AuditPoolTargetReserve), V1Amount(v.AuditPoolAutoTopupMaxPerBlock))...)
	fields = append(fields, shared.RawCanonicalFieldsV1(
		shared.Uint64BE(v.BuilderSilentOutageThresholdBlocks),
		shared.Uint64BE(v.OutageExtensionMaxBlocks),
	)...)
	// C2: fields 58-85, between 57 and 126.
	fields = append(fields, v1C2VerificationCanonicalFields(v)...)
	// C3: fields 86-105, after 85.
	fields = append(fields, v1C3VerificationCanonicalFields(v)...)
	// C4: fields 106 and 107, after C3's 86-105.
	fields = append(fields, v1C4VerificationCanonicalFields(v)...)
	fields = append(fields, shared.RawCanonicalFieldsV1(
		// C6: fields 126 and 127.
		shared.Uint32BE(v.AudioDurationHeaderToleranceBps),
		shared.Uint64BE(v.SpeechMaxBillingDurationMs),
		shared.Uint64BE(v.BuilderHeartbeatIntervalBlocks),
		shared.Uint64BE(v.BillingAttestMaxHoldBlocks),
	)...)
	fields = append(fields, canonicalTaskParamsAmountFields(V1Amount(v.AuditPoolTreasuryMinReserve))...)
	// C2: fields 170 and 171, after 152.
	fields = append(fields, v1C2VerificationTailCanonicalFields(v)...)
	// C3: fields 190-192, after 171.
	return append(fields, v1C3VerificationTailCanonicalFields(v)...)
}

func v1CleanupCanonicalFields(p TaskCleanupParamsV1) []shared.CanonicalFieldV1 {
	fields := shared.RawCanonicalFieldsV1(shared.Uint32BE(p.MaxFenwickPruneNodesPerBlock))
	// C2: fields 9-11, between 8 and 12.
	fields = append(fields, v1C2CleanupCanonicalFields(p)...)
	return append(fields, shared.RawCanonicalFieldV1(shared.Uint32BE(p.MaxArrearsPayoutsPerBlock)))
}

func v1BatchCanonicalFields(p BatchParamsV1) []shared.CanonicalFieldV1 {
	return shared.RawCanonicalFieldsV1(
		shared.Uint32BE(p.MaxBatchReceiptItems),
		shared.Uint64BE(p.MaxBatchReceiptBytes),
	)
}
