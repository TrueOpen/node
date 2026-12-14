package types

import (
	"bytes"
	"fmt"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// V1 protocol, off-chain wiring package B (chain part): store prefixes, limits
// and the genesis check of the material-unavailable reports and the
// per-declarer manual outage rows. Every store below stays empty on a chain
// that never enabled the V1 protocol.
var (
	// V1PBDataUnavailableKey holds V1DataUnavailableReportState by
	// (task, reporter, stage).
	V1PBDataUnavailableKey = MustVersionedStorePrefix("v1_data_unavailable_report", CurrentStoreSchemaVersion)
	// V1PBOutageDeclarationKey holds V1ManualOutageDeclarationState by
	// declarer; V1PBOutageDeclarationDueKey indexes (expires_height,
	// declarer).
	V1PBOutageDeclarationKey    = MustVersionedStorePrefix("v1_manual_outage_decl", CurrentStoreSchemaVersion)
	V1PBOutageDeclarationDueKey = MustVersionedStorePrefix("v1_manual_outage_decl_due", CurrentStoreSchemaVersion)
	// V1PBHolderStatsKey holds V1HolderDisputeStatsState by holding Task
	// Builder.
	V1PBHolderStatsKey = MustVersionedStorePrefix("v1_material_holder_stats", CurrentStoreSchemaVersion)
)

const (
	// V1MaxDataUnavailableReportsPerTask bounds the report rows of one task:
	// at most three primary seats and three substitutes report in the panel
	// stage and at most V1MaxReferenceVerifiers reference Verifiers in the
	// reference stage. The audit close deletes at most this many rows.
	V1MaxDataUnavailableReportsPerTask = 2*V1PanelPrimarySeats + V1MaxReferenceVerifiers
	// V1MaxManualOutageDeclarations is the hard bound on the declaration
	// rows: the largest active BuilderSet the V1 protocol allows plus x/gov.
	V1MaxManualOutageDeclarations = int(hubtypes.V1MaxBuilderSetCap) + 1
)

// ValidateV1WiringGenesis checks the package B rows of a genesis on their
// own. Whether a report's task still has an open audit is checked at import.
func ValidateV1WiringGenesis(gs V1WiringGenesisState) error {
	type reportKey struct {
		task, reporter string
		stage          V1DataUnavailableStageV1
	}
	seen := make(map[reportKey]bool, len(gs.DataUnavailableReports))
	perTask := make(map[string]int)
	for index, report := range gs.DataUnavailableReports {
		if err := validateV1DataUnavailableReport(report); err != nil {
			return fmt.Errorf("data_unavailable_reports[%d]: %w", index, err)
		}
		key := reportKey{string(report.TaskId), report.Reporter, report.Stage}
		if seen[key] {
			return fmt.Errorf("data_unavailable_reports[%d] repeats a (task, reporter, stage)", index)
		}
		seen[key] = true
		perTask[string(report.TaskId)]++
		if perTask[string(report.TaskId)] > V1MaxDataUnavailableReportsPerTask {
			return fmt.Errorf("data_unavailable_reports holds more than %d rows of one task", V1MaxDataUnavailableReportsPerTask)
		}
	}
	holders := make(map[string]bool, len(gs.HolderDisputeStats))
	for index, stats := range gs.HolderDisputeStats {
		if stats.HolderBuilder == "" || holders[stats.HolderBuilder] {
			return fmt.Errorf("holder_dispute_stats[%d] is empty or repeats a holder", index)
		}
		holders[stats.HolderBuilder] = true
	}
	if len(gs.ManualOutageDeclarations) > V1MaxManualOutageDeclarations {
		return fmt.Errorf("manual_outage_declarations holds more than %d rows", V1MaxManualOutageDeclarations)
	}
	declarers := make(map[string]bool, len(gs.ManualOutageDeclarations))
	for index, row := range gs.ManualOutageDeclarations {
		if row.Declarer == "" || row.ExpiresHeight == 0 || row.DeclaredHeight == 0 || row.ExpiresHeight <= row.DeclaredHeight ||
			(row.RetroactiveFromHeight != 0 && row.RetroactiveFromHeight >= row.DeclaredHeight) {
			return fmt.Errorf("manual_outage_declarations[%d] is malformed", index)
		}
		if declarers[row.Declarer] {
			return fmt.Errorf("manual_outage_declarations[%d] repeats a declarer", index)
		}
		declarers[row.Declarer] = true
	}
	return nil
}

func validateV1DataUnavailableReport(report V1DataUnavailableReportState) error {
	if len(report.TaskId) != Hash32Len || bytes.Equal(report.TaskId, make([]byte, Hash32Len)) || report.Reporter == "" {
		return fmt.Errorf("task_id and reporter are required")
	}
	switch report.Stage {
	case V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL, V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_REFERENCE:
	default:
		return fmt.Errorf("stage is not registered")
	}
	if report.MaterialLockedHeight == 0 || report.ReportHeight < report.MaterialLockedHeight {
		return fmt.Errorf("report_height must follow material_locked_height")
	}
	if report.ResolvedHeight != 0 && report.ResolvedHeight < report.ReportHeight {
		return fmt.Errorf("resolved_height precedes report_height")
	}
	if report.ReporterIsReferenceSeat && report.Stage != V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL {
		return fmt.Errorf("reporter_is_reference_seat is a panel-stage flag")
	}
	switch report.Reason {
	case DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_BUILDER_UNAVAILABLE:
		if (report.ResolvedHeight == 0) != (report.ResolvedOutcome == MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_UNSPECIFIED) {
			return fmt.Errorf("a ruled report carries its outcome and an open one none")
		}
		if report.MissDeferred && report.Stage != V1DataUnavailableStageV1_V1_DATA_UNAVAILABLE_STAGE_V1_PANEL {
			return fmt.Errorf("miss_deferred is a panel-stage flag")
		}
	case DataUnavailableReasonV1_DATA_UNAVAILABLE_REASON_V1_WORKER_EVIDENCE_INVALID:
		if report.ResolvedHeight == 0 || report.ResolvedOutcome != MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_UNSPECIFIED || report.MissDeferred {
			return fmt.Errorf("an evidence report is resolved when recorded and carries no ruling")
		}
	default:
		return fmt.Errorf("reason is not registered")
	}
	return nil
}

// V1ManualOutageAggregate is the aggregate of the declaration rows that
// OutagePauseClockState keeps for compatibility: whether any row is in force
// and the latest expiry.
func V1ManualOutageAggregate(rows []V1ManualOutageDeclarationState) (active bool, expires uint64) {
	for _, row := range rows {
		active = true
		expires = max(expires, row.ExpiresHeight)
	}
	return active, expires
}
