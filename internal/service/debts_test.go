package service

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func (e *tenv) debt(ctx context.Context, ws string, kind financev1.DebtKind, account string, amount int64) *financev1.Debt {
	e.t.Helper()
	r, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: kind, Counterparty: "Nam", PrincipalMinor: amount, AccountId: account,
		OpenedOn: e.now.Format("2006-01-02")})
	e.ok(err)
	return r.Debt
}

func (e *tenv) pay(ctx context.Context, ws, debt, account string, principal, interest, fee int64) (*financev1.RecordDebtPaymentResponse, error) {
	return e.svc.RecordDebtPayment(ctx, &financev1.RecordDebtPaymentRequest{WorkspaceId: ws, DebtId: debt, IdempotencyKey: key(), AccountId: account,
		PaidOn: e.now.Format("2006-01-02"), PrincipalMinor: principal, InterestMinor: interest, FeeMinor: fee})
}

const (
	lend   = financev1.DebtKind_DEBT_KIND_LEND
	borrow = financev1.DebtKind_DEBT_KIND_BORROW
)

// Lend 5m from the bank: bank -5m, a receivable of 5m, net worth unchanged, no income or expense. Collecting principal 2m
// plus interest 100k: the bank gets 2.1m, outstanding 3m, and only the 100k interest is income.
func TestLendAndCollect(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 20_000_000)
	before := e.dash(ctx, ws)
	d := e.debt(ctx, ws, lend, b.Id, 5_000_000)
	if e.balance(ctx, ws, b.Id) != 15_000_000 || d.OutstandingMinor != 5_000_000 || d.Status != financev1.DebtStatus_DEBT_STATUS_OPEN {
		t.Fatalf("lend: bank %d outstanding %d status %v", e.balance(ctx, ws, b.Id), d.OutstandingMinor, d.Status)
	}
	after := e.dash(ctx, ws)
	if money(after.Receivables, "VND") != 5_000_000 || money(after.NetWorth, "VND") != money(before.NetWorth, "VND") {
		t.Errorf("receivables %d net worth %d -> %d", money(after.Receivables, "VND"), money(before.NetWorth, "VND"), money(after.NetWorth, "VND"))
	}
	if money(after.Income, "VND") != 0 || money(after.Expense, "VND") != 0 {
		t.Error("creating a debt is income or expense")
	}
	r, err := e.pay(ctx, ws, d.Id, b.Id, 2_000_000, 100_000, 0)
	e.ok(err)
	if r.Payment.TotalMinor != 2_100_000 || r.Debt.OutstandingMinor != 3_000_000 {
		t.Errorf("payment total %d outstanding %d", r.Payment.TotalMinor, r.Debt.OutstandingMinor)
	}
	if e.balance(ctx, ws, b.Id) != 15_000_000+2_100_000 {
		t.Errorf("bank %d, want the principal and the interest", e.balance(ctx, ws, b.Id))
	}
	dd := e.dash(ctx, ws)
	if money(dd.Income, "VND") != 100_000 || money(dd.Expense, "VND") != 0 || money(dd.Receivables, "VND") != 3_000_000 {
		t.Errorf("income %d expense %d receivables %d: only the interest is income", money(dd.Income, "VND"), money(dd.Expense, "VND"), money(dd.Receivables, "VND"))
	}
	interest := e.cat(ws, "Interest received")
	found := false
	for _, x := range dd.ExpenseByCategory {
		if x.Id == interest {
			found = true
		}
	}
	rep, _ := e.svc.GetReport(ctx, &financev1.GetReportRequest{WorkspaceId: ws, Month: e.month(), Months: 1})
	for _, x := range rep.IncomeByCategory {
		if x.Id == interest && x.AmountMinor == 100_000 {
			found = true
		}
	}
	if !found {
		t.Errorf("the interest is not in the Interest received category: %+v", rep.IncomeByCategory)
	}
	// overpaying the principal is refused; paying the rest settles it
	_, err = e.pay(ctx, ws, d.Id, b.Id, 3_000_001, 0, 0)
	e.want(err, codes.FailedPrecondition, "overpay")
	_, err = e.pay(ctx, ws, d.Id, b.Id, 0, 0, 0)
	e.want(err, codes.InvalidArgument, "zero payment")
	r, err = e.pay(ctx, ws, d.Id, b.Id, 3_000_000, 0, 5_000)
	e.ok(err)
	if r.Debt.Status != financev1.DebtStatus_DEBT_STATUS_SETTLED || r.Debt.OutstandingMinor != 0 {
		t.Errorf("not settled: %+v", r.Debt)
	}
	// the fee is income too (fees received)
	if dd = e.dash(ctx, ws); money(dd.Income, "VND") != 105_000 {
		t.Errorf("income %d, want interest 100000 + fee 5000", money(dd.Income, "VND"))
	}
	e.reconcile(ws)
}

// Borrow 5m: account +5m, a payable. Repaying principal 2m + interest 100k: the account -2.1m, payable 3m, expense 100k only.
func TestBorrowAndRepay(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	w := e.account(ctx, ws, "Wallet", cash, 1_000_000)
	d := e.debt(ctx, ws, borrow, w.Id, 5_000_000)
	if e.balance(ctx, ws, w.Id) != 6_000_000 {
		t.Fatalf("wallet %d after borrowing", e.balance(ctx, ws, w.Id))
	}
	dd := e.dash(ctx, ws)
	if money(dd.Payables, "VND") != 5_000_000 || money(dd.Income, "VND") != 0 {
		t.Errorf("payables %d income %d", money(dd.Payables, "VND"), money(dd.Income, "VND"))
	}
	if _, err := e.pay(ctx, ws, d.Id, w.Id, 2_000_000, 100_000, 0); err != nil {
		t.Fatal(err)
	}
	if e.balance(ctx, ws, w.Id) != 6_000_000-2_100_000 {
		t.Errorf("wallet %d", e.balance(ctx, ws, w.Id))
	}
	dd = e.dash(ctx, ws)
	if money(dd.Expense, "VND") != 100_000 || money(dd.Payables, "VND") != 3_000_000 || money(dd.Income, "VND") != 0 {
		t.Errorf("expense %d payables %d: only the interest is an expense", money(dd.Expense, "VND"), money(dd.Payables, "VND"))
	}
	// net worth = assets + receivables - liabilities - payables
	if money(dd.NetWorth, "VND") != 3_900_000-3_000_000 {
		t.Errorf("net worth %d", money(dd.NetWorth, "VND"))
	}
	// a debt with payments cannot be voided; void the payment first, then the debt
	_, err := e.svc.VoidDebt(ctx, &financev1.VoidDebtRequest{WorkspaceId: ws, DebtId: d.Id})
	e.want(err, codes.FailedPrecondition, "void a debt with payments")
	pays, _ := e.svc.ListDebtPayments(ctx, &financev1.ListDebtPaymentsRequest{WorkspaceId: ws, DebtId: d.Id})
	pid := pays.Payments[0].Id
	v, err := e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: pid})
	e.ok(err)
	v2, _ := e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: pid})
	if !v.Payment.Voided || !v2.AlreadyApplied || e.balance(ctx, ws, w.Id) != 6_000_000 {
		t.Errorf("void payment: %v again %v wallet %d", v.Payment.Voided, v2.AlreadyApplied, e.balance(ctx, ws, w.Id))
	}
	if dd = e.dash(ctx, ws); money(dd.Expense, "VND") != 0 || money(dd.Payables, "VND") != 5_000_000 {
		t.Errorf("after voiding the payment: expense %d payables %d", money(dd.Expense, "VND"), money(dd.Payables, "VND"))
	}
	u1, err := e.svc.UndoVoidDebtPayment(ctx, &financev1.UndoVoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: pid})
	e.ok(err)
	if u1.Payment.Voided || e.balance(ctx, ws, w.Id) != 6_000_000-2_100_000 {
		t.Errorf("undo payment: %v wallet %d", u1.Payment.Voided, e.balance(ctx, ws, w.Id))
	}
	e.ok2(e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: pid}))
	e.backdate("finance_debt_payments", pid, 11*time.Minute)
	_, err = e.svc.UndoVoidDebtPayment(ctx, &financev1.UndoVoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: pid})
	e.want(err, codes.FailedPrecondition, "undo after the grace period")
	// now no payment is left: the debt can be voided and undone
	vd, err := e.svc.VoidDebt(ctx, &financev1.VoidDebtRequest{WorkspaceId: ws, DebtId: d.Id})
	e.ok(err)
	if vd.Debt.Status != financev1.DebtStatus_DEBT_STATUS_VOIDED || e.balance(ctx, ws, w.Id) != 1_000_000 {
		t.Errorf("void debt: %v wallet %d", vd.Debt.Status, e.balance(ctx, ws, w.Id))
	}
	_, err = e.svc.UndoVoidDebt(ctx, &financev1.UndoVoidDebtRequest{WorkspaceId: ws, DebtId: d.Id})
	e.ok(err)
	if e.balance(ctx, ws, w.Id) != 6_000_000 {
		t.Errorf("wallet %d after undoing the void", e.balance(ctx, ws, w.Id))
	}
	e.reconcile(ws)
}

// A debt adjustment needs a reason, moves no cash, is neither income nor expense and never makes the outstanding negative.
func TestAdjustDebt(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 1_000)
	d := e.debt(ctx, ws, lend, b.Id, 500)
	adj := func(delta int64, reason string) (*financev1.AdjustDebtResponse, error) {
		return e.svc.AdjustDebt(ctx, &financev1.AdjustDebtRequest{WorkspaceId: ws, DebtId: d.Id, IdempotencyKey: key(), DeltaMinor: delta, Reason: reason})
	}
	_, err := adj(10, "")
	e.want(err, codes.InvalidArgument, "no reason")
	_, err = adj(0, "x")
	e.want(err, codes.InvalidArgument, "zero")
	_, err = adj(-501, "too much")
	e.want(err, codes.FailedPrecondition, "below zero")
	cash0 := e.balance(ctx, ws, b.Id)
	r, err := adj(-100, "forgave part")
	e.ok(err)
	if r.Debt.OutstandingMinor != 400 || e.balance(ctx, ws, b.Id) != cash0 {
		t.Errorf("outstanding %d bank %d -> %d", r.Debt.OutstandingMinor, cash0, e.balance(ctx, ws, b.Id))
	}
	dd := e.dash(ctx, ws)
	if money(dd.Income, "VND") != 0 || money(dd.Expense, "VND") != 0 {
		t.Error("an adjustment of a debt is income or expense")
	}
	// the outstanding is what limits the payments after an adjustment
	_, err = e.pay(ctx, ws, d.Id, b.Id, 401, 0, 0)
	e.want(err, codes.FailedPrecondition, "overpay after the adjustment")
	e.reconcile(ws)
}

// Two concurrent payments cannot overpay a debt.
func TestConcurrentPaymentsCannotOverpay(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 10_000)
	d := e.debt(ctx, ws, lend, b.Id, 1_000)
	var wg sync.WaitGroup
	var ok, refused int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.pay(ctx, ws, d.Id, b.Id, 600, 0, 0)
			switch code(err) {
			case codes.OK:
				atomic.AddInt32(&ok, 1)
			case codes.FailedPrecondition:
				atomic.AddInt32(&refused, 1)
			default:
				t.Errorf("payment: %v", err)
			}
		}()
	}
	wg.Wait()
	g, _ := e.svc.GetDebt(ctx, &financev1.GetDebtRequest{WorkspaceId: ws, DebtId: d.Id})
	if ok != 1 || refused != 7 || g.Debt.OutstandingMinor != 400 {
		t.Errorf("%d paid, %d refused, outstanding %d: want 1, 7 and 400", ok, refused, g.Debt.OutstandingMinor)
	}
	// concurrent void of the payment and a new payment do not break the books
	pays, _ := e.svc.ListDebtPayments(ctx, &financev1.ListDebtPaymentsRequest{WorkspaceId: ws, DebtId: d.Id})
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: pays.Payments[0].Id})
		}()
		go func() {
			defer wg.Done()
			_, _ = e.pay(ctx, ws, d.Id, b.Id, 300, 0, 0)
		}()
	}
	wg.Wait()
	e.reconcile(ws)
}

func TestDebtVisibilityFollowsTheAccount(t *testing.T) {
	f := newFamily(t)
	priv := f.account(f.mc, f.ws, "Mine", bank, 1_000)
	d := f.debt(f.mc, f.ws, lend, priv.Id, 100)
	_, err := f.svc.GetDebt(f.oc, &financev1.GetDebtRequest{WorkspaceId: f.ws, DebtId: d.Id})
	f.want(err, codes.NotFound, "debt of a private account")
	l, _ := f.svc.ListDebts(f.ac, &financev1.ListDebtsRequest{WorkspaceId: f.ws})
	if len(l.Debts) != 0 || money(l.Receivables, "VND") != 0 {
		t.Errorf("the admin sees %d debts, %d receivable", len(l.Debts), money(l.Receivables, "VND"))
	}
	_, err = f.pay(f.oc, f.ws, d.Id, priv.Id, 10, 0, 0)
	f.want(err, codes.NotFound, "pay a hidden debt")
	// a credit card carries no debt of a person
	cc := f.account(f.mc, f.ws, "Visa", card, 0)
	_, err = f.svc.CreateDebt(f.mc, &financev1.CreateDebtRequest{WorkspaceId: f.ws, IdempotencyKey: key(), Kind: lend, Counterparty: "x", PrincipalMinor: 1, AccountId: cc.Id})
	f.want(err, codes.InvalidArgument, "debt on a card")
}

// The payments of a debt are newest first: within a day the one recorded last is first (the id is random).
func TestDebtPaymentsNewestFirst(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	bank1 := e.account(ctx, ws, "Bank", bank, 20_000_000)
	d := e.debt(ctx, ws, lend, bank1.Id, 5_000_000)
	var made []string
	for i := 1; i <= 4; i++ {
		r, err := e.pay(ctx, ws, d.Id, bank1.Id, int64(i)*100_000, 0, 0)
		e.ok(err)
		made = append([]string{r.Payment.Id}, made...)
	}
	l, err := e.svc.ListDebtPayments(ctx, &financev1.ListDebtPaymentsRequest{WorkspaceId: ws, DebtId: d.Id})
	e.ok(err)
	var got []string
	for _, p := range l.Payments {
		got = append(got, p.Id)
	}
	if strings.Join(got, ",") != strings.Join(made, ",") {
		t.Errorf("listed %v, want newest first %v", got, made)
	}
}

// The debts are newest first, on every page: within a day the one entered last is first (the id is random).
func TestListDebtsNewestFirstWithinADay(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	bank1 := e.account(ctx, ws, "Bank", bank, 100_000_000)
	var made []string
	for i := 1; i <= 5; i++ {
		made = append([]string{e.debt(ctx, ws, lend, bank1.Id, int64(i)*100_000).Id}, made...)
	}
	var got []string
	token := ""
	for {
		l, err := e.svc.ListDebts(ctx, &financev1.ListDebtsRequest{WorkspaceId: ws, PageSize: 2, PageToken: token})
		e.ok(err)
		for _, d := range l.Debts {
			got = append(got, d.Id)
		}
		if token = l.NextPageToken; token == "" {
			break
		}
	}
	if strings.Join(got, ",") != strings.Join(made, ",") {
		t.Errorf("listed %v, want newest first %v", got, made)
	}
}

// A debt that existed before the app and was partly paid back: principal_minor is what remains, paid_before_minor is
// shown only. Nothing is posted, so the account is untouched; payments and void work on the remainder.
func TestExistingDebtPaidBefore(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 20_000_000)
	req := func(mod func(*financev1.CreateDebtRequest)) *financev1.CreateDebtRequest {
		r := &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "Nam", PrincipalMinor: 6_000_000,
			AccountId: b.Id, OpenedOn: e.now.Format("2006-01-02"), Existing: true, PaidBeforeMinor: 4_000_000}
		mod(r)
		return r
	}
	r := req(func(*financev1.CreateDebtRequest) {})
	c, err := e.svc.CreateDebt(ctx, r)
	e.ok(err)
	d := c.Debt
	if d.PaidBeforeMinor != 4_000_000 || d.OutstandingMinor != 6_000_000 || d.PrincipalPaidMinor != 0 || e.balance(ctx, ws, b.Id) != 20_000_000 {
		t.Fatalf("paid before %d outstanding %d paid %d bank %d", d.PaidBeforeMinor, d.OutstandingMinor, d.PrincipalPaidMinor, e.balance(ctx, ws, b.Id))
	}
	again, err := e.svc.CreateDebt(ctx, r)
	e.ok(err)
	if again.Debt.Id != d.Id || !again.Replayed {
		t.Errorf("replay made another debt: %v replayed %v", again.Debt.Id, again.Replayed)
	}
	p, err := e.pay(ctx, ws, d.Id, b.Id, 1_000_000, 0, 0)
	e.ok(err)
	if p.Debt.OutstandingMinor != 5_000_000 || p.Debt.PaidBeforeMinor != 4_000_000 || e.balance(ctx, ws, b.Id) != 19_000_000 {
		t.Errorf("after paying: outstanding %d paid before %d bank %d", p.Debt.OutstandingMinor, p.Debt.PaidBeforeMinor, e.balance(ctx, ws, b.Id))
	}
	_, err = e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: p.Payment.Id})
	e.ok(err)
	vd, err := e.svc.VoidDebt(ctx, &financev1.VoidDebtRequest{WorkspaceId: ws, DebtId: d.Id})
	e.ok(err)
	if vd.Debt.Status != financev1.DebtStatus_DEBT_STATUS_VOIDED || e.balance(ctx, ws, b.Id) != 20_000_000 {
		t.Errorf("void: %v bank %d", vd.Debt.Status, e.balance(ctx, ws, b.Id))
	}
	_, err = e.svc.CreateDebt(ctx, req(func(r *financev1.CreateDebtRequest) { r.Existing = false }))
	e.want(err, codes.InvalidArgument, "paid before without existing")
	_, err = e.svc.CreateDebt(ctx, req(func(r *financev1.CreateDebtRequest) { r.PaidBeforeMinor = -1 }))
	e.want(err, codes.InvalidArgument, "negative paid before")
}
