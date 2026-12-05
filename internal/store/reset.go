package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// ResetWorkspace deletes everything the workspace holds in Finance. With remove false it gives the workspace back the
// settings of a new one: it is for a personal workspace that starts again (the workspace service decides that; the
// shared system categories, which have no workspace, stay). With remove true the workspace is being deleted: its
// settings go too and nothing is recreated. One transaction, so a failure leaves the data as it was; running it again
// on an empty (or unknown) workspace changes nothing. The delete triggers of the ledger, the savings entries and the
// budget rules are open for this workspace and this transaction only (SET LOCAL finance.reset_workspace, V92/V94).
//
// No foreign key leads from finance to the workspace any more, so nothing cascades from it: every table that has a
// workspace_id is listed (TestRemoveWorkspaceLeavesNothing checks the list against the schema), children before parents.
func (s *Store) ResetWorkspace(ctx context.Context, workspaceID string, remove bool) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('finance.reset_workspace', $1, true)`, workspaceID); err != nil {
			return err
		}
		steps := []string{
			`DELETE FROM finance_transaction_events WHERE workspace_id = $1`,
			`DELETE FROM finance_transaction_sources WHERE workspace_id = $1`,
			`DELETE FROM finance_ledger_entries WHERE workspace_id = $1`,
			`DELETE FROM finance_savings_entries WHERE workspace_id = $1`,
			`DELETE FROM finance_installment_settlements WHERE workspace_id = $1`,
			`DELETE FROM finance_installment_payments WHERE workspace_id = $1`,
			`DELETE FROM finance_installment_periods WHERE workspace_id = $1`,
			`DELETE FROM finance_installment_plans WHERE workspace_id = $1`,
			`DELETE FROM finance_transaction_splits WHERE workspace_id = $1`,
			`DELETE FROM finance_transactions WHERE workspace_id = $1`,
			`DELETE FROM finance_debt_schedule WHERE workspace_id = $1`,
			`DELETE FROM finance_debt_rate_steps WHERE workspace_id = $1`,
			`DELETE FROM finance_debt_adjustments WHERE workspace_id = $1`,
			`DELETE FROM finance_debt_payments WHERE workspace_id = $1`,
			`DELETE FROM finance_debts WHERE workspace_id = $1`,
			`DELETE FROM finance_savings_goal_access WHERE goal_id IN (SELECT id FROM finance_savings_goals WHERE workspace_id = $1)`,
			`DELETE FROM finance_savings_goals WHERE workspace_id = $1`,
			`DELETE FROM finance_budget_rules WHERE workspace_id = $1`,
			`DELETE FROM finance_account_access WHERE account_id IN (SELECT id FROM finance_accounts WHERE workspace_id = $1)`,
			`DELETE FROM finance_accounts WHERE workspace_id = $1`,
			// the categories of the workspace itself, not the shared system ones (workspace_id IS NULL)
			`DELETE FROM finance_workspace_hidden_categories WHERE workspace_id = $1`,
			`DELETE FROM finance_category_names WHERE workspace_id = $1`,
			`DELETE FROM finance_categories WHERE workspace_id = $1`,
			`DELETE FROM finance_user_usage WHERE workspace_id = $1`,
			`DELETE FROM finance_idempotency_keys WHERE workspace_id = $1`,
			`DELETE FROM finance_notification_log WHERE workspace_id = $1`,
			`DELETE FROM finance_settings WHERE workspace_id = $1`,
		}
		if !remove {
			// the settings come back with their defaults (EnsureWorkspace does the same on first use)
			steps = append(steps, `INSERT INTO finance_settings (workspace_id) VALUES ($1) ON CONFLICT DO NOTHING`)
		}
		for _, q := range steps {
			if _, err := tx.Exec(ctx, q, workspaceID); err != nil {
				return err
			}
		}
		return nil
	})
}
