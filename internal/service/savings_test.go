package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func (e *tenv) goal(ctx context.Context, ws, name string, target int64, mod ...func(*financev1.CreateSavingsGoalRequest)) *financev1.SavingsGoal {
	e.t.Helper()
	req := &financev1.CreateSavingsGoalRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: name, TargetMinor: target}
	for _, m := range mod {
		m(req)
	}
	r, err := e.svc.CreateSavingsGoal(ctx, req)
	e.ok(err)
	return r.Goal
}

func (e *tenv) contribute(ctx context.Context, ws, goal, account string, amount int64) (*financev1.AddSavingsContributionResponse, error) {
	return e.svc.AddSavingsContribution(ctx, &financev1.AddSavingsContributionRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: goal, AccountId: account,
		AmountMinor: amount, OccurredOn: e.now.Format("2006-01-02")})
}

func (e *tenv) mustContribute(ctx context.Context, ws, goal, account string, amount int64) *financev1.SavingsGoal {
	e.t.Helper()
	r, err := e.contribute(ctx, ws, goal, account, amount)
	e.ok(err)
	return r.Goal
}

func (e *tenv) withdraw(ctx context.Context, ws, goal, account string, amount int64) (*financev1.WithdrawSavingsResponse, error) {
	return e.svc.WithdrawSavings(ctx, &financev1.WithdrawSavingsRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: goal, AccountId: account,
		AmountMinor: amount, OccurredOn: e.now.Format("2006-01-02")})
}

func (e *tenv) getGoal(ctx context.Context, ws, id string) *financev1.SavingsGoal {
	e.t.Helper()
	r, err := e.svc.GetSavingsGoal(ctx, &financev1.GetSavingsGoalRequest{WorkspaceId: ws, GoalId: id})
	e.ok(err)
	return r.Goal
}

func (e *tenv) account1(ctx context.Context, ws, id string) *financev1.Account {
	e.t.Helper()
	r, err := e.svc.GetAccount(ctx, &financev1.GetAccountRequest{WorkspaceId: ws, AccountId: id})
	e.ok(err)
	return r.Account
}

func (e *tenv) goalList(ctx context.Context, ws string) *financev1.ListSavingsGoalsResponse {
	e.t.Helper()
	r, err := e.svc.ListSavingsGoals(ctx, &financev1.ListSavingsGoalsRequest{WorkspaceId: ws, IncludeArchived: 1})
	e.ok(err)
	return r
}

func hasGoal(l *financev1.ListSavingsGoalsResponse, id string) bool {
	for _, g := range l.Goals {
		if g.Id == id {
			return true
		}
	}
	return false
}

func withDates(start, target string) func(*financev1.CreateSavingsGoalRequest) {
	return func(r *financev1.CreateSavingsGoalRequest) { r.StartDate, r.TargetDate = start, target }
}

func TestSavingsCreateAndUpdate(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)

	g := e.goal(ctx, ws, "House", 500_000_000, func(r *financev1.CreateSavingsGoalRequest) {
		r.Note, r.MonthlyMinor, r.ReminderDay, r.TargetDate = "down payment", 5_000_000, 5, "2030-01-01"
	})
	if g.Currency != "VND" || g.StartDate != "2026-11-15" || g.TargetDate != "2030-01-01" || g.MonthlyMinor != 5_000_000 || g.ReminderDay != 5 ||
		g.Status != financev1.SavingsStatus_SAVINGS_STATUS_ACTIVE || g.AllocatedMinor != 0 || !g.CanWrite || !g.CanManage || g.Version != 1 {
		t.Fatalf("goal %+v", g)
	}
	if g.Visibility != financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE {
		t.Errorf("a personal goal is private: %v", g.Visibility)
	}

	bad := []func(*financev1.CreateSavingsGoalRequest){
		func(r *financev1.CreateSavingsGoalRequest) { r.Name = "  " },
		func(r *financev1.CreateSavingsGoalRequest) { r.TargetMinor = 0 },
		func(r *financev1.CreateSavingsGoalRequest) { r.ReminderDay = 29 },
		func(r *financev1.CreateSavingsGoalRequest) { r.MonthlyMinor = -1 },
		func(r *financev1.CreateSavingsGoalRequest) { r.StartDate, r.TargetDate = "2026-11-10", "2026-11-01" },
		func(r *financev1.CreateSavingsGoalRequest) { r.Currency = "ZZZ" },
		func(r *financev1.CreateSavingsGoalRequest) { r.TargetDate = "soon" },
	}
	for i, m := range bad {
		req := &financev1.CreateSavingsGoalRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: "x", TargetMinor: 10}
		m(req)
		_, err := e.svc.CreateSavingsGoal(ctx, req)
		e.want(err, codes.InvalidArgument, "bad create "+string(rune('a'+i)))
	}

	// a replay of the same key is the same goal and makes no second one
	req := &financev1.CreateSavingsGoalRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: "Car", TargetMinor: 200}
	r1, err := e.svc.CreateSavingsGoal(ctx, req)
	e.ok(err)
	r2, err := e.svc.CreateSavingsGoal(ctx, req)
	e.ok(err)
	if r1.Goal.Id != r2.Goal.Id || !r2.Replayed || r1.Replayed {
		t.Errorf("replay: %v %v", r1, r2)
	}
	req.TargetMinor = 300
	_, err = e.svc.CreateSavingsGoal(ctx, req)
	e.want(err, codes.FailedPrecondition, "the key of another request")

	up, err := e.svc.UpdateSavingsGoal(ctx, &financev1.UpdateSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id, ExpectedVersion: 1, Name: "House (new)", Note: "n",
		TargetMinor: 600_000_000, TargetDate: "", MonthlyMinor: 0, ReminderDay: 0})
	e.ok(err)
	if up.Goal.Name != "House (new)" || up.Goal.TargetMinor != 600_000_000 || up.Goal.TargetDate != "" || up.Goal.MonthlyMinor != 0 || up.Goal.ReminderDay != 0 ||
		up.Goal.Version != 2 || up.Goal.Pace != financev1.SavingsPace_SAVINGS_PACE_NO_DEADLINE {
		t.Errorf("updated %+v", up.Goal)
	}
	_, err = e.svc.UpdateSavingsGoal(ctx, &financev1.UpdateSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id, ExpectedVersion: 1, Name: "x", TargetMinor: 1})
	e.want(err, codes.Aborted, "stale update")
	_, err = e.svc.UpdateSavingsGoal(ctx, &financev1.UpdateSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id, ExpectedVersion: 2, Name: "x", TargetMinor: 1, TargetDate: "2020-01-01"})
	e.want(err, codes.InvalidArgument, "a target date before the start")
	if n := len(e.goalList(ctx, ws).Goals); n != 2 {
		t.Errorf("%d goals", n)
	}
	e.reconcile(ws)
}

func TestSavingsContributeLimitedByAvailable(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 1_000)
	house, car := e.goal(ctx, ws, "House", 5_000), e.goal(ctx, ws, "Car", 5_000)

	e.mustContribute(ctx, ws, house.Id, acc.Id, 600)
	a := e.account1(ctx, ws, acc.Id)
	if a.BalanceMinor != 1_000 || a.AllocatedMinor != 600 || a.AvailableMinor != 400 {
		t.Fatalf("the balance stays, the allocation is a claim: %+v", a)
	}
	_, err := e.contribute(ctx, ws, house.Id, acc.Id, 500)
	e.want(err, codes.FailedPrecondition, "above the available balance")
	// the same money is never allocated twice, not even to another goal
	_, err = e.contribute(ctx, ws, car.Id, acc.Id, 401)
	e.want(err, codes.FailedPrecondition, "money already set aside for another goal")
	e.mustContribute(ctx, ws, car.Id, acc.Id, 400)
	a = e.account1(ctx, ws, acc.Id)
	if a.AllocatedMinor != 1_000 || a.AvailableMinor != 0 {
		t.Errorf("%+v", a)
	}
	_, err = e.contribute(ctx, ws, car.Id, acc.Id, 1)
	e.want(err, codes.FailedPrecondition, "nothing left")

	_, err = e.contribute(ctx, ws, car.Id, acc.Id, 0)
	e.want(err, codes.InvalidArgument, "zero")
	_, err = e.contribute(ctx, ws, "00000000-0000-0000-0000-000000000000", acc.Id, 1)
	e.want(err, codes.NotFound, "unknown goal")

	// a replay of the same key does not allocate twice
	k := key()
	req := &financev1.AddSavingsContributionRequest{WorkspaceId: ws, IdempotencyKey: k, GoalId: house.Id, AccountId: acc.Id, AmountMinor: 1}
	_, err = e.svc.WithdrawSavings(ctx, &financev1.WithdrawSavingsRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: house.Id, AccountId: acc.Id, AmountMinor: 100})
	e.ok(err)
	_, err = e.svc.AddSavingsContribution(ctx, req)
	e.ok(err)
	r, err := e.svc.AddSavingsContribution(ctx, req)
	e.ok(err)
	if !r.Replayed || e.getGoal(ctx, ws, house.Id).AllocatedMinor != 501 {
		t.Errorf("replayed %v, allocated %d", r.Replayed, e.getGoal(ctx, ws, house.Id).AllocatedMinor)
	}

	// a credit card and another currency are refused
	cc := e.account(ctx, ws, "Card", card, 0)
	_, err = e.contribute(ctx, ws, house.Id, cc.Id, 1)
	e.want(err, codes.InvalidArgument, "a card")
	usd := e.account(ctx, ws, "USD", cash, 500, func(r *financev1.CreateAccountRequest) { r.Currency = "USD" })
	_, err = e.contribute(ctx, ws, house.Id, usd.Id, 1)
	e.want(err, codes.FailedPrecondition, "another currency")
	e.reconcile(ws)
}

// No savings operation writes a ledger entry or changes a balance, a flow or a budget.
func TestSavingsChangeNoLedger(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 10_000)
	e.expense(ctx, ws, acc.Id, 1_000, e.cat(ws, "Food"))
	_, err := e.svc.SetWorkspaceBudget(ctx, &financev1.SetWorkspaceBudgetRequest{WorkspaceId: ws, AmountMinor: 5_000, EffectiveFrom: "2026-11"})
	e.ok(err)

	snap := func() (entries, txs int, d *financev1.GetDashboardResponse) {
		entries = e.count(`SELECT count(*) FROM finance_ledger_entries WHERE workspace_id = $1`, ws)
		txs = e.count(`SELECT count(*) FROM finance_transactions WHERE workspace_id = $1`, ws)
		return entries, txs, e.dash(ctx, ws)
	}
	entries, txs, before := snap()
	g := e.goal(ctx, ws, "Trip", 5_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 4_000)
	_, err = e.withdraw(ctx, ws, g.Id, acc.Id, 1_500)
	e.ok(err)
	_, err = e.svc.ArchiveSavingsGoal(ctx, &financev1.ArchiveSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id})
	e.want(err, codes.FailedPrecondition, "archive while it holds money")
	entries2, txs2, after := snap()
	if entries != entries2 || txs != txs2 {
		t.Errorf("entries %d -> %d, transactions %d -> %d", entries, entries2, txs, txs2)
	}
	if money(before.Assets, "VND") != money(after.Assets, "VND") || money(before.NetWorth, "VND") != money(after.NetWorth, "VND") ||
		money(before.Income, "VND") != money(after.Income, "VND") || money(before.Expense, "VND") != money(after.Expense, "VND") ||
		before.WorkspaceBudget.SpentMinor != after.WorkspaceBudget.SpentMinor || before.WorkspaceBudget.RemainingMinor != after.WorkspaceBudget.RemainingMinor {
		t.Errorf("the dashboard changed:\n%v\n%v", before, after)
	}
	if money(after.SavingsTotal, "VND") != 2_500 {
		t.Errorf("savings total %v", after.SavingsTotal)
	}
	e.reconcile(ws)
}

func TestSavingsMultiAccountAndWithdraw(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c1, c2 := e.account(ctx, ws, "Cash", cash, 1_000), e.account(ctx, ws, "Bank", bank, 5_000)
	g := e.goal(ctx, ws, "House", 100_000)
	e.mustContribute(ctx, ws, g.Id, c1.Id, 700)
	g = e.mustContribute(ctx, ws, g.Id, c2.Id, 3_000)
	if g.AllocatedMinor != 3_700 || len(g.Allocations) != 2 || g.Percent != 3 {
		t.Fatalf("%+v", g)
	}
	_, err := e.withdraw(ctx, ws, g.Id, c1.Id, 701)
	e.want(err, codes.FailedPrecondition, "more than the goal holds on the account")
	r, err := e.withdraw(ctx, ws, g.Id, c1.Id, 700)
	e.ok(err)
	if r.Goal.AllocatedMinor != 3_000 || len(r.Goal.Allocations) != 1 || r.Goal.Allocations[0].AccountId != c2.Id {
		t.Errorf("%+v", r.Goal)
	}
	if a := e.account1(ctx, ws, c1.Id); a.AllocatedMinor != 0 || a.AvailableMinor != 1_000 {
		t.Errorf("released: %+v", a)
	}
	// the history, newest first
	h, err := e.svc.ListSavingsEntries(ctx, &financev1.ListSavingsEntriesRequest{WorkspaceId: ws, GoalId: g.Id})
	e.ok(err)
	if len(h.Entries) != 3 || h.Entries[0].Kind != financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_WITHDRAWAL {
		t.Errorf("history %v", h.Entries)
	}
	h, err = e.svc.ListSavingsEntries(ctx, &financev1.ListSavingsEntriesRequest{WorkspaceId: ws, AccountId: c2.Id, PageSize: 1})
	e.ok(err)
	if len(h.Entries) != 1 || h.Entries[0].AccountId != c2.Id {
		t.Errorf("by account %v", h.Entries)
	}
	// nothing of it is a transfer: the ledger has no entry of the goal
	if n := e.count(`SELECT count(*) FROM finance_ledger_entries WHERE workspace_id = $1 AND entry_type IN ('transfer_in', 'transfer_out')`, ws); n != 0 {
		t.Errorf("%d transfer entries", n)
	}
	e.reconcile(ws)
}

// Spending is never blocked and never touches the allocations: the goals that hold money on the account are underfunded
// by their share of what is missing, and the flag clears when the money is released.
func TestSavingsUnderfunded(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 1_000)
	other := e.account(ctx, ws, "Bank", bank, 1_000)
	a, b := e.goal(ctx, ws, "A", 5_000), e.goal(ctx, ws, "B", 5_000)
	e.mustContribute(ctx, ws, a.Id, acc.Id, 600)
	e.mustContribute(ctx, ws, b.Id, acc.Id, 200)
	e.mustContribute(ctx, ws, b.Id, other.Id, 100)

	e.expense(ctx, ws, acc.Id, 500, e.cat(ws, "Food")) // balance 500 < 800 allocated
	ga, gb := e.getGoal(ctx, ws, a.Id), e.getGoal(ctx, ws, b.Id)
	if !ga.Underfunded || ga.ShortfallMinor != 225 || ga.AllocatedMinor != 600 {
		t.Errorf("A: %+v", ga)
	}
	if !gb.Underfunded || gb.ShortfallMinor != 75 || gb.AllocatedMinor != 300 {
		t.Errorf("B (the money on the other account is fine): %+v", gb)
	}
	ac := e.account1(ctx, ws, acc.Id)
	if ac.BalanceMinor != 500 || ac.AllocatedMinor != 800 || ac.AvailableMinor != -300 {
		t.Errorf("account %+v", ac)
	}
	if d := e.dash(ctx, ws); d.UnderfundedGoals != 2 {
		t.Errorf("dashboard underfunded %d", d.UnderfundedGoals)
	}
	// spending below the allocation is still allowed
	e.expense(ctx, ws, acc.Id, 100, e.cat(ws, "Food"))
	if g := e.getGoal(ctx, ws, a.Id); g.ShortfallMinor != 300 || g.AllocatedMinor != 600 { // balance 400 of 800 allocated: half of 600
		t.Errorf("A after more spending: %+v", g)
	}
	// but a new allocation cannot use money that is not there
	_, err := e.contribute(ctx, ws, a.Id, acc.Id, 1)
	e.want(err, codes.FailedPrecondition, "available is negative")

	// releasing A brings the account back to what it can cover
	_, err = e.withdraw(ctx, ws, a.Id, acc.Id, 600)
	e.ok(err)
	if g := e.getGoal(ctx, ws, a.Id); g.Underfunded || g.ShortfallMinor != 0 {
		t.Errorf("A after the release: %+v", g)
	}
	if g := e.getGoal(ctx, ws, b.Id); g.Underfunded {
		t.Errorf("B holds 200 on a balance of 400: %+v", g)
	}
	e.reconcile(ws)
}

func TestSavingsCompletion(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 5_000)
	g := e.goal(ctx, ws, "Laptop", 1_000)
	g = e.mustContribute(ctx, ws, g.Id, acc.Id, 999)
	if g.CompletedAt != nil || g.Status != financev1.SavingsStatus_SAVINGS_STATUS_ACTIVE {
		t.Fatalf("not yet: %+v", g)
	}
	g = e.mustContribute(ctx, ws, g.Id, acc.Id, 1)
	if g.CompletedAt == nil || g.Status != financev1.SavingsStatus_SAVINGS_STATUS_COMPLETED || g.Pace != financev1.SavingsPace_SAVINGS_PACE_COMPLETED || g.Percent != 100 {
		t.Fatalf("complete: %+v", g)
	}
	r, err := e.withdraw(ctx, ws, g.Id, acc.Id, 100)
	e.ok(err)
	if r.Goal.CompletedAt != nil || r.Goal.Status != financev1.SavingsStatus_SAVINGS_STATUS_ACTIVE || r.Goal.Percent != 90 {
		t.Errorf("reopened by the withdrawal: %+v", r.Goal)
	}
	g = e.mustContribute(ctx, ws, g.Id, acc.Id, 100)
	if g.CompletedAt == nil {
		t.Error("complete again")
	}
	// a higher target reopens it, a lower one completes it
	up, err := e.svc.UpdateSavingsGoal(ctx, &financev1.UpdateSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id, ExpectedVersion: g.Version, Name: "Laptop", TargetMinor: 2_000})
	e.ok(err)
	if up.Goal.CompletedAt != nil {
		t.Errorf("raised: %+v", up.Goal)
	}
	up, err = e.svc.UpdateSavingsGoal(ctx, &financev1.UpdateSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id, ExpectedVersion: up.Goal.Version, Name: "Laptop", TargetMinor: 800})
	e.ok(err)
	if up.Goal.CompletedAt == nil || up.Goal.Percent != 125 {
		t.Errorf("lowered: %+v", up.Goal)
	}
	e.reconcile(ws)
}

func TestSavingsPace(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 100_000)
	// 30 days from 2026-11-01 to 2026-12-01; on the 15th 14 days have passed: the plan holds 1,400 of 3,000
	g := e.goal(ctx, ws, "Trip", 3_000, withDates("2026-11-01", "2026-12-01"))
	none := e.goal(ctx, ws, "Rainy day", 3_000)
	if g.Pace != financev1.SavingsPace_SAVINGS_PACE_BEHIND || g.ExpectedMinor != 1_400 {
		t.Fatalf("behind: %+v", g)
	}
	if none.Pace != financev1.SavingsPace_SAVINGS_PACE_NO_DEADLINE {
		t.Errorf("no deadline: %+v", none)
	}
	g = e.mustContribute(ctx, ws, g.Id, acc.Id, 1_400)
	if g.Pace != financev1.SavingsPace_SAVINGS_PACE_ON_TRACK {
		t.Errorf("on track: %+v", g)
	}
	e.now = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if g = e.getGoal(ctx, ws, g.Id); g.Pace != financev1.SavingsPace_SAVINGS_PACE_OVERDUE {
		t.Errorf("overdue: %+v", g)
	}
	g = e.mustContribute(ctx, ws, g.Id, acc.Id, 1_600)
	if g.Pace != financev1.SavingsPace_SAVINGS_PACE_COMPLETED {
		t.Errorf("a complete goal is never overdue: %+v", g)
	}
}

// The goal is seen by its own visibility, whatever the visibility of the accounts it draws from.
func TestSavingsVisibilityIndependentOfAccounts(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, mctx := e.user("member")
	e.join(ws, member, workspaceclient.Member)
	other, xctx := e.user("other")
	e.join(ws, other, workspaceclient.Member)

	secret := e.account(octx, ws, "Owner private", cash, 10_000) // private: the member never sees it
	mine := e.account(mctx, ws, "Member cash", cash, 3_000)

	private := e.goal(octx, ws, "Private goal", 5_000)
	if private.Visibility != financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE {
		t.Fatalf("a family goal is private by default: %v", private.Visibility)
	}
	e.mustContribute(octx, ws, private.Id, secret.Id, 1_000)
	_, err := e.svc.GetSavingsGoal(mctx, &financev1.GetSavingsGoalRequest{WorkspaceId: ws, GoalId: private.Id})
	e.want(err, codes.NotFound, "a private goal of another member")
	if l := e.goalList(mctx, ws); hasGoal(l, private.Id) {
		t.Error("the private goal is listed to the member")
	}
	_, err = e.contribute(mctx, ws, private.Id, mine.Id, 1)
	e.want(err, codes.NotFound, "contribute to a goal that is not visible")

	// shared by the owner of the workspace: everyone sees it and the allocation on the private account, without the account
	shared := e.goal(octx, ws, "Family trip", 20_000, func(r *financev1.CreateSavingsGoalRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED
	})
	e.mustContribute(octx, ws, shared.Id, secret.Id, 2_000)
	g := e.getGoal(mctx, ws, shared.Id)
	if g.AllocatedMinor != 2_000 || len(g.Allocations) != 1 || !g.Allocations[0].Masked || !g.CanWrite || g.CanManage {
		t.Fatalf("what the member sees of the shared goal: %+v", g)
	}
	_, err = e.svc.GetAccount(mctx, &financev1.GetAccountRequest{WorkspaceId: ws, AccountId: secret.Id})
	e.want(err, codes.NotFound, "seeing the goal does not open the account")
	if acc := e.account1(octx, ws, secret.Id); acc.AllocatedMinor != 3_000 || acc.AvailableMinor != 7_000 {
		t.Errorf("the owner sees the total on the account: %+v", acc)
	}
	// the member allocates from their own account, but not from an account they cannot write
	e.mustContribute(mctx, ws, shared.Id, mine.Id, 500)
	_, err = e.contribute(mctx, ws, shared.Id, secret.Id, 1)
	e.want(err, codes.NotFound, "an account the member cannot see")
	// releasing needs only the goal: the member releases what sits on the private account
	r, err := e.withdraw(mctx, ws, shared.Id, secret.Id, 500)
	e.ok(err)
	if r.Goal.AllocatedMinor != 2_000 {
		t.Errorf("%+v", r.Goal)
	}
	// only a manager changes who sees the goal
	_, err = e.svc.SetSavingsGoalAccess(mctx, &financev1.SetSavingsGoalAccessRequest{WorkspaceId: ws, GoalId: shared.Id, ExpectedVersion: g.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE})
	e.want(err, codes.PermissionDenied, "a plain member changes the access of a shared goal")

	// restricted: a view grant sees, a write grant contributes; a member without a grant sees nothing
	restricted := e.goal(octx, ws, "Tuition", 9_000)
	acs, err := e.svc.SetSavingsGoalAccess(octx, &financev1.SetSavingsGoalAccessRequest{WorkspaceId: ws, GoalId: restricted.Id, ExpectedVersion: restricted.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED,
		Grants:     []*financev1.AccessGrant{{UserId: member, Level: financev1.AccessLevel_ACCESS_LEVEL_VIEW}}})
	e.ok(err)
	if len(acs.Goal.Grants) != 1 {
		t.Errorf("the owner reads the grants: %+v", acs.Goal)
	}
	if g := e.getGoal(mctx, ws, restricted.Id); g.CanWrite || g.CanManage || len(g.Grants) != 0 {
		t.Errorf("view grant: %+v", g)
	}
	_, err = e.contribute(mctx, ws, restricted.Id, mine.Id, 1)
	e.want(err, codes.PermissionDenied, "a view grant does not contribute")
	_, err = e.svc.GetSavingsGoal(xctx, &financev1.GetSavingsGoalRequest{WorkspaceId: ws, GoalId: restricted.Id})
	e.want(err, codes.NotFound, "no grant")
	acs, err = e.svc.SetSavingsGoalAccess(octx, &financev1.SetSavingsGoalAccessRequest{WorkspaceId: ws, GoalId: restricted.Id, ExpectedVersion: acs.Goal.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED,
		Grants:     []*financev1.AccessGrant{{UserId: member, Level: financev1.AccessLevel_ACCESS_LEVEL_WRITE}}})
	e.ok(err)
	e.mustContribute(mctx, ws, restricted.Id, mine.Id, 100)
	_, err = e.svc.SetSavingsGoalAccess(octx, &financev1.SetSavingsGoalAccessRequest{WorkspaceId: ws, GoalId: restricted.Id, ExpectedVersion: acs.Goal.Version,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, Grants: []*financev1.AccessGrant{{UserId: "00000000-0000-0000-0000-000000000000"}}})
	e.want(err, codes.InvalidArgument, "a grant to someone outside the workspace")
	// a plain member cannot create a shared goal
	_, err = e.svc.CreateSavingsGoal(mctx, &financev1.CreateSavingsGoalRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: "x", TargetMinor: 1,
		Visibility: financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED})
	e.want(err, codes.PermissionDenied, "a shared goal of a plain member")
	e.reconcile(ws)
}

// A goal whose owner left is still reachable by an admin of the workspace.
func TestSavingsOwnerLeft(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, mctx := e.user("member")
	e.join(ws, member, workspaceclient.Member)
	acc := e.account(mctx, ws, "Cash", cash, 1_000)
	g := e.goal(mctx, ws, "Mine", 2_000)
	e.mustContribute(mctx, ws, g.Id, acc.Id, 400)
	e.leave(ws, member)

	got := e.getGoal(octx, ws, g.Id)
	if !got.CanManage || !got.CanWrite || got.AllocatedMinor != 400 {
		t.Fatalf("the owner of the workspace takes over: %+v", got)
	}
	if _, err := e.withdraw(octx, ws, g.Id, acc.Id, 400); err != nil {
		t.Fatal(err)
	}
	ar, err := e.svc.ArchiveSavingsGoal(octx, &financev1.ArchiveSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id})
	e.ok(err)
	if !ar.Goal.Archived || ar.AlreadyApplied {
		t.Errorf("%+v", ar)
	}
	rs, err := e.svc.RestoreSavingsGoal(octx, &financev1.RestoreSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id})
	e.ok(err)
	if rs.Goal.Archived || rs.Goal.OwnerUserId != owner {
		t.Errorf("restored goal takes the one who restores it as its owner: %+v", rs.Goal)
	}
	e.reconcile(ws)
}

func TestSavingsArchiveAndAccountGuards(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	pw := e.personal(u)
	fw := e.family(u)
	e.ok(e.st.EnsureWorkspace(context.Background(), pw))
	e.ok(e.st.EnsureWorkspace(context.Background(), fw))
	acc := e.account(ctx, pw, "Cash", cash, 1_000)
	g := e.goal(ctx, pw, "Trip", 5_000)
	e.mustContribute(ctx, pw, g.Id, acc.Id, 300)

	// an account with an allocation cannot be archived (even once its balance is gone) nor moved
	_, err := e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: pw, AccountId: acc.Id})
	e.want(err, codes.FailedPrecondition, "archive an account with an allocation")
	p, err := e.preview(ctx, pw, fw, acc.Id)
	e.ok(err)
	if len(p.Blockers) != 1 || p.Blockers[0].Code != "has_allocation" {
		t.Fatalf("blockers %v", p.Blockers)
	}
	_, err = e.move(ctx, pw, fw, financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE, acc.Id)
	e.want(err, codes.PermissionDenied, "move an account with an allocation")

	// withdrawn, the history of the goal still keeps the account in its workspace; archiving it works once the balance is zero
	_, err = e.withdraw(ctx, pw, g.Id, acc.Id, 300)
	e.ok(err)
	if p, err = e.preview(ctx, pw, fw, acc.Id); err != nil || len(p.Blockers) != 1 {
		t.Errorf("the savings history keeps the account: %v %v", p, err)
	}
	e.expense(ctx, pw, acc.Id, 1_000, e.cat(pw, "Food"))
	_, err = e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: pw, AccountId: acc.Id})
	e.ok(err)

	// and a goal that holds money is not archived
	acc2 := e.account(ctx, pw, "Bank", bank, 500)
	e.mustContribute(ctx, pw, g.Id, acc2.Id, 100)
	_, err = e.svc.ArchiveSavingsGoal(ctx, &financev1.ArchiveSavingsGoalRequest{WorkspaceId: pw, GoalId: g.Id})
	e.want(err, codes.FailedPrecondition, "archive a goal with money")
	if ar, err := e.svc.ArchiveSavingsGoal(ctx, &financev1.ArchiveSavingsGoalRequest{WorkspaceId: pw, GoalId: "00000000-0000-0000-0000-000000000000"}); err == nil {
		t.Errorf("%v", ar)
	}
	_, err = e.withdraw(ctx, pw, g.Id, acc2.Id, 100)
	e.ok(err)
	ar, err := e.svc.ArchiveSavingsGoal(ctx, &financev1.ArchiveSavingsGoalRequest{WorkspaceId: pw, GoalId: g.Id})
	e.ok(err)
	ar2, err := e.svc.ArchiveSavingsGoal(ctx, &financev1.ArchiveSavingsGoalRequest{WorkspaceId: pw, GoalId: g.Id})
	e.ok(err)
	if ar.AlreadyApplied || !ar2.AlreadyApplied || ar2.Goal.Status != financev1.SavingsStatus_SAVINGS_STATUS_ARCHIVED {
		t.Errorf("idempotent by state: %v %v", ar, ar2)
	}
	active, err := e.svc.ListSavingsGoals(ctx, &financev1.ListSavingsGoalsRequest{WorkspaceId: pw})
	e.ok(err)
	if hasGoal(active, g.Id) {
		t.Error("an archived goal is listed by default")
	}
	_, err = e.contribute(ctx, pw, g.Id, acc2.Id, 1)
	e.want(err, codes.FailedPrecondition, "contribute to an archived goal")
	rs, err := e.svc.RestoreSavingsGoal(ctx, &financev1.RestoreSavingsGoalRequest{WorkspaceId: pw, GoalId: g.Id})
	e.ok(err)
	if rs.Goal.Archived {
		t.Error("restored")
	}
	e.reconcile(pw)
	e.reconcile(fw)
}

// However the requests interleave, the allocations on an account never exceed what it holds.
func TestSavingsConcurrentContributionsNeverOverAllocate(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 500)
	var goals []*financev1.SavingsGoal
	for _, n := range []string{"A", "B", "C", "D", "E"} {
		goals = append(goals, e.goal(ctx, ws, n, 10_000))
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.contribute(ctx, ws, goals[i%len(goals)].Id, acc.Id, 100)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else if code(err) != codes.FailedPrecondition {
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	a := e.account1(ctx, ws, acc.Id)
	if ok != 5 || a.AllocatedMinor != 500 || a.AvailableMinor != 0 {
		t.Errorf("%d succeeded, account %+v", ok, a)
	}
	e.reconcile(ws)
}

func TestSavingsReport(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 100_000)
	ahead := e.goal(ctx, ws, "Ahead", 10_000, withDates("2026-11-01", "2026-12-01"))
	late := e.goal(ctx, ws, "Late", 10_000, withDates("2026-11-01", "2026-12-01"))
	done := e.goal(ctx, ws, "Done", 1_000)

	e.now = time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	e.income(ctx, ws, acc.Id, 20_000, e.cat(ws, "Salary"))
	e.mustContribute(ctx, ws, done.Id, acc.Id, 1_000)
	e.now = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	e.income(ctx, ws, acc.Id, 40_000, e.cat(ws, "Salary"))
	e.mustContribute(ctx, ws, ahead.Id, acc.Id, 5_000)
	e.mustContribute(ctx, ws, late.Id, acc.Id, 100)
	_, err := e.withdraw(ctx, ws, late.Id, acc.Id, 40)
	e.ok(err)
	e.expense(ctx, ws, acc.Id, 158_000, e.cat(ws, "Food")) // balance 2,000 of 6,060 allocated: underfunds the goals

	r, err := e.svc.GetSavingsReport(ctx, &financev1.GetSavingsReportRequest{WorkspaceId: ws, Month: "2026-11", Months: 3})
	e.ok(err)
	rep := r.Report
	if len(rep.Months) != 3 || rep.Months[0].Month != "2026-09" {
		t.Fatalf("months %v", rep.Months)
	}
	oct, nov := rep.Months[1], rep.Months[2]
	if oct.ContributedMinor != 1_000 || oct.NetMinor != 1_000 || oct.IncomeMinor != 20_000 {
		t.Errorf("october %+v", oct)
	}
	if nov.ContributedMinor != 5_100 || nov.WithdrawnMinor != 40 || nov.NetMinor != 5_060 || nov.IncomeMinor != 40_000 {
		t.Errorf("november %+v", nov)
	}
	if money(rep.Allocated, "VND") != 6_060 || rep.GoalsCompleted != 1 || rep.GoalsOnTrack != 1 || rep.GoalsBehind != 1 || rep.GoalsActive != 2 || rep.GoalsUnderfunded < 1 {
		t.Errorf("report %+v", rep)
	}
	if len(rep.Recent) != 4 {
		t.Errorf("recent %d", len(rep.Recent))
	}
	_, err = e.svc.GetSavingsReport(ctx, &financev1.GetSavingsReportRequest{WorkspaceId: ws, Month: "2026-11", Months: 5})
	e.want(err, codes.InvalidArgument, "a range of 5 months")
}

type notifyReq = notifyclient.Request

func (e *tenv) savingsReminders(n interface{ SavingsReminders(context.Context) error }) {
	e.t.Helper()
	e.ok(n.SavingsReminders(context.Background()))
}

// forUser keeps the requests addressed to the user (the database of the tests holds the goals of every test).
func forUser(reqs []notifyReq, user string) []notifyReq {
	var out []notifyReq
	for _, r := range reqs {
		for _, u := range r.UserIDs {
			if u == user {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

func states(reqs []notifyReq) map[string]int {
	m := map[string]int{}
	for _, r := range reqs {
		m[r.Data["state"]]++
	}
	return m
}

func TestSavingsReminders(t *testing.T) {
	e := newEnv(t)
	fs, n := e.notified()
	u, ctx := e.user("a")
	ws := e.personal(u)
	e.switches(ctx, ws, &financev1.NotificationSettings{Savings: true})
	acc := e.account(ctx, ws, "Cash", cash, 100_000)
	// the 15th, a deadline in 5 days, behind the plan (19 days, 14 passed: 736 of 1,000)
	g := e.goal(ctx, ws, "Trip", 1_000, func(r *financev1.CreateSavingsGoalRequest) {
		r.StartDate, r.TargetDate, r.ReminderDay = "2026-11-01", "2026-11-20", 15
	})

	e.savingsReminders(n)
	got := forUser(fs.take("finance.savings_reminder"), u)
	st := states(got)
	if len(got) != 3 || st["monthly"] != 1 || st["deadline"] != 1 || st["behind"] != 1 {
		t.Fatalf("first run: %v", st)
	}
	for _, r := range got {
		if r.Data["goal"] != "Trip" || r.Data["link"] != "https://money.test/w/"+ws+"/savings/"+g.Id || r.Data["target"] == "" {
			t.Errorf("data %v", r.Data)
		}
	}
	// each state once: a second run sends nothing
	e.savingsReminders(n)
	if got := forUser(fs.take(""), u); len(got) != 0 {
		t.Errorf("rerun: %v", states(got))
	}

	// the target date passed: overdue, once
	e.now = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	e.savingsReminders(n)
	e.savingsReminders(n)
	if st := states(forUser(fs.take(""), u)); st["overdue"] != 1 || len(st) != 1 {
		t.Errorf("overdue: %v", st)
	}

	// the next month: the monthly reminder again, the behind one again (a goal behind is told once a month)
	e.switches(ctx, ws, &financev1.NotificationSettings{Budget: true})
	e.now = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	e.savingsReminders(n)
	if got := forUser(fs.take(""), u); len(got) != 0 {
		t.Errorf("the switch is off: %v", states(got))
	}
	e.switches(ctx, ws, &financev1.NotificationSettings{Savings: true})
	e.savingsReminders(n)
	if st := states(forUser(fs.take(""), u)); st["monthly"] != 1 {
		t.Errorf("monthly again: %v", st)
	}

	// the goal completes: told once after the write, and a complete goal is no more reminded of
	e.mustContribute(ctx, ws, g.Id, acc.Id, 1_000)
	n.Wait()
	got = forUser(fs.take(""), u)
	if st := states(got); st["completed"] != 1 || len(st) != 1 {
		t.Errorf("completed: %v", st)
	}
	e.now = time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	e.savingsReminders(n)
	if got := forUser(fs.take(""), u); len(got) != 0 {
		t.Errorf("complete goals are not reminded of: %v", states(got))
	}
}

func TestSavingsRemindersAudience(t *testing.T) {
	e := newEnv(t)
	fs, n := e.notified()
	owner, octx := e.user("owner")
	ws := e.family(owner)
	reader, _ := e.user("reader")
	writer, _ := e.user("writer")
	outsider, _ := e.user("outsider")
	for _, u := range []string{reader, writer, outsider} {
		e.join(ws, u, workspaceclient.Member)
	}
	e.switches(octx, ws, &financev1.NotificationSettings{Savings: true})
	acc := e.account(octx, ws, "Cash", cash, 10_000)
	access := func(id string, vis financev1.AccountVisibility, grants ...*financev1.AccessGrant) {
		g := e.getGoal(octx, ws, id)
		_, err := e.svc.SetSavingsGoalAccess(octx, &financev1.SetSavingsGoalAccessRequest{WorkspaceId: ws, GoalId: id, ExpectedVersion: g.Version, Visibility: vis, Grants: grants})
		e.ok(err)
	}
	reminder := func(r *financev1.CreateSavingsGoalRequest) { r.ReminderDay = 15 }

	priv := e.goal(octx, ws, "Private", 1_000, reminder)
	restr := e.goal(octx, ws, "Restricted", 1_000, reminder)
	access(restr.Id, financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED,
		&financev1.AccessGrant{UserId: reader, Level: financev1.AccessLevel_ACCESS_LEVEL_VIEW},
		&financev1.AccessGrant{UserId: writer, Level: financev1.AccessLevel_ACCESS_LEVEL_WRITE})
	shr := e.goal(octx, ws, "Shared", 1_000, reminder, func(r *financev1.CreateSavingsGoalRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED
	})

	e.savingsReminders(n)
	by := map[string]map[string]bool{}
	for _, r := range fs.take("finance.savings_reminder") {
		if r.Data["state"] != "monthly" {
			continue
		}
		users := map[string]bool{}
		for _, u := range r.UserIDs {
			users[u] = true
		}
		by[r.Data["goal"]] = users
	}
	want := map[string][]string{"Private": {owner}, "Restricted": {owner, writer}, "Shared": {owner, reader, writer, outsider}}
	for goal, users := range want {
		if len(by[goal]) != len(users) {
			t.Errorf("%s: %v, want %v", goal, by[goal], users)
		}
		for _, u := range users {
			if !by[goal][u] {
				t.Errorf("%s: %s is not told", goal, u)
			}
		}
	}

	// the completion goes to everyone who sees the goal, the reader of a restricted goal included
	e.mustContribute(octx, ws, restr.Id, acc.Id, 1_000)
	n.Wait()
	for _, r := range fs.take("finance.savings_reminder") {
		if r.Data["state"] != "completed" {
			continue
		}
		users := map[string]bool{}
		for _, u := range r.UserIDs {
			users[u] = true
		}
		if len(users) != 3 || !users[owner] || !users[reader] || !users[writer] {
			t.Errorf("completed audience %v", users)
		}
	}
	_ = priv
	_ = shr
}

// Only a restricted goal has grants: private is the owner alone, whatever the request carries.
func TestPrivateGoalHasNoGrants(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, mctx := e.user("member")
	e.join(ws, member, workspaceclient.Member)
	grant := []*financev1.AccessGrant{{UserId: member, Level: financev1.AccessLevel_ACCESS_LEVEL_WRITE}}

	priv := e.goal(octx, ws, "Mine", 5_000, func(r *financev1.CreateSavingsGoalRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE
		r.Grants = grant
	})
	if hasGoal(e.goalList(mctx, ws), priv.Id) || len(e.getGoal(octx, ws, priv.Id).Grants) != 0 {
		t.Error("a private goal was created with a grant")
	}
	rest := e.goal(octx, ws, "Tuition", 5_000, func(r *financev1.CreateSavingsGoalRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED
		r.Grants = grant
	})
	if !hasGoal(e.goalList(mctx, ws), rest.Id) {
		t.Fatal("a restricted goal does not reach its grantee")
	}
	set := func(version int64, vis financev1.AccountVisibility, g []*financev1.AccessGrant) int64 {
		r, err := e.svc.SetSavingsGoalAccess(octx, &financev1.SetSavingsGoalAccessRequest{WorkspaceId: ws, GoalId: rest.Id, ExpectedVersion: version, Visibility: vis, Grants: g})
		e.ok(err)
		return r.Goal.Version
	}
	v := set(rest.Version, financev1.AccountVisibility_ACCOUNT_VISIBILITY_PRIVATE, grant)
	if hasGoal(e.goalList(mctx, ws), rest.Id) || len(e.getGoal(octx, ws, rest.Id).Grants) != 0 {
		t.Error("a private goal still reaches the former grantee")
	}
	set(v, financev1.AccountVisibility_ACCOUNT_VISIBILITY_RESTRICTED, nil)
	if hasGoal(e.goalList(mctx, ws), rest.Id) {
		t.Error("going back to restricted brought the old grant back")
	}
}
