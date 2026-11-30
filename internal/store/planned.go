package store

import (
	"context"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// plannedDueFrom is what the due notification of planned transactions reads: a planned transaction that is not voided,
// of a workspace that wants these notifications, whose date is today of its workspace (time zone) or before, and that has
// not been told yet: the due day once, and overdue (a later day, still planned) once. $1 is now.
const plannedDueFrom = `FROM finance_transactions t LEFT JOIN finance_settings st ON st.workspace_id = t.workspace_id
	WHERE t.status = 'planned' AND t.voided_at IS NULL AND COALESCE(st.notify_planned_due, true)
	  AND t.occurred_on <= ($1::timestamptz AT TIME ZONE COALESCE(st.timezone, '` + DefaultTimezone + `'))::date
	  AND (t.due_notified_at IS NULL
	       OR (t.occurred_on < ($1::timestamptz AT TIME ZONE COALESCE(st.timezone, '` + DefaultTimezone + `'))::date AND t.overdue_notified_at IS NULL))`

// PlannedDueIDs returns up to limit ids, after afterID in id order, of the planned transactions to announce at now. It
// never loads them all: the caller pages with the last id it got.
func (s *Store) PlannedDueIDs(ctx context.Context, now time.Time, afterID string, limit int) ([]string, error) {
	if afterID == "" {
		afterID = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.pool.Query(ctx, `SELECT t.id::text `+plannedDueFrom+` AND t.id > $2::uuid ORDER BY t.id LIMIT $3`, now, afterID, limit)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, id)
	}
	return out, wrapDB(rows.Err())
}

// Planned states of a due notification.
const (
	PlannedStateDue     = "due"
	PlannedStateOverdue = "overdue"
)

// PlannedDue is a planned transaction to announce.
type PlannedDue struct {
	WorkspaceID string
	ID          string
	Type        string
	Currency    string
	Note        string
	Amount      int64
	// Date is the planned date; State is overdue when it is before today of the workspace, due otherwise.
	Date  time.Time
	State string
	// Viewers are the members who can see an account of the transaction.
	Viewers []string
}

// AnnouncePlannedDue announces one planned transaction in its own database transaction. It locks the row (FOR UPDATE
// SKIP LOCKED) and checks the conditions again, so another worker that holds it, or a row completed or voided meanwhile,
// is skipped (announced false). send delivers the notification; only when it succeeds the row is marked, so a failed send
// rolls back and is retried at the next run. It never touches the ledger.
func (s *Store) AnnouncePlannedDue(ctx context.Context, now time.Time, id string, send func(context.Context, PlannedDue) error) (announced bool, err error) {
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var p PlannedDue
		var local time.Time
		var from, to, acct string
		err := tx.QueryRow(ctx, `SELECT t.workspace_id::text, t.id::text, t.type, t.currency, t.note, t.amount_minor, t.occurred_on,
			($1::timestamptz AT TIME ZONE COALESCE(st.timezone, '`+DefaultTimezone+`'))::date,
			COALESCE(t.account_id::text, ''), COALESCE(t.from_account_id::text, ''), COALESCE(t.to_account_id::text, '')
			`+plannedDueFrom+` AND t.id = $2::uuid FOR UPDATE OF t SKIP LOCKED`, now, id).
			Scan(&p.WorkspaceID, &p.ID, &p.Type, &p.Currency, &p.Note, &p.Amount, &p.Date, &local, &acct, &from, &to)
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		p.State = PlannedStateDue
		if p.Date.Before(local) {
			p.State = PlannedStateOverdue
		}
		seen := map[string]bool{}
		for _, a := range []string{acct, from, to} {
			if a == "" {
				continue
			}
			ids, err := s.AccountViewers(ctx, p.WorkspaceID, a)
			if err != nil {
				return err
			}
			for _, u := range ids {
				if !seen[u] {
					seen[u] = true
					p.Viewers = append(p.Viewers, u)
				}
			}
		}
		sort.Strings(p.Viewers)
		if err := send(ctx, p); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_transactions SET due_notified_at = COALESCE(due_notified_at, now()),
			overdue_notified_at = CASE WHEN $2 = 'overdue' THEN now() ELSE overdue_notified_at END WHERE id = $1::uuid`, p.ID, p.State); err != nil {
			return err
		}
		announced = true
		return nil
	})
	return announced, err
}
