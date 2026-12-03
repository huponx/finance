package service

import (
	"context"
	"testing"

	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func (e *tenv) goalEntries(ctx context.Context, ws, goal string) []*financev1.SavingsEntry {
	e.t.Helper()
	r, err := e.svc.ListSavingsEntries(ctx, &financev1.ListSavingsEntriesRequest{WorkspaceId: ws, GoalId: goal})
	e.ok(err)
	return r.Entries
}

// kinds counts the entries of a goal per kind.
func kinds(list []*financev1.SavingsEntry) map[financev1.SavingsEntryKind]int {
	m := map[financev1.SavingsEntryKind]int{}
	for _, x := range list {
		m[x.Kind]++
	}
	return m
}

func useOf(goal string, amount int64, markUsed, release bool) func(*financev1.CreateTransactionRequest) {
	return func(r *financev1.CreateTransactionRequest) {
		r.SavingsUse = &financev1.SavingsUseInput{GoalId: goal, AmountMinor: amount, MarkUsed: markUsed, ReleaseUnused: release}
	}
}

// The goal is told, in the same write, that an expense used its money; the unused part goes back when the person says it is done.
func TestSavingsUseByExpense(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 25_000)
	food := e.cat(ws, "Food")
	g := e.goal(ctx, ws, "Phone", 20_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 20_000)

	tx := e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, acc.Id, 19_000, food, useOf(g.Id, 19_000, true, true))
	if len(tx.SavingsUses) != 1 || tx.SavingsUses[0].GoalId != g.Id || tx.SavingsUses[0].GoalName != "Phone" || tx.SavingsUses[0].AmountMinor != 19_000 {
		t.Fatalf("uses of the expense %+v", tx.SavingsUses)
	}
	got := e.getGoal(ctx, ws, g.Id)
	if got.Status != financev1.SavingsStatus_SAVINGS_STATUS_USED || got.UsedAt == nil || got.AllocatedMinor != 0 {
		t.Fatalf("the goal is used and holds nothing: %+v", got)
	}
	a := e.account1(ctx, ws, acc.Id)
	if a.BalanceMinor != 6_000 || a.AllocatedMinor != 0 {
		t.Errorf("only the expense moved money: %+v", a)
	}
	// Allocate +20, Use -19, Unused -1: nothing was erased
	list := e.goalEntries(ctx, ws, g.Id)
	k := kinds(list)
	if len(list) != 3 || k[financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_CONTRIBUTION] != 1 || k[financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_USE] != 1 || k[financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_WITHDRAWAL] != 1 {
		t.Fatalf("entries %v", list)
	}
	for _, x := range list {
		switch x.Kind {
		case financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_USE:
			if x.TransactionId != tx.Id || x.AmountMinor != 19_000 {
				t.Errorf("use %+v", x)
			}
		case financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_WITHDRAWAL:
			if !x.Closing || x.AmountMinor != 1_000 {
				t.Errorf("unused %+v", x)
			}
		}
	}
	// the expense is read back with the goal
	r, err := e.svc.GetTransaction(ctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	if len(r.Transaction.SavingsUses) != 1 {
		t.Errorf("get: %+v", r.Transaction.SavingsUses)
	}
	// a used goal sets no more money aside until it is reopened
	_, err = e.contribute(ctx, ws, g.Id, acc.Id, 100)
	e.want(err, codes.FailedPrecondition, "a used goal")
	_, err = e.svc.ReopenSavingsGoal(ctx, &financev1.ReopenSavingsGoalRequest{WorkspaceId: ws, GoalId: g.Id})
	e.ok(err)
	if e.getGoal(ctx, ws, g.Id).Status == financev1.SavingsStatus_SAVINGS_STATUS_USED {
		t.Error("reopened")
	}
	e.mustContribute(ctx, ws, g.Id, acc.Id, 100)
	e.reconcile(ws)
}

// The goal does not become used because its allocation fell: the person confirms it, and chooses what happens to the rest.
func TestSavingsUseNeedsConfirmationAndKeepsTheRest(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 25_000)
	food := e.cat(ws, "Food")
	g := e.goal(ctx, ws, "Phone", 20_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 20_000)

	e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, acc.Id, 20_000, food, useOf(g.Id, 20_000, false, false))
	got := e.getGoal(ctx, ws, g.Id)
	if got.AllocatedMinor != 0 || got.Status == financev1.SavingsStatus_SAVINGS_STATUS_USED || got.Status == financev1.SavingsStatus_SAVINGS_STATUS_COMPLETED {
		t.Fatalf("not used by itself, and no more complete: %+v", got)
	}

	// a second purchase from the same goal; then the person says it is done and keeps what is left
	e.mustContribute(ctx, ws, g.Id, acc.Id, 3_000)
	e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, acc.Id, 1_000, food, useOf(g.Id, 1_000, false, false))
	r, err := e.svc.MarkSavingsGoalUsed(ctx, &financev1.MarkSavingsGoalUsedRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: g.Id})
	e.ok(err)
	if r.Goal.Status != financev1.SavingsStatus_SAVINGS_STATUS_USED || r.Goal.AllocatedMinor != 2_000 {
		t.Errorf("used and keeps its money: %+v", r.Goal)
	}
	if kinds(e.goalEntries(ctx, ws, g.Id))[financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_WITHDRAWAL] != 0 {
		t.Error("nothing was released")
	}
	// the same call again changes nothing
	r, err = e.svc.MarkSavingsGoalUsed(ctx, &financev1.MarkSavingsGoalUsedRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: g.Id, ReleaseUnused: true})
	e.ok(err)
	if r.Goal.AllocatedMinor != 2_000 {
		t.Errorf("already used: %+v", r.Goal)
	}
	e.reconcile(ws)
}

func TestSavingsUseLimits(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 25_000)
	other := e.account(ctx, ws, "Other", cash, 25_000)
	food := e.cat(ws, "Food")
	g := e.goal(ctx, ws, "Phone", 20_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 10_000)
	mk := func(account string, amount int64, mod func(*financev1.CreateTransactionRequest)) error {
		req := &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, AccountId: account,
			AmountMinor: amount, OccurredOn: e.now.Format("2006-01-02"), Splits: []*financev1.Split{{CategoryId: food}}}
		mod(req)
		_, err := e.svc.CreateTransaction(ctx, req)
		return err
	}
	// more than the goal holds, more than the expense costs, from an account the goal holds nothing on, a planned expense,
	// an income: the whole write is refused, the expense too
	e.want(mk(acc.Id, 11_000, useOf(g.Id, 10_001, false, false)), codes.FailedPrecondition, "more than held")
	e.want(mk(acc.Id, 5_000, useOf(g.Id, 6_000, false, false)), codes.FailedPrecondition, "more than the expense")
	e.want(mk(other.Id, 5_000, useOf(g.Id, 1_000, false, false)), codes.FailedPrecondition, "held on another account")
	e.want(mk(acc.Id, 5_000, func(r *financev1.CreateTransactionRequest) {
		useOf(g.Id, 1_000, false, false)(r)
		r.OccurredOn = "2026-12-20"
	}), codes.InvalidArgument, "planned")
	e.want(mk(acc.Id, 5_000, useOf(g.Id, 0, false, false)), codes.InvalidArgument, "zero")
	e.want(mk(acc.Id, 5_000, useOf("00000000-0000-0000-0000-000000000000", 1_000, false, false)), codes.NotFound, "unknown goal")
	if b := e.balance(ctx, ws, acc.Id); b != 25_000 {
		t.Errorf("a refused write left an expense: %d", b)
	}
	if got := e.getGoal(ctx, ws, g.Id); got.AllocatedMinor != 10_000 {
		t.Errorf("a refused write moved the goal: %+v", got)
	}
	// income takes no money out
	req := &financev1.CreateTransactionRequest{WorkspaceId: ws, IdempotencyKey: key(), Type: financev1.TransactionType_TRANSACTION_TYPE_INCOME, AccountId: acc.Id, AmountMinor: 5_000,
		OccurredOn: e.now.Format("2006-01-02"), Splits: []*financev1.Split{{CategoryId: e.cat(ws, "Salary")}},
		SavingsUse: &financev1.SavingsUseInput{GoalId: g.Id, AmountMinor: 1_000}}
	_, err := e.svc.CreateTransaction(ctx, req)
	e.want(err, codes.InvalidArgument, "an income")
	e.reconcile(ws)
}

// Voiding what used the goal gives the money back to it, and the goal is not used any more; the amount and the account of
// what a goal paid for cannot be changed.
func TestSavingsUseVoidAndGuard(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 25_000)
	food := e.cat(ws, "Food")
	g := e.goal(ctx, ws, "Phone", 20_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 20_000)
	tx := e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, acc.Id, 19_000, food, useOf(g.Id, 19_000, true, true))

	_, err := e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id, ExpectedVersion: tx.Version, AccountId: acc.Id,
		AmountMinor: 18_000, OccurredOn: tx.OccurredOn, Splits: []*financev1.Split{{CategoryId: food}}})
	e.want(err, codes.FailedPrecondition, "the amount of what a goal paid for")
	// the note is not money
	_, err = e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id, ExpectedVersion: tx.Version, AccountId: acc.Id,
		AmountMinor: 19_000, OccurredOn: tx.OccurredOn, Note: "iPhone", Splits: []*financev1.Split{{CategoryId: food}}})
	e.ok(err)

	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	got := e.getGoal(ctx, ws, g.Id)
	if got.Status == financev1.SavingsStatus_SAVINGS_STATUS_USED || got.AllocatedMinor != 19_000 {
		t.Fatalf("the goal is back: %+v", got)
	}
	if k := kinds(e.goalEntries(ctx, ws, g.Id)); k[financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_UNUSE] != 1 {
		t.Errorf("an unuse, nothing erased: %v", k)
	}
	if a := e.account1(ctx, ws, acc.Id); a.BalanceMinor != 25_000 || a.AllocatedMinor != 19_000 {
		t.Errorf("%+v", a)
	}
	// voiding twice gives nothing back twice
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	if e.getGoal(ctx, ws, g.Id).AllocatedMinor != 19_000 {
		t.Error("given back twice")
	}
	e.reconcile(ws)
}

// A transfer to a savings account uses the goal as well: the money left the account the goal held it on.
func TestSavingsUseByTransfer(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 25_000)
	sav := e.account(ctx, ws, "Savings", bank, 0)
	g := e.goal(ctx, ws, "Holiday", 20_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 20_000)

	req := &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: acc.Id, ToAccountId: sav.Id, AmountMinor: 20_000,
		OccurredOn: e.now.Format("2006-01-02"), SavingsUse: &financev1.SavingsUseInput{GoalId: g.Id, AmountMinor: 20_000, MarkUsed: true, ReleaseUnused: true}}
	r, err := e.svc.CreateTransfer(ctx, req)
	e.ok(err)
	if len(r.Transaction.SavingsUses) != 1 {
		t.Fatalf("%+v", r.Transaction)
	}
	if got := e.getGoal(ctx, ws, g.Id); got.Status != financev1.SavingsStatus_SAVINGS_STATUS_USED || got.AllocatedMinor != 0 {
		t.Errorf("%+v", got)
	}
	// a goal that holds money on the account the transfer goes to has nothing taken out there
	g2 := e.goal(ctx, ws, "Rainy day", 5_000)
	e.mustContribute(ctx, ws, g2.Id, sav.Id, 1_000)
	_, err = e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: acc.Id, ToAccountId: sav.Id, AmountMinor: 100,
		OccurredOn: e.now.Format("2006-01-02"), SavingsUse: &financev1.SavingsUseInput{GoalId: g2.Id, AmountMinor: 100}})
	e.want(err, codes.FailedPrecondition, "the goal holds its money on the destination")
	// a transfer cannot change its amount once a goal gave money to it
	_, err = e.svc.UpdateTransfer(ctx, &financev1.UpdateTransferRequest{WorkspaceId: ws, TransactionId: r.Transaction.Id, ExpectedVersion: r.Transaction.Version,
		FromAccountId: acc.Id, ToAccountId: sav.Id, AmountMinor: 19_000, OccurredOn: r.Transaction.OccurredOn})
	e.want(err, codes.FailedPrecondition, "the amount of a transfer a goal gave money to")
	e.reconcile(ws)
}

// A debt I owe is paid with a goal; the money of a goal never pays a debt I am owed.
func TestSavingsUseByDebtPayment(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 25_000)
	d := e.debt(ctx, ws, borrow, acc.Id, 10_000)
	g := e.goal(ctx, ws, "Pay Nam", 12_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 12_000)

	pay := func(principal, interest int64, su *financev1.SavingsUseInput) (*financev1.RecordDebtPaymentResponse, error) {
		return e.svc.RecordDebtPayment(ctx, &financev1.RecordDebtPaymentRequest{WorkspaceId: ws, DebtId: d.Id, IdempotencyKey: key(), AccountId: acc.Id,
			PaidOn: e.now.Format("2006-01-02"), PrincipalMinor: principal, InterestMinor: interest, SavingsUse: su})
	}
	// the payment (principal and interest) is what the goal can cover, not more
	_, err := pay(9_000, 1_000, &financev1.SavingsUseInput{GoalId: g.Id, AmountMinor: 10_001})
	e.want(err, codes.FailedPrecondition, "more than the payment")
	r, err := pay(9_000, 1_000, &financev1.SavingsUseInput{GoalId: g.Id, AmountMinor: 10_000, MarkUsed: true, ReleaseUnused: true})
	e.ok(err)
	if len(r.Payment.SavingsUses) != 1 || r.Payment.SavingsUses[0].AmountMinor != 10_000 {
		t.Fatalf("%+v", r.Payment)
	}
	if got := e.getGoal(ctx, ws, g.Id); got.Status != financev1.SavingsStatus_SAVINGS_STATUS_USED || got.AllocatedMinor != 0 {
		t.Errorf("%+v", got)
	}
	l, err := e.svc.ListDebtPayments(ctx, &financev1.ListDebtPaymentsRequest{WorkspaceId: ws, DebtId: d.Id})
	e.ok(err)
	if len(l.Payments) != 1 || len(l.Payments[0].SavingsUses) != 1 {
		t.Errorf("listed %+v", l.Payments)
	}
	// voiding the payment gives the money back to the goal
	_, err = e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: r.Payment.Id})
	e.ok(err)
	if got := e.getGoal(ctx, ws, g.Id); got.Status == financev1.SavingsStatus_SAVINGS_STATUS_USED || got.AllocatedMinor != 10_000 {
		t.Errorf("%+v", got)
	}
	// a debt I am owed
	owed := e.debt(ctx, ws, lend, acc.Id, 1_000)
	_, err = e.svc.RecordDebtPayment(ctx, &financev1.RecordDebtPaymentRequest{WorkspaceId: ws, DebtId: owed.Id, IdempotencyKey: key(), AccountId: acc.Id,
		PaidOn: e.now.Format("2006-01-02"), PrincipalMinor: 500, SavingsUse: &financev1.SavingsUseInput{GoalId: g.Id, AmountMinor: 500}})
	e.want(err, codes.InvalidArgument, "a debt I am owed")
	e.reconcile(ws)
}

// An expense that exists is linked to a goal afterwards, once, and not beyond what it cost.
func TestSavingsUseLinkLater(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 25_000)
	food := e.cat(ws, "Food")
	g := e.goal(ctx, ws, "Phone", 20_000)
	e.mustContribute(ctx, ws, g.Id, acc.Id, 10_000)
	tx := e.expense(ctx, ws, acc.Id, 8_000, food)

	use := func(amount int64, k string) (*financev1.UseSavingsResponse, error) {
		return e.svc.UseSavings(ctx, &financev1.UseSavingsRequest{WorkspaceId: ws, IdempotencyKey: k, GoalId: g.Id, TransactionId: tx.Id, AmountMinor: amount})
	}
	k := key()
	r, err := use(5_000, k)
	e.ok(err)
	if r.Entry.Kind != financev1.SavingsEntryKind_SAVINGS_ENTRY_KIND_USE || r.Entry.TransactionId != tx.Id || r.Goal.AllocatedMinor != 5_000 {
		t.Fatalf("%+v", r)
	}
	// a replay is the same entry and takes nothing twice
	r2, err := use(5_000, k)
	e.ok(err)
	if !r2.Replayed || r2.Entry.Id != r.Entry.Id || e.getGoal(ctx, ws, g.Id).AllocatedMinor != 5_000 {
		t.Errorf("replay %+v", r2)
	}
	_, err = use(3_001, key())
	e.want(err, codes.FailedPrecondition, "more than what is left of the expense")
	_, err = use(3_000, key())
	e.ok(err)
	_, err = e.svc.UseSavings(ctx, &financev1.UseSavingsRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: g.Id, AmountMinor: 1})
	e.want(err, codes.InvalidArgument, "no source")
	_, err = e.svc.UseSavings(ctx, &financev1.UseSavingsRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: g.Id, TransactionId: tx.Id, DebtPaymentId: tx.Id, AmountMinor: 1})
	e.want(err, codes.InvalidArgument, "two sources")
	e.reconcile(ws)
}

// A goal that other people cannot see is counted on the expense without its name.
func TestSavingsUseHidesAGoalFromThoseWhoCannotSeeIt(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	member, mctx := e.user("member")
	ws := e.family(owner)
	e.join(ws, member, workspaceclient.Member)
	acc := e.account(octx, ws, "Joint", cash, 25_000, shared)
	food := e.cat(ws, "Food")
	g := e.goal(octx, ws, "Surprise gift", 20_000)
	e.mustContribute(octx, ws, g.Id, acc.Id, 5_000)
	tx := e.txn(octx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, acc.Id, 5_000, food, useOf(g.Id, 5_000, false, false))
	r, err := e.svc.GetTransaction(mctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: tx.Id})
	e.ok(err)
	if len(r.Transaction.SavingsUses) != 1 || r.Transaction.SavingsUses[0].GoalName != "" || r.Transaction.SavingsUses[0].GoalId != "" {
		t.Errorf("a private goal shown to a member: %+v", r.Transaction.SavingsUses)
	}
}

// The used and the archived goals come a page at a time, the one used (archived) last first; the counts and the total are
// those of every goal, not of the page.
func TestSavingsListGroupsPaged(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	acc := e.account(ctx, ws, "Cash", cash, 100_000)
	list := func(g financev1.SavingsGroup, size int32, token string, hideEmpty bool) *financev1.ListSavingsGoalsResponse {
		t.Helper()
		var h int32
		if hideEmpty {
			h = 1
		}
		r, err := e.svc.ListSavingsGoals(ctx, &financev1.ListSavingsGoalsRequest{WorkspaceId: ws, Group: g, PageSize: size, PageToken: token, HideEmpty: h})
		e.ok(err)
		return r
	}
	names := func(r *financev1.ListSavingsGoalsResponse) []string {
		var out []string
		for _, g := range r.Goals {
			out = append(out, g.Name)
		}
		return out
	}
	active := e.goal(ctx, ws, "Active", 10_000)
	e.mustContribute(ctx, ws, active.Id, acc.Id, 1_000)
	var used []*financev1.SavingsGoal
	for _, n := range []string{"U1", "U2", "U3"} {
		g := e.goal(ctx, ws, n, 10_000)
		e.mustContribute(ctx, ws, g.Id, acc.Id, 500)
		// U2 keeps what is left, the others give it back
		_, err := e.svc.MarkSavingsGoalUsed(ctx, &financev1.MarkSavingsGoalUsedRequest{WorkspaceId: ws, IdempotencyKey: key(), GoalId: g.Id, ReleaseUnused: n != "U2"})
		e.ok(err)
		used = append(used, g)
	}
	old := e.goal(ctx, ws, "Old", 10_000)
	_, err := e.svc.ArchiveSavingsGoal(ctx, &financev1.ArchiveSavingsGoalRequest{WorkspaceId: ws, GoalId: old.Id})
	e.ok(err)

	a := list(financev1.SavingsGroup_SAVINGS_GROUP_ACTIVE, 0, "", false)
	if n := names(a); len(n) != 1 || n[0] != "Active" {
		t.Fatalf("active %v", n)
	}
	if a.UsedCount != 3 || a.UsedEmptyCount != 2 || a.ArchivedCount != 1 || money(a.Allocated, "VND") != 1_500 {
		t.Errorf("counts %d %d %d, held %d", a.UsedCount, a.UsedEmptyCount, a.ArchivedCount, money(a.Allocated, "VND"))
	}
	// the used ones, the one used last first, two at a time
	p1 := list(financev1.SavingsGroup_SAVINGS_GROUP_USED, 2, "", false)
	if n := names(p1); len(n) != 2 || n[0] != "U3" || n[1] != "U2" || p1.NextPageToken == "" {
		t.Fatalf("page 1 %v %q", names(p1), p1.NextPageToken)
	}
	p2 := list(financev1.SavingsGroup_SAVINGS_GROUP_USED, 2, p1.NextPageToken, false)
	if n := names(p2); len(n) != 1 || n[0] != "U1" || p2.NextPageToken != "" {
		t.Errorf("page 2 %v %q", names(p2), p2.NextPageToken)
	}
	// the ones that hold nothing are left out on request
	if n := names(list(financev1.SavingsGroup_SAVINGS_GROUP_USED, 10, "", true)); len(n) != 1 || n[0] != "U2" {
		t.Errorf("hide empty %v", n)
	}
	if n := names(list(financev1.SavingsGroup_SAVINGS_GROUP_ARCHIVED, 10, "", false)); len(n) != 1 || n[0] != "Old" {
		t.Errorf("archived %v", n)
	}
	if _, err := e.svc.ListSavingsGoals(ctx, &financev1.ListSavingsGoalsRequest{WorkspaceId: ws, Group: financev1.SavingsGroup_SAVINGS_GROUP_USED, PageToken: "x"}); err == nil {
		t.Error("a bad token")
	}
	_ = used
}
