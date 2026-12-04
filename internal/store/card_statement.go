package store

import (
	"context"
	"time"
)

// A card with a statement day owes, by the due date that follows a statement, what that statement asked: the balance of the card
// when the statement closed. Spending after it belongs to the next statement. The bank may close it a few days before or after
// its day, so the date of a statement is its day of the month plus an offset of -7..7 days.

func lastDayOf(month time.Time) int {
	return addMonths(time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC), 1).AddDate(0, 0, -1).Day()
}

// statementDate is the date the statement of the month of `month` closes.
func statementDate(month time.Time, day, offset int) time.Time {
	return time.Date(month.Year(), month.Month(), min(day, lastDayOf(month)), 0, 0, 0, 0, time.UTC).AddDate(0, 0, offset)
}

// dueAfter is the due date of the statement closed on s: the first time the due day comes after it, moved to a working day by shift (nil: kept).
func dueAfter(stmt time.Time, dueDay int, shift func(time.Time) time.Time) time.Time {
	first := time.Date(stmt.Year(), stmt.Month(), 1, 0, 0, 0, 0, time.UTC)
	for n := 0; ; n++ {
		m := addMonths(first, n)
		d := time.Date(m.Year(), m.Month(), min(dueDay, lastDayOf(m)), 0, 0, 0, 0, time.UTC)
		if d.After(stmt) {
			if shift != nil {
				d = shift(d)
			}
			return d
		}
	}
}

// statementCycle is the statement that closed last (on or before today) with its due date, and the next one that closes after today.
type statementCycle struct{ Stmt, Due, NextStmt, NextDue time.Time }

func statementCycleOf(today time.Time, day, offset, dueDay int, shift func(time.Time) time.Time) statementCycle {
	first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	var c statementCycle
	for n := -2; n <= 2; n++ {
		d := statementDate(addMonths(first, n), day, offset)
		if !d.After(today) {
			c.Stmt = d
		} else if c.NextStmt.IsZero() {
			c.NextStmt = d
		}
	}
	c.Due, c.NextDue = dueAfter(c.Stmt, dueDay, shift), dueAfter(c.NextStmt, dueDay, shift)
	return c
}

// chargesSince is what was put on the card after the day `stmt`: the debit entries dated later, without the opening balance and the
// adjustments (they are what the card owed already) and without an entry that was reversed or is the reversal of one.
func (s *Store) chargesSince(ctx context.Context, accountID string, stmt time.Time) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(e.amount_minor), 0)::bigint FROM finance_ledger_entries e
		WHERE e.account_id = $1::uuid AND e.direction = 'debit' AND e.occurred_on > $2 AND e.entry_type NOT IN ('opening_balance', 'adjustment')
		AND e.reverses_entry_id IS NULL AND NOT EXISTS (SELECT 1 FROM finance_ledger_entries r WHERE r.reverses_entry_id = e.id)`, accountID, stmt).Scan(&n)
	return n, wrapDB(err)
}
