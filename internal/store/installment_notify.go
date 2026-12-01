package store

import (
	"context"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// installmentDueFrom is what the due notification of installment periods reads: a period still to pay (planned, charged or
// partially paid) of an active plan, of a workspace that wants these notifications, due today of its workspace (time
// zone) or before, and not told yet: the due day once, and overdue (a later day, still open) once. $1 is now.
const installmentDueFrom = `FROM finance_installment_periods p JOIN finance_installment_plans pl ON pl.id = p.plan_id
	LEFT JOIN finance_settings st ON st.workspace_id = p.workspace_id
	WHERE pl.status = 'active' AND p.status IN ('planned', 'charged', 'partially_paid') AND NOT p.historical AND COALESCE(st.notify_installment, true)
	  AND p.due_on <= ($1::timestamptz AT TIME ZONE COALESCE(st.timezone, '` + DefaultTimezone + `'))::date
	  AND (p.due_notified_at IS NULL
	       OR (p.due_on < ($1::timestamptz AT TIME ZONE COALESCE(st.timezone, '` + DefaultTimezone + `'))::date AND p.overdue_notified_at IS NULL))`

// InstallmentDueIDs returns up to limit period ids, after afterID in id order, to announce at now.
func (s *Store) InstallmentDueIDs(ctx context.Context, now time.Time, afterID string, limit int) ([]string, error) {
	if afterID == "" {
		afterID = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.pool.Query(ctx, `SELECT p.id::text `+installmentDueFrom+` AND p.id > $2::uuid ORDER BY p.id LIMIT $3`, now, afterID, limit)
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

// InstallmentDue is a period to announce.
type InstallmentDue struct {
	WorkspaceID string
	PlanID      string
	PeriodID    string
	PlanName    string
	Account     string
	Currency    string
	Seq, Count  int
	Due         time.Time
	// Remaining is what is left to pay of the period; AmountDue its whole amount.
	Remaining, AmountDue int64
	// State is PlannedStateOverdue when the due date is before today of the workspace, PlannedStateDue otherwise.
	State string
	// Viewers are the members who can see the card.
	Viewers []string
}

// AnnounceInstallmentDue announces one period in its own database transaction, like AnnouncePlannedDue: the row is locked
// (FOR UPDATE SKIP LOCKED) and the conditions are checked again; only when send succeeds the period is marked. It never
// touches the ledger.
func (s *Store) AnnounceInstallmentDue(ctx context.Context, now time.Time, id string, send func(context.Context, InstallmentDue) error) (announced bool, err error) {
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var d InstallmentDue
		var local time.Time
		var paid, waived int64
		var status, accountID string
		err := tx.QueryRow(ctx, `SELECT p.workspace_id::text, pl.id::text, p.id::text, pl.name, pl.currency, p.seq, pl.installment_count, p.due_on,
			p.amount_due_minor, p.paid_minor, p.waived_minor, p.status, pl.account_id::text, ($1::timestamptz AT TIME ZONE COALESCE(st.timezone, '`+DefaultTimezone+`'))::date
			`+installmentDueFrom+` AND p.id = $2::uuid FOR UPDATE OF p SKIP LOCKED`, now, id).
			Scan(&d.WorkspaceID, &d.PlanID, &d.PeriodID, &d.PlanName, &d.Currency, &d.Seq, &d.Count, &d.Due, &d.AmountDue, &paid, &waived, &status, &accountID, &local)
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		d.Remaining = d.AmountDue - paid - waived
		d.State = PlannedStateDue
		if d.Due.Before(local) {
			d.State = PlannedStateOverdue
		}
		if err := tx.QueryRow(ctx, `SELECT name FROM finance_accounts WHERE id = $1::uuid`, accountID).Scan(&d.Account); err != nil {
			return err
		}
		if d.Viewers, err = s.AccountViewers(ctx, d.WorkspaceID, accountID); err != nil {
			return err
		}
		sort.Strings(d.Viewers)
		if err := send(ctx, d); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_installment_periods SET due_notified_at = COALESCE(due_notified_at, now()),
			overdue_notified_at = CASE WHEN $2 = 'overdue' THEN now() ELSE overdue_notified_at END WHERE id = $1::uuid`, d.PeriodID, d.State); err != nil {
			return err
		}
		announced = true
		return nil
	})
	return announced, err
}
