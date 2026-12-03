package store

import (
	"context"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
)

// Reminder states of a savings goal (the `state` of the courier event finance.savings_reminder).
const (
	SavingsMonthly   = "monthly"   // the reminder day of the month
	SavingsDeadline  = "deadline"  // the target date is within SavingsDeadlineDays
	SavingsOverdue   = "overdue"   // the target date passed and the goal is not complete
	SavingsBehind    = "behind"    // the goal holds less than the plan of the month
	SavingsCompleted = "completed" // the goal holds its target (sent after the write, not by the job)
)

// SavingsDeadlineDays is how many days before its target date a goal is announced.
const SavingsDeadlineDays = 7

// SavingsReminder is a reminder the job may send: the goal, the state and the period that makes it once (a month for a
// monthly or behind reminder, the target date for a deadline or overdue one).
type SavingsReminder struct {
	WorkspaceID, GoalID, Name, Currency string
	State, Period, DueOn                string
	Allocated, Target                   int64
	Percent                             int
}

// Key is the key of the log of sent alerts (and of courier): one per goal and state.
func (r SavingsReminder) Key() string { return "savings:" + r.GoalID + ":" + r.State }

// SavingsReminders lists the reminders due at `now` for the active goals of the workspaces that want them. "Today" is
// the day of the time zone of each workspace. It reads only: the caller claims each one before it sends it.
func (s *Store) SavingsReminders(ctx context.Context, now time.Time) ([]SavingsReminder, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+goalCols+`, g.workspace_id::text, COALESCE(st.timezone, $1),
		COALESCE((SELECT sum(`+allocSQL+`) FROM finance_savings_entries x WHERE x.goal_id = g.id), 0)::bigint
		FROM finance_savings_goals g LEFT JOIN finance_settings st ON st.workspace_id = g.workspace_id
		WHERE g.archived_at IS NULL AND g.used_at IS NULL AND COALESCE(st.notify_savings, true) ORDER BY g.workspace_id, g.id`, DefaultTimezone)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []SavingsReminder
	for rows.Next() {
		var g goalRow
		var ws, tz string
		var held int64
		if err := rows.Scan(&g.ID, &g.Name, &g.Note, &g.Currency, &g.Target, &g.Monthly, &g.ReminderDay, &g.Start, &g.TargetDate, &g.Visibility,
			&g.OwnerID, &g.CompletedAt, &g.UsedAt, &g.ArchivedAt, &g.Version, &ws, &tz, &held); err != nil {
			return nil, wrapDB(err)
		}
		if held >= g.Target {
			continue // complete: nothing to remind of
		}
		today := localDate(now, location(tz))
		pace, _ := paceOf(g, held, today)
		month := today.Format("2006-01")
		base := SavingsReminder{WorkspaceID: ws, GoalID: g.ID, Name: g.Name, Currency: g.Currency, Allocated: held, Target: g.Target,
			Percent: int(mulDiv(held, 100, g.Target, false))}
		if g.TargetDate != nil {
			base.DueOn = formatDate(*g.TargetDate)
		}
		add := func(state, period string) {
			r := base
			r.State, r.Period = state, period
			out = append(out, r)
		}
		if g.ReminderDay > 0 && today.Day() == g.ReminderDay {
			add(SavingsMonthly, month)
		}
		if g.TargetDate != nil {
			switch days := int(g.TargetDate.Sub(today).Hours() / 24); {
			case days < 0:
				add(SavingsOverdue, base.DueOn)
			case days <= SavingsDeadlineDays:
				add(SavingsDeadline, base.DueOn)
			}
		}
		if pace == financev1.SavingsPace_SAVINGS_PACE_BEHIND {
			add(SavingsBehind, month)
		}
	}
	return out, wrapDB(rows.Err())
}
