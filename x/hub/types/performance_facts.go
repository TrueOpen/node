package types

import (
	"fmt"
	"strings"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// DispatchAttemptCount classifies one recorded dispatch attempt for the reject
// rate. Task maps outcomes and reject reasons; Hub verifies the one claim it
// can check against its own state, liability exhaustion.
type DispatchAttemptCount int

const (
	// DispatchAttemptUncounted is an expired or invalid ticket, or a voided or
	// revoked attempt: neither a dispatch nor a reject.
	DispatchAttemptUncounted DispatchAttemptCount = iota
	// DispatchAttemptAccepted is the winner's accept.
	DispatchAttemptAccepted
	// DispatchAttemptRejected is a PROFILE_UNAVAILABLE reject or a timeout.
	DispatchAttemptRejected
	// DispatchAttemptNoCapacity is a NO_CAPACITY reject, subject to the
	// collision rule.
	DispatchAttemptNoCapacity
	// DispatchAttemptLiabilityExhausted is counted only when the claim is false.
	DispatchAttemptLiabilityExhausted
)

// DispatchAttemptFact is one attempt of an accepted dispatch record.
type DispatchAttemptFact struct {
	Operator string
	Count    DispatchAttemptCount
}

// DispatchAttemptsFact is every attempt of one accepted record. All attempts
// share the task's profile and therefore one bucket.
type DispatchAttemptsFact struct {
	BucketID           []byte
	OrderValue         uint64
	StakelessAdmission bool
	Height             uint64
	Attempts           []DispatchAttemptFact
}

// VerifierSelectionFact is one Verifier selection of a settled task.
type VerifierSelectionFact struct {
	Operator string
	// Reliable: revealed on time and matched the final conclusion.
	Reliable bool
	// Paid: earned a seat fee, which counts toward audited volume.
	Paid bool
}

// SettlementPerformanceFact is what one normal settlement contributes.
type SettlementPerformanceFact struct {
	BucketID      []byte
	AnchorBucket  bool
	Height        uint64
	Worker        string
	WorkerPaid    bool
	RecordHeight  uint64
	ReceiptHeight uint64
	// GeneratedTokens of zero records no speed value.
	GeneratedTokens uint64
	Verifiers       []VerifierSelectionFact
}

// VerifierWindowFact is a frozen Verifier window and which members hand-raised.
type VerifierWindowFact struct {
	BucketID   []byte
	Height     uint64
	Window     []string
	Handraised []bool
}

// PenaltyForFaultType maps a role fault to its penalty. Faults that only cost
// money or count as a reject (worker_infer_timeout, worker_dispatch_ineligible)
// and fault types the chain no longer produces map to none.
func PenaltyForFaultType(faultType string) (PenaltyEventKind, PenaltyTriggerV1, bool) {
	switch strings.TrimSpace(faultType) {
	case FaultTypeObjectiveForgery:
		return PenaltyEventCheat, PenaltyTriggerV1_PENALTY_TRIGGER_V1_OBJECTIVE_FORGERY, true
	case FaultTypeAnchorReject:
		return PenaltyEventCheat, PenaltyTriggerV1_PENALTY_TRIGGER_V1_ANCHOR_REJECT, true
	case FaultTypeWorkerDispatchContradiction:
		return PenaltyEventCheat, PenaltyTriggerV1_PENALTY_TRIGGER_V1_WORKER_DISPATCH_CONTRADICTION, true
	case FaultTypeRoundDivergence:
		return PenaltyEventCheat, PenaltyTriggerV1_PENALTY_TRIGGER_V1_ROUND_DIVERGENCE, true
	case FaultTypeCommitNoResult:
		return PenaltyEventJail, PenaltyTriggerV1_PENALTY_TRIGGER_V1_COMMIT_NO_RESULT, true
	case FaultTypeVerifierMiss:
		return PenaltyEventJail, PenaltyTriggerV1_PENALTY_TRIGGER_V1_VERIFIER_MISS, true
	case FaultTypeAnchorTimeout:
		// Settlement records anchor_timeout only for a final timeout: the late
		// window expired, or the miss exceeded the free count.
		return PenaltyEventJail, PenaltyTriggerV1_PENALTY_TRIGGER_V1_ANCHOR_TIMEOUT, true
	default:
		return 0, PenaltyTriggerV1_PENALTY_TRIGGER_V1_UNSPECIFIED, false
	}
}

// PenaltyForValueEvidence maps a value-evidence fault class to a cheat mark.
func PenaltyForValueEvidence(class shared.FaultKind) (PenaltyTriggerV1, error) {
	switch class {
	case shared.FaultKind_FAULT_KIND_WORKER_VALUES_INVALID:
		return PenaltyTriggerV1_PENALTY_TRIGGER_V1_WORKER_VALUES_INVALID, nil
	case shared.FaultKind_FAULT_KIND_VERIFIER_VALUE_MISMATCH:
		return PenaltyTriggerV1_PENALTY_TRIGGER_V1_VERIFIER_VALUE_MISMATCH, nil
	default:
		return 0, fmt.Errorf("value evidence fault class %s has no penalty", class)
	}
}

// RequiredTaskLiabilityForMode returns one duty's reservation. With stakeless
// admission it covers the order only, so the number of duties a bond can carry
// grows with the bond; a node without a bond reserves nothing and is bounded by
// the in-flight cap instead.
func RequiredTaskLiabilityForMode(
	stakeless bool,
	effectiveBond, orderValue uint64,
	orderCoverageBps, objectiveSlashBps uint32,
	minLiabilityFloor uint64,
) (uint64, error) {
	if !stakeless {
		return RequiredTaskLiability(effectiveBond, orderValue, orderCoverageBps, objectiveSlashBps, minLiabilityFloor)
	}
	if effectiveBond == 0 {
		return 0, nil
	}
	exposure, err := ceilMulDivU64(orderValue, uint64(orderCoverageBps), ObjectiveForgerySlashDenom)
	if err != nil {
		return 0, fmt.Errorf("task liability order-value exposure: %w", err)
	}
	return max(exposure, minLiabilityFloor), nil
}
