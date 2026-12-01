package store

import (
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
