package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huponx/finance/internal/notify"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/notifyclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"google.golang.org/grpc/codes"
)

const (
	byBank    = financev1.InstallmentPlanType_INSTALLMENT_PLAN_TYPE_BANK_CONVERSION
	byMerch   = financev1.InstallmentPlanType_INSTALLMENT_PLAN_TYPE_MERCHANT
	upfront   = financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_FULL_UPFRONT
	monthly   = financev1.InstallmentCollectionMethod_INSTALLMENT_COLLECTION_METHOD_MONTHLY_CHARGES
	feeCard   = financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_CHARGED_TO_CARD
	feeBank   = financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_PAID_FROM_BANK
	feeIncl   = financev1.InstallmentFeeTreatment_INSTALLMENT_FEE_TREATMENT_INCLUDED_IN_INSTALLMENT
	stPlanned = financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_PLANNED
	stCharged = financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_CHARGED
	stPartial = financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_PARTIALLY_PAID
	stPaid    = financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_PAID
	stWaived  = financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_WAIVED
	stCancel  = financev1.InstallmentPeriodStatus_INSTALLMENT_PERIOD_STATUS_CANCELLED
)

func (e *tenv) createPlan(ctx context.Context, ws, card string, mod func(*financev1.CreateInstallmentPlanRequest)) (*financev1.InstallmentPlan, error) {
	req := &financev1.CreateInstallmentPlanRequest{WorkspaceId: ws, IdempotencyKey: key(), AccountId: card, PlanType: byBank, Name: "Phone",
		PrincipalMinor: 30_000_000, InstallmentCount: 6, FirstDueOn: "2026-12-05", Imported: true, PaidCount: 2, RemainingPrincipalMinor: 20_000_000}
	if mod != nil {
		mod(req)
	}
	r, err := e.svc.CreateInstallmentPlan(ctx, req)
	if err != nil {
		return nil, err
	}
	return r.Plan, nil
}

// imported is the user's example: 30M in 6 periods, 2 paid, 20M left.
func (e *tenv) imported(ctx context.Context, ws, card string) *financev1.InstallmentPlan {
	e.t.Helper()
	p, err := e.createPlan(ctx, ws, card, nil)
	e.ok(err)
	return p
}

func (e *tenv) plan(ctx context.Context, ws, id string) *financev1.InstallmentPlan {
	e.t.Helper()
	r, err := e.svc.GetInstallmentPlan(ctx, &financev1.GetInstallmentPlanRequest{WorkspaceId: ws, PlanId: id})
	e.ok(err)
	return r.Plan
}

func (e *tenv) payNew(ctx context.Context, ws, plan, from string, transfer int64, allocs ...*financev1.InstallmentAllocationInput) (*financev1.RecordInstallmentPaymentResponse, error) {
	return e.svc.RecordInstallmentPayment(ctx, &financev1.RecordInstallmentPaymentRequest{WorkspaceId: ws, IdempotencyKey: key(), PlanId: plan, Allocations: allocs,
		Source: &financev1.RecordInstallmentPaymentRequest_Create{Create: &financev1.InstallmentTransferSource{FromAccountId: from, TransferAmountMinor: transfer, PaidOn: e.now.Format("2006-01-02")}}})
}

func (e *tenv) payLinked(ctx context.Context, ws, plan, transfer string, allocs ...*financev1.InstallmentAllocationInput) (*financev1.RecordInstallmentPaymentResponse, error) {
	return e.svc.RecordInstallmentPayment(ctx, &financev1.RecordInstallmentPaymentRequest{WorkspaceId: ws, IdempotencyKey: key(), PlanId: plan, Allocations: allocs,
		Source: &financev1.RecordInstallmentPaymentRequest_ExistingTransactionId{ExistingTransactionId: transfer}})
}

func al(period string, amount int64) *financev1.InstallmentAllocationInput {
	return &financev1.InstallmentAllocationInput{PeriodId: period, AmountMinor: amount}
}

func (e *tenv) entryCount(ctx context.Context, ws, account string) int {
	e.t.Helper()
	r, err := e.svc.ListAccountEntries(ctx, &financev1.ListAccountEntriesRequest{WorkspaceId: ws, AccountId: account, PageSize: 100})
	e.ok(err)
	return len(r.Entries)
}

func (e *tenv) expenseOf(ctx context.Context, ws, account string) int64 {
	e.t.Helper()
	r, err := e.svc.GetAccountSummary(ctx, &financev1.GetAccountSummaryRequest{WorkspaceId: ws, AccountId: account, Month: e.now.Format("2006-01")})
	e.ok(err)
	return r.ExpenseMinor
}

func withLimit(r *financev1.CreateAccountRequest) { r.CreditLimitMinor = 100_000_000 }

// The user's example: a plan imported with 2 of 6 periods paid and 20M left. It stores all 6 periods (2 historical summing
// 10M, 4 planned summing 20M), shows 2/6, adds nothing to the card and posts no entry.
func TestImportedPlanFullHistory(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	p := e.imported(ctx, ws, c.Id)
	if len(p.Periods) != 6 || p.ProgressDone != 2 || p.RemainingPrincipalMinor != 20_000_000 {
		t.Fatalf("periods %d progress %d remaining %d", len(p.Periods), p.ProgressDone, p.RemainingPrincipalMinor)
	}
	var hist, future int64
	for i, pr := range p.Periods {
		if pr.Historical != (i < 2) {
			t.Errorf("period %d historical = %v", i+1, pr.Historical)
		}
		if pr.Historical {
			hist += pr.PrincipalMinor
			if pr.Status != stPaid || pr.PaidMinor != pr.AmountDueMinor || len(pr.Allocations) != 0 {
				t.Errorf("historical period %d: %v paid %d", i+1, pr.Status, pr.PaidMinor)
			}
		} else {
			future += pr.PrincipalMinor
			if pr.Status != stPlanned {
				t.Errorf("period %d is %v", i+1, pr.Status)
			}
		}
	}
	if hist != 10_000_000 || future != 20_000_000 {
		t.Errorf("historical %d future %d", hist, future)
	}
	if e.balance(ctx, ws, c.Id) != 28_000_000 || e.entryCount(ctx, ws, c.Id) != 1 {
		t.Errorf("the import changed the card: balance %d, %d entries", e.balance(ctx, ws, c.Id), e.entryCount(ctx, ws, c.Id))
	}
	l, err := e.svc.ListInstallmentPlans(ctx, &financev1.ListInstallmentPlansRequest{WorkspaceId: ws, AccountId: c.Id})
	e.ok(err)
	if l.InstallmentOwedMinor != 20_000_000 || l.RegularOwedMinor != 8_000_000 || l.TotalOwedMinor != 28_000_000 || l.AvailableMinor != 72_000_000 {
		t.Errorf("breakdown %d / %d / %d, available %d", l.InstallmentOwedMinor, l.RegularOwedMinor, l.TotalOwedMinor, l.AvailableMinor)
	}
	if len(l.Plans) != 1 || len(l.Plans[0].Periods) != 0 || l.Plans[0].ProgressDone != 2 {
		t.Errorf("list: %+v", l.Plans)
	}
	// the typed remaining wins over original - k x installment
	p2, err := e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) {
		r.RemainingPrincipalMinor = 7_700_000
		r.PrincipalMinor = 10_000_000
		r.PaidCount = 1
		r.Name = "TV"
	})
	e.ok(err)
	if p2.RemainingPrincipalMinor != 7_700_000 {
		t.Errorf("remaining %d", p2.RemainingPrincipalMinor)
	}
	// more than the card owed when the user started: 20M + 7.7M + 1M > 28M
	_, err = e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) {
		r.RemainingPrincipalMinor = 1_000_000
		r.PrincipalMinor = 2_000_000
		r.PaidCount = 1
		r.Name = "x"
	})
	e.want(err, codes.FailedPrecondition, "imported more than the opening balance")
	e.reconcile(ws)
}

func TestImportedPlanRejectsBadInput(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	for name, mod := range map[string]func(*financev1.CreateInstallmentPlanRequest){
		"all paid":             func(r *financev1.CreateInstallmentPlanRequest) { r.PaidCount = 6 },
		"remaining zero":       func(r *financev1.CreateInstallmentPlanRequest) { r.RemainingPrincipalMinor = 0 },
		"remaining above":      func(r *financev1.CreateInstallmentPlanRequest) { r.RemainingPrincipalMinor = 31_000_000 },
		"none paid, less left": func(r *financev1.CreateInstallmentPlanRequest) { r.PaidCount = 0 },
		"paid, all left":       func(r *financev1.CreateInstallmentPlanRequest) { r.RemainingPrincipalMinor = 30_000_000 },
		"monthly is no import": func(r *financev1.CreateInstallmentPlanRequest) {
			r.PlanType = byMerch
			r.CollectionMethod = monthly
			r.ChargeAccountId = c.Id
		},
		"fee charged to a card": func(r *financev1.CreateInstallmentPlanRequest) { r.FeeMinor = 1000; r.FeeTreatment = feeCard },
	} {
		_, err := e.createPlan(ctx, ws, c.Id, mod)
		e.want(err, codes.InvalidArgument, name)
	}
	e.reconcile(ws)
}

// A bank conversion links the purchase that is on the card: no second expense, no balance change by the schedule.
func TestBankConversionLinksTheExpense(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 0, withLimit)
	buy := e.expense(ctx, ws, c.Id, 30_000_000, e.cat(ws, "Home"))
	_, err := e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) {
		r.Imported, r.PaidCount, r.RemainingPrincipalMinor = false, 0, 0
	})
	e.want(err, codes.InvalidArgument, "a conversion without a purchase")
	p, err := e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) {
		r.Imported, r.PaidCount, r.RemainingPrincipalMinor, r.OriginalTransactionId = false, 0, 0, buy.Id
		r.InterestTotalMinor, r.FeeMinor, r.FirstDueOn = 600_000, 300_000, "2026-12-05"
	})
	e.ok(err)
	if len(p.Periods) != 6 || p.OriginalTransactionId != buy.Id || p.RemainingPrincipalMinor != 30_000_000 {
		t.Fatalf("plan %+v", p)
	}
	if e.balance(ctx, ws, c.Id) != 30_000_000 || e.expenseOf(ctx, ws, c.Id) != 30_000_000 || e.entryCount(ctx, ws, c.Id) != 1 {
		t.Errorf("the plan moved money: balance %d expense %d", e.balance(ctx, ws, c.Id), e.expenseOf(ctx, ws, c.Id))
	}
	// one plan per purchase
	_, err = e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) {
		r.Imported, r.PaidCount, r.RemainingPrincipalMinor, r.OriginalTransactionId = false, 0, 0, buy.Id
	})
	e.want(err, codes.FailedPrecondition, "second plan on the purchase")
	// the purchase belongs to the plan: no void, no money edit
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: buy.Id})
	e.want(err, codes.FailedPrecondition, "void the purchase of a plan")
	// marking a period charged expenses its interest + fee once (included in the installment), never the principal
	per := p.Periods[0]
	if per.InterestMinor != 100_000 || per.FeeMinor != 50_000 {
		t.Fatalf("period %+v", per)
	}
	_, err = e.svc.MarkInstallmentCharged(ctx, &financev1.MarkInstallmentChargedRequest{WorkspaceId: ws, PeriodId: per.Id, ChargedOn: e.now.Format("2006-01-02")})
	e.ok(err)
	if e.expenseOf(ctx, ws, c.Id) != 30_150_000 || e.balance(ctx, ws, c.Id) != 30_150_000 {
		t.Errorf("expense %d balance %d", e.expenseOf(ctx, ws, c.Id), e.balance(ctx, ws, c.Id))
	}
	again, err := e.svc.MarkInstallmentCharged(ctx, &financev1.MarkInstallmentChargedRequest{WorkspaceId: ws, PeriodId: per.Id})
	e.ok(err)
	if !again.AlreadyApplied || e.expenseOf(ctx, ws, c.Id) != 30_150_000 {
		t.Error("charged twice")
	}
	if e.plan(ctx, ws, p.Id).Periods[0].Status != stCharged {
		t.Error("period not charged")
	}
	// cancel keeps everything and frees the purchase
	_, err = e.svc.CancelInstallmentPlan(ctx, &financev1.CancelInstallmentPlanRequest{WorkspaceId: ws, PlanId: p.Id})
	e.ok(err)
	if e.balance(ctx, ws, c.Id) != 30_150_000 {
		t.Error("cancel moved money")
	}
	e.reconcile(ws)
}

// Paying a period is a transfer bank -> card with an allocation: the card drops once, the unallocated part is a plain repayment.
func TestPaymentAllocation(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	p3, p4, p5 := p.Periods[2], p.Periods[3], p.Periods[4]
	if p3.AmountDueMinor != 5_000_000 {
		t.Fatalf("period %d", p3.AmountDueMinor)
	}
	// transfer 10M, allocate 5M: the card drops 10M once
	r, err := e.payNew(ctx, ws, p.Id, b.Id, 10_000_000, al(p3.Id, 5_000_000))
	e.ok(err)
	if r.TransferAmountMinor != 10_000_000 || r.AllocatedTotalMinor != 5_000_000 || r.UnallocatedMinor != 5_000_000 {
		t.Errorf("response %+v", r)
	}
	if e.balance(ctx, ws, c.Id) != 18_000_000 || e.balance(ctx, ws, b.Id) != 40_000_000 {
		t.Errorf("card %d bank %d", e.balance(ctx, ws, c.Id), e.balance(ctx, ws, b.Id))
	}
	got := e.plan(ctx, ws, p.Id)
	if got.Periods[2].Status != stPaid || got.ProgressDone != 3 || got.RemainingPrincipalMinor != 15_000_000 {
		t.Errorf("period %v progress %d remaining %d", got.Periods[2].Status, got.ProgressDone, got.RemainingPrincipalMinor)
	}
	// a duplicate (transfer, period) is refused
	_, err = e.payLinked(ctx, ws, p.Id, r.TransactionId, al(p3.Id, 1))
	e.want(err, codes.FailedPrecondition, "period already paid")
	// the 5M that is left of that transfer pays two periods at once... 3M + 3M is too much, 2.5M + 2.5M fits
	_, err = e.payLinked(ctx, ws, p.Id, r.TransactionId, al(p4.Id, 3_000_000), al(p5.Id, 3_000_000))
	e.want(err, codes.FailedPrecondition, "more than what is left of the transfer")
	_, err = e.payLinked(ctx, ws, p.Id, r.TransactionId, al(p4.Id, 2_500_000), al(p5.Id, 2_500_000))
	e.ok(err)
	got = e.plan(ctx, ws, p.Id)
	if got.Periods[3].Status != stPartial || got.Periods[3].RemainingMinor != 2_500_000 {
		t.Errorf("period 4 %v remaining %d", got.Periods[3].Status, got.Periods[3].RemainingMinor)
	}
	// an allocated transfer cannot be voided
	_, err = e.svc.DeleteTransfer(ctx, &financev1.DeleteTransferRequest{WorkspaceId: ws, TransactionId: r.TransactionId})
	e.want(err, codes.FailedPrecondition, "void an allocated transfer")
	// undoing every allocation leaves the transfer; then it can be voided
	for _, per := range got.Periods {
		for _, a := range per.Allocations {
			_, err := e.svc.UndoInstallmentPayment(ctx, &financev1.UndoInstallmentPaymentRequest{WorkspaceId: ws, PaymentId: a.Id})
			e.ok(err)
		}
	}
	got = e.plan(ctx, ws, p.Id)
	if got.Periods[2].Status != stPlanned || got.Periods[3].Status != stPlanned || e.balance(ctx, ws, c.Id) != 18_000_000 {
		t.Errorf("after undo: %v %v balance %d", got.Periods[2].Status, got.Periods[3].Status, e.balance(ctx, ws, c.Id))
	}
	_, err = e.svc.DeleteTransfer(ctx, &financev1.DeleteTransferRequest{WorkspaceId: ws, TransactionId: r.TransactionId})
	e.ok(err)
	e.reconcile(ws)
}

func TestAllocationRules(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	other := e.account(ctx, ws, "Card 2", card, 1_000_000)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	p3, p4 := p.Periods[2], p.Periods[3]
	tr := e.transfer(ctx, ws, b.Id, c.Id, 10_000_000, nil)
	_, err := e.payLinked(ctx, ws, p.Id, tr.Id, al(p3.Id, 5_000_000), al(p4.Id, 5_010_000))
	e.want(err, codes.FailedPrecondition, "5M + 5.01M of a 10M transfer / over a period")
	_, err = e.payLinked(ctx, ws, p.Id, tr.Id, al(p3.Id, 1), al(p3.Id, 1))
	e.want(err, codes.FailedPrecondition, "the same period twice")
	_, err = e.payLinked(ctx, ws, p.Id, tr.Id, al(p.Periods[0].Id, 1))
	e.want(err, codes.FailedPrecondition, "a historical period")
	// not eligible: another card, another direction, a planned one
	to2 := e.transfer(ctx, ws, b.Id, other.Id, 1_000_000, nil)
	_, err = e.payLinked(ctx, ws, p.Id, to2.Id, al(p3.Id, 1_000_000))
	e.want(err, codes.FailedPrecondition, "a transfer into another card")
	out := e.transfer(ctx, ws, c.Id, b.Id, 1_000_000, nil)
	_, err = e.payLinked(ctx, ws, p.Id, out.Id, al(p3.Id, 1_000_000))
	e.want(err, codes.FailedPrecondition, "a transfer out of the card")
	_, err = e.svc.DeleteTransfer(ctx, &financev1.DeleteTransferRequest{WorkspaceId: ws, TransactionId: tr.Id})
	e.ok(err)
	_, err = e.payLinked(ctx, ws, p.Id, tr.Id, al(p3.Id, 1_000_000))
	e.want(err, codes.FailedPrecondition, "a voided transfer")
	e.reconcile(ws)
}

// Idempotency: the same key replays and does not allocate or transfer twice.
func TestPaymentIdempotentReplay(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	req := &financev1.RecordInstallmentPaymentRequest{WorkspaceId: ws, IdempotencyKey: key(), PlanId: p.Id, Allocations: []*financev1.InstallmentAllocationInput{al(p.Periods[2].Id, 5_000_000)},
		Source: &financev1.RecordInstallmentPaymentRequest_Create{Create: &financev1.InstallmentTransferSource{FromAccountId: b.Id, PaidOn: e.now.Format("2006-01-02")}}}
	r1, err := e.svc.RecordInstallmentPayment(ctx, req)
	e.ok(err)
	r2, err := e.svc.RecordInstallmentPayment(ctx, req)
	e.ok(err)
	if !r2.Replayed || r1.TransactionId != r2.TransactionId || e.balance(ctx, ws, c.Id) != 23_000_000 {
		t.Errorf("replayed %v, card %d", r2.Replayed, e.balance(ctx, ws, c.Id))
	}
	e.reconcile(ws)
}

// Two allocations of one transfer that together exceed it: exactly one wins.
func TestConcurrentAllocationsShareTheTransfer(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	tr := e.transfer(ctx, ws, b.Id, c.Id, 6_000_000, nil)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.payLinked(ctx, ws, p.Id, tr.Id, al(p.Periods[2+i].Id, 4_000_000))
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		if err == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Errorf("%d allocations won (%v)", wins, errs)
	}
	e.reconcile(ws)
}

// 5M period: pay 3M -> partially paid (2M left); pay 2M -> paid; undo the 2M -> partial; undo all -> back; overpay refused;
// waive after a partial payment keeps what was paid.
func TestPartialPayments(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	per := p.Periods[2]
	first, err := e.payNew(ctx, ws, p.Id, b.Id, 0, al(per.Id, 3_000_000))
	e.ok(err)
	got := e.plan(ctx, ws, p.Id).Periods[2]
	if got.Status != stPartial || got.PaidMinor != 3_000_000 || got.RemainingMinor != 2_000_000 {
		t.Fatalf("after 3M: %v paid %d remaining %d", got.Status, got.PaidMinor, got.RemainingMinor)
	}
	_, err = e.payNew(ctx, ws, p.Id, b.Id, 0, al(per.Id, 2_000_001))
	e.want(err, codes.FailedPrecondition, "overpay")
	second, err := e.payNew(ctx, ws, p.Id, b.Id, 0, al(per.Id, 2_000_000))
	e.ok(err)
	if e.plan(ctx, ws, p.Id).Periods[2].Status != stPaid {
		t.Error("not paid")
	}
	_, err = e.svc.UndoInstallmentPayment(ctx, &financev1.UndoInstallmentPaymentRequest{WorkspaceId: ws, PaymentId: second.Allocations[0].Id})
	e.ok(err)
	if e.plan(ctx, ws, p.Id).Periods[2].Status != stPartial {
		t.Error("not back to partial")
	}
	// a partial period is still overdue when its date passes (derived)
	e.now = time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	if g := e.plan(ctx, ws, p.Id).Periods[2]; !g.Overdue || g.Status != stPartial {
		t.Errorf("overdue %v status %v", g.Overdue, g.Status)
	}
	e.now = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	w, err := e.svc.WaiveInstallment(ctx, &financev1.WaiveInstallmentRequest{WorkspaceId: ws, PeriodId: per.Id})
	e.ok(err)
	if g := w.Plan.Periods[2]; g.Status != stWaived || g.PaidMinor != 3_000_000 || g.WaivedMinor != 2_000_000 {
		t.Errorf("waived: %v paid %d waived %d", g.Status, g.PaidMinor, g.WaivedMinor)
	}
	_, err = e.svc.UndoInstallmentPayment(ctx, &financev1.UndoInstallmentPaymentRequest{WorkspaceId: ws, PaymentId: first.Allocations[0].Id})
	e.ok(err)
	if g := e.plan(ctx, ws, p.Id).Periods[2]; g.PaidMinor != 0 || g.WaivedMinor != 2_000_000 || g.Status != stPlanned {
		t.Errorf("after undo of all: %v paid %d", g.Status, g.PaidMinor)
	}
	e.reconcile(ws)
}

// One transfer split across two periods.
func TestOneTransferTwoPeriods(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	tr := e.transfer(ctx, ws, b.Id, c.Id, 10_000_000, nil)
	links, err := e.svc.ListLinkableTransfers(ctx, &financev1.ListLinkableTransfersRequest{WorkspaceId: ws, PlanId: p.Id})
	e.ok(err)
	if len(links.Transfers) != 1 || links.Transfers[0].UnallocatedMinor != 10_000_000 {
		t.Fatalf("linkable %+v", links.Transfers)
	}
	r, err := e.payLinked(ctx, ws, p.Id, tr.Id, al(p.Periods[2].Id, 5_000_000), al(p.Periods[3].Id, 5_000_000))
	e.ok(err)
	if r.UnallocatedMinor != 0 || e.balance(ctx, ws, c.Id) != 18_000_000 {
		t.Errorf("unallocated %d card %d", r.UnallocatedMinor, e.balance(ctx, ws, c.Id))
	}
	// lowering the transfer below the allocated sum is refused
	_, err = e.svc.UpdateTransfer(ctx, &financev1.UpdateTransferRequest{WorkspaceId: ws, TransactionId: tr.Id, ExpectedVersion: tr.Version, FromAccountId: b.Id, ToAccountId: c.Id,
		AmountMinor: 9_000_000, OccurredOn: e.now.Format("2006-01-02")})
	e.want(err, codes.FailedPrecondition, "lower the transfer below the allocations")
	e.reconcile(ws)
}

// full_upfront creates its purchase once, monthly_charges has no expense until a charge.
func TestMerchantPlans(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 0, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	cat := e.cat(ws, "Home")
	up, err := e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) {
		r.Imported, r.PaidCount, r.RemainingPrincipalMinor = false, 0, 0
		r.PlanType, r.CollectionMethod, r.PrincipalMinor = byMerch, upfront, 12_000_000
		r.CreatePurchase = &financev1.CreatePurchase{CategoryId: cat, OccurredOn: e.now.Format("2006-01-02")}
	})
	e.ok(err)
	if e.balance(ctx, ws, c.Id) != 12_000_000 || up.OriginalTransactionId == "" {
		t.Fatalf("upfront: balance %d, purchase %q", e.balance(ctx, ws, c.Id), up.OriginalTransactionId)
	}
	// full_upfront cannot record charges
	_, err = e.svc.RecordInstallmentCharge(ctx, &financev1.RecordInstallmentChargeRequest{WorkspaceId: ws, IdempotencyKey: key(), PeriodId: up.Periods[0].Id, CategoryId: cat})
	e.want(err, codes.InvalidArgument, "charge of a full upfront plan")

	// monthly charges: the charge account is required, and only for them
	mk := func(acc string) func(*financev1.CreateInstallmentPlanRequest) {
		return func(r *financev1.CreateInstallmentPlanRequest) {
			r.Imported, r.PaidCount, r.RemainingPrincipalMinor = false, 0, 0
			r.PlanType, r.CollectionMethod, r.PrincipalMinor, r.ChargeAccountId, r.Name = byMerch, monthly, 6_000_000, acc, "Gym"
		}
	}
	_, err = e.createPlan(ctx, ws, c.Id, mk(""))
	e.want(err, codes.InvalidArgument, "monthly without a charge account")
	_, err = e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) { r.ChargeAccountId = c.Id })
	e.want(err, codes.InvalidArgument, "a charge account on a bank conversion")
	other := e.account(ctx, ws, "Other card", card, 0)
	_, err = e.createPlan(ctx, ws, c.Id, mk(other.Id))
	e.want(err, codes.InvalidArgument, "charging a different card")
	usd := e.account(ctx, ws, "USD", bank, 0, func(r *financev1.CreateAccountRequest) { r.Currency = "USD" })
	_, err = e.createPlan(ctx, ws, c.Id, mk(usd.Id))
	e.want(err, codes.FailedPrecondition, "charging another currency")

	toBank, err := e.createPlan(ctx, ws, c.Id, mk(b.Id))
	e.ok(err)
	if e.balance(ctx, ws, c.Id) != 12_000_000 || e.balance(ctx, ws, b.Id) != 50_000_000 {
		t.Fatal("the schedule moved money")
	}
	per := toBank.Periods[0]
	chargeReq := func(period string, acc string) *financev1.RecordInstallmentChargeRequest {
		return &financev1.RecordInstallmentChargeRequest{WorkspaceId: ws, IdempotencyKey: key(), PeriodId: period, ChargedOn: e.now.Format("2006-01-02"), CategoryId: cat, AccountId: acc}
	}
	// the bank is debited and the period is paid at once; the card does not change
	r, err := e.svc.RecordInstallmentCharge(ctx, chargeReq(per.Id, ""))
	e.ok(err)
	if e.balance(ctx, ws, b.Id) != 49_000_000 || e.balance(ctx, ws, c.Id) != 12_000_000 || r.Plan.Periods[0].Status != stPaid || e.expenseOf(ctx, ws, b.Id) != 1_000_000 {
		t.Errorf("bank %d card %d status %v", e.balance(ctx, ws, b.Id), e.balance(ctx, ws, c.Id), r.Plan.Periods[0].Status)
	}
	_, err = e.svc.RecordInstallmentCharge(ctx, chargeReq(per.Id, ""))
	e.want(err, codes.FailedPrecondition, "a second charge on the period")
	_, err = e.svc.DeleteTransaction(ctx, &financev1.DeleteTransactionRequest{WorkspaceId: ws, TransactionId: r.TransactionId})
	e.want(err, codes.FailedPrecondition, "a direct void of the charge")
	// an account of a plan cannot be archived, deleted or moved
	_, err = e.svc.DeleteAccount(ctx, &financev1.DeleteAccountRequest{WorkspaceId: ws, AccountId: b.Id})
	e.want(err, codes.FailedPrecondition, "delete the charge account")
	undo, err := e.svc.UndoInstallmentCharge(ctx, &financev1.UndoInstallmentChargeRequest{WorkspaceId: ws, PeriodId: per.Id})
	e.ok(err)
	if e.balance(ctx, ws, b.Id) != 50_000_000 || undo.Plan.Periods[0].Status != stPlanned {
		t.Errorf("after undo: bank %d status %v", e.balance(ctx, ws, b.Id), undo.Plan.Periods[0].Status)
	}
	// the per-charge override: to the card (owed +amount, period charged), then repaid by an allocation
	r, err = e.svc.RecordInstallmentCharge(ctx, chargeReq(per.Id, c.Id))
	e.ok(err)
	if e.balance(ctx, ws, c.Id) != 13_000_000 || e.balance(ctx, ws, b.Id) != 50_000_000 || r.Plan.Periods[0].Status != stCharged {
		t.Errorf("card %d bank %d status %v", e.balance(ctx, ws, c.Id), e.balance(ctx, ws, b.Id), r.Plan.Periods[0].Status)
	}
	_, err = e.payNew(ctx, ws, toBank.Id, b.Id, 0, al(per.Id, 1_000_000))
	e.ok(err)
	if e.plan(ctx, ws, toBank.Id).Periods[0].Status != stPaid || e.balance(ctx, ws, c.Id) != 12_000_000 {
		t.Error("the charged period was not repaid")
	}
	// override to an invalid account: another card, archived, another currency
	_, err = e.svc.RecordInstallmentCharge(ctx, chargeReq(toBank.Periods[1].Id, other.Id))
	e.want(err, codes.InvalidArgument, "override to another card")
	_, err = e.svc.RecordInstallmentCharge(ctx, chargeReq(toBank.Periods[1].Id, usd.Id))
	e.want(err, codes.FailedPrecondition, "override to another currency")
	arch := e.account(ctx, ws, "Old", bank, 0)
	_, err = e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: ws, AccountId: arch.Id})
	e.ok(err)
	_, err = e.svc.RecordInstallmentCharge(ctx, chargeReq(toBank.Periods[1].Id, arch.Id))
	e.want(err, codes.FailedPrecondition, "override to an archived account")
	// a bank conversion records no charge
	c2 := e.account(ctx, ws, "Card 3", card, 28_000_000)
	conv, err := e.createPlan(ctx, ws, c2.Id, nil)
	e.ok(err)
	_, err = e.svc.RecordInstallmentCharge(ctx, chargeReq(conv.Periods[2].Id, ""))
	e.want(err, codes.InvalidArgument, "charge of a bank conversion")
	e.reconcile(ws)
}

// Early settlement, the user's example: principal 20M, interest 500K fully waived, fee 200K, actual 20.2M. Only the fee is an
// expense; the card drops 20M net; the bank pays 20.2M; the plan is settled and its open periods cancelled.
func TestEarlySettlement(t *testing.T) {
	for _, treat := range []financev1.InstallmentFeeTreatment{feeCard, feeBank} {
		e := newEnv(t)
		u, ctx := e.user("a")
		ws := e.personal(u)
		c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
		b := e.account(ctx, ws, "Bank", bank, 50_000_000)
		p, err := e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) { r.InterestTotalMinor = 500_000 })
		e.ok(err)
		pv, err := e.svc.PreviewInstallmentSettlement(ctx, &financev1.PreviewInstallmentSettlementRequest{WorkspaceId: ws, PlanId: p.Id})
		e.ok(err)
		if pv.RemainingPrincipalMinor != 20_000_000 || pv.RemainingFutureInterestMinor != 500_000 || pv.OpenPeriodCount != 4 {
			t.Fatalf("preview %+v", pv)
		}
		req := func(mod func(*financev1.SettleInstallmentPlanRequest)) *financev1.SettleInstallmentPlanRequest {
			r := &financev1.SettleInstallmentPlanRequest{WorkspaceId: ws, IdempotencyKey: key(), PlanId: p.Id, SettledOn: e.now.Format("2006-01-02"),
				PrincipalSettledMinor: 20_000_000, InterestWaivedMinor: 500_000, SettlementFeeMinor: 200_000, SettlementFeeTreatment: treat, ActualSettlementMinor: 20_200_000,
				Payment: &financev1.SettleInstallmentPlanRequest_Create{Create: &financev1.SettlementPayment{FundingAccountId: b.Id, PaidOn: e.now.Format("2006-01-02")}}}
			if mod != nil {
				mod(r)
			}
			return r
		}
		for name, mod := range map[string]func(*financev1.SettleInstallmentPlanRequest){
			"mismatch":              func(r *financev1.SettleInstallmentPlanRequest) { r.ActualSettlementMinor = 20_000_000 },
			"waived more than left": func(r *financev1.SettleInstallmentPlanRequest) { r.InterestWaivedMinor = 500_001 },
			"principal above": func(r *financev1.SettleInstallmentPlanRequest) {
				r.PrincipalSettledMinor = 20_000_001
				r.ActualSettlementMinor = 20_200_001
			},
			"fee included": func(r *financev1.SettleInstallmentPlanRequest) { r.SettlementFeeTreatment = feeIncl },
		} {
			_, err := e.svc.SettleInstallmentPlan(ctx, req(mod))
			if code(err) != codes.FailedPrecondition && code(err) != codes.InvalidArgument {
				t.Errorf("%s: %v", name, err)
			}
		}
		if e.balance(ctx, ws, c.Id) != 28_000_000 {
			t.Fatal("a refused settlement moved money")
		}
		r, err := e.svc.SettleInstallmentPlan(ctx, req(nil))
		e.ok(err)
		if r.Plan.Status != financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_SETTLED || r.Settlement.BalanceAdjustmentNeededMinor != 0 {
			t.Errorf("plan %v adjustment %d", r.Plan.Status, r.Settlement.BalanceAdjustmentNeededMinor)
		}
		for i, per := range r.Plan.Periods {
			if i >= 2 && per.Status != stCancel {
				t.Errorf("period %d is %v", i+1, per.Status)
			}
		}
		if e.balance(ctx, ws, c.Id) != 8_000_000 || e.balance(ctx, ws, b.Id) != 29_800_000 {
			t.Errorf("%v: card %d bank %d", treat, e.balance(ctx, ws, c.Id), e.balance(ctx, ws, b.Id))
		}
		if feeOn := map[bool]string{true: c.Id, false: b.Id}[treat == feeCard]; e.expenseOf(ctx, ws, feeOn) != 200_000 || e.expenseOf(ctx, ws, c.Id)+e.expenseOf(ctx, ws, b.Id) != 200_000 {
			t.Errorf("%v: expenses card %d bank %d", treat, e.expenseOf(ctx, ws, c.Id), e.expenseOf(ctx, ws, b.Id))
		}
		if _, err := e.svc.SettleInstallmentPlan(ctx, req(nil)); err != nil && code(err) != codes.OK {
			// the same key replays; a new key on a settled plan is refused
		}
		_, err = e.svc.SettleInstallmentPlan(ctx, req(func(r *financev1.SettleInstallmentPlanRequest) { r.IdempotencyKey = key() }))
		e.want(err, codes.FailedPrecondition, "second settlement")
		e.reconcile(ws)

		// undo within the grace: everything the settlement created is reversed and the plan is open again
		_, err = e.svc.UndoInstallmentSettlement(ctx, &financev1.UndoInstallmentSettlementRequest{WorkspaceId: ws, PlanId: p.Id})
		e.ok(err)
		got := e.plan(ctx, ws, p.Id)
		if e.balance(ctx, ws, c.Id) != 28_000_000 || e.balance(ctx, ws, b.Id) != 50_000_000 || got.Status != financev1.InstallmentPlanStatus_INSTALLMENT_PLAN_STATUS_ACTIVE || got.Periods[2].Status != stPlanned {
			t.Errorf("after undo: card %d bank %d plan %v period %v", e.balance(ctx, ws, c.Id), e.balance(ctx, ws, b.Id), got.Status, got.Periods[2].Status)
		}
		e.reconcile(ws)
	}
}

func TestSettlementInterestBilledAndLinkedTransfer(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	tr := e.transfer(ctx, ws, b.Id, c.Id, 20_300_000, nil)
	// principal 19M settled (1M forgiven), interest billed 300K, fee 0: the actual is 19.3M, paid by a linked transfer
	r, err := e.svc.SettleInstallmentPlan(ctx, &financev1.SettleInstallmentPlanRequest{WorkspaceId: ws, IdempotencyKey: key(), PlanId: p.Id, SettledOn: e.now.Format("2006-01-02"),
		PrincipalSettledMinor: 19_000_000, InterestBilledMinor: 300_000, ActualSettlementMinor: 19_300_000,
		Payment: &financev1.SettleInstallmentPlanRequest_ExistingTransactionId{ExistingTransactionId: tr.Id}})
	e.ok(err)
	if r.Settlement.BalanceAdjustmentNeededMinor != 1_000_000 || e.expenseOf(ctx, ws, c.Id) != 300_000 {
		t.Errorf("adjustment %d, interest expense %d", r.Settlement.BalanceAdjustmentNeededMinor, e.expenseOf(ctx, ws, c.Id))
	}
	// the linked transfer is shared with period payments: 20.3M - 19.3M = 1M left
	links, err := e.svc.ListLinkableTransfers(ctx, &financev1.ListLinkableTransfersRequest{WorkspaceId: ws, PlanId: p.Id})
	e.ok(err)
	if links.Transfers[0].UnallocatedMinor != 1_000_000 {
		t.Errorf("unallocated %d", links.Transfers[0].UnallocatedMinor)
	}
	_, err = e.svc.DeleteTransfer(ctx, &financev1.DeleteTransferRequest{WorkspaceId: ws, TransactionId: tr.Id})
	e.want(err, codes.FailedPrecondition, "void the transfer of a settlement")
	// undo leaves a linked transfer alone
	_, err = e.svc.UndoInstallmentSettlement(ctx, &financev1.UndoInstallmentSettlementRequest{WorkspaceId: ws, PlanId: p.Id})
	e.ok(err)
	if e.expenseOf(ctx, ws, c.Id) != 0 || e.balance(ctx, ws, c.Id) != 28_000_000-20_300_000 {
		t.Errorf("after undo: expense %d card %d", e.expenseOf(ctx, ws, c.Id), e.balance(ctx, ws, c.Id))
	}
	e.reconcile(ws)
}

func TestSettlementUndoExpires(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	_, err := e.svc.SettleInstallmentPlan(ctx, &financev1.SettleInstallmentPlanRequest{WorkspaceId: ws, IdempotencyKey: key(), PlanId: p.Id, SettledOn: e.now.Format("2006-01-02"),
		ActualSettlementMinor: 20_000_000, Payment: &financev1.SettleInstallmentPlanRequest_Create{Create: &financev1.SettlementPayment{FundingAccountId: b.Id}}})
	e.ok(err)
	if _, err := e.pool.Exec(context.Background(), `UPDATE finance_installment_settlements SET created_at = now() - interval '1 hour' WHERE plan_id = $1`, p.Id); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.UndoInstallmentSettlement(ctx, &financev1.UndoInstallmentSettlementRequest{WorkspaceId: ws, PlanId: p.Id})
	e.want(err, codes.FailedPrecondition, "undo after the grace period")
	e.reconcile(ws)
}

func TestPlanAccountGuards(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	e.imported(ctx, ws, c.Id)
	_, err := e.svc.ArchiveAccount(ctx, &financev1.ArchiveAccountRequest{WorkspaceId: ws, AccountId: c.Id})
	e.want(err, codes.FailedPrecondition, "archive a card with a plan")
	_, err = e.svc.DeleteAccount(ctx, &financev1.DeleteAccountRequest{WorkspaceId: ws, AccountId: c.Id})
	e.want(err, codes.FailedPrecondition, "delete a card with a plan")
	// plan_type is immutable and the amounts are not editable: an update changes the name and the note only
	got, err := e.svc.ListInstallmentPlans(ctx, &financev1.ListInstallmentPlansRequest{WorkspaceId: ws})
	e.ok(err)
	up, err := e.svc.UpdateInstallmentPlan(ctx, &financev1.UpdateInstallmentPlanRequest{WorkspaceId: ws, PlanId: got.Plans[0].Id, ExpectedVersion: got.Plans[0].Version, Name: "New", Note: "n"})
	e.ok(err)
	if up.Plan.Name != "New" || up.Plan.PlanType != byBank {
		t.Error("update")
	}
	_, err = e.svc.UpdateInstallmentPlan(ctx, &financev1.UpdateInstallmentPlanRequest{WorkspaceId: ws, PlanId: got.Plans[0].Id, ExpectedVersion: got.Plans[0].Version, Name: "Old"})
	e.want(err, codes.Aborted, "stale update")
}

// An account that starts with an opening date and an existing debt that posts no entry.
func TestAccountInitialization(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	a := e.account(ctx, ws, "Wallet", cash, 1_000_000, func(r *financev1.CreateAccountRequest) { r.OpenedOn = "2026-10-01" })
	r, err := e.svc.ListAccountEntries(ctx, &financev1.ListAccountEntriesRequest{WorkspaceId: ws, AccountId: a.Id, PageSize: 10})
	e.ok(err)
	if len(r.Entries) != 1 || r.Entries[0].OccurredOn != "2026-10-01" {
		t.Errorf("opening entry %+v", r.Entries)
	}
	_, err = e.svc.CreateAccount(ctx, &financev1.CreateAccountRequest{WorkspaceId: ws, IdempotencyKey: key(), Name: "Future", Type: cash, OpenedOn: "2027-01-01"})
	e.want(err, codes.InvalidArgument, "a start date in the future")

	d, err := e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "Nam", PrincipalMinor: 6_000_000, AccountId: a.Id,
		OpenedOn: "2026-10-01", Existing: true, Schedule: []*financev1.DebtScheduleRow{{DueOn: "2026-12-01", PrincipalMinor: 3_000_000}, {DueOn: "2027-01-01", PrincipalMinor: 3_000_000}}})
	e.ok(err)
	if e.balance(ctx, ws, a.Id) != 1_000_000 || e.entryCount(ctx, ws, a.Id) != 1 || d.Debt.OutstandingMinor != 6_000_000 {
		t.Errorf("existing debt: balance %d entries %d outstanding %d", e.balance(ctx, ws, a.Id), e.entryCount(ctx, ws, a.Id), d.Debt.OutstandingMinor)
	}
	_, err = e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "x", PrincipalMinor: 1_000, AccountId: a.Id,
		Existing: true, Schedule: []*financev1.DebtScheduleRow{{DueOn: "2026-12-01", PrincipalMinor: 2_000}}})
	e.want(err, codes.InvalidArgument, "a schedule above the remaining principal")
	_, err = e.svc.VoidDebt(ctx, &financev1.VoidDebtRequest{WorkspaceId: ws, DebtId: d.Debt.Id})
	e.ok(err)
	_, err = e.svc.UndoVoidDebt(ctx, &financev1.UndoVoidDebtRequest{WorkspaceId: ws, DebtId: d.Debt.Id})
	e.ok(err)
	if e.entryCount(ctx, ws, a.Id) != 1 {
		t.Error("an entry appeared")
	}
	e.reconcile(ws)
}

func TestInstallmentNotifications(t *testing.T) {
	e := newEnv(t)
	fs, n := e.notified()
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 50_000_000)
	p := e.imported(ctx, ws, c.Id)
	_, err := e.payNew(ctx, ws, p.Id, b.Id, 0, al(p.Periods[2].Id, 3_000_000))
	e.ok(err)
	e.now = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	e.ok(n.InstallmentDue(context.Background()))
	e.ok(n.InstallmentDue(context.Background())) // a second run sends nothing
	got := mine(fs.take(notify.TypeInstallmentDue), ws)
	if len(got) != 1 || got[0].Data["remaining"] == "" || got[0].Data["period"] != "3/6" || got[0].UserIDs[0] != u {
		t.Fatalf("due: %+v", got)
	}
	if got[0].Data["link"] != "https://money.test/w/"+ws+"/installments/"+p.Id {
		t.Errorf("link %s", got[0].Data["link"])
	}
	e.now = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	e.ok(n.InstallmentDue(context.Background()))
	e.ok(n.InstallmentDue(context.Background()))
	if over := mine(fs.take(notify.TypeInstallmentOverdue), ws); len(over) != 1 {
		t.Errorf("overdue: %d", len(over))
	}
	// the switch
	e.switches(ctx, ws, &financev1.NotificationSettings{Installments: false})
	e.now = time.Date(2027, 1, 7, 9, 0, 0, 0, time.UTC)
	e.ok(n.InstallmentDue(context.Background()))
	if left := mine(fs.take(""), ws); len(left) != 0 {
		t.Errorf("sent with the switch off: %+v", left)
	}
}

// mine keeps the notifications of one workspace: the job reads every workspace of the database.
func mine(in []notifyclient.Request, ws string) []notifyclient.Request {
	var out []notifyclient.Request
	for _, r := range in {
		if strings.Contains(r.Data["link"], "/w/"+ws+"/") {
			out = append(out, r)
		}
	}
	return out
}

// An input the form cannot check itself comes back with a reason of its own (and the parameters of its text): the web
// translates it instead of showing the English message.
func TestInputErrorsCarryReasons(t *testing.T) {
	e := newEnv(t)
	u, ctx := e.user("a")
	ws := e.personal(u)
	c := e.account(ctx, ws, "Card", card, 28_000_000, withLimit)
	b := e.account(ctx, ws, "Bank", bank, 1_000_000)
	reason := func(err error) (string, map[string]string) {
		ae := apperror.From(err)
		return ae.Reason, ae.Params
	}
	_, err := e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) { r.PaidCount = 6 })
	if r, p := reason(err); r != "import_paid_range" || p["max"] != "5" {
		t.Errorf("paid count: %q %v (%v)", r, p, err)
	}
	_, err = e.createPlan(ctx, ws, c.Id, func(r *financev1.CreateInstallmentPlanRequest) { r.InstallmentCount = 500 })
	if r, p := reason(err); r != "count_range" || p["max"] != "120" {
		t.Errorf("count: %q %v", r, p)
	}
	_, err = e.svc.CreateDebt(ctx, &financev1.CreateDebtRequest{WorkspaceId: ws, IdempotencyKey: key(), Kind: borrow, Counterparty: "x", PrincipalMinor: 1000, AccountId: b.Id,
		Existing: true, Schedule: []*financev1.DebtScheduleRow{{DueOn: "2026-12-01", PrincipalMinor: 2000}}})
	if r, _ := reason(err); r != "schedule_over_principal" {
		t.Errorf("schedule: %q", r)
	}
}
