package types

import (
	"fmt"
)

// ValidateV1C2Genesis checks the C2 rows of a genesis on their own: ids are
// unique and below their sequences, and the per-row fields are consistent.
// Cross-row checks that need the stores are done at import.
func ValidateV1C2Genesis(gs V1ConsequenceGenesisState) error {
	seq := gs.Seq
	if seq.NextIncidentSeq == 0 || seq.NextEscalationSeq == 0 || seq.NextPendingCheatSeq == 0 || seq.NextProbeRootSeq == 0 || seq.NextReviewSeq == 0 {
		return fmt.Errorf("v1_consequences.seq values start at 1")
	}
	incidentBelow := func(id uint64, what string) error {
		if id >= seq.NextIncidentSeq {
			return fmt.Errorf("%s incident %d is not below next_incident_seq", what, id)
		}
		return nil
	}
	seenTask := map[string]bool{}
	for _, lock := range gs.MaterialLocks {
		if len(lock.TaskId) != Hash32Len || seenTask[string(lock.TaskId)] {
			return fmt.Errorf("material lock task_id is invalid or repeated")
		}
		seenTask[string(lock.TaskId)] = true
		if lock.Phase == V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_UNSPECIFIED ||
			(lock.DueHeight != 0) != (lock.Phase == V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD ||
				lock.Phase == V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD || lock.Phase == V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE) {
			return fmt.Errorf("material lock phase and due height disagree")
		}
	}
	seenEffect := map[uint64]bool{}
	seenTrigger := map[string]bool{}
	for _, effect := range gs.PendingCheatEffects {
		if effect.EffectId == 0 || effect.EffectId >= seq.NextPendingCheatSeq || seenEffect[effect.EffectId] {
			return fmt.Errorf("pending cheat effect id %d is invalid or repeated", effect.EffectId)
		}
		seenEffect[effect.EffectId] = true
		if len(effect.TriggerTaskId) != 0 {
			if len(effect.TriggerTaskId) != Hash32Len || seenTrigger[string(effect.TriggerTaskId)] {
				return fmt.Errorf("pending cheat effect trigger task is invalid or repeated")
			}
			seenTrigger[string(effect.TriggerTaskId)] = true
		}
		if effect.EffectKind != PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_CHEAT &&
			effect.EffectKind != PendingCheatEffectKindV1_PENDING_CHEAT_EFFECT_KIND_V1_MATERIAL_EXPIRED {
			return fmt.Errorf("pending cheat effect kind is not registered")
		}
		if effect.SlashBps > BasisPointsMaximum || effect.ExecuteAtHeight == 0 || len(effect.ModelId) != Hash32Len {
			return fmt.Errorf("pending cheat effect %d is malformed", effect.EffectId)
		}
	}
	seenWorker := map[string]bool{}
	for _, escalation := range gs.MinerEscalations {
		if seenWorker[escalation.Worker] || escalation.EscalationId == 0 || escalation.EscalationId >= seq.NextEscalationSeq {
			return fmt.Errorf("miner escalation of %s is invalid or repeated", escalation.Worker)
		}
		seenWorker[escalation.Worker] = true
		if err := incidentBelow(escalation.IncidentId, "escalation"); err != nil {
			return err
		}
		if escalation.ResolvedOrders > escalation.TargetOrders || escalation.DrawnOrders > escalation.TargetOrders && escalation.Phase != EscalationPhaseV1_ESCALATION_PHASE_V1_DRAIN {
			return fmt.Errorf("miner escalation counters are inconsistent")
		}
	}
	seenGate := map[string]bool{}
	for _, gate := range gs.MinerV1Gates {
		if gate.Worker == "" || seenGate[gate.Worker] || gate.GateUntilHeight == 0 {
			return fmt.Errorf("miner V1 gate of %s is invalid or repeated", gate.Worker)
		}
		seenGate[gate.Worker] = true
	}
	for _, hits := range gs.MinerSporadicHits {
		for _, hit := range hits.Hits {
			if err := incidentBelow(hit.IncidentId, "sporadic hit"); err != nil {
				return err
			}
		}
	}
	for _, review := range gs.MinerGrayReviews {
		if review.ReviewId == 0 || review.ReviewId >= seq.NextReviewSeq {
			return fmt.Errorf("gray review id is invalid")
		}
		if err := incidentBelow(review.IncidentId, "gray review"); err != nil {
			return err
		}
	}
	for _, watch := range gs.MinerGrayWatches {
		if err := incidentBelow(watch.BatchIncidentId, "gray watch"); err != nil {
			return err
		}
	}
	for _, prune := range gs.PenaltySummaryPrunes {
		if len(prune.SourceId) != Hash32Len {
			return fmt.Errorf("penalty summary prune source_id must be Hash32")
		}
	}
	for _, retry := range gs.DeadlineRetries {
		if retry.Kind == 0 || retry.Kind > 6 || len(retry.ItemKey) == 0 || retry.Failures == 0 {
			return fmt.Errorf("deadline retry row is malformed")
		}
	}
	seenRoot := map[uint64]bool{}
	for _, root := range gs.ProbeBatchRoots {
		if root.RootId == 0 || root.RootId >= seq.NextProbeRootSeq || seenRoot[root.RootId] || len(root.CommitmentRoot) != Hash32Len {
			return fmt.Errorf("probe root %d is invalid or repeated", root.RootId)
		}
		seenRoot[root.RootId] = true
	}
	for _, salt := range gs.ProbeUsedSalts {
		if !seenRoot[salt.RootId] || len(salt.Salt) != Hash32Len || len(salt.TaskId) != Hash32Len {
			return fmt.Errorf("probe used salt names no imported root or is malformed")
		}
	}
	return nil
}
