package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// ResetWorkspace deletes everything the workspace holds in Finance and gives it back the settings of a new one. It is
// for a personal workspace that starts again (the workspace service decides that; the shared system categories, which
// have no workspace, stay). One transaction, so a failure leaves the data as it was; running it again on an empty
// workspace changes nothing. The delete triggers of the ledger, the savings entries and the budget rules are open for
// this workspace and this transaction only (SET LOCAL finance.reset_workspace, V92).
func (s *Store) ResetWorkspace(ctx context.Context, workspaceID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('finance.reset_workspace', $1, true)`, workspaceID); err != nil {
			return err
		}
		// Children before parents; what cascades (splits, periods, installment payments and settlements, goal and
		// account access, debt schedules, hidden categories) is not listed.
		steps := []string{
			`DELETE FROM finance_transaction_events WHERE workspace_id = $1`,
			`DELETE FROM finance_transaction_sources WHERE workspace_id = $1`,
			`DELETE FROM finance_ledger_entries WHERE workspace_id = $1`,
			`DELETE FROM finance_savings_entries WHERE workspace_id = $1`,
			`DELETE FROM finance_installment_plans WHERE workspace_id = $1`,
			`DELETE FROM finance_transactions WHERE workspace_id = $1`,
			`DELETE FROM finance_debt_adjustments WHERE workspace_id = $1`,
			`DELETE FROM finance_debt_payments WHERE workspace_id = $1`,
			`DELETE FROM finance_debts WHERE workspace_id = $1`,
			`DELETE FROM finance_savings_goals WHERE workspace_id = $1`,
			`DELETE FROM finance_budget_rules WHERE workspace_id = $1`,
			`DELETE FROM finance_accounts WHERE workspace_id = $1`,
			// the categories of the workspace itself, not the shared system ones (workspace_id IS NULL)
			`DELETE FROM finance_category_names WHERE workspace_id = $1`,
			`DELETE FROM finance_categories WHERE workspace_id = $1`,
			`DELETE FROM finance_user_usage WHERE workspace_id = $1`,
			`DELETE FROM finance_idempotency_keys WHERE workspace_id = $1`,
			`DELETE FROM finance_notification_log WHERE workspace_id = $1`,
			// the settings come back with their defaults (EnsureWorkspace does the same on first use)
			`DELETE FROM finance_settings WHERE workspace_id = $1`,
			`INSERT INTO finance_settings (workspace_id) VALUES ($1) ON CONFLICT DO NOTHING`,
		}
		for _, q := range steps {
			if _, err := tx.Exec(ctx, q, workspaceID); err != nil {
				return err
			}
		}
		return nil
	})
}
