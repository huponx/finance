package service

import (
	"context"
	"testing"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

// Budgets are effective-dated: changing one never rewrites an earlier month.
func TestBudgetsAreEffectiveDated(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	set := func(amount int64, from string) error {
		_, err := e.svc.SetCategoryBudget(ctx, &financev1.SetCategoryBudgetRequest{WorkspaceId: ws, CategoryId: food, AmountMinor: amount, EffectiveFrom: from})
		return err
	}
	list := func(month string) *financev1.ListBudgetsResponse {
		r, err := e.svc.ListBudgets(ctx, &financev1.ListBudgetsRequest{WorkspaceId: ws, Month: month})
		e.ok(err)
		return r
	}
	line := func(r *financev1.ListBudgetsResponse) *financev1.BudgetLine {
		for _, l := range r.Categories {
			if l.CategoryId == food {
				return l
			}
		}
		t.Fatal("no food line")
		return nil
	}
	// November (the current month) 5m, then December changed to 7m
	e.ok(set(5_000_000, "2026-11"))
	e.ok(set(7_000_000, "2026-12"))
	if l := line(list("2026-11")); !l.HasBudget || l.BudgetMinor != 5_000_000 {
		t.Errorf("November reads %d, want 5000000", l.BudgetMinor)
	}
	if l := line(list("2026-12")); l.BudgetMinor != 7_000_000 || l.EffectiveFrom != "2026-12-01" {
		t.Errorf("December reads %d from %s", l.BudgetMinor, l.EffectiveFrom)
	}
	if l := line(list("2027-03")); l.BudgetMinor != 7_000_000 {
		t.Errorf("March reads %d, the rule applies until changed", l.BudgetMinor)
	}
	if l := line(list("2026-10")); l.HasBudget {
		t.Error("October has a budget from before it started")
	}
	// a rule cannot start in a past month
	e.want(set(1, "2026-10"), codes.FailedPrecondition, "past month")
	// history: two periods, no gap, no overlap
	h, err := e.svc.ListBudgetHistory(ctx, &financev1.ListBudgetHistoryRequest{WorkspaceId: ws, CategoryId: food})
	e.ok(err)
	if len(h.Rules) != 2 || h.Rules[1].EffectiveTo != "2026-12-01" || h.Rules[0].EffectiveFrom != "2026-12-01" || h.Rules[0].EffectiveTo != "" {
		t.Errorf("history %+v", h.Rules)
	}
	// a rule not yet started can be replaced; the running one is only closed
	e.ok(set(8_000_000, "2026-12"))
	if l := line(list("2026-12")); l.BudgetMinor != 8_000_000 {
		t.Errorf("December reads %d after replacing the future rule", l.BudgetMinor)
	}
	if l := line(list("2026-11")); l.BudgetMinor != 5_000_000 {
		t.Errorf("November changed to %d", l.BudgetMinor)
	}
	// the database refuses to rewrite or delete a rule that covered a past month
	if _, err := e.pool.Exec(ctxBG, `UPDATE finance_budget_rules SET amount_minor = 1 WHERE workspace_id::text = $1`, ws); err == nil {
		t.Error("the amount of a rule was updated")
	}
	// a rule that started before the current month is history: insert one directly and try to delete it
	if _, err := e.pool.Exec(ctxBG, `INSERT INTO finance_budget_rules (workspace_id, category_id, amount_minor, effective_from, effective_to, created_by)
		VALUES ($1, $2, 9, '2025-01-01', '2025-02-01', $3)`, ws, e.cat(ws, "Bills"), u); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctxBG, `DELETE FROM finance_budget_rules WHERE workspace_id::text = $1 AND effective_from = '2025-01-01'`, ws); err == nil {
		t.Error("a rule of a past month was deleted")
	}
	// clearing ends the rule from a month on
	_, err = e.svc.ClearBudget(ctx, &financev1.ClearBudgetRequest{WorkspaceId: ws, CategoryId: food, EffectiveFrom: "2027-01"})
	e.ok(err)
	if l := line(list("2027-01")); l.HasBudget {
		t.Error("cleared budget still applies")
	}
	if l := line(list("2026-12")); l.BudgetMinor != 8_000_000 {
		t.Errorf("December %d after clearing from January", l.BudgetMinor)
	}
	// archiving the category ends its rule from the current month; earlier months keep theirs, restoring does not revive it
	e.ok(set(3_000_000, "2026-11"))
	_, err = e.svc.ArchiveCategory(ctx, &financev1.ArchiveCategoryRequest{WorkspaceId: ws, CategoryId: food})
	e.ok(err)
	r := list("2026-12")
	for _, l := range r.Categories {
		if l.CategoryId == food && l.HasBudget {
			t.Error("an archived category keeps a budget")
		}
	}
	if _, err := e.svc.RestoreCategory(ctx, &financev1.RestoreCategoryRequest{WorkspaceId: ws, CategoryId: food}); err != nil {
		t.Fatal(err)
	}
	if l := line(list("2026-12")); l.HasBudget {
		t.Error("restoring revived the old budget")
	}
}

// The category budgets are an allocation of the workspace budget, never added to it.
func TestBudgetAllocationNeverExceedsTheWorkspaceBudget(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food, fun, bills := e.cat(ws, "Food"), e.cat(ws, "Fun"), e.cat(ws, "Bills")
	_, err := e.svc.SetWorkspaceBudget(ctx, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: ws, AmountMinor: 10_000_000, EffectiveFrom: "2026-11"})
	e.ok(err)
	setC := func(c string, amount int64, from string) error {
		_, err := e.svc.SetCategoryBudget(ctx, &financev1.SetCategoryBudgetRequest{WorkspaceId: ws, CategoryId: c, AmountMinor: amount, EffectiveFrom: from})
		return err
	}
	e.ok(setC(food, 3_000_000, "2026-11"))
	e.ok(setC(fun, 5_000_000, "2026-11"))
	r, _ := e.svc.ListBudgets(ctx, &financev1.ListBudgetsRequest{WorkspaceId: ws, Month: "2026-11"})
	if r.Workspace.BudgetMinor != 10_000_000 || r.AllocatedMinor != 8_000_000 || r.UnallocatedMinor != 2_000_000 {
		t.Errorf("workspace %d allocated %d unallocated %d, want 10m, 8m, 2m", r.Workspace.BudgetMinor, r.AllocatedMinor, r.UnallocatedMinor)
	}
	// exceeding in either direction is refused
	e.want(setC(bills, 2_000_001, "2026-11"), codes.FailedPrecondition, "category over the unallocated")
	_, err = e.svc.SetWorkspaceBudget(ctx, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: ws, AmountMinor: 7_000_000, EffectiveFrom: "2026-11"})
	e.want(err, codes.FailedPrecondition, "workspace budget below the allocation")
	// at a later change point: December's workspace budget is smaller than what the categories carry over
	_, err = e.svc.SetWorkspaceBudget(ctx, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: ws, AmountMinor: 6_000_000, EffectiveFrom: "2026-12"})
	e.want(err, codes.FailedPrecondition, "a later month is checked too")
	e.ok(setC(food, 1_000_000, "2026-12"))
	e.ok(setC(fun, 4_000_000, "2026-12"))
	_, err = e.svc.SetWorkspaceBudget(ctx, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: ws, AmountMinor: 6_000_000, EffectiveFrom: "2026-12"})
	e.ok(err)
	// without a workspace budget the category budgets stand alone
	_, err = e.svc.ClearBudget(ctx, &financev1.ClearBudgetRequest{WorkspaceId: ws, EffectiveFrom: "2027-01"})
	e.ok(err)
	e.ok(setC(bills, 50_000_000, "2027-01"))
	// workspace spent includes categories without a budget and the transfers never count
	b := e.account(ctx, ws, "Bank", bank, 100_000_000)
	c := e.account(ctx, ws, "Cash", cash, 0)
	e.expense(ctx, ws, b.Id, 400, food)
	e.expense(ctx, ws, b.Id, 100, e.cat(ws, "Home"))
	e.transfer(ctx, ws, b.Id, c.Id, 5_000, nil)
	e.ok2(e.svc.AdjustAccountBalance(ctx, &financev1.AdjustAccountBalanceRequest{WorkspaceId: ws, AccountId: b.Id, IdempotencyKey: key(), RealBalanceMinor: 1, Reason: "x"}))
	r, _ = e.svc.ListBudgets(ctx, &financev1.ListBudgetsRequest{WorkspaceId: ws, Month: "2026-11"})
	if r.Workspace.SpentMinor != 500 || r.Workspace.RemainingMinor != 10_000_000-500 {
		t.Errorf("spent %d remaining %d, want 500 and %d", r.Workspace.SpentMinor, r.Workspace.RemainingMinor, 10_000_000-500)
	}
	// only a manager sets budgets
	f := newFamily(t)
	_, err = f.svc.SetWorkspaceBudget(f.mc, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: f.ws, AmountMinor: 1, EffectiveFrom: "2026-11"})
	f.want(err, codes.PermissionDenied, "a member sets a budget")
	e.reconcile(ws)
}

// Spending in another currency is not counted against the budget.
func TestBudgetCountsTheWorkspaceCurrencyOnly(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	usd := e.account(ctx, ws, "USD", bank, 10_000, func(r *financev1.CreateAccountRequest) { r.Currency = "USD" })
	e.expense(ctx, ws, usd.Id, 2_000, food)
	r, err := e.svc.ListBudgets(ctx, &financev1.ListBudgetsRequest{WorkspaceId: ws, Month: "2026-11"})
	e.ok(err)
	if r.Workspace.SpentMinor != 0 || money(r.OtherCurrenciesSpent, "USD") != 2_000 {
		t.Errorf("spent %d, other %+v", r.Workspace.SpentMinor, r.OtherCurrenciesSpent)
	}
}

var ctxBG = context.Background()
