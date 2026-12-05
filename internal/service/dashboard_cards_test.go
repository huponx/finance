package service

import (
	"testing"
	"time"

	"github.com/huponx/gocommon/businessday"
	"github.com/huponx/gocommon/calendarclient"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

func withDue(day int32, nextBD bool) func(*financev1.CreateAccountRequest) {
	return func(r *financev1.CreateAccountRequest) { r.PaymentDueDay, r.PaymentDueNextBusinessDay = day, nextBD }
}

func TestDashboardInstallments(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	other, uctx := e.user("other")
	e.join(ws, other, workspaceclient.Member)
	mine := e.account(octx, ws, "Mine", card, 50_000_000, withLimit)
	theirs := e.account(uctx, ws, "Theirs", card, 28_000_000, withLimit)

	// 6 periods, 2 historical: the first open one is 3/6, due 2026-12-05, 5M left
	p := e.imported(octx, ws, mine.Id)
	if _, err := e.createPlan(uctx, ws, theirs.Id, nil); err != nil {
		t.Fatal(err)
	}
	// a plan that is cancelled gives no line
	gone, err := e.createPlan(octx, ws, mine.Id, func(r *financev1.CreateInstallmentPlanRequest) { r.Name = "Gone" })
	e.ok(err)
	_, err = e.svc.CancelInstallmentPlan(octx, &financev1.CancelInstallmentPlanRequest{WorkspaceId: ws, PlanId: gone.Id})
	e.ok(err)

	d := e.dashboard(octx, ws)
	if len(d.UpcomingInstallments) != 1 {
		t.Fatalf("lines %v, want one (the plan of the other member is hidden, the cancelled one is gone)", d.UpcomingInstallments)
	}
	l := d.UpcomingInstallments[0]
	if l.PlanId != p.Id || l.AccountId != mine.Id || l.PlanName != "Phone" || l.AccountName != "Mine" || l.Period != "3/6" || l.DueOn != "2026-12-05" || l.RemainingMinor != 5_000_000 || l.Overdue {
		t.Fatalf("line %+v", l)
	}
	if d.UpcomingInstallmentsTotal != 1 {
		t.Fatalf("total %d", d.UpcomingInstallmentsTotal)
	}
	if d.OverdueInstallments != 0 {
		t.Fatalf("overdue %d", d.OverdueInstallments)
	}

	// the period 3 is past its date a month later: the same line, now overdue, and one period is counted
	e.now = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	d = e.dashboard(octx, ws)
	// the overdue period is still to pay in December: 5M, and the January ones are not due this month
	if len(d.DueThisMonth) != 1 || d.DueThisMonth[0].InstallmentsMinor != 5_000_000 || d.DueThisMonth[0].CardsMinor != 0 {
		t.Fatalf("due this month %v", d.DueThisMonth)
	}
	if len(d.UpcomingInstallments) != 1 || !d.UpcomingInstallments[0].Overdue || d.OverdueInstallments != 1 {
		t.Fatalf("lines %v overdue %d", d.UpcomingInstallments, d.OverdueInstallments)
	}
	// the other member sees only their own plan
	if o := e.dashboard(uctx, ws); len(o.UpcomingInstallments) != 1 || o.UpcomingInstallments[0].AccountId != theirs.Id {
		t.Fatalf("other member: %v", o.UpcomingInstallments)
	}
}

func TestDashboardCards(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	other, uctx := e.user("other")
	e.join(ws, other, workspaceclient.Member)

	// the date of the test is Sunday 15 Nov 2026
	plain := e.account(octx, ws, "Plain", card, 3_000_000, withLimit, withDue(20, false))
	e.account(octx, ws, "NoDue", card, 3_000_000, withLimit)
	e.account(octx, ws, "Paid", card, 0, withLimit, withDue(20, false))
	hidden := e.account(uctx, ws, "Hidden", card, 3_000_000, withLimit, withDue(20, false))
	arch := e.account(octx, ws, "Archived", card, 0, withLimit, withDue(20, false))
	_, err := e.svc.ArchiveAccount(octx, &financev1.ArchiveAccountRequest{WorkspaceId: ws, AccountId: arch.Id})
	e.ok(err)
	// 28M owed, of which 20M is installment principal: the line is the 8M of the rest
	inst := e.account(octx, ws, "Inst", card, 28_000_000, withLimit, withDue(12, true))
	e.imported(octx, ws, inst.Id)
	// a card whose balance is all installments owes nothing regular
	allInst := e.account(octx, ws, "AllInst", card, 20_000_000, withLimit, withDue(25, false))
	e.imported(octx, ws, allInst.Id)
	cal := calendarclient.NewFake()
	cal.Set("VN", businessday.Calendar{}, true)
	e.st.SetCalendar(cal)

	d := e.dashboard(octx, ws)
	got := map[string]*financev1.CardDue{}
	for _, c := range d.UpcomingCards {
		got[c.AccountName] = c
	}
	if d.UpcomingCardsTotal != 2 {
		t.Fatalf("total %d", d.UpcomingCardsTotal)
	}
	if len(got) != 2 || len(d.UpcomingCards) != 2 {
		t.Fatalf("cards %v", d.UpcomingCards)
	}
	if c := got["Plain"]; c == nil || c.AccountId != plain.Id || c.DueOn != "2026-11-20" || c.RegularOwedMinor != 3_000_000 || c.InstallmentOwedMinor != 0 {
		t.Fatalf("plain %+v", c)
	}
	// 12 Dec 2026 is a Saturday: with the switch it is paid on Monday the 14th
	if c := got["Inst"]; c == nil || c.DueOn != "2026-12-14" || c.RegularOwedMinor != 8_000_000 || c.InstallmentOwedMinor != 20_000_000 {
		t.Fatalf("inst %+v", c)
	}
	if d.UpcomingCards[0].AccountName != "Plain" {
		t.Fatalf("not soonest first: %v", d.UpcomingCards)
	}
	// the card of another member is theirs to see
	if o := e.dashboard(uctx, ws); len(o.UpcomingCards) != 1 || o.UpcomingCards[0].AccountId != hidden.Id {
		t.Fatalf("other member: %v", o.UpcomingCards)
	}
}

func TestPaymentDueDayRules(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("rules")
	ws := e.personal(u)
	for _, day := range []int32{-1, 32} {
		_, err := e.svc.CreateAccount(ctx, &financev1.CreateAccountRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: "C", Type: card, PaymentDueDay: day})
		e.want(err, codes.InvalidArgument, "day out of range")
	}
	_, err := e.svc.CreateAccount(ctx, &financev1.CreateAccountRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: "B", Type: bank, PaymentDueDay: 5})
	e.want(err, codes.InvalidArgument, "a bank account has no due day")

	c := e.account(ctx, ws, "Card", card, 0, withDue(31, true))
	if c.PaymentDueDay != 31 || !c.PaymentDueNextBusinessDay {
		t.Fatalf("created %+v", c)
	}
	// absent keeps both, 0 clears the day (and the switch with it)
	r, err := e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: c.Version, Name: "Card"})
	e.ok(err)
	if r.Account.PaymentDueDay != 31 || !r.Account.PaymentDueNextBusinessDay {
		t.Fatalf("kept %+v", r.Account)
	}
	zero, off := int32(0), false
	r, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: r.Account.Version, Name: "Card", PaymentDueDay: &zero, PaymentDueNextBusinessDay: &off})
	e.ok(err)
	if r.Account.PaymentDueDay != 0 || r.Account.PaymentDueNextBusinessDay {
		t.Fatalf("cleared %+v", r.Account)
	}
	bad := int32(40)
	_, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: r.Account.Version, Name: "Card", PaymentDueDay: &bad})
	e.want(err, codes.InvalidArgument, "update with day 40")
	b := e.account(ctx, ws, "Bank", bank, 0)
	five := int32(5)
	_, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: b.Id, ExpectedVersion: b.Version, Name: "Bank", PaymentDueDay: &five})
	e.want(err, codes.InvalidArgument, "update a bank with a day")
}

func withStatement(day, offset int32) func(*financev1.CreateAccountRequest) {
	return func(r *financev1.CreateAccountRequest) { r.StatementDay, r.StatementOffsetDays = day, offset }
}

func cardLine(t *testing.T, d *financev1.GetDashboardResponse, id string) *financev1.CardDue {
	t.Helper()
	for _, c := range d.UpcomingCards {
		if c.AccountId == id {
			return c
		}
	}
	t.Fatalf("no line for the card: %v", d.UpcomingCards)
	return nil
}

// The date of the test is Sunday 15 Nov 2026; the statement closes on the 5th and the payment is due on the 25th. A card owes
// 10M at the statement and spends 2M after it: by the due date it asks 10M, not 12M.
func TestDashboardCardStatement(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("stmt")
	ws := e.personal(u)
	food := e.cat(ws, "Food")
	bank1 := e.account(ctx, ws, "Bank", bank, 30_000_000)
	on := func(d string) func(*financev1.CreateTransactionRequest) {
		return func(r *financev1.CreateTransactionRequest) { r.OccurredOn = d }
	}
	both := func(c func(*financev1.CreateAccountRequest)) func(*financev1.CreateAccountRequest) {
		return func(r *financev1.CreateAccountRequest) { withDue(25, false)(r); c(r) }
	}
	spend := func(c *financev1.Account, day string) {
		e.txn(ctx, ws, financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, c.Id, 2_000_000, food, on(day))
	}
	main := e.account(ctx, ws, "Main", card, 10_000_000, withLimit, both(withStatement(5, 0)))
	spend(main, "2026-11-10")
	// 2M spent on 6 Nov is after a statement of the 5th, and inside one that closes 2 days late
	exact := e.account(ctx, ws, "Exact", card, 10_000_000, withLimit, both(withStatement(5, 0)))
	spend(exact, "2026-11-06")
	late := e.account(ctx, ws, "Late", card, 10_000_000, withLimit, both(withStatement(5, 2)))
	spend(late, "2026-11-06")
	// no statement day: the whole balance
	plain := e.account(ctx, ws, "Plain", card, 10_000_000, withLimit, withDue(25, false))
	spend(plain, "2026-11-10")
	// a card that pays its statement
	paid := e.account(ctx, ws, "Paid", card, 10_000_000, withLimit, both(withStatement(5, 0)))
	spend(paid, "2026-11-10")
	e.transfer(ctx, ws, bank1.Id, paid.Id, 10_000_000, nil)

	d := e.dashboard(ctx, ws)
	for name, want := range map[string]struct {
		id     string
		amount int64
		due    string
		est    bool
	}{
		"main":  {main.Id, 10_000_000, "2026-11-25", false},
		"exact": {exact.Id, 10_000_000, "2026-11-25", false},
		"late":  {late.Id, 12_000_000, "2026-11-25", false},
		"plain": {plain.Id, 12_000_000, "2026-11-25", false},
		"paid":  {paid.Id, 2_000_000, "2026-12-25", true},
	} {
		c := cardLine(t, d, want.id)
		if c.RegularOwedMinor != want.amount || c.DueOn != want.due || c.Estimated != want.est || c.Overdue {
			t.Errorf("%s: %+v, want %d due %s estimated %v", name, c, want.amount, want.due, want.est)
		}
	}
	// due by the end of November: the four cards of the 25th (10 + 10 + 12 + 12M); the card that paid its statement is due in December
	if len(d.DueThisMonth) != 1 || d.DueThisMonth[0].CardsMinor != 44_000_000 {
		t.Errorf("due this month %v", d.DueThisMonth)
	}
	if c := cardLine(t, d, main.Id); c.StatementOn != "2026-11-05" {
		t.Errorf("statement of main: %s", c.StatementOn)
	}
	if c := cardLine(t, d, late.Id); c.StatementOn != "2026-11-07" {
		t.Errorf("statement of late: %s", c.StatementOn)
	}
	if c := cardLine(t, d, plain.Id); c.StatementOn != "" {
		t.Errorf("plain has a statement: %s", c.StatementOn)
	}

	// after the due date the statement not paid in full is overdue, and the line stays on that due date
	e.now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	d = e.dashboard(ctx, ws)
	if c := cardLine(t, d, main.Id); !c.Overdue || c.DueOn != "2026-11-25" || c.RegularOwedMinor != 10_000_000 || c.Estimated {
		t.Errorf("overdue: %+v", c)
	}
	// paid or not, the card without a statement day moves to the next month
	if c := cardLine(t, d, plain.Id); c.Overdue || c.DueOn != "2026-12-25" {
		t.Errorf("plain after the due date: %+v", c)
	}
	// the next statement closes: the old one is part of it, and nothing is overdue any more
	e.now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	d = e.dashboard(ctx, ws)
	if c := cardLine(t, d, main.Id); c.Overdue || c.DueOn != "2026-12-25" || c.RegularOwedMinor != 12_000_000 || c.StatementOn != "2026-12-05" {
		t.Errorf("next statement: %+v", c)
	}
}

func TestStatementDayRules(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("stmtrules")
	ws := e.personal(u)
	create := func(mod func(*financev1.CreateAccountRequest)) error {
		r := &financev1.CreateAccountRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: "C", Type: card}
		mod(r)
		_, err := e.svc.CreateAccount(ctx, r)
		return err
	}
	e.want(create(func(r *financev1.CreateAccountRequest) { r.StatementDay = 5 }), codes.InvalidArgument, "a statement day without a due day")
	e.want(create(func(r *financev1.CreateAccountRequest) { r.PaymentDueDay, r.StatementDay = 25, 32 }), codes.InvalidArgument, "day 32")
	e.want(create(func(r *financev1.CreateAccountRequest) {
		r.PaymentDueDay, r.StatementDay, r.StatementOffsetDays = 25, 5, 8
	}), codes.InvalidArgument, "offset 8")
	e.want(create(func(r *financev1.CreateAccountRequest) {
		r.PaymentDueDay, r.StatementDay, r.StatementOffsetDays = 25, 5, -8
	}), codes.InvalidArgument, "offset -8")
	e.want(create(func(r *financev1.CreateAccountRequest) { r.Type, r.StatementDay = bank, 5 }), codes.InvalidArgument, "a bank account")

	c := e.account(ctx, ws, "Card", card, 0, withDue(25, false), withStatement(5, -2))
	if c.StatementDay != 5 || c.StatementOffsetDays != -2 {
		t.Fatalf("created %+v", c)
	}
	// absent keeps both; the offset alone changes
	r, err := e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: c.Version, Name: "Card"})
	e.ok(err)
	if r.Account.StatementDay != 5 || r.Account.StatementOffsetDays != -2 {
		t.Fatalf("kept %+v", r.Account)
	}
	three := int32(3)
	r, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: r.Account.Version, Name: "Card", StatementOffsetDays: &three})
	e.ok(err)
	if r.Account.StatementDay != 5 || r.Account.StatementOffsetDays != 3 {
		t.Fatalf("offset %+v", r.Account)
	}
	// clearing the statement day clears the offset too
	zero := int32(0)
	r, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: r.Account.Version, Name: "Card", StatementDay: &zero})
	e.ok(err)
	if r.Account.StatementDay != 0 || r.Account.StatementOffsetDays != 0 {
		t.Fatalf("cleared %+v", r.Account)
	}
	// clearing the payment due day takes the statement day with it
	five := int32(5)
	r, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: r.Account.Version, Name: "Card", StatementDay: &five})
	e.ok(err)
	r, err = e.svc.UpdateAccount(ctx, &financev1.UpdateAccountRequest{WorkspaceId: ws, AccountId: c.Id, ExpectedVersion: r.Account.Version, Name: "Card", PaymentDueDay: &zero})
	e.ok(err)
	if r.Account.PaymentDueDay != 0 || r.Account.StatementDay != 0 {
		t.Fatalf("due cleared %+v", r.Account)
	}
}
