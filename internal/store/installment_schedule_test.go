package store

import (
	"github.com/huponx/gocommon/businessday"
	"testing"
	"time"
)

func sum(ps []periodSpec, f func(periodSpec) int64, hist *bool) int64 {
	var n int64
	for _, p := range ps {
		if hist == nil || p.Historical == *hist {
			n += f(p)
		}
	}
	return n
}

func TestBuildScheduleImportedExample(t *testing.T) {
	// 30M in 6 periods, 2 paid, 20M remaining: 2 historical periods summing 10M, 4 planned summing 20M
	first := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	ps := buildSchedule(scheduleInput{Count: 6, FirstDue: first, Principal: 30_000_000, Interest: 400_000, Fee: 100_000, Imported: true, PaidCount: 2, Remaining: 20_000_000})
	if len(ps) != 6 {
		t.Fatalf("periods = %d", len(ps))
	}
	yes, no := true, false
	if got := sum(ps, func(p periodSpec) int64 { return p.Principal }, &yes); got != 10_000_000 {
		t.Errorf("historical principal = %d", got)
	}
	if got := sum(ps, func(p periodSpec) int64 { return p.Principal }, &no); got != 20_000_000 {
		t.Errorf("future principal = %d", got)
	}
	if got := sum(ps, func(p periodSpec) int64 { return p.Interest }, nil); got != 400_000 {
		t.Errorf("interest = %d", got)
	}
	if ps[0].Interest != 0 || !ps[1].Historical || ps[2].Historical || !ps[2].Due.Equal(first) {
		t.Errorf("bad split: %+v", ps)
	}
	if !ps[0].Due.Equal(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("first historical due %v", ps[0].Due)
	}
}

func TestBuildScheduleRemainingWins(t *testing.T) {
	// remaining 19.7M is not original - k x installment (20M): the typed value wins and the sums still hold
	ps := buildSchedule(scheduleInput{Count: 6, FirstDue: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), Principal: 30_000_000, Imported: true, PaidCount: 2, Remaining: 19_700_000})
	yes := true
	if got := sum(ps, func(p periodSpec) int64 { return p.Principal }, &yes); got != 10_300_000 {
		t.Errorf("historical = %d", got)
	}
	if got := sum(ps, func(p periodSpec) int64 { return p.Principal }, nil); got != 30_000_000 {
		t.Errorf("total = %d", got)
	}
}

func TestSplitEqualRoundingOnTheLast(t *testing.T) {
	got := splitEqual(100, 3)
	if got[0] != 33 || got[1] != 33 || got[2] != 34 {
		t.Errorf("split = %v", got)
	}
}

func TestAddMonthsClamps(t *testing.T) {
	jan31 := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	if got := addMonths(jan31, 1); got.Day() != 28 || got.Month() != time.February {
		t.Errorf("feb = %v", got)
	}
	if got := addMonths(jan31, 2); got.Day() != 31 || got.Month() != time.March {
		t.Errorf("mar = %v", got)
	}
	if got := addMonths(jan31, -2); got.Month() != time.November || got.Day() != 30 || got.Year() != 2025 {
		t.Errorf("back = %v", got)
	}
}

func TestValidateImport(t *testing.T) {
	for _, c := range []struct {
		paid      int
		remaining int64
		ok        bool
	}{{2, 20_000_000, true}, {0, 30_000_000, true}, {0, 29_000_000, false}, {2, 30_000_000, false}, {6, 1, false}, {-1, 1, false}, {2, 0, false}, {2, 31_000_000, false}} {
		if err := validateImport(6, c.paid, 30_000_000, c.remaining); (err == nil) != c.ok {
			t.Errorf("paid %d remaining %d: %v", c.paid, c.remaining, err)
		}
	}
}

func d(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 0, 0, 0, 0, time.UTC) }

func TestBuildScheduleMovesToWorkingDays(t *testing.T) {
	// Sat 2026-08-15 is the first due date; 2026-09-15 is a Tuesday; 2026-10-15 a Thursday that is a holiday
	// followed by Friday 16th which is a make-up Saturday-style day off too; 2026-11-15 is a Sunday
	cal := businessday.Calendar{Holidays: map[businessday.Day]struct{}{
		businessday.DayOf(d(2026, 10, 15)): {}, businessday.DayOf(d(2026, 10, 16)): {},
	}}
	ps := buildSchedule(scheduleInput{Count: 4, FirstDue: d(2026, 8, 15), Principal: 4_000, Shift: cal.Next})
	want := []time.Time{d(2026, 8, 17), d(2026, 9, 15), d(2026, 10, 19), d(2026, 11, 16)}
	for i, p := range ps {
		if !p.Due.Equal(want[i]) {
			t.Errorf("period %d due %s, want %s", p.Seq, p.Due.Format("2006-01-02"), want[i].Format("2006-01-02"))
		}
	}
}

func TestBuildScheduleDoesNotDrift(t *testing.T) {
	// the nominal date is always first + n months: a period moved to Monday 17 does not move the next ones to the 17th
	cal := businessday.Calendar{}
	ps := buildSchedule(scheduleInput{Count: 3, FirstDue: d(2026, 8, 15), Principal: 3_000, Shift: cal.Next})
	if !ps[1].Due.Equal(d(2026, 9, 15)) || !ps[2].Due.Equal(d(2026, 10, 15)) {
		t.Errorf("drift: %v %v", ps[1].Due, ps[2].Due)
	}
	// 15 October 2026 is a Thursday: nothing to move; 15 August is a Saturday
	if ps[2].Due.Weekday() != time.Thursday {
		t.Errorf("weekday %s", ps[2].Due.Weekday())
	}
}

func TestBuildScheduleKeepsHistoricalAndOffAsIs(t *testing.T) {
	first := d(2026, 12, 5) // a Saturday
	shift := businessday.Calendar{}.Next
	ps := buildSchedule(scheduleInput{Count: 6, FirstDue: first, Principal: 30_000_000, Imported: true, PaidCount: 2, Remaining: 20_000_000, Shift: shift})
	if !ps[0].Due.Equal(d(2026, 10, 5)) || !ps[1].Due.Equal(d(2026, 11, 5)) {
		t.Errorf("historical periods must keep their nominal dates: %v %v", ps[0].Due, ps[1].Due)
	}
	if !ps[2].Due.Equal(d(2026, 12, 7)) {
		t.Errorf("first planned period (Saturday) = %v, want Monday 7 December", ps[2].Due)
	}
	off := buildSchedule(scheduleInput{Count: 6, FirstDue: first, Principal: 30_000_000, Imported: true, PaidCount: 2, Remaining: 20_000_000})
	if !off[2].Due.Equal(first) {
		t.Errorf("without a shift the date stays: %v", off[2].Due)
	}
}
