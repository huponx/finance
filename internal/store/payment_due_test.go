package store

import (
	"testing"
	"time"
)

func TestNextPaymentDay(t *testing.T) {
	at := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		name  string
		today time.Time
		day   int
		want  time.Time
	}{
		{"later this month", at(11, 15), 20, at(11, 20)},
		{"today counts", at(11, 15), 15, at(11, 15)},
		{"next month", at(11, 15), 5, at(12, 5)},
		{"last day of a short month", at(2, 1), 31, at(2, 28)},
		{"short month already passed", at(2, 28).AddDate(0, 0, 1), 31, at(3, 31)},
		{"over the year", at(12, 20), 5, time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		if got := nextPaymentDue(c.today, c.day, nil); !got.Equal(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// 12 Dec 2026 is a Saturday: it moves to Monday the 14th, and on Sunday the 13th it is still ahead
	mon := func(d time.Time) time.Time {
		for d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			d = d.AddDate(0, 0, 1)
		}
		return d
	}
	if got := nextPaymentDue(at(12, 13), 12, mon); !got.Equal(at(12, 14)) {
		t.Errorf("shifted: %v", got)
	}
	if got := nextPaymentDue(at(12, 15), 12, mon); !got.Equal(time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("after the shifted date: %v", got)
	}
}

func TestStatementCycle(t *testing.T) {
	at := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	// statement on the 5th, due on the 25th: today 15 Nov is after the statement of 5 Nov (due 25 Nov), before the one of 5 Dec
	c := statementCycleOf(at(11, 15), 5, 0, 25, nil)
	if !c.Stmt.Equal(at(11, 5)) || !c.Due.Equal(at(11, 25)) || !c.NextStmt.Equal(at(12, 5)) || !c.NextDue.Equal(at(12, 25)) {
		t.Fatalf("%+v", c)
	}
	// the statement day itself closes the statement
	if c := statementCycleOf(at(11, 5), 5, 0, 25, nil); !c.Stmt.Equal(at(11, 5)) {
		t.Fatalf("on the day: %+v", c)
	}
	// statement on the 25th, due on the 15th of the next month
	c = statementCycleOf(at(11, 30), 25, 0, 15, nil)
	if !c.Stmt.Equal(at(11, 25)) || !c.Due.Equal(at(12, 15)) || !c.NextStmt.Equal(at(12, 25)) || !c.NextDue.Equal(time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("due before the statement day: %+v", c)
	}
	// the bank closes 2 days late / 3 days early; a short month keeps its last day
	if c := statementCycleOf(at(11, 15), 5, 2, 25, nil); !c.Stmt.Equal(at(11, 7)) {
		t.Fatalf("late: %+v", c)
	}
	if c := statementCycleOf(at(11, 15), 5, -3, 25, nil); !c.Stmt.Equal(at(11, 2)) {
		t.Fatalf("early: %+v", c)
	}
	if c := statementCycleOf(at(3, 10), 31, 0, 15, nil); !c.Stmt.Equal(at(2, 28)) || !c.Due.Equal(at(3, 15)) {
		t.Fatalf("short month: %+v", c)
	}
	// a due date on a day off is moved by shift
	mon := func(d time.Time) time.Time {
		for d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			d = d.AddDate(0, 0, 1)
		}
		return d
	}
	if c := statementCycleOf(at(11, 15), 5, 0, 28, mon); !c.Due.Equal(at(11, 30)) { // 28 Nov 2026 is a Saturday
		t.Fatalf("shifted: %+v", c)
	}
}
