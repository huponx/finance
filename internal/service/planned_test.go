package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huponx/finance/internal/notify"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

const (
	planned = financev1.TransactionStatus_TRANSACTION_STATUS_PLANNED
	posted  = financev1.TransactionStatus_TRANSACTION_STATUS_POSTED
)

// e.now is 2026-11-15 12:00 UTC: 19:00 on the 15th in the default zone (Asia/Ho_Chi_Minh).
const dayAfter = "2026-11-20"

func (e *tenv) txEntries(id string) int {
	e.t.Helper()
	var n int
	e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM finance_ledger_entries WHERE transaction_id = $1::uuid`, id).Scan(&n))
	return n
}

func (e *tenv) planTxn(ctx context.Context, ws string, typ financev1.TransactionType, account string, amount int64, cat, date string) *financev1.Transaction {
	e.t.Helper()
	t := e.txn(ctx, ws, typ, account, amount, cat, func(r *financev1.CreateTransactionRequest) { r.OccurredOn = date })
	if t.Status != planned {
		e.t.Fatalf("a transaction dated %s is %v, want planned", date, t.Status)
	}
	return t
}

func (e *tenv) dashboard(ctx context.Context, ws string) *financev1.GetDashboardResponse {
	e.t.Helper()
	r, err := e.svc.GetDashboard(ctx, &financev1.GetDashboardRequest{WorkspaceId: ws, Month: "2026-11"})
	e.ok(err)
	return r
}

func (e *tenv) spent(ctx context.Context, ws, cat string) int64 {
	e.t.Helper()
	r, err := e.svc.ListBudgets(ctx, &financev1.ListBudgetsRequest{WorkspaceId: ws, Month: "2026-11"})
	e.ok(err)
	for _, l := range r.Categories {
		if l.CategoryId == cat {
			return l.SpentMinor
		}
	}
	return 0
}

func (e *tenv) complete(ctx context.Context, ws string, t *financev1.Transaction, mod func(*financev1.CompleteTransactionRequest)) (*financev1.CompleteTransactionResponse, error) {
	req := &financev1.CompleteTransactionRequest{WorkspaceId: ws, TransactionId: t.Id, IdempotencyKey: key(), ExpectedVersion: t.Version,
		AccountId: t.AccountId, FromAccountId: t.FromAccountId, ToAccountId: t.ToAccountId, AmountMinor: t.AmountMinor, OccurredOn: e.now.Format("2006-01-02"), Note: t.Note}
	if mod != nil {
		mod(req)
	}
	return e.svc.CompleteTransaction(ctx, req)
}

func TestPlannedMovesNothingUntilCompleted(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food, salary := e.cat(ws, "Food"), e.cat(ws, "Salary")
	cashAcc := e.account(ctx, ws, "Cash", cash, 1_000_000)
	bankAcc := e.account(ctx, ws, "Bank", bank, 0)
	_, err := e.svc.SetCategoryBudget(ctx, &financev1.SetCategoryBudgetRequest{WorkspaceId: ws, CategoryId: food, AmountMinor: 5_000_000, EffectiveFrom: "2026-11"})
	e.ok(err)

	exp := e.planTxn(ctx, ws, spend, cashAcc.Id, 100_000, food, dayAfter)
	inc := e.planTxn(ctx, ws, income, cashAcc.Id, 200_000, salary, dayAfter)
	tr, err := e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: cashAcc.Id, ToAccountId: bankAcc.Id,
		AmountMinor: 300_000, OccurredOn: dayAfter, Fee: &financev1.TransferFee{AmountMinor: 1_000}})
	e.ok(err)
	if tr.Transaction.Status != planned {
		t.Fatalf("transfer status %v", tr.Transaction.Status)
	}
	for _, x := range []*financev1.Transaction{exp, inc, tr.Transaction} {
		if n := e.txEntries(x.Id); n != 0 {
			t.Errorf("planned %v has %d entries", x.Type, n)
		}
	}
	if b := e.balance(ctx, ws, cashAcc.Id); b != 1_000_000 {
		t.Errorf("cash %d after planning", b)
	}
	if b := e.balance(ctx, ws, bankAcc.Id); b != 0 {
		t.Errorf("bank %d after planning", b)
	}
	d := e.dashboard(ctx, ws)
	if money(d.Income, "VND") != 0 || money(d.Expense, "VND") != 0 || money(d.NetWorth, "VND") != 1_000_000 {
		t.Errorf("dashboard income %v expense %v net %v", d.Income, d.Expense, d.NetWorth)
	}
	if len(d.Upcoming) != 3 || d.Today != "2026-11-15" || d.Upcoming[0].Status != planned {
		t.Errorf("upcoming %d today %q", len(d.Upcoming), d.Today)
	}
	if len(d.Recent) != 0 {
		t.Errorf("recent has %d planned rows", len(d.Recent))
	}
	if s := e.spent(ctx, ws, food); s != 0 {
		t.Errorf("budget spent %d", s)
	}
	rep, err := e.svc.GetReport(ctx, &financev1.GetReportRequest{WorkspaceId: ws, Month: "2026-11", Months: 1})
	e.ok(err)
	if rep.IncomeMinor != 0 || rep.ExpenseMinor != 0 || len(rep.TopTransactions) != 0 {
		t.Errorf("report income %d expense %d top %d", rep.IncomeMinor, rep.ExpenseMinor, len(rep.TopTransactions))
	}
	for _, f := range rep.AccountFlow {
		if f.InflowMinor != 0 || f.OutflowMinor != 0 || f.TransfersInMinor != 0 {
			t.Errorf("account flow %+v", f)
		}
	}
	// the Transactions page still lists them, and filters by status
	all, err := e.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: ws})
	e.ok(err)
	pl, err := e.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: ws, Status: planned})
	e.ok(err)
	po, err := e.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: ws, Status: posted})
	e.ok(err)
	if len(pl.Transactions) == 3 && (pl.Transactions[0].Id != exp.Id && pl.Transactions[0].Id != inc.Id && pl.Transactions[0].Id != tr.Transaction.Id) {
		t.Error("planned list")
	}
	if len(all.Transactions) != 3 || len(pl.Transactions) != 3 || len(po.Transactions) != 0 {
		t.Errorf("list all %d planned %d posted %d", len(all.Transactions), len(pl.Transactions), len(po.Transactions))
	}
	e.reconcile(ws)

	// complete the expense with another amount, account and date: everything moves
	e.now = e.now.Add(48 * time.Hour)
	done, err := e.complete(ctx, ws, exp, func(r *financev1.CompleteTransactionRequest) {
		r.AmountMinor, r.AccountId, r.Note, r.OccurredOn = 120_000, bankAcc.Id, "actual", "2026-11-16"
	})
	e.ok(err)
	x := done.Transaction
	if x.Status != posted || x.CompletedAt == nil || x.AmountMinor != 120_000 || x.AccountId != bankAcc.Id || x.OccurredOn != "2026-11-16" || x.Note != "actual" || x.Version != exp.Version+1 {
		t.Errorf("completed %+v", x)
	}
	if e.txEntries(x.Id) != 1 {
		t.Error("completing posts one entry")
	}
	if b := e.balance(ctx, ws, bankAcc.Id); b != -120_000 {
		t.Errorf("bank %d", b)
	}
	if b := e.balance(ctx, ws, cashAcc.Id); b != 1_000_000 {
		t.Errorf("cash %d", b)
	}
	d = e.dashboard(ctx, ws)
	if money(d.Expense, "VND") != 120_000 || len(d.Upcoming) != 2 || len(d.Recent) != 1 {
		t.Errorf("dashboard expense %v upcoming %d recent %d", d.Expense, len(d.Upcoming), len(d.Recent))
	}
	if s := e.spent(ctx, ws, food); s != 120_000 {
		t.Errorf("budget spent %d", s)
	}
	// income, then the transfer (its fee is an expense)
	_, err = e.complete(ctx, ws, inc, nil)
	e.ok(err)
	_, err = e.complete(ctx, ws, tr.Transaction, nil)
	e.ok(err)
	if b := e.balance(ctx, ws, cashAcc.Id); b != 1_000_000+200_000-300_000-1_000 {
		t.Errorf("cash %d", b)
	}
	if b := e.balance(ctx, ws, bankAcc.Id); b != -120_000+300_000 {
		t.Errorf("bank %d", b)
	}
	e.reconcile(ws)
}

func TestCompleteRules(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	other := e.cat(ws, "Fun")
	acc := e.account(ctx, ws, "Cash", cash, 1_000_000)

	p := e.txn(ctx, ws, spend, acc.Id, 100_000, food, func(r *financev1.CreateTransactionRequest) {
		r.OccurredOn = dayAfter
		r.Splits = []*financev1.Split{{CategoryId: food, AmountMinor: 60_000}, {CategoryId: other, AmountMinor: 40_000}}
	})
	// a date after today is refused; a stale version is refused
	_, err := e.complete(ctx, ws, p, func(r *financev1.CompleteTransactionRequest) { r.OccurredOn = dayAfter })
	e.want(err, codes.InvalidArgument, "complete in the future")
	_, err = e.complete(ctx, ws, p, func(r *financev1.CompleteTransactionRequest) { r.ExpectedVersion = 99 })
	e.want(err, codes.Aborted, "stale")
	_, err = e.complete(ctx, ws, p, func(r *financev1.CompleteTransactionRequest) { r.AmountMinor = 0 })
	e.want(err, codes.InvalidArgument, "no amount")
	if e.txEntries(p.Id) != 0 || e.balance(ctx, ws, acc.Id) != 1_000_000 {
		t.Fatal("a refused completion changed the ledger")
	}
	// the splits follow a new amount
	k := key()
	r, err := e.complete(ctx, ws, p, func(r *financev1.CompleteTransactionRequest) { r.AmountMinor, r.IdempotencyKey = 50_000, k })
	e.ok(err)
	sum := int64(0)
	for _, sp := range r.Transaction.Splits {
		sum += sp.AmountMinor
		if sp.CategoryId == food && sp.AmountMinor != 30_000 || sp.CategoryId == other && sp.AmountMinor != 20_000 {
			t.Errorf("split %+v", sp)
		}
	}
	if sum != 50_000 || len(r.Transaction.Splits) != 2 {
		t.Errorf("splits %+v", r.Transaction.Splits)
	}
	// the same key replays; a posted transaction is already applied
	again, err := e.complete(ctx, ws, p, func(r *financev1.CompleteTransactionRequest) { r.AmountMinor, r.IdempotencyKey = 50_000, k })
	e.ok(err)
	if !again.AlreadyApplied {
		t.Error("a replay is not reported")
	}
	twice, err := e.complete(ctx, ws, p, nil)
	e.ok(err)
	if !twice.AlreadyApplied || e.txEntries(p.Id) != 1 || e.balance(ctx, ws, acc.Id) != 950_000 {
		t.Errorf("second completion: applied %v entries %d balance %d", twice.AlreadyApplied, e.txEntries(p.Id), e.balance(ctx, ws, acc.Id))
	}
	// a voided planned transaction cannot be completed
	v := e.planTxn(ctx, ws, spend, acc.Id, 10_000, food, dayAfter)
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: v.Id})
	e.ok(err)
	v.Version++ // the delete bumped it
	_, err = e.complete(ctx, ws, v, nil)
	e.want(err, codes.FailedPrecondition, "voided")
	e.reconcile(ws)
}

func TestPlannedUpdateVoidUndoRefund(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 1_000_000)
	bankAcc := e.account(ctx, ws, "Bank", bank, 0)

	p := e.planTxn(ctx, ws, spend, acc.Id, 100_000, food, dayAfter)
	// a planned expense cannot be refunded
	_, err := e.svc.CreateRefund(ctx, &financev1.CreateRefundRequest{WorkspaceId: ws, IdempotencyKey: key(), RefundOfTransactionId: p.Id, AmountMinor: 1,
		Splits: []*financev1.Split{{CategoryId: food}}})
	e.want(err, codes.FailedPrecondition, "refund of a planned expense")
	// update: amount, date and account change with no entries and it stays planned
	up, err := e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: p.Id, ExpectedVersion: p.Version, AccountId: bankAcc.Id,
		AmountMinor: 150_000, OccurredOn: "2026-12-01", Note: "moved", Splits: []*financev1.Split{{CategoryId: food}}})
	e.ok(err)
	if x := up.Transaction; x.Status != planned || x.AmountMinor != 150_000 || x.AccountId != bankAcc.Id || e.txEntries(p.Id) != 0 {
		t.Errorf("updated %+v entries %d", x, e.txEntries(p.Id))
	}
	// void and undo touch voided_at only
	del, err := e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: p.Id})
	e.ok(err)
	if !del.Transaction.Voided || del.Transaction.Status != planned || e.txEntries(p.Id) != 0 {
		t.Errorf("voided %+v", del.Transaction)
	}
	und, err := e.svc.UndoDeleteTransaction(ctx, &financev1.UndoDeleteTransactionRequest{WorkspaceId: ws, TransactionId: p.Id})
	e.ok(err)
	if und.Transaction.Voided || und.Transaction.Status != planned || e.txEntries(p.Id) != 0 {
		t.Errorf("undone %+v", und.Transaction)
	}
	// a posted transaction cannot be moved to the future
	q := e.expense(ctx, ws, acc.Id, 10_000, food)
	_, err = e.svc.UpdateTransaction(ctx, &financev1.UpdateTransactionRequest{WorkspaceId: ws, TransactionId: q.Id, ExpectedVersion: q.Version, AccountId: acc.Id,
		AmountMinor: 10_000, OccurredOn: dayAfter, Splits: []*financev1.Split{{CategoryId: food}}})
	e.want(err, codes.InvalidArgument, "posted to the future")
	// a planned transfer likewise
	tr, err := e.svc.CreateTransfer(ctx, &financev1.CreateTransferRequest{WorkspaceId: ws, IdempotencyKey: key(), FromAccountId: acc.Id, ToAccountId: bankAcc.Id, AmountMinor: 5_000, OccurredOn: dayAfter})
	e.ok(err)
	ut, err := e.svc.UpdateTransfer(ctx, &financev1.UpdateTransferRequest{WorkspaceId: ws, TransactionId: tr.Transaction.Id, ExpectedVersion: tr.Transaction.Version,
		FromAccountId: bankAcc.Id, ToAccountId: acc.Id, AmountMinor: 6_000, OccurredOn: dayAfter})
	e.ok(err)
	if ut.Transaction.Status != planned || e.txEntries(tr.Transaction.Id) != 0 {
		t.Errorf("planned transfer update %+v", ut.Transaction)
	}
	pt := e.transfer(ctx, ws, acc.Id, bankAcc.Id, 5_000, nil)
	_, err = e.svc.UpdateTransfer(ctx, &financev1.UpdateTransferRequest{WorkspaceId: ws, TransactionId: pt.Id, ExpectedVersion: pt.Version,
		FromAccountId: acc.Id, ToAccountId: bankAcc.Id, AmountMinor: 5_000, OccurredOn: dayAfter})
	e.want(err, codes.InvalidArgument, "posted transfer to the future")
	e.reconcile(ws)
}

func TestWorkspaceTimezoneDecidesToday(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 1_000_000)
	// 2026-11-15 20:00 UTC: already the 16th in Ho Chi Minh (UTC+7), still the 15th in Los Angeles
	e.now = time.Date(2026, 11, 15, 20, 0, 0, 0, time.UTC)
	mk := func(date string) *financev1.Transaction {
		return e.txn(ctx, ws, spend, acc.Id, 1_000, food, func(r *financev1.CreateTransactionRequest) { r.OccurredOn = date })
	}
	if s := mk("2026-11-16").Status; s != posted {
		t.Errorf("the 16th in the default zone is %v", s)
	}
	if x := mk("2026-11-17"); x.Status != planned {
		t.Errorf("the 17th is %v", x.Status)
	}
	if x := mk(""); x.OccurredOn != "2026-11-16" || x.Status != posted {
		t.Errorf("an empty date is %s %v in the default zone", x.OccurredOn, x.Status)
	}
	_, err := e.svc.UpdateSettings(ctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Timezone: "America/Los_Angeles"})
	e.ok(err)
	s, err := e.svc.GetSettings(ctx, &financev1.GetSettingsRequest{WorkspaceId: ws})
	e.ok(err)
	if s.Settings.Timezone != "America/Los_Angeles" {
		t.Errorf("timezone %q", s.Settings.Timezone)
	}
	if x := mk("2026-11-16"); x.Status != planned {
		t.Errorf("the 16th in Los Angeles is %v", x.Status)
	}
	if x := mk(""); x.OccurredOn != "2026-11-15" || x.Status != posted {
		t.Errorf("an empty date is %s %v in Los Angeles", x.OccurredOn, x.Status)
	}
	if d := e.dashboard(ctx, ws); d.Today != "2026-11-15" {
		t.Errorf("dashboard today %s", d.Today)
	}
	_, err = e.svc.UpdateSettings(ctx, &financev1.UpdateSettingsRequest{WorkspaceId: ws, Timezone: "Mars/Olympus"})
	e.want(err, codes.InvalidArgument, "unknown zone")
	e.reconcile(ws)
}

// countSender counts every call (unlike fakeSender it does not collapse repeated keys) and can fail or wait.
type countSender struct {
	mu    sync.Mutex
	calls []notifyclient.Request
	fail  func(notifyclient.Request) bool
	delay time.Duration
	n     atomic.Int32
}

func (c *countSender) Notify(_ context.Context, r notifyclient.Request) (notifyclient.Result, error) {
	c.n.Add(1)
	time.Sleep(c.delay)
	if c.fail != nil && c.fail(r) {
		return notifyclient.Result{}, errors.New("courier down")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, r)
	return notifyclient.Result{Queued: len(r.UserIDs)}, nil
}

func (c *countSender) take() []notifyclient.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.calls
	c.calls = nil
	return out
}

func (e *tenv) plannedNotifier(s notify.Sender) *notify.Notifier {
	n := notify.New(e.st, s, nil, notify.WithOrigin("https://money.test"), notify.WithClock(func() time.Time { return e.now }))
	e.svc = New(e.st, e.fake, WithNotifier(n))
	return n
}

func TestPlannedDueJob(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 1_000_000)
	cs := &countSender{}
	n := e.plannedNotifier(cs)
	run := func() []notifyclient.Request {
		t.Helper()
		n.Wait()
		e.ok(n.PlannedDue(ctx))
		return cs.take()
	}
	p := e.planTxn(ctx, ws, spend, acc.Id, 100_000, food, dayAfter)
	before := e.balance(ctx, ws, acc.Id)

	if got := run(); len(got) != 0 {
		t.Fatalf("before the day: %d", len(got))
	}
	// the due day (noon UTC of the 20th is the evening of the 20th in the default zone)
	n.Wait()
	e.now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	got := run()
	if len(got) != 1 || got[0].EventType != notify.TypePlannedDue || got[0].Data["state"] != "due" || got[0].UserIDs[0] != u ||
		got[0].IdempotencyKey != "finance:"+ws+":planned:"+p.Id+":due" || got[0].Data["due_on"] != dayAfter {
		t.Fatalf("due: %+v", got)
	}
	if got := run(); len(got) != 0 {
		t.Fatalf("second run on the due day sent %d", len(got))
	}
	// the next day: overdue, once
	n.Wait()
	e.now = e.now.Add(24 * time.Hour)
	got = run()
	if len(got) != 1 || got[0].Data["state"] != "overdue" || got[0].IdempotencyKey != "finance:"+ws+":planned:"+p.Id+":overdue" {
		t.Fatalf("overdue: %+v", got)
	}
	if got := run(); len(got) != 0 {
		t.Fatalf("second run overdue sent %d", len(got))
	}
	n.Wait()
	e.now = e.now.Add(5 * 24 * time.Hour)
	if got := run(); len(got) != 0 {
		t.Fatalf("a later day sent %d", len(got))
	}
	// the job only notifies
	x, err := e.svc.GetTransaction(ctx, &financev1.GetTransactionRequest{WorkspaceId: ws, TransactionId: p.Id})
	e.ok(err)
	if x.Transaction.Status != planned || e.txEntries(p.Id) != 0 || e.balance(ctx, ws, acc.Id) != before {
		t.Error("the job changed the ledger or completed the transaction")
	}

	// a missed due day goes straight to overdue, once
	n.Wait()
	e.now = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	q := e.planTxn(ctx, ws, spend, acc.Id, 5_000, food, "2026-11-24")
	n.Wait()
	e.now = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	got = run()
	if len(got) != 1 || got[0].Data["state"] != "overdue" {
		t.Fatalf("missed day: %+v", got)
	}
	n.Wait()
	e.now = e.now.Add(24 * time.Hour)
	if got := run(); len(got) != 0 {
		t.Fatalf("after the missed day sent %d", len(got))
	}
	// completed or voided meanwhile: nothing
	r1 := e.planTxn(ctx, ws, spend, acc.Id, 1_000, food, "2026-11-28")
	r2 := e.planTxn(ctx, ws, spend, acc.Id, 1_000, food, "2026-11-28")
	n.Wait()
	e.now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	_, err = e.complete(ctx, ws, r1, nil)
	e.ok(err)
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: r2.Id})
	e.ok(err)
	if got := run(); len(got) != 0 {
		t.Fatalf("completed or voided sent %d", len(got))
	}
	_ = q
	e.reconcile(ws)
}

func TestPlannedDueSwitchAndFailures(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 1_000_000)
	cs := &countSender{}
	n := e.plannedNotifier(cs)
	a := e.planTxn(ctx, ws, spend, acc.Id, 1_000, food, dayAfter)
	b := e.planTxn(ctx, ws, spend, acc.Id, 2_000, food, dayAfter)
	n.Wait()
	e.now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	// the switch off: nothing is sent and nothing is marked
	e.switches(ctx, ws, &financev1.NotificationSettings{Budget: true})
	e.ok(n.PlannedDue(ctx))
	if cs.n.Load() != 0 {
		t.Fatal("sent with the switch off")
	}
	e.switches(ctx, ws, &financev1.NotificationSettings{PlannedDue: true})

	// one failing item does not stop the rest and is retried at the next run
	cs.fail = func(r notifyclient.Request) bool { return r.IdempotencyKey == "finance:"+ws+":planned:"+a.Id+":due" }
	e.ok(n.PlannedDue(ctx))
	got := cs.take()
	if len(got) != 1 || got[0].IdempotencyKey != "finance:"+ws+":planned:"+b.Id+":due" {
		t.Fatalf("with one failing: %+v", got)
	}
	cs.fail = nil
	e.ok(n.PlannedDue(ctx))
	got = cs.take()
	if len(got) != 1 || got[0].IdempotencyKey != "finance:"+ws+":planned:"+a.Id+":due" {
		t.Fatalf("retry: %+v", got)
	}
	e.ok(n.PlannedDue(ctx))
	if len(cs.take()) != 0 {
		t.Fatal("sent again after success")
	}
}

func TestPlannedDueConcurrentRunsSendOnce(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 1_000_000)
	cs := &countSender{delay: 200 * time.Millisecond}
	n := e.plannedNotifier(cs)
	e.planTxn(ctx, ws, spend, acc.Id, 1_000, food, dayAfter)
	n.Wait()
	e.now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = n.PlannedDue(ctx)
		}()
	}
	wg.Wait()
	if c := cs.n.Load(); c != 1 {
		t.Errorf("three concurrent runs sent %d times", c)
	}
}

func TestPlannedDueOnlyToViewers(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, _ := e.user("member")
	e.join(ws, member, workspaceclient.Member)
	food := e.cat(ws, "Food")
	private := e.account(octx, ws, "Mine", cash, 1_000_000)
	pub := e.account(octx, ws, "Home", cash, 1_000_000, shared)
	cs := &countSender{}
	n := e.plannedNotifier(cs)
	e.planTxn(octx, ws, spend, private.Id, 1_000, food, dayAfter)
	n.Wait()
	e.now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	e.ok(n.PlannedDue(octx))
	got := cs.take()
	if len(got) != 1 || len(got[0].UserIDs) != 1 || got[0].UserIDs[0] != owner {
		t.Fatalf("private account: %+v", got)
	}
	n.Wait()
	e.now = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	e.planTxn(octx, ws, spend, pub.Id, 1_000, food, "2026-11-23")
	n.Wait()
	e.now = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	e.ok(n.PlannedDue(octx))
	got = cs.take()
	var forShared *notifyclient.Request
	for i := range got {
		if got[i].Data["state"] == "due" {
			forShared = &got[i]
		}
	}
	if forShared == nil || len(forShared.UserIDs) != 2 {
		t.Fatalf("shared account: %+v", got)
	}
}

func TestPlannedListNearestFirst(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	acc := e.account(ctx, ws, "Cash", cash, 1_000_000)
	far := e.planTxn(ctx, ws, spend, acc.Id, 1_000, food, "2026-12-30")
	near := e.planTxn(ctx, ws, spend, acc.Id, 1_000, food, "2026-11-16")
	mid := e.planTxn(ctx, ws, spend, acc.Id, 1_000, food, "2026-12-01")
	var got []string
	tok := ""
	for {
		r, err := e.svc.ListTransactions(ctx, &financev1.ListTransactionsRequest{WorkspaceId: ws, Status: planned, PageSize: 2, PageToken: tok})
		e.ok(err)
		for _, x := range r.Transactions {
			got = append(got, x.Id)
		}
		if tok = r.NextPageToken; tok == "" {
			break
		}
	}
	if len(got) != 3 || got[0] != near.Id || got[1] != mid.Id || got[2] != far.Id {
		t.Errorf("order %v", got)
	}
}
