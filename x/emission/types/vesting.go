package types

import (
	"fmt"
	"time"
)

// maxVestingUnix is 9999-12-31T23:59:59Z, the end of the calendar the month
// arithmetic is defined on.
const maxVestingUnix = int64(253_402_300_799)

// VestingTerms are the terms of one genesis grant. Nothing vests up to and
// including the end of the cliff; after that Total is released in LinearMonths
// equal monthly steps.
type VestingTerms struct {
	Total        uint64
	StartUnix    int64
	CliffMonths  uint32
	LinearMonths uint32
}

// VestedAmount is the cumulative amount released at nowUnix:
//
//	k = whole UTC calendar months since the start, minus CliffMonths
//	floor(Total * min(k, LinearMonths) / LinearMonths)
//
// The last step releases exactly Total, whatever the rounding before it.
func (v VestingTerms) VestedAmount(nowUnix int64) (uint64, error) {
	if v.LinearMonths == 0 {
		return 0, fmt.Errorf("the linear release has zero months")
	}
	for _, unix := range []int64{v.StartUnix, nowUnix} {
		if unix < 0 || unix > maxVestingUnix {
			return 0, fmt.Errorf("unix time %d is outside the vesting calendar", unix)
		}
	}
	months := elapsedMonthsUTC(v.StartUnix, nowUnix)
	if months <= uint64(v.CliffMonths) {
		return 0, nil
	}
	steps := min(months-uint64(v.CliffMonths), uint64(v.LinearMonths))
	return mulDivFloor(v.Total, steps, uint64(v.LinearMonths)), nil
}

// Claimable is the vested amount that was not released yet.
func (v VestingTerms) Claimable(released uint64, nowUnix int64) (uint64, error) {
	vested, err := v.VestedAmount(nowUnix)
	if err != nil {
		return 0, err
	}
	if released > vested {
		return 0, fmt.Errorf("released %d exceeds the vested %d", released, vested)
	}
	return vested - released, nil
}

// elapsedMonthsUTC counts the monthly anniversaries of start that now has
// reached. An anniversary has the day of month and time of day of start; in a
// month too short for that day it is the last day. Every anniversary is
// derived from start, so a short month does not shift the later ones.
func elapsedMonthsUTC(startUnix, nowUnix int64) uint64 {
	if nowUnix <= startUnix {
		return 0
	}
	start, now := time.Unix(startUnix, 0).UTC(), time.Unix(nowUnix, 0).UTC()
	months := (now.Year()-start.Year())*12 + int(now.Month()) - int(start.Month())
	lastDay := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	hour, minute, second := start.Clock()
	anniversary := time.Date(now.Year(), now.Month(), min(start.Day(), lastDay), hour, minute, second, 0, time.UTC)
	if now.Before(anniversary) {
		months--
	}
	return uint64(months)
}
