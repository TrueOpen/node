package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C3: environment classes, deviation tolerances and step slots
// of a model audit configuration (ModelAuditConfigState 9-11).
const (
	// MaxModelEnvClassesV1 bounds allowed_env_class_ids.
	MaxModelEnvClassesV1 = 16
	// MaxEnvClassIDBytesV1 bounds one environment class id.
	MaxEnvClassIDBytesV1 = 64
	// MaxStepSlotsV1 bounds step_slot_thresholds.
	MaxStepSlotsV1 = 4
	// MaxStepMetricNameBytesV1 bounds a slot's metric name.
	MaxStepMetricNameBytesV1 = 64
	// V1StepRejectMetricFp1e6 is the metric a Verifier reports on a step
	// slot it found failed (1e6). A slot whose hard_reject_min is above it
	// can never judge a failed position REJECT.
	V1StepRejectMetricFp1e6 = uint32(1_000_000)
)

// ValidEnvClassIDV1 reports whether an environment class id is well formed:
// 1..64 bytes of [A-Za-z0-9._:-].
func ValidEnvClassIDV1(id string) bool {
	if len(id) == 0 || len(id) > MaxEnvClassIDBytesV1 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// validateV1C3 checks fields 9-11. A configuration that lists environment
// classes is one the V1 panel serves, so it must carry the deviation
// tolerances of its mode: a logprob model (no step slots) the capped-mean
// tolerance, a step-sampled model one tolerance per slot, with
// 0 < pass_max < hard_reject_min on every slot.
func (s ModelAuditConfigState) validateV1C3() error {
	if len(s.AllowedEnvClassIds) > MaxModelEnvClassesV1 {
		return fmt.Errorf("allowed_env_class_ids holds at most %d classes", MaxModelEnvClassesV1)
	}
	for i, id := range s.AllowedEnvClassIds {
		if !ValidEnvClassIDV1(id) {
			return fmt.Errorf("allowed_env_class_ids[%d] is not a valid environment class id", i)
		}
		if i > 0 && s.AllowedEnvClassIds[i-1] >= id {
			return fmt.Errorf("allowed_env_class_ids must be strictly ascending")
		}
	}
	if len(s.StepSlotThresholds) > MaxStepSlotsV1 {
		return fmt.Errorf("step_slot_thresholds holds at most %d slots", MaxStepSlotsV1)
	}
	for i, slot := range s.StepSlotThresholds {
		if slot.SlotIndex != uint32(i) {
			return fmt.Errorf("step_slot_thresholds[%d].slot_index must be %d", i, i)
		}
		if len(slot.MetricName) > MaxStepMetricNameBytesV1 {
			return fmt.Errorf("step_slot_thresholds[%d].metric_name is too long", i)
		}
		if slot.PassMaxFp_1E6 == 0 || slot.PassMaxFp_1E6 >= slot.HardRejectMinFp_1E6 {
			return fmt.Errorf("step_slot_thresholds[%d] must satisfy 0 < pass_max_fp_1e6 < hard_reject_min_fp_1e6", i)
		}
	}
	deviation := s.DeviationConfig
	if deviation != nil && len(deviation.StepPrimaryTolerancesFp_1E6) > MaxStepSlotsV1 {
		return fmt.Errorf("deviation_config.step_primary_tolerances_fp_1e6 holds at most %d values", MaxStepSlotsV1)
	}
	if len(s.AllowedEnvClassIds) == 0 {
		return nil
	}
	if deviation == nil {
		return fmt.Errorf("a model with environment classes requires deviation_config")
	}
	if len(s.StepSlotThresholds) == 0 {
		if deviation.TolMeanLogprobDiffFp_1E6 == 0 || len(deviation.StepPrimaryTolerancesFp_1E6) != 0 {
			return fmt.Errorf("a logprob model requires deviation_config.tol_mean_logprob_diff_fp_1e6 > 0 and no step tolerances")
		}
		return nil
	}
	if len(deviation.StepPrimaryTolerancesFp_1E6) != len(s.StepSlotThresholds) {
		return fmt.Errorf("deviation_config.step_primary_tolerances_fp_1e6 must hold one tolerance per step slot")
	}
	for i, tolerance := range deviation.StepPrimaryTolerancesFp_1E6 {
		if tolerance == 0 {
			return fmt.Errorf("deviation_config.step_primary_tolerances_fp_1e6[%d] must be > 0", i)
		}
	}
	return nil
}

// ValidateForV1 checks what a configuration must satisfy while the V1
// protocol is on (CHAINFIX1, package C audit): every step slot's
// hard_reject_min_fp_1e6 is at most V1StepRejectMetricFp1e6, so a slot a
// Verifier reports failed is judged REJECT.
func (s ModelAuditConfigState) ValidateForV1() error {
	for i, slot := range s.StepSlotThresholds {
		if slot.HardRejectMinFp_1E6 > V1StepRejectMetricFp1e6 {
			return fmt.Errorf("step_slot_thresholds[%d].hard_reject_min_fp_1e6 must be at most %d while the V1 protocol is enabled", i, V1StepRejectMetricFp1e6)
		}
	}
	return nil
}

// V1MediaInputTaskType reports whether a task type feeds the model media
// (audio, images) besides text: speech transcription and multimodal tasks. A
// V1 Verifier recomputes a sample from token ids alone, so it cannot judge
// such a task; a model whose profile accepts one is not served by the V1
// audit (CHAINFIX1, package C round 2 N3).
func V1MediaInputTaskType(taskType shared.TaskType) bool {
	return taskType == shared.TaskType_TASK_TYPE_SPEECH_TRANSCRIPTION || taskType == shared.TaskType_TASK_TYPE_MULTIMODAL
}
