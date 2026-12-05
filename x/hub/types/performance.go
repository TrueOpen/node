package types

import (
	"fmt"
	"math/bits"

	shared "github.com/TrueOpen/node/x/shared/types"
)

const (
	// PerformanceMethodVersionV2 scores four items against bucket references.
	PerformanceMethodVersionV2 = uint64(2)

	PerformanceCounterSchemaVersionV1  = uint32(1)
	PerformanceOperatorSchemaVersionV1 = uint32(1)
	PenaltyStateSchemaVersionV1        = uint32(1)

	// PerformanceWindowDays and ReliabilityWindowDays are the ring sizes; a slot
	// holds day % size and a read sums only slots inside the window.
	PerformanceWindowDays = uint64(7)
	ReliabilityWindowDays = uint64(30)

	VerificationModeLogprob = uint32(1)
	VerificationModeAnchor  = uint32(2)

	// MaxPenaltyJailTier is the deepest jail tier; further jail faults keep it.
	MaxPenaltyJailTier = uint32(3)
)

// PerformanceBucketID binds a profile's model, resource tier and verification
// mode. Profile versions that keep all three share counters, so seniority and
// newbie progress survive a profile upgrade.
func PerformanceBucketID(modelID []byte, resourceTier, verificationMode uint32) ([]byte, error) {
	if len(modelID) != shared.Hash32KeySize {
		return nil, fmt.Errorf("performance bucket model_id must be 32 bytes")
	}
	if verificationMode != VerificationModeLogprob && verificationMode != VerificationModeAnchor {
		return nil, fmt.Errorf("performance bucket verification_mode must be 1 or 2")
	}
	return shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainPerfBucketV1)).
		Raw(modelID, shared.Uint32BE(resourceTier), shared.Uint32BE(verificationMode)).Sum()
}

// ProfileVerificationMode is 2 when the profile requires the anchor opening
// evidence and 1 otherwise.
func ProfileVerificationMode(schema shared.EvidenceSchemaV1) uint32 {
	if _, anchored := shared.AnchorTwoStepSamplingRequired(schema); anchored {
		return VerificationModeAnchor
	}
	return VerificationModeLogprob
}

// ProfilePerformanceBucket returns the bucket and verification mode of a profile.
func ProfilePerformanceBucket(profile ProfileState) ([]byte, uint32, error) {
	mode := ProfileVerificationMode(profile.VerificationProfile.EvidenceSchema)
	bucket, err := PerformanceBucketID(profile.ModelId, profile.ResourceTier, mode)
	return bucket, mode, err
}

// PerformanceDay numbers the counting day of height. The base moves only when
// performance_day_blocks changes, which keeps day numbers continuous.
func PerformanceDay(height uint64, base PerformanceDayBaseState, dayBlocks uint64) (uint64, error) {
	if dayBlocks == 0 {
		return 0, fmt.Errorf("performance_day_blocks must be positive")
	}
	if height < base.BaseHeight {
		return 0, fmt.Errorf("height %d precedes the performance day base %d", height, base.BaseHeight)
	}
	day, overflow := shared.CheckedAddUint64(base.BaseDay, (height-base.BaseHeight)/dayBlocks)
	if overflow {
		return 0, fmt.Errorf("performance day overflows")
	}
	return day, nil
}

// NextPerformanceDayBase starts a new day at height when performance_day_blocks
// changes from oldDayBlocks, so slots written under the old length keep their
// day numbers and stay inside later windows. A change on the first block of a
// day keeps that day's number, so no day is left empty.
func NextPerformanceDayBase(height uint64, current PerformanceDayBaseState, oldDayBlocks uint64) (PerformanceDayBaseState, error) {
	day, err := PerformanceDay(height, current, oldDayBlocks)
	if err != nil {
		return PerformanceDayBaseState{}, err
	}
	if (height-current.BaseHeight)%oldDayBlocks == 0 {
		return PerformanceDayBaseState{BaseHeight: height, BaseDay: day}, nil
	}
	next, overflow := shared.CheckedAddUint64(day, 1)
	if overflow {
		return PerformanceDayBaseState{}, fmt.Errorf("performance day overflows")
	}
	return PerformanceDayBaseState{BaseHeight: height, BaseDay: next}, nil
}

// NewPerformanceCounter returns an empty row with its fixed slot counts.
func NewPerformanceCounter(operator string, bucketID []byte, duty shared.Duty) PerformanceCounterState {
	row := PerformanceCounterState{
		SchemaVersion: PerformanceCounterSchemaVersionV1, OperatorAddress: operator,
		BucketId: append([]byte(nil), bucketID...), Duty: duty,
		Days: make([]PerformanceDayV1, PerformanceWindowDays),
	}
	if duty == shared.Duty_DUTY_VERIFIER {
		row.ReliabilityDays = make([]ReliabilityDayV1, ReliabilityWindowDays)
	}
	return row
}

// Validate checks the slot geometry and that no slot is dated after today.
func (c PerformanceCounterState) Validate(today uint64) error {
	if c.SchemaVersion != PerformanceCounterSchemaVersionV1 || c.OperatorAddress == "" || len(c.BucketId) != shared.Hash32KeySize {
		return fmt.Errorf("performance counter identity is invalid")
	}
	if c.Duty != shared.Duty_DUTY_WORKER && c.Duty != shared.Duty_DUTY_VERIFIER {
		return fmt.Errorf("performance counter duty is invalid")
	}
	if uint64(len(c.Days)) != PerformanceWindowDays {
		return fmt.Errorf("performance counter must have %d day slots", PerformanceWindowDays)
	}
	for i, slot := range c.Days {
		if err := validateRingSlot(slot.Day, uint64(i), PerformanceWindowDays, today, slot == PerformanceDayV1{}); err != nil {
			return err
		}
	}
	wantReliability := uint64(0)
	if c.Duty == shared.Duty_DUTY_VERIFIER {
		wantReliability = ReliabilityWindowDays
	}
	if uint64(len(c.ReliabilityDays)) != wantReliability {
		return fmt.Errorf("performance counter reliability slots are invalid")
	}
	for i, slot := range c.ReliabilityDays {
		if err := validateRingSlot(slot.Day, uint64(i), ReliabilityWindowDays, today, slot == ReliabilityDayV1{}); err != nil {
			return err
		}
	}
	if c.Week > today/7 {
		return fmt.Errorf("performance counter week is in the future")
	}
	return nil
}

// validateRingSlot accepts a never-written slot or one whose day maps to its
// index and is not after today.
func validateRingSlot(day, index, size, today uint64, empty bool) error {
	if empty {
		return nil
	}
	if day%size != index || day > today {
		return fmt.Errorf("performance slot %d holds day %d", index, day)
	}
	return nil
}

// daySlot returns today's slot, clearing a stale one first.
func (c *PerformanceCounterState) daySlot(day uint64) *PerformanceDayV1 {
	slot := &c.Days[day%PerformanceWindowDays]
	if slot.Day != day {
		*slot = PerformanceDayV1{Day: day}
	}
	return slot
}

func (c *PerformanceCounterState) reliabilitySlot(day uint64) *ReliabilityDayV1 {
	slot := &c.ReliabilityDays[day%ReliabilityWindowDays]
	if slot.Day != day {
		*slot = ReliabilityDayV1{Day: day}
	}
	return slot
}

// AddDispatch counts one dispatched attempt and, when counted, its reject.
func (c *PerformanceCounterState) AddDispatch(day uint64, rejected bool) {
	slot := c.daySlot(day)
	slot.Dispatched = saturatingIncU32(slot.Dispatched)
	if rejected {
		slot.Rejected = saturatingIncU32(slot.Rejected)
	}
}

// AddReject counts a reject without a new dispatch (a receipt timeout after
// an accepted dispatch).
func (c *PerformanceCounterState) AddReject(day uint64) {
	slot := c.daySlot(day)
	slot.Rejected = saturatingIncU32(slot.Rejected)
}

// RevokeReject undoes one counted reject of day, the dispatch it was counted
// with included, if its slot still holds day.
func (c *PerformanceCounterState) RevokeReject(day uint64) {
	slot := &c.Days[day%PerformanceWindowDays]
	if slot.Day == day && slot.Rejected > 0 {
		slot.Rejected--
		if slot.Dispatched > 0 {
			slot.Dispatched--
		}
	}
}

// AddWindow counts a Verifier window membership and whether it hand-raised.
func (c *PerformanceCounterState) AddWindow(day uint64, handraised bool) {
	slot := c.daySlot(day)
	slot.Windowed = saturatingIncU32(slot.Windowed)
	if handraised {
		slot.Handraised = saturatingIncU32(slot.Handraised)
	}
}

// AddSelection counts a Verifier selection and whether its result was reliable.
func (c *PerformanceCounterState) AddSelection(day uint64, reliable bool) error {
	if len(c.ReliabilityDays) != int(ReliabilityWindowDays) {
		return fmt.Errorf("worker performance rows carry no reliability slots")
	}
	slot := c.reliabilitySlot(day)
	slot.Selected = saturatingIncU32(slot.Selected)
	if reliable {
		slot.Reliable = saturatingIncU32(slot.Reliable)
	}
	return nil
}

// AddSettled counts a normal settlement, rolling the effective-week tally
// first when the week changed. speed is recorded when hasSpeed is true.
func (c *PerformanceCounterState) AddSettled(day uint64, weekThreshold uint32, speed uint64, hasSpeed bool) {
	slot := c.daySlot(day)
	slot.Settled = saturatingIncU32(slot.Settled)
	if hasSpeed {
		slot.SpeedSum = saturatingAddU64(slot.SpeedSum, speed)
		slot.SpeedCount = saturatingIncU32(slot.SpeedCount)
	}
	week := day / 7
	if c.Week < week {
		if c.WeekSettled >= weekThreshold {
			c.EffectiveWeeks = saturatingIncU32(c.EffectiveWeeks)
		}
		c.Week = week
		c.WeekSettled = 0
	}
	c.WeekSettled = saturatingIncU32(c.WeekSettled)
	c.TotalSettled = saturatingAddU64(c.TotalSettled, 1)
}

// PerformanceWindow holds one row's sums over the read windows.
type PerformanceWindow struct {
	Dispatched, Rejected, Settled, SpeedSum, SpeedCount, Windowed, Handraised uint64
	Selected, Reliable                                                        uint64
}

// Window sums the slots dated inside the windows ending at today. Slots that
// were never overwritten keep old days and are skipped, so a long-idle row
// reads as empty without a write.
func (c PerformanceCounterState) Window(today uint64) PerformanceWindow {
	var w PerformanceWindow
	for _, slot := range c.Days {
		if !dayInWindow(slot.Day, today, PerformanceWindowDays) {
			continue
		}
		w.Dispatched += uint64(slot.Dispatched)
		w.Rejected += uint64(slot.Rejected)
		w.Settled += uint64(slot.Settled)
		w.SpeedSum = saturatingAddU64(w.SpeedSum, slot.SpeedSum)
		w.SpeedCount += uint64(slot.SpeedCount)
		w.Windowed += uint64(slot.Windowed)
		w.Handraised += uint64(slot.Handraised)
	}
	for _, slot := range c.ReliabilityDays {
		if !dayInWindow(slot.Day, today, ReliabilityWindowDays) {
			continue
		}
		w.Selected += uint64(slot.Selected)
		w.Reliable += uint64(slot.Reliable)
	}
	return w
}

func dayInWindow(day, today, size uint64) bool {
	return day <= today && today-day < size
}

// InPerformanceWindow reports whether a seven-day ring slot of day still
// counts on today. A slot outside it is a stale value the next write of that
// slot overwrites.
func InPerformanceWindow(day, today uint64) bool {
	return dayInWindow(day, today, PerformanceWindowDays)
}

// EffectiveWeeksAt counts the open week as effective once it already met the
// threshold, without writing it back.
func (c PerformanceCounterState) EffectiveWeeksAt(today uint64, weekThreshold uint32) uint32 {
	if c.Week < today/7 && c.WeekSettled >= weekThreshold {
		return saturatingIncU32(c.EffectiveWeeks)
	}
	return c.EffectiveWeeks
}

// NewBucketTotals returns an empty totals row.
func NewBucketTotals(bucketID []byte, duty shared.Duty) PerformanceBucketTotalsState {
	return PerformanceBucketTotalsState{BucketId: append([]byte(nil), bucketID...), Duty: duty, Days: make([]BucketDayV1, PerformanceWindowDays)}
}

// AddSettled mirrors a member's settled count and speed into the bucket.
func (t *PerformanceBucketTotalsState) AddSettled(day, speed uint64, hasSpeed bool) {
	slot := &t.Days[day%PerformanceWindowDays]
	if slot.Day != day {
		*slot = BucketDayV1{Day: day}
	}
	slot.Settled = saturatingAddU64(slot.Settled, 1)
	if hasSpeed {
		slot.SpeedSum = saturatingAddU64(slot.SpeedSum, speed)
		slot.SpeedCount = saturatingAddU64(slot.SpeedCount, 1)
	}
}

// Window sums the totals inside the 7-day window ending at today.
func (t PerformanceBucketTotalsState) Window(today uint64) (settled, speedSum, speedCount uint64) {
	for _, slot := range t.Days {
		if !dayInWindow(slot.Day, today, PerformanceWindowDays) {
			continue
		}
		settled = saturatingAddU64(settled, slot.Settled)
		speedSum = saturatingAddU64(speedSum, slot.SpeedSum)
		speedCount = saturatingAddU64(speedCount, slot.SpeedCount)
	}
	return settled, speedSum, speedCount
}

// Validate checks the totals slot geometry.
func (t PerformanceBucketTotalsState) Validate(today uint64) error {
	if len(t.BucketId) != shared.Hash32KeySize || (t.Duty != shared.Duty_DUTY_WORKER && t.Duty != shared.Duty_DUTY_VERIFIER) ||
		uint64(len(t.Days)) != PerformanceWindowDays {
		return fmt.Errorf("performance bucket totals row is invalid")
	}
	for i, slot := range t.Days {
		if err := validateRingSlot(slot.Day, uint64(i), PerformanceWindowDays, today, slot == BucketDayV1{}); err != nil {
			return err
		}
	}
	return nil
}

// BucketReference is a bucket's frozen 7-day totals and the member count of the
// previous snapshot, the references every member of one build scores against.
type BucketReference struct {
	Settled, SpeedSum, SpeedCount uint64
	PreviousMembers               uint64
}

// PerformanceScoreInputs are the parameters one score reads.
type PerformanceScoreInputs struct {
	Params        DispatchWeightParamsV1
	AnchorBucket  bool
	Today         uint64
	Reference     BucketReference
	Counter       PerformanceCounterState
	PenaltyFactor uint32
}

// PerformanceScores returns the four item ratios, the weighted score and the
// newbie-adjusted score frozen into a snapshot member.
type PerformanceScores struct {
	ItemRatiosPPM [4]uint32
	// ItemScoresPPM are the ratios with the floor applied; their weighted sum
	// is ScorePPM.
	ItemScoresPPM [4]uint32
	ScorePPM      uint32
	AdjustedPPM   uint32
}

// ScoreItem maps a ratio in [0, 1e6] onto [floor, 1e6].
func ScoreItem(floor, ratio uint32) uint32 {
	r := min(uint64(ratio), CandidateWeightScale)
	return floor + uint32((CandidateWeightScale-uint64(floor))*r/CandidateWeightScale)
}

// ComputePerformanceScores scores one counter row. Worker items are reject
// rate, speed, volume and seniority; Verifier items are reliability, response,
// audited volume and seniority.
func ComputePerformanceScores(in PerformanceScoreInputs) (PerformanceScores, error) {
	p := in.Params
	if err := validateDispatchWeightParams(p); err != nil {
		return PerformanceScores{}, err
	}
	w := in.Counter.Window(in.Today)
	weekThreshold, newbieFull, newbieRamp := p.EffectiveWeekMinSettled, p.NewbieFullCount, p.NewbieRampCount
	verifier := in.Counter.Duty == shared.Duty_DUTY_VERIFIER
	if verifier && in.AnchorBucket {
		weekThreshold, newbieFull, newbieRamp = p.AnchorVerifierEffectiveWeekMinSettled, p.AnchorVerifierNewbieFullCount, p.AnchorVerifierNewbieRampCount
	}
	smoothing := uint64(p.RateSmoothingCount)
	volume := volumeRatio(w.Settled, in.Reference.PreviousMembers, in.Reference.Settled)
	seniority := ratioPPM(uint64(in.Counter.EffectiveWeeksAt(in.Today, weekThreshold)), uint64(p.SeniorityFullWeeks))
	var ratios [4]uint32
	var weights [4]uint32
	if verifier {
		ratios = [4]uint32{
			complementRate(saturatingSubU64(w.Selected, w.Reliable), w.Selected+smoothing),
			complementRate(saturatingSubU64(w.Windowed, w.Handraised), w.Windowed+smoothing),
			volume, seniority,
		}
		weights = [4]uint32{p.VerifierReliabilityWeightPpm, p.VerifierResponseWeightPpm, p.VerifierAuditedWeightPpm, p.VerifierSeniorityWeightPpm}
	} else {
		speed := speedRatio(w.SpeedSum, w.SpeedCount, in.Reference.SpeedSum, in.Reference.SpeedCount, uint64(p.SpeedSmoothingOrders))
		ratios = [4]uint32{complementRate(w.Rejected, w.Dispatched+smoothing), speed, volume, seniority}
		weights = [4]uint32{p.WorkerRejectWeightPpm, p.WorkerSpeedWeightPpm, p.WorkerVolumeWeightPpm, p.WorkerSeniorityWeightPpm}
	}
	var sum uint64
	var items [4]uint32
	for i := range ratios {
		items[i] = ScoreItem(p.ScoreFloorPpm, ratios[i])
		sum += uint64(weights[i]) * uint64(items[i])
	}
	score := uint32(sum / CandidateWeightScale)
	return PerformanceScores{
		ItemRatiosPPM: ratios, ItemScoresPPM: items, ScorePPM: score,
		AdjustedPPM: newbieAdjusted(score, in.Counter.TotalSettled, newbieFull, newbieRamp),
	}, nil
}

// complementRate is 1e6 - min(bad * 1e6 / denominator, 1e6).
func complementRate(bad, denominator uint64) uint32 {
	if denominator == 0 {
		return uint32(CandidateWeightScale)
	}
	rate := min(mulDivFloor(bad, CandidateWeightScale, denominator), CandidateWeightScale)
	return uint32(CandidateWeightScale - rate)
}

// ratioPPM is min(value * 1e6 / reference, 1e6); a zero reference scores full.
func ratioPPM(value, reference uint64) uint32 {
	if reference == 0 {
		return uint32(CandidateWeightScale)
	}
	return uint32(min(mulDivFloor(value, CandidateWeightScale, reference), CandidateWeightScale))
}

// volumeRatio compares a member's settled count with the per-member average
// S * M / BS; an empty bucket or no previous members scores full.
func volumeRatio(settled, members, bucketSettled uint64) uint32 {
	if bucketSettled == 0 || members == 0 {
		return uint32(CandidateWeightScale)
	}
	high, low := bits.Mul64(settled, members)
	if high != 0 {
		return uint32(CandidateWeightScale)
	}
	return ratioPPM(low, bucketSettled)
}

// speedRatio compares the bucket average with the member's smoothed average;
// lower blocks per token is faster, so the bucket average is the numerator.
//
// The prior and both sums saturate instead of failing: the score is computed
// while a candidate pool is built in EndBlock, where an error would stop the
// chain. MaxSpeedSmoothingOrders keeps them exact for every reachable value.
func speedRatio(sum, count, bucketSum, bucketCount, smoothingOrders uint64) uint32 {
	if bucketCount == 0 {
		return uint32(CandidateWeightScale)
	}
	avg := bucketSum / bucketCount
	prior, overflow := checkedMulU64(smoothingOrders, avg)
	if overflow {
		prior = ^uint64(0)
	}
	smoothed := saturatingAddU64(sum, prior) / saturatingAddU64(count, smoothingOrders)
	if smoothed == 0 {
		return uint32(CandidateWeightScale)
	}
	return ratioPPM(avg, smoothed)
}

// newbieAdjusted gives full score for the first full settlements in a bucket
// and ramps linearly to the measured score over the next ramp settlements.
func newbieAdjusted(score uint32, totalSettled uint64, full, ramp uint32) uint32 {
	switch {
	case totalSettled < uint64(full):
		return uint32(CandidateWeightScale)
	case totalSettled < uint64(full)+uint64(ramp):
		remaining := uint64(full) + uint64(ramp) - totalSettled
		return score + uint32((CandidateWeightScale-uint64(score))*remaining/uint64(ramp))
	default:
		return score
	}
}

// PenaltyFactorPPM is min(jail tier factor, cheat factor) for one duty.
func PenaltyFactorPPM(state PenaltyState, p DispatchWeightParamsV1) uint32 {
	factor := uint32(CandidateWeightScale)
	switch state.JailTier {
	case 0:
	case 1:
		factor = p.PenaltyJailTier1Ppm
	case 2:
		factor = p.PenaltyJailTier2Ppm
	default:
		factor = p.PenaltyJailTier3Ppm
	}
	if state.Cheat && p.PenaltyCheatPpm < factor {
		factor = p.PenaltyCheatPpm
	}
	return factor
}

// PenaltyEventKind is the class a fault maps to.
type PenaltyEventKind int

const (
	PenaltyEventCheat PenaltyEventKind = iota + 1
	PenaltyEventJail
)

// ApplyPenaltyEvent records a fault. Any new fault restarts both recovery
// counts so a node cannot recover through a fault.
func ApplyPenaltyEvent(state PenaltyState, kind PenaltyEventKind, height uint64) (PenaltyState, error) {
	switch kind {
	case PenaltyEventCheat:
		state.Cheat = true
	case PenaltyEventJail:
		if state.JailTier < MaxPenaltyJailTier {
			state.JailTier++
		}
	default:
		return PenaltyState{}, fmt.Errorf("penalty event kind %d is invalid", kind)
	}
	state.JailRecoveryProgress = 0
	state.CheatRecoveryProgress = 0
	state.UpdatedHeight = height
	return state, nil
}

// AdvancePenaltyRecovery credits units of fault-free released duty to both
// recoveries in parallel. It reports whether the tier or the cheat mark moved.
func AdvancePenaltyRecovery(state PenaltyState, units uint32, p DispatchWeightParamsV1, height uint64) (PenaltyState, bool) {
	changed := false
	if state.Cheat {
		state.CheatRecoveryProgress = saturatingAddU32(state.CheatRecoveryProgress, units)
		if state.CheatRecoveryProgress >= p.RecoveryCheatUnits {
			state.Cheat = false
			state.CheatRecoveryProgress = 0
			changed = true
		}
	}
	if state.JailTier > 0 {
		state.JailRecoveryProgress = saturatingAddU32(state.JailRecoveryProgress, units)
		if state.JailRecoveryProgress >= p.RecoveryJailUnits {
			state.JailTier--
			state.JailRecoveryProgress = 0
			changed = true
		}
	}
	if units > 0 && (state.Cheat || state.JailTier > 0 || changed) {
		state.UpdatedHeight = height
	}
	return state, changed
}

// PenaltyCleared reports whether the row should be deleted.
func PenaltyCleared(state PenaltyState) bool {
	return state.JailTier == 0 && !state.Cheat
}

// Validate checks a stored penalty row. Progress is not bounded by the
// recovery units: governance may lower them, and the next recovery step then
// clears a row whose progress already reaches the new value.
func (s PenaltyState) Validate() error {
	if s.SchemaVersion != PenaltyStateSchemaVersionV1 || s.OperatorAddress == "" ||
		(s.Duty != shared.Duty_DUTY_WORKER && s.Duty != shared.Duty_DUTY_VERIFIER) {
		return fmt.Errorf("penalty state identity is invalid")
	}
	if PenaltyCleared(s) || s.JailTier > MaxPenaltyJailTier ||
		(s.JailTier == 0 && s.JailRecoveryProgress != 0) || (!s.Cheat && s.CheatRecoveryProgress != 0) {
		return fmt.Errorf("penalty state tier or progress is out of range")
	}
	return nil
}

// CollisionOutcome says how a NO_CAPACITY reject is counted.
type CollisionOutcome int

const (
	// CollisionCounted keeps the reject; it becomes the pending reject a later
	// accept inside the window may revoke.
	CollisionCounted CollisionOutcome = iota
	// CollisionOffset drops the reject against an accept that had not yet
	// offset one.
	CollisionOffset
)

// NoteNoCapacityReject applies the collision rule to a NO_CAPACITY reject at
// height. One accept offsets at most one such reject.
func NoteNoCapacityReject(op *PerformanceOperatorState, height, day, window uint64, bucketID []byte) CollisionOutcome {
	if op.LastAcceptHeight > 0 && height >= op.LastAcceptHeight && height-op.LastAcceptHeight <= window && !op.LastAcceptOffsetUsed {
		op.LastAcceptOffsetUsed = true
		return CollisionOffset
	}
	op.PendingNoCapacityHeight = height
	op.PendingNoCapacityDay = day
	op.PendingNoCapacityBucketId = append([]byte(nil), bucketID...)
	return CollisionCounted
}

// PendingReject is a counted NO_CAPACITY reject an accept revoked.
type PendingReject struct {
	Day      uint64
	BucketID []byte
}

// NoteAccept records an accept at height and returns the pending reject it
// revokes, if any.
func NoteAccept(op *PerformanceOperatorState, height, window uint64) (PendingReject, bool) {
	var revoked PendingReject
	found := false
	if op.PendingNoCapacityHeight > 0 && height >= op.PendingNoCapacityHeight && height-op.PendingNoCapacityHeight <= window {
		revoked = PendingReject{Day: op.PendingNoCapacityDay, BucketID: append([]byte(nil), op.PendingNoCapacityBucketId...)}
		found = true
		op.PendingNoCapacityHeight, op.PendingNoCapacityDay, op.PendingNoCapacityBucketId = 0, 0, nil
	}
	op.LastAcceptHeight = height
	op.LastAcceptOffsetUsed = found
	return revoked, found
}

// Validate checks an operator row.
func (s PerformanceOperatorState) Validate() error {
	if s.SchemaVersion != PerformanceOperatorSchemaVersionV1 || s.OperatorAddress == "" {
		return fmt.Errorf("performance operator identity is invalid")
	}
	pending := s.PendingNoCapacityHeight != 0
	if pending != (len(s.PendingNoCapacityBucketId) == shared.Hash32KeySize) || (!pending && (s.PendingNoCapacityDay != 0 || len(s.PendingNoCapacityBucketId) != 0)) {
		return fmt.Errorf("performance operator pending reject is inconsistent")
	}
	if s.AnchorPrepFrom > s.AnchorPrepUntil || (s.LastAcceptHeight == 0 && s.LastAcceptOffsetUsed) {
		return fmt.Errorf("performance operator window or accept flag is inconsistent")
	}
	return nil
}

// NoteAnchorPrep merges an overlapping preparation window and otherwise
// replaces it with the newer one.
func NoteAnchorPrep(op *PerformanceOperatorState, from, until uint64) {
	if from > until {
		return
	}
	if op.AnchorPrepUntil != 0 && from <= op.AnchorPrepUntil && until >= op.AnchorPrepFrom {
		op.AnchorPrepFrom = min(op.AnchorPrepFrom, from)
		op.AnchorPrepUntil = max(op.AnchorPrepUntil, until)
		return
	}
	op.AnchorPrepFrom, op.AnchorPrepUntil = from, until
}

// InAnchorPrep reports whether height falls in the preparation window.
func (s PerformanceOperatorState) InAnchorPrep(height uint64) bool {
	return s.AnchorPrepUntil != 0 && height >= s.AnchorPrepFrom && height <= s.AnchorPrepUntil
}

func mulDivFloor(a, b, d uint64) uint64 {
	high, low := bits.Mul64(a, b)
	if high >= d {
		return ^uint64(0)
	}
	quotient, _ := bits.Div64(high, low, d)
	return quotient
}

func checkedMulU64(a, b uint64) (uint64, bool) {
	high, low := bits.Mul64(a, b)
	return low, high != 0
}

func saturatingAddU64(a, b uint64) uint64 {
	if sum, overflow := shared.CheckedAddUint64(a, b); !overflow {
		return sum
	}
	return ^uint64(0)
}

func saturatingAddU32(a, b uint32) uint32 {
	if sum := uint64(a) + uint64(b); sum <= uint64(^uint32(0)) {
		return uint32(sum)
	}
	return ^uint32(0)
}

func saturatingIncU32(a uint32) uint32 { return saturatingAddU32(a, 1) }

func saturatingSubU64(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}
