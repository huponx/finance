package service

import (
	"context"
	"testing"

	"github.com/huponx/finance/internal/store"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func i32(v int32) *int32 { return &v }

func (e *tenv) loanTerms(first string) *financev1.LoanTerms {
	return &financev1.LoanTerms{Method: financev1.LoanMethod_LOAN_METHOD_EQUAL_PRINCIPAL, RateBps: 1200, TermMonths: 12, FirstDueOn: first}
}

func (e *tenv) loanDebt(ctx context.Context, ws, account string, amount int64, terms *financev1.LoanTerms) *financev1.Debt {
	e.t.Helper()
	r, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "Bank", PrincipalMinor: amount,
		AccountId: account, OpenedOn: e.now.Format("2006-01-02"), Loan: terms})
	e.ok(err)
	return r.Debt
}

func (e *tenv) getDebt(ctx context.Context, ws, id string) *financev1.Debt {
	e.t.Helper()
	r, err := e.svc.GetDebt(ctx, &financev1.GetDebtRequest{WorkspaceId: ws, DebtId: id})
	e.ok(err)
	return r.Debt
}

func (e *tenv) payPeriod(ctx context.Context, ws, debt, account string, seq *int32, principal, interest int64, effect financev1.PrepayEffect) (*financev1.RecordDebtPaymentResponse, error) {
	req := &financev1.RecordDebtPaymentRequest{WorkspaceId: ws, DebtId: debt, IdempotencyKey: key(), AccountId: account, PaidOn: e.now.Format("2006-01-02"),
		PrincipalMinor: principal, InterestMinor: interest, ScheduleSeq: seq}
	if effect != financev1.PrepayEffect_PREPAY_EFFECT_UNSPECIFIED {
		req.PrepayEffect = &effect
	}
	return e.svc.RecordDebtPayment(ctx, req)
}

func TestLoanLifecycle(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 500_000_000)
	d := e.loanDebt(ctx, ws, b.Id, 120_000_000, e.loanTerms("2026-12-05"))
	got := e.getDebt(ctx, ws, d.Id)
	if len(got.Schedule) != 12 || got.DueOn != "2027-11-05" || got.NextPeriod.Seq != 1 || got.NextPeriod.InterestMinor != 1_200_000 {
		t.Fatalf("schedule: %d periods due %s next %+v", len(got.Schedule), got.DueOn, got.NextPeriod)
	}
	if got.PayoffQuote == nil || got.PayoffQuote.PrincipalMinor != 120_000_000 {
		t.Fatalf("payoff %+v", got.PayoffQuote)
	}
	// period 1, then a prepayment of 30,000,000 that recomputes the rest
	r, err := e.payPeriod(ctx, ws, d.Id, b.Id, i32(1), 10_000_000, 1_200_000, 0)
	e.ok(err)
	if r.Debt.OutstandingMinor != 110_000_000 || r.Debt.Schedule[0].Status != financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_DONE || r.Debt.NextPeriod.Seq != 2 {
		t.Fatalf("after period 1: %d %+v", r.Debt.OutstandingMinor, r.Debt.NextPeriod)
	}
	pre, err := e.payPeriod(ctx, ws, d.Id, b.Id, nil, 30_000_000, 0, financev1.PrepayEffect_PREPAY_EFFECT_RECOMPUTE)
	e.ok(err)
	if s := pre.Debt.Schedule[1]; s.PrincipalMinor != 7_272_727 || s.InterestMinor != 800_000 {
		t.Fatalf("recompute: %+v", s)
	}
	// voiding the prepayment brings the schedule back
	v, err := e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: pre.Payment.Id})
	e.ok(err)
	_ = v
	if s := e.getDebt(ctx, ws, d.Id).Schedule[1]; s.PrincipalMinor != 10_000_000 || s.InterestMinor != 1_100_000 {
		t.Fatalf("after void: %+v", s)
	}
	// the same prepayment with the offset effect: periods 2..4 pay no principal
	_, err = e.payPeriod(ctx, ws, d.Id, b.Id, nil, 30_000_000, 0, financev1.PrepayEffect_PREPAY_EFFECT_OFFSET)
	e.ok(err)
	g := e.getDebt(ctx, ws, d.Id)
	if g.Schedule[1].PrincipalMinor != 0 || g.Schedule[3].PrincipalMinor != 0 || g.Schedule[4].PrincipalMinor != 10_000_000 || g.Schedule[1].InterestMinor != 800_000 {
		t.Fatalf("offset: %+v %+v", g.Schedule[1], g.Schedule[4])
	}
	// a partial payment of a period keeps it open
	r, err = e.payPeriod(ctx, ws, d.Id, b.Id, i32(2), 0, 800_000, 0)
	e.ok(err)
	if r.Debt.Schedule[1].Status != financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_DONE {
		t.Fatalf("a period without principal is paid with its interest: %+v", r.Debt.Schedule[1])
	}
	// settle
	q := e.getDebt(ctx, ws, d.Id).PayoffQuote
	r, err = e.payPeriod(ctx, ws, d.Id, b.Id, nil, q.PrincipalMinor, q.AccruedInterestMinor, 0)
	e.ok(err)
	if r.Debt.Status != financev1.DebtStatus_DEBT_STATUS_SETTLED {
		t.Fatalf("status %v", r.Debt.Status)
	}
	last := e.getDebt(ctx, ws, d.Id).Schedule[11]
	if last.Status != financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_CANCELLED {
		t.Fatalf("the periods after a settlement are cancelled: %+v", last)
	}
	e.reconcile(ws)
}

func TestLoanPartialPeriodAndOffsetFlat(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 500_000_000)
	d := e.loanDebt(ctx, ws, b.Id, 120_000_000, e.loanTerms("2026-12-05"))
	r, err := e.payPeriod(ctx, ws, d.Id, b.Id, i32(1), 4_000_000, 1_200_000, 0)
	e.ok(err)
	if s := r.Debt.Schedule[0]; s.Status != financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_PARTIALLY_PAID || s.PaidPrincipalMinor != 4_000_000 || !r.Debt.NextPeriod.Due {
		t.Fatalf("%+v", s)
	}
	flat := e.loanTerms("2026-12-05")
	flat.Method = financev1.LoanMethod_LOAN_METHOD_FLAT
	flat.PrepayMode = financev1.PrepayEffect_PREPAY_EFFECT_OFFSET
	_, err = e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "F", PrincipalMinor: 1_000_000,
		AccountId: b.Id, OpenedOn: e.now.Format("2006-01-02"), Loan: flat})
	e.want(err, codes.InvalidArgument, "offset on a flat loan")
}

func TestLoanRateChange(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 500_000_000)
	d := e.loanDebt(ctx, ws, b.Id, 120_000_000, e.loanTerms("2026-12-05"))
	_, err := e.payPeriod(ctx, ws, d.Id, b.Id, i32(1), 10_000_000, 1_200_000, 0)
	e.ok(err)
	cur := e.getDebt(ctx, ws, d.Id)
	// 6% from the period that starts on 2027-05-05 (period 7)
	sr, err := e.svc.SetDebtRate(ctx, &financev1.SetDebtRateRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: cur.Version, EffectiveOn: "2027-05-05", RateBps: 600})
	e.ok(err)
	if s := sr.Debt.Schedule; s[0].InterestMinor != 1_200_000 || s[6].InterestMinor != 300_000 || s[11].InterestMinor != 50_000 || len(sr.Debt.Loan.RateSteps) != 1 {
		t.Fatalf("rate change: %+v %+v", s[6], sr.Debt.Loan.RateSteps)
	}
	_, err = e.svc.SetDebtRate(ctx, &financev1.SetDebtRateRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: cur.Version, EffectiveOn: "2027-07-05", RateBps: 500})
	e.want(err, codes.Aborted, "stale version")
	// a rate before the schedule starts is refused for a loan created here
	_, err = e.svc.SetDebtRate(ctx, &financev1.SetDebtRateRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: sr.Debt.Version, EffectiveOn: "2020-01-01", RateBps: 500})
	e.want(err, codes.InvalidArgument, "rate before base")
	dr, err := e.svc.DeleteDebtRate(ctx, &financev1.DeleteDebtRateRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: sr.Debt.Version, EffectiveOn: "2027-05-05"})
	e.ok(err)
	if dr.Debt.Schedule[6].InterestMinor != 600_000 || dr.Debt.Schedule[0].Status != financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_DONE {
		t.Fatalf("after delete: %+v", dr.Debt.Schedule[6])
	}
}

func TestLoanConvertAndRemove(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 500_000_000)
	d := e.debt(ctx, ws, borrow, b.Id, 100_000_000)
	p1, err := e.pay(ctx, ws, d.Id, b.Id, 10_000_000, 0, 0)
	e.ok(err)
	_, err = e.pay(ctx, ws, d.Id, b.Id, 10_000_000, 0, 0)
	e.ok(err)
	cur := e.getDebt(ctx, ws, d.Id)
	terms := e.loanTerms("2026-12-05")
	terms.TermMonths = 8
	cv, err := e.svc.ConvertDebtToLoan(ctx, &financev1.ConvertDebtToLoanRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: cur.Version, IdempotencyKey: key(), Loan: terms})
	e.ok(err)
	if cv.Debt.OutstandingMinor != 80_000_000 || len(cv.Debt.Schedule) != 8 || cv.Debt.Schedule[0].PrincipalMinor != 10_000_000 || cv.Debt.DueOn != "2027-07-05" {
		t.Fatalf("converted: %d %d %+v", cv.Debt.OutstandingMinor, len(cv.Debt.Schedule), cv.Debt.Schedule[0])
	}
	// the earlier payments are history: they cannot be voided any more
	_, err = e.svc.VoidDebtPayment(ctx, &financev1.VoidDebtPaymentRequest{WorkspaceId: ws, PaymentId: p1.Payment.Id})
	e.want(err, codes.FailedPrecondition, "void a payment before the conversion")
	_, err = e.svc.ConvertDebtToLoan(ctx, &financev1.ConvertDebtToLoanRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: cv.Debt.Version, IdempotencyKey: key(), Loan: terms})
	e.want(err, codes.FailedPrecondition, "already a loan")
	rm, err := e.svc.RemoveDebtLoan(ctx, &financev1.RemoveDebtLoanRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: cv.Debt.Version})
	e.ok(err)
	if rm.Debt.Loan != nil || rm.Debt.OutstandingMinor != 80_000_000 {
		t.Fatalf("removed: %+v", rm.Debt)
	}
	if n := len(e.getDebt(ctx, ws, d.Id).Schedule); n != 0 {
		t.Fatalf("%d periods left", n)
	}
	e.reconcile(ws)
}

func TestLoanExistingByContractAndRemaining(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 100_000_000)
	// way A: 120M contract, 3 periods paid, the bank says 85M is left
	terms := e.loanTerms("2026-09-05")
	terms.FromContract, terms.PaidPeriods = true, 3
	r, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "Bank", PrincipalMinor: 85_000_000,
		PaidBeforeMinor: 35_000_000, Existing: true, AccountId: b.Id, OpenedOn: "2026-06-05", Loan: terms})
	e.ok(err)
	g := e.getDebt(ctx, ws, r.Debt.Id)
	if g.OutstandingMinor != 85_000_000 || !g.Schedule[2].Historical || g.Schedule[3].PrincipalMinor != 85_000_000/9 || g.NextPeriod.Seq != 4 {
		t.Fatalf("A: %d %+v %+v", g.OutstandingMinor, g.Schedule[3], g.NextPeriod)
	}
	if e.balance(ctx, ws, b.Id) != 100_000_000 {
		t.Fatal("an existing debt posts nothing")
	}
	// way B: only the balance, 5 periods left, numbered from 8 of 12
	tb := e.loanTerms("2026-12-05")
	tb.PaidPeriods = 7
	r2, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "B", PrincipalMinor: 50_000_000,
		Existing: true, AccountId: b.Id, OpenedOn: "2026-06-05", Loan: tb})
	e.ok(err)
	g = e.getDebt(ctx, ws, r2.Debt.Id)
	if len(g.Schedule) != 5 || g.Schedule[0].Seq != 8 || g.Schedule[0].PrincipalMinor != 10_000_000 || g.NextPeriod.Seq != 8 {
		t.Fatalf("B: %+v", g.Schedule)
	}
	// converting a debt that existed and has no payment: the number given wins and paid_before follows
	d, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "C", PrincipalMinor: 90_000_000,
		Existing: true, AccountId: b.Id, OpenedOn: "2026-06-05"})
	e.ok(err)
	tc := e.loanTerms("2026-12-05")
	tc.OpeningRemainingMinor = func() *int64 { v := int64(60_000_000); return &v }()
	cv, err := e.svc.ConvertDebtToLoan(ctx, &financev1.ConvertDebtToLoanRequest{WorkspaceId: ws, DebtId: d.Debt.Id, ExpectedVersion: d.Debt.Version, IdempotencyKey: key(), Loan: tc})
	e.ok(err)
	if cv.Debt.OutstandingMinor != 60_000_000 || cv.Debt.PaidBeforeMinor != 30_000_000 || cv.Debt.Schedule[0].PrincipalMinor != 5_000_000 {
		t.Fatalf("convert: %d %d %+v", cv.Debt.OutstandingMinor, cv.Debt.PaidBeforeMinor, cv.Debt.Schedule[0])
	}
	e.reconcile(ws)
}

func TestLoanPreviewAndOverdueAndUpcoming(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 100_000_000)
	pr, err := e.svc.PreviewDebtSchedule(ctx, &financev1.PreviewDebtScheduleRequest{WorkspaceId: ws, PrincipalMinor: 120_000_000, Currency: "VND", Loan: e.loanTerms("2026-12-05")})
	e.ok(err)
	if pr.Totals.InterestMinor != 7_800_000 || pr.Totals.TotalMinor != 127_800_000 || len(pr.Periods) != 12 {
		t.Fatalf("%+v", pr.Totals)
	}
	// a loan whose next period is in the past is overdue and is the first of the upcoming debts
	tb := e.loanTerms("2026-11-01")
	tb.PaidPeriods = 2
	r, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "Late", PrincipalMinor: 100_000_000,
		Existing: true, AccountId: b.Id, OpenedOn: "2026-06-05", Loan: tb})
	e.ok(err)
	if r.Debt.Status != financev1.DebtStatus_DEBT_STATUS_OVERDUE {
		t.Fatalf("status %v", r.Debt.Status)
	}
	_, err = e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "Plain", PrincipalMinor: 1_000_000,
		AccountId: b.Id, OpenedOn: e.now.Format("2006-01-02"), DueOn: "2027-01-01"})
	e.ok(err)
	dd := e.dash(ctx, ws)
	if dd.OverdueDebts != 1 || len(dd.UpcomingDebts) != 2 || dd.UpcomingDebts[0].Counterparty != "Late" || !dd.UpcomingDebts[0].Overdue || dd.UpcomingDebts[0].Period != "3/12" {
		t.Fatalf("overdue %d upcoming %+v", dd.OverdueDebts, dd.UpcomingDebts)
	}
	// reminders come from the period: its date, what is left of it, "3/12"
	due, err := e.st.DueDebts(ctx, e.now.Truncate(24*60*60*1e9), 3)
	e.ok(err)
	found := false
	for _, x := range due {
		if x.ID == r.Debt.Id {
			found = x.Period == "3/12" && x.Amount == 100_000_000/10+1_000_000 && x.DueOn.Format("2006-01-02") == "2026-11-01"
		}
	}
	if !found {
		t.Fatalf("due debts %+v", due)
	}
}

func TestLoanNextBusinessDayAndProrate(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 100_000_000)
	// 2026-12-05 is a Saturday: the first period moves to Monday the 7th, the next ones do not drift
	terms := e.loanTerms("2026-12-05")
	terms.NextBusinessDay = true
	d := e.loanDebt(ctx, ws, b.Id, 120_000_000, terms)
	g := e.getDebt(ctx, ws, d.Id)
	if g.Schedule[0].DueOn != "2026-12-07" || g.Schedule[1].DueOn != "2027-01-05" {
		t.Fatalf("%s %s", g.Schedule[0].DueOn, g.Schedule[1].DueOn)
	}
	// a plain debt moves its due date too
	pd, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "P", PrincipalMinor: 1000,
		AccountId: b.Id, OpenedOn: e.now.Format("2006-01-02"), DueOn: "2026-12-05", NextBusinessDay: true})
	e.ok(err)
	if pd.Debt.DueOn != "2026-12-07" || !pd.Debt.NextBusinessDay {
		t.Fatalf("due %s", pd.Debt.DueOn)
	}
	// the first period by days: lent on 15 Nov, first due 5 Dec = 20 days
	tp := e.loanTerms("2026-12-05")
	tp.ProrateFirstPeriod = true
	d2 := e.loanDebt(ctx, ws, b.Id, 120_000_000, tp)
	if s := e.getDebt(ctx, ws, d2.Id).Schedule; s[0].InterestMinor != 1_200_000*20/30 || s[1].InterestMinor != 1_100_000 {
		t.Fatalf("%+v", s[0])
	}
}

var _ = store.MethodFlat

func TestLoanNotificationsToOtherMembers(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, _ := e.user("member")
	e.join(ws, member, workspaceclient.Member)
	fs, n := e.notified()
	e.switches(octx, ws, allOn)
	b := e.account(octx, ws, "Bank", bank, 500_000_000, func(r *financev1.CreateAccountRequest) {
		r.Visibility = financev1.AccountVisibility_ACCOUNT_VISIBILITY_SHARED
	})
	d := e.loanDebt(octx, ws, b.Id, 120_000_000, e.loanTerms("2026-12-05"))
	_, err := e.payPeriod(octx, ws, d.Id, b.Id, i32(1), 10_000_000, 1_200_000, 0)
	e.ok(err)
	n.Wait()
	got := fs.take("finance.debt_payment")
	if len(got) != 1 || got[0].UserIDs[0] != member || got[0].Data["period"] != "1/12" {
		t.Fatalf("payment notification: %+v", got)
	}
	cur := e.getDebt(octx, ws, d.Id)
	_, err = e.svc.SetDebtRate(octx, &financev1.SetDebtRateRequest{WorkspaceId: ws, DebtId: d.Id, ExpectedVersion: cur.Version, EffectiveOn: "2026-12-05", RateBps: 600})
	e.ok(err)
	n.Wait()
	got = fs.take("finance.debt_rate_changed")
	if len(got) != 1 || len(got[0].UserIDs) != 1 || got[0].UserIDs[0] != member || got[0].Data["rate"] != "6%" {
		t.Fatalf("rate notification: %+v", got)
	}
}

// A loan given by what remains (88M, 44 periods paid, 136 left) whose original principal is known (800M): what was paid above
// the schedule is a prepayment, so with "offset" the next periods pay interest only.
func TestLoanRemainingOnlyWithKnownOriginalOffsets(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	b := e.account(ctx, ws, "Bank", bank, 1_000_000)
	terms := e.loanTerms("2026-12-25")
	terms.TermMonths, terms.PaidPeriods = 180, 44
	terms.PrepayMode = financev1.PrepayEffect_PREPAY_EFFECT_OFFSET
	r, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "Bank", PrincipalMinor: 88_000_000,
		PaidBeforeMinor: 712_000_000, Existing: true, AccountId: b.Id, OpenedOn: "2020-01-05", Loan: terms})
	e.ok(err)
	g := e.getDebt(ctx, ws, r.Debt.Id)
	if g.OutstandingMinor != 88_000_000 || g.NextPeriod.Seq != 45 || g.NextPeriod.PrincipalMinor != 0 || g.NextPeriod.InterestMinor != 880_000 {
		t.Fatalf("next %+v", g.NextPeriod)
	}
	// converting a debt entered that way does the same
	d, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "B2", PrincipalMinor: 88_000_000,
		PaidBeforeMinor: 712_000_000, Existing: true, AccountId: b.Id, OpenedOn: "2020-01-05"})
	e.ok(err)
	cv, err := e.svc.ConvertDebtToLoan(ctx, &financev1.ConvertDebtToLoanRequest{WorkspaceId: ws, DebtId: d.Debt.Id, ExpectedVersion: d.Debt.Version, IdempotencyKey: key(), Loan: terms})
	e.ok(err)
	if cv.Debt.NextPeriod.PrincipalMinor != 0 || cv.Debt.OutstandingMinor != 88_000_000 {
		t.Fatalf("converted next %+v", cv.Debt.NextPeriod)
	}
}
