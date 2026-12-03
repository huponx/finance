package store

import (
	"context"
	"errors"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// NotificationLogTTL is how long the log of sent alerts is kept.
const NotificationLogTTL = 90 * 24 * time.Hour

// defaultNotifySettings are what a workspace without a settings row reads.
func defaultNotifySettings() *financev1.NotificationSettings {
	return &financev1.NotificationSettings{Budget: true, DebtDue: true, AccountAccess: true, MemberActivity: false, PlannedDue: true, Savings: true, Installments: true}
}

// NotifySettings returns the notification switches of the workspace (the defaults without a row).
func (s *Store) NotifySettings(ctx context.Context, workspaceID string) (*financev1.NotificationSettings, error) {
	n := &financev1.NotificationSettings{}
	err := s.pool.QueryRow(ctx, `SELECT notify_budget, notify_debt_due, notify_account_access, notify_member_activity, notify_planned_due, notify_savings, notify_installment
		FROM finance_settings WHERE workspace_id = $1`, workspaceID).Scan(&n.Budget, &n.DebtDue, &n.AccountAccess, &n.MemberActivity, &n.PlannedDue, &n.Savings, &n.Installments)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaultNotifySettings(), nil
	}
	return n, wrapDB(err)
}

// SetNotifySettings stores the six switches (the row is created when it does not exist).
func (s *Store) SetNotifySettings(ctx context.Context, workspaceID string, n *financev1.NotificationSettings) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO finance_settings (workspace_id, notify_budget, notify_debt_due, notify_account_access, notify_member_activity, notify_planned_due, notify_savings, notify_installment)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (workspace_id) DO UPDATE SET notify_budget = EXCLUDED.notify_budget, notify_debt_due = EXCLUDED.notify_debt_due,
			notify_account_access = EXCLUDED.notify_account_access, notify_member_activity = EXCLUDED.notify_member_activity,
			notify_planned_due = EXCLUDED.notify_planned_due, notify_savings = EXCLUDED.notify_savings,
			notify_installment = EXCLUDED.notify_installment`,
		workspaceID, n.GetBudget(), n.GetDebtDue(), n.GetAccountAccess(), n.GetMemberActivity(), n.GetPlannedDue(), n.GetSavings(), n.GetInstallments())
	return wrapDB(err)
}

// ClaimNotification records that an alert is about to be sent and reports whether the caller is the one that must send
// it: the first inserter of (workspace, key, period) wins, so replicas and restarts never send the same alert twice.
func (s *Store) ClaimNotification(ctx context.Context, workspaceID, key, period string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `INSERT INTO finance_notification_log (workspace_id, key, period) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		workspaceID, key, period)
	if err != nil {
		return false, wrapDB(err)
	}
	return tag.RowsAffected() == 1, nil
}

// PurgeNotificationLog deletes the log rows older than 90 days.
func (s *Store) PurgeNotificationLog(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM finance_notification_log WHERE sent_at < now() - make_interval(secs => $1)`, NotificationLogTTL.Seconds())
	return tag.RowsAffected(), wrapDB(err)
}

// ---- what the notifications read ----

// BudgetFigure is a budget in force this month and what was spent against it.
type BudgetFigure struct {
	// CategoryID is empty for the workspace budget.
	CategoryID string
	// Category is the name of the category; empty for the workspace budget.
	Category string
	Currency string
	Budget   int64
	Spent    int64
}

// CurrentBudgetFigures returns, for the current month only, the workspace budget and the budget of every category that has
// one, with the figures the budgets screen shows (the family overview scope of the actor's workspace).
func (s *Store) CurrentBudgetFigures(ctx context.Context, a Actor) ([]BudgetFigure, error) {
	mb, err := s.monthBudget(ctx, a, s.currentMonth())
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	rows, err := s.pool.Query(ctx, `SELECT c.id::text, c.name FROM finance_categories c WHERE `+visibleSQL+` AND c.kind = 'expense'`, a.WorkspaceID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, wrapDB(err)
		}
		names[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	var out []BudgetFigure
	for cat, r := range mb.Rules {
		spent := mb.Spent[cat]
		if cat == "" {
			spent = mb.Total
		}
		out = append(out, BudgetFigure{CategoryID: cat, Category: names[cat], Currency: mb.Currency, Budget: r.Amount, Spent: spent})
	}
	return out, nil
}

// MemberIDs lists the users of a workspace, optionally without one of them.
func (s *Store) MemberIDs(ctx context.Context, workspaceID, except string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_id::text FROM workspace_members WHERE workspace_id = $1 AND user_id::text <> $2 ORDER BY user_id`, workspaceID, except)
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

// WorkspaceName is the name of a workspace (empty for a personal one).
func (s *Store) WorkspaceName(ctx context.Context, workspaceID string) (string, error) {
	var n string
	err := s.pool.QueryRow(ctx, `SELECT name FROM workspace_workspaces WHERE id = $1`, workspaceID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return n, wrapDB(err)
}

// UserName is the display name of a user of identity.
func (s *Store) UserName(ctx context.Context, userID string) (string, error) {
	var n string
	err := s.pool.QueryRow(ctx, `SELECT name FROM identity_users WHERE id = $1`, userID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return n, wrapDB(err)
}

// SharedAccountNames returns the names of the accounts and whether every one of them is shared (visible to the whole
// workspace): only then may an event about them be told to the other members.
func (s *Store) SharedAccountNames(ctx context.Context, workspaceID string, ids ...string) (names []string, allShared bool, err error) {
	allShared = len(ids) > 0
	for _, id := range ids {
		var name, vis string
		if err := s.pool.QueryRow(ctx, `SELECT name, visibility FROM finance_accounts WHERE workspace_id = $1 AND id::text = $2`, workspaceID, id).Scan(&name, &vis); err != nil {
			return nil, false, wrapDB(err)
		}
		names = append(names, name)
		allShared = allShared && vis == "shared"
	}
	return names, allShared, nil
}

// DueDebt is an open debt that falls due soon or is overdue.
type DueDebt struct {
	WorkspaceID  string
	ID           string
	Kind         string // lend | borrow
	Counterparty string
	Currency     string
	Outstanding  int64
	DueOn        time.Time
	AccountID    string
}

// nextDebtDueSQL is the date a debt is next due: the first row of its schedule that the principal paid does not cover
// yet, else its own due date. The schedule is informational (reminders only), it is never a second ledger.
const nextDebtDueSQL = `COALESCE((SELECT min(s.due_on) FROM finance_debt_schedule s WHERE s.debt_id = d.id AND s.status <> 'cancelled'
	AND (SELECT sum(s2.principal_minor) FROM finance_debt_schedule s2 WHERE s2.debt_id = d.id AND s2.seq <= s.seq AND s2.status <> 'cancelled')
		> COALESCE((SELECT sum(p.principal_minor) FROM finance_debt_payments p WHERE p.debt_id = d.id AND p.voided_at IS NULL), 0)), d.due_on)`

// DueDebts selects the open debts (not voided, something outstanding) of the workspaces that want debt notifications
// whose due date is on or before today + days. today is a date (UTC midnight).
func (s *Store) DueDebts(ctx context.Context, today time.Time, days int) ([]DueDebt, error) {
	rows, err := s.pool.Query(ctx, `SELECT d.workspace_id::text, d.id::text, d.kind, d.counterparty, d.currency, `+outstandingSQL+`, `+nextDebtDueSQL+`, d.account_id::text
		FROM finance_debts d LEFT JOIN finance_settings st ON st.workspace_id = d.workspace_id
		WHERE d.voided_at IS NULL AND `+nextDebtDueSQL+` IS NOT NULL AND `+nextDebtDueSQL+` <= $1::date + $2::int
		  AND COALESCE(st.notify_debt_due, true) AND `+outstandingSQL+` > 0
		ORDER BY d.workspace_id, d.due_on, d.id`, today, days)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []DueDebt
	for rows.Next() {
		var d DueDebt
		if err := rows.Scan(&d.WorkspaceID, &d.ID, &d.Kind, &d.Counterparty, &d.Currency, &d.Outstanding, &d.DueOn, &d.AccountID); err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, d)
	}
	return out, wrapDB(rows.Err())
}

// AccountViewers lists the members of the workspace who can see the account (the ones a debt of it is shown to).
func (s *Store) AccountViewers(ctx context.Context, workspaceID, accountID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT m.user_id::text FROM workspace_members m JOIN finance_accounts a ON a.id = $2::uuid AND a.workspace_id = m.workspace_id
		WHERE m.workspace_id = $1 AND `+canViewFor("a", "m.user_id")+` ORDER BY m.user_id`, workspaceID, accountID)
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
