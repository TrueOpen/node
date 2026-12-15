package types

// V1 protocol, C2: the request and result of a V1 penalty slash, shared by the
// Task module (which decides the amounts) and the Hub (which runs the slash).

// V1PenaltyPayout is one priority share of a V1 cheat waterfall. Exactly one
// of Beneficiary (credited as task earnings) and ToAuditPool is set.
type V1PenaltyPayout struct {
	Beneficiary string
	ToAuditPool bool
	Amount      uint64
}

// V1WorkerPenaltyRequest is one V1 penalty slash.
type V1WorkerPenaltyRequest struct {
	OperatorAddress string
	// TaskID is the trigger task; SourceID is the 32-byte identity of this
	// penalty step, unique per pending effect and step (replay-safe).
	TaskID      []byte
	SourceID    []byte
	Requested   uint64
	Height      uint64
	Destination SlashDestination
	// Payouts is used with SLASH_DESTINATION_V1_CHEAT_WATERFALL only.
	Payouts []V1PenaltyPayout
}

// V1WorkerPenaltyResult reports where the slashed amount went.
type V1WorkerPenaltyResult struct {
	Applied        uint64
	PayoutsPaid    []uint64
	ToAuditPool    uint64
	ToSecurityFund uint64
	Replayed       bool
}
