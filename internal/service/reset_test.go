package service

import (
	"context"
	"testing"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

// rows returns the rows of a table of the workspace.
func (e *tenv) rows(table, ws string) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table+` WHERE workspace_id = $1`, ws).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// seed fills a workspace with one of everything a reset has to delete.
func (e *tenv) seed(ctx context.Context, ws string) {
	e.t.Helper()
	a := e.account(ctx, ws, "Cash", cash, 1_000_000)
	b := e.account(ctx, ws, "Bank", bank, 500_000)
	pets, err := e.svc.CreateCategory(ctx, &financev1.CreateCategoryRequest{WorkspaceId: ws, Kind: financev1.CategoryKind_CATEGORY_KIND_EXPENSE, Name: "Pets"})
	e.ok(err)
	e.expense(ctx, ws, a.Id, 50_000, pets.Category.Id)
	e.income(ctx, ws, b.Id, 20_000, e.cat(ws, "Salary"))
	e.transfer(ctx, ws, a.Id, b.Id, 10_000, nil)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	e.imported(ctx, ws, c.Id)
	goal := e.goal(ctx, ws, "House", 5_000_000)
	e.mustContribute(ctx, ws, goal.Id, a.Id, 100_000)
	_, err = e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: financev1.DebtKind_DEBT_KIND_BORROW,
		Counterparty: "Friend", PrincipalMinor: 200_000, AccountId: a.Id, OpenedOn: "2026-11-01"})
	e.ok(err)
	// a rule that covered a past month: the guard of the budget rules refuses its delete outside a reset
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO finance_budget_rules (workspace_id, amount_minor, effective_from, effective_to, created_by)
		SELECT $1, 10000000, '2026-08-01', '2026-10-01', created_by FROM finance_accounts WHERE workspace_id = $1 LIMIT 1`, ws); err != nil {
		e.t.Fatal(err)
	}
}

var financeTables = []string{"finance_accounts", "finance_transactions", "finance_ledger_entries", "finance_savings_goals",
	"finance_savings_entries", "finance_debts", "finance_installment_plans", "finance_installment_periods", "finance_budget_rules", "finance_categories", "finance_user_usage", "finance_idempotency_keys"}

func TestResetWorkspaceData(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	u2, ctx2 := e.user("b")
	other := e.personal(u2)
	e.seed(ctx, ws)
	e.seed(ctx2, other)
	if _, err := e.svc.UpdateSettings(ctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Currency: "USD"}); err != nil {
		t.Fatal(err)
	}
	var system int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id IS NULL`).Scan(&system))
	kept := map[string]int{}
	for _, tb := range financeTables {
		kept[tb] = e.rows(tb, other)
		if e.rows(tb, ws) == 0 && tb != "finance_user_usage" {
			t.Fatalf("seed left %s empty", tb)
		}
	}

	for i := 0; i < 2; i++ { // the second run is a no-op that still succeeds
		if _, err := e.svc.ResetWorkspaceData(context.Background(), &financev1.ResetWorkspaceDataRequest{WorkspaceId: ws}); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	for _, tb := range financeTables {
		if n := e.rows(tb, ws); n != 0 {
			t.Errorf("%s: %d rows left", tb, n)
		}
		if n := e.rows(tb, other); n != kept[tb] {
			t.Errorf("%s of another workspace: %d rows, want %d", tb, n, kept[tb])
		}
	}
	var after int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_categories WHERE workspace_id IS NULL`).Scan(&after))
	if after != system {
		t.Errorf("system categories: %d, want %d", after, system)
	}
	var cur string
	e.ok(e.pool.QueryRow(context.Background(), `SELECT currency FROM finance_settings WHERE workspace_id = $1`, ws).Scan(&cur))
	if cur != "VND" {
		t.Errorf("settings come back with the defaults: currency %q", cur)
	}

	// the workspace is usable again, and the other one reconciles as before
	a := e.account(ctx, ws, "New", cash, 1_000)
	if e.balance(ctx, ws, a.Id) != 1_000 {
		t.Error("new account")
	}
	e.reconcile(ws)
	e.reconcile(other)
}

func TestResetWorkspaceDataInvalid(t *testing.T) {
	e := newEnv(t)
	_, err := e.svc.ResetWorkspaceData(context.Background(), &financev1.ResetWorkspaceDataRequest{WorkspaceId: "x"})
	e.want(err, codes.InvalidArgument, "not a uuid")
}
