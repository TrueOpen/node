package types

import "fmt"

// V1 protocol, C2 §3.3: the false-trigger budgets of the gray window, the gray
// review and the 30-day gray watch, shared by the Task parameter check and the
// Hub model audit configuration check.
const (
	v1GrayRateHonestMaximum   = uint32(3_000)
	v1GrayProbeFalseTriggerPm = uint64(1_000)
	v1PpmScale                = uint64(1_000_000)
)

// ValidateV1GrayTriggers checks one model's gray configuration (honest rate
// and the three trigger counts) against the global sizes and budgets:
//
//	window: Pr[Binom(windowSize, p) > windowTrig] <= maxPpm / 1e6
//	review: Pr[Binom(probeOrders, p) > probeTrig] <= 1000 / 1e6
//	watch:  Pr[Binom(probeOrders, p) > watchTrig] <= maxPpm / (1e6 * maxBatches)
func ValidateV1GrayTriggers(windowSize, probeOrders, maxBatches, maxPpm, honest, windowTrig, probeTrig, watchTrig uint32) error {
	if honest == 0 || honest > v1GrayRateHonestMaximum {
		return fmt.Errorf("gray_rate_honest_bps must be in [1, %d]", v1GrayRateHonestMaximum)
	}
	if windowTrig == 0 || windowTrig >= windowSize {
		return fmt.Errorf("gray_window_trigger_count must be in [1, gray_window_size)")
	}
	if BinomTailExceeds(windowSize, honest, windowTrig+1, uint64(maxPpm), v1PpmScale) {
		return fmt.Errorf("gray_window_trigger_count %d exceeds the false trigger budget of %d ppm at an honest gray rate of %d bps",
			windowTrig, maxPpm, honest)
	}
	if probeTrig == 0 || probeTrig >= probeOrders {
		return fmt.Errorf("gray_probe_trigger_count must be in [1, gray_probe_orders)")
	}
	if BinomTailExceeds(probeOrders, honest, probeTrig+1, v1GrayProbeFalseTriggerPm, v1PpmScale) {
		return fmt.Errorf("gray_probe_trigger_count %d exceeds the false trigger budget of %d ppm", probeTrig, v1GrayProbeFalseTriggerPm)
	}
	if watchTrig == 0 || watchTrig >= probeOrders {
		return fmt.Errorf("gray_watch_trigger_count must be in [1, gray_probe_orders)")
	}
	if BinomTailExceeds(probeOrders, honest, watchTrig+1, uint64(maxPpm), v1PpmScale*uint64(maxBatches)) {
		return fmt.Errorf("gray_watch_trigger_count %d exceeds the 30-day gray watch false trigger budget of %d ppm over %d batches",
			watchTrig, maxPpm, maxBatches)
	}
	return nil
}
