package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C3: the Verifier panel, the reference group and the Verifier
// faults. The Recommended* values are the C3 design's (§4); every Default*
// stays zero, so a chain that never enables the V1 protocol frames and
// validates exactly as before.
const (
	RecommendedMinIndependentVerifiersPure    = uint32(7)
	RecommendedBackupVerifierCount            = uint32(2)
	RecommendedUploadWindowBlocks             = uint64(225)
	RecommendedReuploadWindowBlocks           = uint64(150)
	RecommendedVerifyWindowBlocks             = uint64(2_400)
	RecommendedPrimaryCommitWindowBlocks      = uint64(1_200)
	RecommendedBackupCommitWindowBlocks       = uint64(900)
	RecommendedReferenceWindowBlocks          = uint64(450)
	RecommendedReferenceArbFeeBpsOfPanel      = uint32(3_333)
	RecommendedMaxVerifierInflightCap         = uint32(64)
	RecommendedMinRefBacklogPauseFloor        = uint32(32)
	RecommendedPausePropagationGraceBlocks    = uint64(2)
	RecommendedVerifierWrongVoteSlashTier1Bps = uint32(2_000)
	RecommendedVerifierWrongVoteWindowBlocks  = uint64(15_552_000)
	RecommendedVerifierWrongVoteSuspendBlocks = uint64(1_209_600)
	RecommendedVerifierMissFreePeriods        = uint32(2)
	RecommendedVerifierMissSlashBps           = uint32(500)
	RecommendedVerifierMissWindowBlocks       = uint64(5_184_000)
	RecommendedVerifierMissSuspendBlocks      = uint64(172_800)
	RecommendedVerifierConsecutiveMissEvict   = uint32(2)
	RecommendedMinAvailEntityShareBpsPure     = uint32(5_000)
	RecommendedDefaultVerifierMaxConcurrent   = uint32(8)
	RecommendedForceReferenceMajority         = true
	v1C3MinIndependentVerifiersPureMinimum    = uint32(7)
	v1C3MinIndependentVerifiersPureMaximum    = uint32(64)
	v1C3BackupVerifierCountMaximum            = uint32(2)
	v1C3UploadWindowMinimum                   = uint64(10)
	v1C3UploadWindowMaximum                   = uint64(100_000)
	v1C3VerifyWindowMinimum                   = uint64(30)
	v1C3VerifyWindowMaximum                   = uint64(200_000)
	v1C3CommitWindowMinimum                   = uint64(10)
	v1C3MaxVerifierInflightCapMaximum         = uint32(1_024)
	v1C3MinRefBacklogPauseFloorMinimum        = uint32(2)
	v1C3MinRefBacklogPauseFloorMaximum        = uint32(10_000)
	v1C3PausePropagationGraceMaximum          = uint64(20)
	v1C3WrongVoteSuspendMinimum               = uint64(100)
	v1C3MissFreePeriodsMaximum                = uint32(10)
	v1C3MissSuspendMaximum                    = uint64(5_184_000)
	v1C3ConsecutiveMissEvictMaximum           = uint32(10)
	v1C3MinAvailEntityShareBpsMinimum         = uint32(1_000)
	v1C3YearBlocks                            = uint64(31_536_000)
	v1C3PrimaryCommitToVerifyMargin           = uint64(20)
	v1C3BackupCommitToVerifyMargin            = uint64(10)
	V1PanelPrimarySeats                       = 3
	V1PanelMaxStepSlots                       = 4
	V1PanelAssignPerBlock                     = 32
	// V1RevealMarginBlocks is the least time to reveal in once the reveals
	// open; a substitute's commit deadline keeps it before the verify
	// deadline (H4). V1BackupMinCommitBlocks is a substitute's least commit
	// window.
	V1RevealMarginBlocks    = v1C3PrimaryCommitToVerifyMargin
	V1BackupMinCommitBlocks = v1C3CommitWindowMinimum
	// V1PoolSnapshotIntervalBlocks: a dispatch record of a (model,
	// environment class) whose latest pool snapshot is at least this old
	// takes a new one (H2).
	V1PoolSnapshotIntervalBlocks = uint64(64)
	// V1PoolSnapshotLagBlocks bounds, beyond max_vrf_wait_blocks + 2, how long
	// after its anchor a task's panel may still be drawn from a superseded
	// snapshot; older superseded snapshots are pruned (the task then goes to
	// the reference group alone).
	V1PoolSnapshotLagBlocks = uint64(256)
	// V1VerifierPenaltyMaxAttempts is how many executions of a pending
	// Verifier penalty may fail before it is held for governance (L1).
	V1VerifierPenaltyMaxAttempts                = uint32(16)
	V1PanelDueItemsPerBlock                     = 256
	V1VerifierPenaltiesPerBlock                 = 64
	V1MaxReferenceVerifiers                     = 64
	V1MaxVerifiersPerEnvClass                   = 128
	V1MaxEnvClassIDBytes                        = 64
	V1MaxReferenceModels                        = 64
	V1MaxReferenceEnvClasses                    = 16
	V1MaxExemptValidatorsPerTx                  = 64
	V1VerifierLedgerEntriesMax                  = 64
	V1BacklogPauseReasonReference               = uint32(1)
	V1BacklogPauseReasonUncovered               = uint32(2)
	v1C3RecommendedResultRevealMissingSlashBps  = RecommendedVerifierWrongVoteSlashTier1Bps
	v1C3ReferenceArbFeeBpsMinimum               = uint32(1)
	v1C3MaxVerifierInflightCapMinimum           = uint32(1)
	v1C3DefaultVerifierMaxConcurrentMinimum     = uint32(1)
	v1C3VerifierConsecutiveMissEvictMinimum     = uint32(1)
	v1C3VerifierMissFreePeriodsMinimum          = uint32(1)
	v1C3VerifierWrongVoteSlashTier1BpsMaximum   = BasisPointsMaximum - 1
	v1C3VerifierMissSuspendMinimum              = uint64(100)
	v1C3PausePropagationGraceMinimum            = uint64(1)
	v1C3ReferenceWindowMinimum                  = uint64(10)
	v1C3ReferenceWindowMaximum                  = uint64(100_000)
	v1C3ReuploadWindowMinimum                   = uint64(10)
	v1C3ReuploadWindowMaximum                   = uint64(100_000)
	v1C3MinAvailEntityShareBpsMaximum           = BasisPointsMaximum
	v1C3VerifierMissSlashBpsMinimum             = uint32(1)
	v1C3VerifierMissSlashBpsMaximum             = BasisPointsMaximum
	v1C3BackupVerifierCountMinimum              = uint32(1)
	v1C3MaxVerifierInflightCapForDefaultMaximum = uint32(1_024)
)

// withV1C3Recommended sets every C3 field to its Recommended value and
// calibrates result_reveal_missing_slash_bps, which must equal the first
// wrong-vote tier while the V1 protocol is on (R3-01). It is part of
// WithV1Recommended.
func (p TaskParamsV1) withV1C3Recommended() TaskParamsV1 {
	v := &p.Verification
	v.MinIndependentVerifiersPure = RecommendedMinIndependentVerifiersPure
	v.BackupVerifierCount = RecommendedBackupVerifierCount
	v.UploadWindowBlocks = RecommendedUploadWindowBlocks
	v.ReuploadWindowBlocks = RecommendedReuploadWindowBlocks
	v.VerifyWindowBlocks = RecommendedVerifyWindowBlocks
	v.PrimaryCommitWindowBlocks = RecommendedPrimaryCommitWindowBlocks
	v.BackupCommitWindowBlocks = RecommendedBackupCommitWindowBlocks
	v.ReferenceWindowBlocks = RecommendedReferenceWindowBlocks
	v.ReferenceArbFeeBpsOfPanel = RecommendedReferenceArbFeeBpsOfPanel
	v.MaxVerifierInflightCap = RecommendedMaxVerifierInflightCap
	v.MinRefBacklogPauseFloor = RecommendedMinRefBacklogPauseFloor
	v.PausePropagationGraceBlocks = RecommendedPausePropagationGraceBlocks
	v.VerifierWrongVoteSlashTier1Bps = RecommendedVerifierWrongVoteSlashTier1Bps
	v.VerifierWrongVoteWindowBlocks = RecommendedVerifierWrongVoteWindowBlocks
	v.VerifierWrongVoteSuspendBlocks = RecommendedVerifierWrongVoteSuspendBlocks
	v.VerifierMissFreePeriods = RecommendedVerifierMissFreePeriods
	v.VerifierMissSlashBps = RecommendedVerifierMissSlashBps
	v.VerifierMissWindowBlocks = RecommendedVerifierMissWindowBlocks
	v.VerifierMissSuspendBlocks = RecommendedVerifierMissSuspendBlocks
	v.VerifierConsecutiveMissEvict = RecommendedVerifierConsecutiveMissEvict
	v.MinAvailEntityShareBpsPure = RecommendedMinAvailEntityShareBpsPure
	v.DefaultVerifierMaxConcurrent = RecommendedDefaultVerifierMaxConcurrent
	v.ForceReferenceMajority = RecommendedForceReferenceMajority
	v.ResultRevealMissingSlashBps = v1C3RecommendedResultRevealMissingSlashBps
	return p
}

// v1C3FieldsUnset reports whether every C3 field holds its proto zero value.
func (p TaskParamsV1) v1C3FieldsUnset() bool {
	v := p.Verification
	return v.MinIndependentVerifiersPure == 0 && v.BackupVerifierCount == 0 && v.UploadWindowBlocks == 0 &&
		v.ReuploadWindowBlocks == 0 && v.VerifyWindowBlocks == 0 && v.PrimaryCommitWindowBlocks == 0 &&
		v.BackupCommitWindowBlocks == 0 && v.ReferenceWindowBlocks == 0 && v.ReferenceArbFeeBpsOfPanel == 0 &&
		v.MaxVerifierInflightCap == 0 && v.MinRefBacklogPauseFloor == 0 && v.PausePropagationGraceBlocks == 0 &&
		v.VerifierWrongVoteSlashTier1Bps == 0 && v.VerifierWrongVoteWindowBlocks == 0 &&
		v.VerifierWrongVoteSuspendBlocks == 0 && v.VerifierMissFreePeriods == 0 && v.VerifierMissSlashBps == 0 &&
		v.VerifierMissWindowBlocks == 0 && v.VerifierMissSuspendBlocks == 0 && v.VerifierConsecutiveMissEvict == 0 &&
		v.MinAvailEntityShareBpsPure == 0 && v.DefaultVerifierMaxConcurrent == 0 && !v.ForceReferenceMajority
}

// V1PoolSnapshotRetainBlocks is how long a superseded pool snapshot is kept:
// a task anchored before its successor is drawn within max_vrf_wait_blocks +
// 2 of its anchor and assigned within V1PoolSnapshotLagBlocks after that.
func (v VerificationParamsV1) V1PoolSnapshotRetainBlocks() uint64 {
	return v.MaxVrfWaitBlocks + 2 + V1PoolSnapshotLagBlocks
}

// V1AuditLifecycleFloor is the worst audit path the life cap must cover
// (R4-3): upload + verify + re-upload + late window + verify + reference +
// outage extension. With the Recommended values it is
// 225 + 2,400 + 150 + 172,800 + 2,400 + 450 + 14,400 = 192,825 blocks.
func (v VerificationParamsV1) V1AuditLifecycleFloor() (uint64, bool) {
	sum := uint64(0)
	for _, part := range []uint64{
		v.UploadWindowBlocks, v.VerifyWindowBlocks, v.ReuploadWindowBlocks, v.AnchorLateWindowBlocks,
		v.VerifyWindowBlocks, v.ReferenceWindowBlocks, v.OutageExtensionMaxBlocks,
	} {
		next, overflow := shared.CheckedHeightAddV1(sum, part)
		if overflow {
			return 0, false
		}
		sum = next
	}
	return sum, true
}

// ValidateV1C3Lifecycle is the complete lifecycle check C2 left to C3
// (registered through AddV1ParamsCheck as well): the life cap covers the
// worst audit path, and the silent-outage threshold of the Task Builder is
// below the upload window (C1 答复 4).
func ValidateV1C3Lifecycle(p TaskParamsV1) error {
	v := p.Verification
	if !v.V1ProtocolEnabled {
		return nil
	}
	floor, ok := v.V1AuditLifecycleFloor()
	if !ok || v.MaxAuditLifecycleBlocks < floor {
		return fmt.Errorf("verification.max_audit_lifecycle_blocks must be at least upload + verify + reupload + anchor_late_window + verify + reference + outage_extension_max (%d)", floor)
	}
	if v.BuilderSilentOutageThresholdBlocks >= v.UploadWindowBlocks {
		return fmt.Errorf("verification.builder_silent_outage_threshold_blocks must be below verification.upload_window_blocks, the upload window")
	}
	return nil
}

// validateV1C3Params checks the C3 fields. Below schema version 3 every C3
// field must be unset; the ranges apply once the switch is on.
func (p TaskParamsV1) validateV1C3Params() error {
	if p.SchemaVersion < TaskParamsSchemaVersionV3 {
		if !p.v1C3FieldsUnset() {
			return fmt.Errorf("V1 protocol parameters require schema_version %d", TaskParamsSchemaVersionV3)
		}
		return nil
	}
	v := p.Verification
	for _, item := range []struct {
		name  string
		value uint32
	}{
		{"verification.reference_arb_fee_bps_of_panel", v.ReferenceArbFeeBpsOfPanel},
		{"verification.verifier_wrong_vote_slash_tier1_bps", v.VerifierWrongVoteSlashTier1Bps},
		{"verification.verifier_miss_slash_bps", v.VerifierMissSlashBps},
		{"verification.min_avail_entity_share_bps_pure", v.MinAvailEntityShareBpsPure},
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
	primaryMax := uint64(0)
	if v.VerifyWindowBlocks > v1C3PrimaryCommitToVerifyMargin {
		primaryMax = v.VerifyWindowBlocks - v1C3PrimaryCommitToVerifyMargin
	}
	backupMax := uint64(0)
	if v.VerifyWindowBlocks > v.PrimaryCommitWindowBlocks+v1C3BackupCommitToVerifyMargin {
		backupMax = v.VerifyWindowBlocks - v.PrimaryCommitWindowBlocks - v1C3BackupCommitToVerifyMargin
	}
	for _, check := range []error{
		inRange32("verification.min_independent_verifiers_pure", v.MinIndependentVerifiersPure, v1C3MinIndependentVerifiersPureMinimum, v1C3MinIndependentVerifiersPureMaximum),
		inRange32("verification.backup_verifier_count", v.BackupVerifierCount, v1C3BackupVerifierCountMinimum, v1C3BackupVerifierCountMaximum),
		inRange64("verification.upload_window_blocks", v.UploadWindowBlocks, v1C3UploadWindowMinimum, v1C3UploadWindowMaximum),
		inRange64("verification.reupload_window_blocks", v.ReuploadWindowBlocks, v1C3ReuploadWindowMinimum, v1C3ReuploadWindowMaximum),
		inRange64("verification.verify_window_blocks", v.VerifyWindowBlocks, v1C3VerifyWindowMinimum, v1C3VerifyWindowMaximum),
		inRange64("verification.primary_commit_window_blocks", v.PrimaryCommitWindowBlocks, v1C3CommitWindowMinimum, primaryMax),
		inRange64("verification.backup_commit_window_blocks", v.BackupCommitWindowBlocks, v1C3CommitWindowMinimum, backupMax),
		inRange64("verification.reference_window_blocks", v.ReferenceWindowBlocks, v1C3ReferenceWindowMinimum, v1C3ReferenceWindowMaximum),
		inRange32("verification.reference_arb_fee_bps_of_panel", v.ReferenceArbFeeBpsOfPanel, v1C3ReferenceArbFeeBpsMinimum, BasisPointsMaximum),
		inRange32("verification.max_verifier_inflight_cap", v.MaxVerifierInflightCap, v1C3MaxVerifierInflightCapMinimum, v1C3MaxVerifierInflightCapMaximum),
		inRange32("verification.min_ref_backlog_pause_floor", v.MinRefBacklogPauseFloor, v1C3MinRefBacklogPauseFloorMinimum, v1C3MinRefBacklogPauseFloorMaximum),
		inRange64("verification.pause_propagation_grace_blocks", v.PausePropagationGraceBlocks, v1C3PausePropagationGraceMinimum, v1C3PausePropagationGraceMaximum),
		inRange32("verification.verifier_wrong_vote_slash_tier1_bps", v.VerifierWrongVoteSlashTier1Bps, 1, v1C3VerifierWrongVoteSlashTier1BpsMaximum),
		inRange64("verification.verifier_wrong_vote_window_blocks", v.VerifierWrongVoteWindowBlocks, period, v1C3YearBlocks),
		inRange64("verification.verifier_wrong_vote_suspend_blocks", v.VerifierWrongVoteSuspendBlocks, v1C3WrongVoteSuspendMinimum, v1C3YearBlocks),
		inRange32("verification.verifier_miss_free_periods", v.VerifierMissFreePeriods, v1C3VerifierMissFreePeriodsMinimum, v1C3MissFreePeriodsMaximum),
		inRange32("verification.verifier_miss_slash_bps", v.VerifierMissSlashBps, v1C3VerifierMissSlashBpsMinimum, v1C3VerifierMissSlashBpsMaximum),
		inRange64("verification.verifier_miss_window_blocks", v.VerifierMissWindowBlocks, period, v1C3YearBlocks),
		inRange64("verification.verifier_miss_suspend_blocks", v.VerifierMissSuspendBlocks, v1C3VerifierMissSuspendMinimum, v1C3MissSuspendMaximum),
		inRange32("verification.verifier_consecutive_miss_evict", v.VerifierConsecutiveMissEvict, v1C3VerifierConsecutiveMissEvictMinimum, v1C3ConsecutiveMissEvictMaximum),
		inRange32("verification.min_avail_entity_share_bps_pure", v.MinAvailEntityShareBpsPure, v1C3MinAvailEntityShareBpsMinimum, v1C3MinAvailEntityShareBpsMaximum),
		inRange32("verification.default_verifier_max_concurrent", v.DefaultVerifierMaxConcurrent, v1C3DefaultVerifierMaxConcurrentMinimum, v.MaxVerifierInflightCap),
	} {
		if check != nil {
			return check
		}
	}
	// LEAD_DECISIONS 3 / M4: every panel is reference-majority until the
	// persistent entity graph is in place.
	if !v.ForceReferenceMajority {
		return fmt.Errorf("verification.force_reference_majority must stay true until the persistent entity graph is in place")
	}
	// R3-01: an escalated unrevealed commit costs exactly the first
	// wrong-vote tier, through the existing parameter.
	if v.ResultRevealMissingSlashBps != v.VerifierWrongVoteSlashTier1Bps {
		return fmt.Errorf("verification.result_reveal_missing_slash_bps must equal verification.verifier_wrong_vote_slash_tier1_bps while the V1 protocol is enabled")
	}
	return ValidateV1C3Lifecycle(p)
}

// V1MaterialWindowsOf returns the C3 windows of parameters frozen on a task.
func (v VerificationParamsV1) V1MaterialWindowsOf() (upload, reupload, verify, reference uint64) {
	return v.UploadWindowBlocks, v.ReuploadWindowBlocks, v.VerifyWindowBlocks, v.ReferenceWindowBlocks
}

// v1C3VerificationCanonicalFields frames VerificationParamsV1 fields 86-105.
func v1C3VerificationCanonicalFields(v VerificationParamsV1) []shared.CanonicalFieldV1 {
	return shared.RawCanonicalFieldsV1(
		shared.Uint32BE(v.MinIndependentVerifiersPure),
		shared.Uint32BE(v.BackupVerifierCount),
		shared.Uint64BE(v.UploadWindowBlocks),
		shared.Uint64BE(v.ReuploadWindowBlocks),
		shared.Uint64BE(v.VerifyWindowBlocks),
		shared.Uint64BE(v.PrimaryCommitWindowBlocks),
		shared.Uint64BE(v.BackupCommitWindowBlocks),
		shared.Uint64BE(v.ReferenceWindowBlocks),
		shared.Uint32BE(v.ReferenceArbFeeBpsOfPanel),
		shared.Uint32BE(v.MaxVerifierInflightCap),
		shared.Uint32BE(v.MinRefBacklogPauseFloor),
		shared.Uint64BE(v.PausePropagationGraceBlocks),
		shared.Uint32BE(v.VerifierWrongVoteSlashTier1Bps),
		shared.Uint64BE(v.VerifierWrongVoteWindowBlocks),
		shared.Uint64BE(v.VerifierWrongVoteSuspendBlocks),
		shared.Uint32BE(v.VerifierMissFreePeriods),
		shared.Uint32BE(v.VerifierMissSlashBps),
		shared.Uint64BE(v.VerifierMissWindowBlocks),
		shared.Uint64BE(v.VerifierMissSuspendBlocks),
		shared.Uint32BE(v.VerifierConsecutiveMissEvict),
	)
}

// v1C3VerificationTailCanonicalFields frames VerificationParamsV1 fields
// 190-192, after field 171.
func v1C3VerificationTailCanonicalFields(v VerificationParamsV1) []shared.CanonicalFieldV1 {
	return shared.RawCanonicalFieldsV1(
		shared.Uint32BE(v.MinAvailEntityShareBpsPure),
		shared.Uint32BE(v.DefaultVerifierMaxConcurrent),
		shared.BoolByte(v.ForceReferenceMajority),
	)
}
