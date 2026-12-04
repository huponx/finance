package store

import (
	"context"
	"errors"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

// A debt with loan terms is paid monthly: its schedule (finance_debt_schedule) is DERIVED by Replay from the terms and the
// payments that are not voided, and written again whenever one of them changes. Nothing here touches the ledger.

// ReasonLoanPaymentBeforeConversion: the schedule starts from the balance at the conversion, so a payment made before it
// cannot be voided without converting the debt again.
const ReasonLoanPaymentBeforeConversion = "loan_payment_before_conversion"

const (
	maxLoanTerm = 360
	maxRateBP   = 1_000_000
)

// loanRow are the loan columns of a debt.
type loanRow struct {
	Method                   string
	RateBP                   int64
	Term, Grace, PaidPeriods int
	FirstDue                 time.Time
	NextBusinessDay          bool
	PeriodFee, PrepayFeeBP   int64
	FromContract, Prorate    bool
	Opening                  *int64
	Base                     int64
	BaseAt                   time.Time
	PayAccountID, PrepayMode string
}

// loanColumns are scanned after debtCols; the loan columns are NULL for a debt without a loan.
const loanColumns = `d.next_business_day, d.loan_method, d.rate_bps, d.term_months, d.grace_months, d.first_due_on, d.period_fee_minor, d.prepay_fee_bps,
	d.loan_from_contract, d.paid_periods_at_import, d.opening_remaining_minor, d.loan_base_minor, d.loan_base_at, d.prorate_first_period,
	COALESCE(d.pay_account_id::text, ''), d.prepay_mode`

// overdueDateSQL is the date a debt is due: the earliest period of a loan not paid in full, else its due date.
const overdueDateSQL = `(CASE WHEN d.loan_method IS NOT NULL THEN (SELECT min(s.due_on) FROM finance_debt_schedule s WHERE s.debt_id = d.id AND s.status IN ('planned', 'partially_paid'))
	ELSE d.due_on END)`

type loanScan struct {
	nbd                    bool
	method                 *string
	rate                   *int32
	term                   *int32
	grace                  int32
	first                  *time.Time
	fee, prepayFee         int64
	fromContract           bool
	paidPeriods            int32
	opening, base          *int64
	baseAt                 *time.Time
	prorate                bool
	payAccount, prepayMode string
	periodFee              int64
}

func (ls *loanScan) dest() []any {
	return []any{&ls.nbd, &ls.method, &ls.rate, &ls.term, &ls.grace, &ls.first, &ls.periodFee, &ls.prepayFee, &ls.fromContract, &ls.paidPeriods,
		&ls.opening, &ls.base, &ls.baseAt, &ls.prorate, &ls.payAccount, &ls.prepayMode}
}

func (ls *loanScan) row() *loanRow {
	if ls.method == nil {
		return nil
	}
	return &loanRow{Method: *ls.method, RateBP: int64(*ls.rate), Term: int(*ls.term), Grace: int(ls.grace), PaidPeriods: int(ls.paidPeriods), FirstDue: *ls.first,
		NextBusinessDay: ls.nbd, PeriodFee: ls.periodFee, PrepayFeeBP: ls.prepayFee, FromContract: ls.fromContract, Prorate: ls.prorate, Opening: ls.opening,
		Base: *ls.base, BaseAt: *ls.baseAt, PayAccountID: ls.payAccount, PrepayMode: ls.prepayMode}
}

func methodName(m financev1.LoanMethod) string {
	switch m {
	case financev1.LoanMethod_LOAN_METHOD_EQUAL_PRINCIPAL:
		return MethodEqualPrincipal
	case financev1.LoanMethod_LOAN_METHOD_FLAT:
		return MethodFlat
	case financev1.LoanMethod_LOAN_METHOD_ANNUITY:
		return MethodAnnuity
	case financev1.LoanMethod_LOAN_METHOD_INTEREST_ONLY:
		return MethodInterestOnly
	}
	return ""
}

func methodEnum(m string) financev1.LoanMethod {
	switch m {
	case MethodEqualPrincipal:
		return financev1.LoanMethod_LOAN_METHOD_EQUAL_PRINCIPAL
	case MethodFlat:
		return financev1.LoanMethod_LOAN_METHOD_FLAT
	case MethodAnnuity:
		return financev1.LoanMethod_LOAN_METHOD_ANNUITY
	case MethodInterestOnly:
		return financev1.LoanMethod_LOAN_METHOD_INTEREST_ONLY
	}
	return financev1.LoanMethod_LOAN_METHOD_UNSPECIFIED
}

func effectName(e financev1.PrepayEffect) string {
	switch e {
	case financev1.PrepayEffect_PREPAY_EFFECT_RECOMPUTE:
		return EffectRecompute
	case financev1.PrepayEffect_PREPAY_EFFECT_OFFSET:
		return EffectOffset
	}
	return ""
}

func effectEnum(e string) financev1.PrepayEffect {
	switch e {
	case EffectRecompute:
		return financev1.PrepayEffect_PREPAY_EFFECT_RECOMPUTE
	case EffectOffset:
		return financev1.PrepayEffect_PREPAY_EFFECT_OFFSET
	}
	return financev1.PrepayEffect_PREPAY_EFFECT_UNSPECIFIED
}

// loanInput is what the terms of a request say, validated.
type loanInput struct {
	Terms      LoanTerms
	Mode       string
	PayAccount string
	Opening    int64
}

// parseLoan validates the terms of a request (the schedule is built from them by the caller).
func (s *Store) parseLoan(l *financev1.LoanTerms) (loanInput, error) {
	var in loanInput
	m := methodName(l.GetMethod())
	if m == "" {
		return in, invalidReason("loan_method", "choose how the interest is charged")
	}
	if l.GetRateBps() < 0 || int64(l.GetRateBps()) > maxRateBP {
		return in, invalidReason("loan_rate_range", "the rate is from 0% to 10000% a year")
	}
	if l.GetTermMonths() < 1 || l.GetTermMonths() > maxLoanTerm {
		return in, invalidReason("loan_term_range", "the number of periods is from 1 to "+itoa(maxLoanTerm), "max", itoa(maxLoanTerm))
	}
	term := int(l.GetTermMonths())
	if l.GetGraceMonths() < 0 || int(l.GetGraceMonths()) >= term {
		return in, invalidReason("loan_grace_range", "the grace periods must be fewer than the periods")
	}
	if l.GetPaidPeriods() < 0 || int(l.GetPaidPeriods()) >= term {
		return in, invalidReason("loan_paid_periods_range", "the periods already paid must be fewer than the periods")
	}
	if l.GetPeriodFeeMinor() < 0 || l.GetPrepayFeeBps() < 0 || l.GetPrepayFeeBps() > 10000 {
		return in, invalidReason("loan_fee_range", "the fees cannot be negative and the prepayment fee is at most 100%")
	}
	if l.GetFirstDueOn() == "" {
		return in, invalidReason("first_due_required", "the first due date is required")
	}
	first, err := s.parseDate(l.GetFirstDueOn())
	if err != nil {
		return in, err
	}
	mode := effectName(l.GetPrepayMode())
	if mode == "" {
		mode = EffectRecompute
	}
	if mode == EffectOffset && m == MethodFlat {
		return in, invalidReason("offset_not_for_flat", "a flat loan can only recompute after a prepayment")
	}
	seen := map[string]bool{}
	var steps []RateStep
	for _, r := range l.GetRateSteps() {
		on, err := s.parseDate(r.GetEffectiveOn())
		if err != nil || r.GetEffectiveOn() == "" {
			return in, invalidReason("rate_step_date", "a rate change needs a date (YYYY-MM-DD)")
		}
		if r.GetRateBps() < 0 || int64(r.GetRateBps()) > maxRateBP {
			return in, invalidReason("loan_rate_range", "the rate is from 0% to 10000% a year")
		}
		if seen[r.GetEffectiveOn()] {
			return in, invalidReason("rate_step_duplicate", "two rate changes on the same day")
		}
		seen[r.GetEffectiveOn()] = true
		steps = append(steps, RateStep{On: on, BP: int64(r.GetRateBps())})
	}
	in = loanInput{Mode: mode, PayAccount: l.GetPayAccountId(), Opening: l.GetOpeningRemainingMinor(), Terms: LoanTerms{
		Method: m, RateBP: int64(l.GetRateBps()), Steps: steps, Term: term, Grace: int(l.GetGraceMonths()), FirstDue: first,
		PeriodFee: l.GetPeriodFeeMinor(), PrepayFeeBP: int64(l.GetPrepayFeeBps()), FromContract: l.GetFromContract(),
		PaidPeriods: int(l.GetPaidPeriods()), Prorate: l.GetProrateFirstPeriod(), PrepayMode: mode}}
	if in.Opening < 0 {
		return in, invalidReason("loan_remaining_range", "the balance cannot be negative")
	}
	return in, nil
}

// liftToContract: a loan given by its remaining balance with some periods already paid, whose original principal is known
// (more than what remains), is read as the contract: the first due date of the contract is paid_periods months before the
// next one, the first paid_periods periods are history, and what was paid above the schedule is a prepayment (a credit with
// the "offset" effect, a new split of the balance otherwise). It reports whether it did.
func liftToContract(t *LoanTerms, original, remaining int64) bool {
	if t.FromContract || t.PaidPeriods <= 0 || original <= remaining {
		return false
	}
	t.FromContract = true
	t.FirstDue = addMonths(t.FirstDue, -t.PaidPeriods)
	return true
}

// loanShift asks the calendar (before any transaction) for the function that moves the dates of a loan.
func (s *Store) loanShift(ctx context.Context, workspaceID string, nbd bool, first time.Time, term int) (func(time.Time) time.Time, bool, error) {
	if !nbd {
		return nil, false, nil
	}
	return s.dueShift(ctx, workspaceID, first, term)
}

// shiftDate moves one date to a working day (a debt without a loan).
func (s *Store) shiftDate(ctx context.Context, workspaceID string, nbd bool, d *time.Time) (*time.Time, bool, error) {
	if !nbd || d == nil {
		return d, false, nil
	}
	shift, incomplete, err := s.dueShift(ctx, workspaceID, *d, 1)
	if err != nil {
		return nil, false, err
	}
	v := shift(*d)
	return &v, incomplete, nil
}

// debtShift is loanShift for a debt that is already stored: it reads where its dates start outside the transaction
// (the debt is read again under the lock).
func (s *Store) debtShift(ctx context.Context, a Actor, debtID string) (func(time.Time) time.Time, bool, error) {
	var first *time.Time
	var term *int32
	var nbd bool
	err := s.pool.QueryRow(ctx, `SELECT first_due_on, term_months, next_business_day FROM finance_debts WHERE workspace_id = $1 AND id::text = $2`, a.WorkspaceID, debtID).Scan(&first, &term, &nbd)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil // the call fails later with not found
	}
	if err != nil {
		return nil, false, wrapDB(err)
	}
	if first == nil || term == nil {
		return nil, false, nil
	}
	return s.loanShift(ctx, a.WorkspaceID, nbd, *first, int(*term))
}

// paymentDebtID is the debt of a payment, read outside the transaction.
func (s *Store) paymentDebtID(ctx context.Context, a Actor, paymentID string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT debt_id::text FROM finance_debt_payments WHERE workspace_id = $1 AND id::text = $2`, a.WorkspaceID, paymentID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, wrapDB(err)
}

// shiftForPayment is debtShift for the debt of a payment.
func (s *Store) shiftForPayment(ctx context.Context, a Actor, paymentID string) (func(time.Time) time.Time, error) {
	id, err := s.paymentDebtID(ctx, a, paymentID)
	if err != nil || id == "" {
		return nil, err
	}
	shift, _, err := s.debtShift(ctx, a, id)
	return shift, err
}

func (s *Store) loadRateSteps(ctx context.Context, q querier, debtID string) ([]RateStep, error) {
	rows, err := q.Query(ctx, `SELECT effective_on, rate_bps FROM finance_debt_rate_steps WHERE debt_id = $1::uuid ORDER BY effective_on`, debtID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []RateStep
	for rows.Next() {
		var r RateStep
		var bp int32
		if err := rows.Scan(&r.On, &bp); err != nil {
			return nil, wrapDB(err)
		}
		r.BP = int64(bp)
		out = append(out, r)
	}
	return out, wrapDB(rows.Err())
}

// terms are the terms of a stored loan.
func (l *loanRow) terms(d debtRow, steps []RateStep, shift func(time.Time) time.Time) LoanTerms {
	t := LoanTerms{Method: l.Method, RateBP: l.RateBP, Steps: steps, Term: l.Term, Grace: l.Grace, FirstDue: l.FirstDue, PeriodFee: l.PeriodFee,
		PrepayFeeBP: l.PrepayFeeBP, Shift: shift, Disbursed: d.Opened, Prorate: l.Prorate, FromContract: l.FromContract, PaidPeriods: l.PaidPeriods, PrepayMode: l.PrepayMode}
	if l.Opening != nil {
		t.OpeningRemaining = *l.Opening
	}
	return t
}

// rebuildSchedule derives the schedule of a loan from its terms and the payments and adjustments made after the base, and
// writes it. The due date of the debt is the one of its last period.
func (s *Store) rebuildSchedule(ctx context.Context, tx pgx.Tx, d debtRow, shift func(time.Time) time.Time) error {
	if d.Loan == nil {
		return nil
	}
	steps, err := s.loadRateSteps(ctx, tx, d.ID)
	if err != nil {
		return err
	}
	prows, err := tx.Query(ctx, `SELECT paid_on, COALESCE(schedule_seq, 0), principal_minor, interest_minor, fee_minor, COALESCE(prepay_effect, '')
		FROM finance_debt_payments WHERE debt_id = $1::uuid AND voided_at IS NULL AND created_at > $2 ORDER BY paid_on, created_at, id`, d.ID, d.Loan.BaseAt)
	if err != nil {
		return wrapDB(err)
	}
	var pays []LoanPayment
	for prows.Next() {
		var p LoanPayment
		if err := prows.Scan(&p.PaidOn, &p.Seq, &p.Principal, &p.Interest, &p.Fee, &p.Effect); err != nil {
			prows.Close()
			return wrapDB(err)
		}
		if p.Effect == "" {
			p.Effect = d.Loan.PrepayMode
		}
		pays = append(pays, p)
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return wrapDB(err)
	}
	arows, err := tx.Query(ctx, `SELECT created_at, delta_minor FROM finance_debt_adjustments WHERE debt_id = $1::uuid AND created_at > $2 ORDER BY created_at, id`, d.ID, d.Loan.BaseAt)
	if err != nil {
		return wrapDB(err)
	}
	var adjs []LoanAdjustment
	for arows.Next() {
		var a LoanAdjustment
		if err := arows.Scan(&a.On, &a.Delta); err != nil {
			arows.Close()
			return wrapDB(err)
		}
		a.On = a.On.UTC().Truncate(24 * time.Hour)
		adjs = append(adjs, a)
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return wrapDB(err)
	}
	periods := Replay(d.Loan.Base, d.Loan.terms(d, steps, shift), pays, adjs)
	if _, err := tx.Exec(ctx, `DELETE FROM finance_debt_schedule WHERE debt_id = $1::uuid`, d.ID); err != nil {
		return wrapDB(err)
	}
	b := &pgx.Batch{}
	for _, p := range periods {
		status := "planned"
		switch {
		case p.Cancelled:
			status = "cancelled"
		case p.Done:
			status = "done"
		case p.Partial():
			status = "partially_paid"
		}
		b.Queue(`INSERT INTO finance_debt_schedule (debt_id, workspace_id, seq, due_on, principal_minor, interest_minor, fee_minor, paid_principal_minor, status, historical)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, d.ID, d.Workspace, p.Seq, p.Due, p.Principal, p.Interest, p.Fee, p.PaidPrincipal, status, p.Historical)
	}
	res := tx.SendBatch(ctx, b)
	for range periods {
		if _, err := res.Exec(); err != nil {
			res.Close()
			return wrapDB(err)
		}
	}
	if err := res.Close(); err != nil {
		return wrapDB(err)
	}
	if n := len(periods); n > 0 {
		if _, err := tx.Exec(ctx, `UPDATE finance_debts SET due_on = $2 WHERE id = $1::uuid`, d.ID, periods[n-1].Due); err != nil {
			return wrapDB(err)
		}
	}
	return nil
}

// loadSchedule reads the stored periods of a loan.
func loadSchedule(ctx context.Context, q querier, debtID string) ([]Period, error) {
	rows, err := q.Query(ctx, `SELECT seq, due_on, principal_minor, interest_minor, fee_minor, paid_principal_minor, status, historical
		FROM finance_debt_schedule WHERE debt_id = $1::uuid ORDER BY seq`, debtID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []Period
	for rows.Next() {
		var p Period
		var status string
		if err := rows.Scan(&p.Seq, &p.Due, &p.Principal, &p.Interest, &p.Fee, &p.PaidPrincipal, &status, &p.Historical); err != nil {
			return nil, wrapDB(err)
		}
		p.Done, p.Cancelled = status == "done", status == "cancelled"
		out = append(out, p)
	}
	return out, wrapDB(rows.Err())
}

func debtPeriodStatus(p Period) financev1.DebtPeriodStatus {
	switch {
	case p.Cancelled:
		return financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_CANCELLED
	case p.Done:
		return financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_DONE
	case p.Partial():
		return financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_PARTIALLY_PAID
	}
	return financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_PLANNED
}

// periodProto is a period for a client; due marks the one a payment is for.
func periodProto(p Period, today time.Time, due bool) *financev1.DebtPeriod {
	open := !p.Done && !p.Cancelled
	return &financev1.DebtPeriod{Seq: int32(p.Seq), DueOn: formatDate(p.Due), PrincipalMinor: p.Principal, InterestMinor: p.Interest, FeeMinor: p.Fee,
		AmountDueMinor: p.AmountDue(), Status: debtPeriodStatus(p), Due: due, Overdue: open && p.Due.Before(today), Historical: p.Historical,
		PaidPrincipalMinor: p.PaidPrincipal}
}

// firstOpen is the index of the first period not done (-1 when there is none).
func firstOpen(ps []Period) int {
	for i, p := range ps {
		if !p.Done && !p.Cancelled {
			return i
		}
	}
	return -1
}

func loanProto(l *loanRow, steps []RateStep) *financev1.LoanTerms {
	if l == nil {
		return nil
	}
	out := &financev1.LoanTerms{Method: methodEnum(l.Method), RateBps: int32(l.RateBP), TermMonths: int32(l.Term), FirstDueOn: formatDate(l.FirstDue),
		GraceMonths: int32(l.Grace), PeriodFeeMinor: l.PeriodFee, PrepayFeeBps: int32(l.PrepayFeeBP), NextBusinessDay: l.NextBusinessDay,
		PaidPeriods: int32(l.PaidPeriods), PrepayMode: effectEnum(l.PrepayMode), ProrateFirstPeriod: l.Prorate, PayAccountId: l.PayAccountID, FromContract: l.FromContract,
		OpeningRemainingMinor: l.Opening}
	for _, r := range steps {
		out.RateSteps = append(out.RateSteps, &financev1.RateStep{EffectiveOn: formatDate(r.On), RateBps: int32(r.BP)})
	}
	return out
}

// debtDetail is debtProto with what a loan adds: the rate changes, the schedule, the next period and the payoff quote.
func (s *Store) debtDetail(ctx context.Context, q querier, a Actor, d debtRow) (*financev1.Debt, error) {
	p := s.debtProto(d)
	if d.Loan == nil {
		return p, nil
	}
	steps, err := s.loadRateSteps(ctx, q, d.ID)
	if err != nil {
		return nil, err
	}
	p.Loan = loanProto(d.Loan, steps)
	ps, err := loadSchedule(ctx, q, d.ID)
	if err != nil {
		return nil, err
	}
	today, err := s.workspaceToday(ctx, q, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	next := firstOpen(ps)
	for i, per := range ps {
		p.Schedule = append(p.Schedule, periodProto(per, today, i == next))
	}
	if next >= 0 {
		p.NextPeriod = periodProto(ps[next], today, true)
	}
	if d.VoidedAt == nil && d.Outstanding > 0 {
		p.PayoffQuote = payoffQuote(d, ps, next, today)
	}
	return p, nil
}

// payoffQuote is what it costs to settle the loan today: the balance, the interest of the days since the last period (at
// most one period), and the fee of prepaying the balance.
func payoffQuote(d debtRow, ps []Period, next int, today time.Time) *financev1.PayoffQuote {
	q := &financev1.PayoffQuote{PrincipalMinor: d.Outstanding, AsOf: formatDate(today)}
	if next >= 0 {
		prev := addMonths(ps[next].Due, -1)
		if next > 0 {
			prev = ps[next-1].Due
		}
		days := int64(today.Sub(prev).Hours() / 24)
		if days < 0 {
			days = 0
		}
		if days > 30 {
			days = 30
		}
		q.AccruedInterestMinor = roundDiv(ps[next].Interest, days, 30)
	}
	q.PrepayFeeMinor = PrepayFee(d.Outstanding, d.Loan.PrepayFeeBP)
	q.TotalMinor = q.PrincipalMinor + q.AccruedInterestMinor + q.PrepayFeeMinor
	return q
}

// attachNextPeriods fills next_period of the loans in a list.
func (s *Store) attachNextPeriods(ctx context.Context, q querier, a Actor, debts []*financev1.Debt) error {
	var ids []string
	for _, d := range debts {
		if d.GetLoan() != nil {
			ids = append(ids, d.GetId())
		}
	}
	if len(ids) == 0 {
		return nil
	}
	today, err := s.workspaceToday(ctx, q, a.WorkspaceID)
	if err != nil {
		return err
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (debt_id) debt_id::text, seq, due_on, principal_minor, interest_minor, fee_minor, paid_principal_minor, status, historical
		FROM finance_debt_schedule WHERE debt_id::text = ANY($1) AND status IN ('planned', 'partially_paid') ORDER BY debt_id, seq`, ids)
	if err != nil {
		return wrapDB(err)
	}
	defer rows.Close()
	next := map[string]*financev1.DebtPeriod{}
	for rows.Next() {
		var id, status string
		var p Period
		if err := rows.Scan(&id, &p.Seq, &p.Due, &p.Principal, &p.Interest, &p.Fee, &p.PaidPrincipal, &status, &p.Historical); err != nil {
			return wrapDB(err)
		}
		next[id] = periodProto(p, today, true)
		next[id].Status = financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_PLANNED
		if status == "partially_paid" {
			next[id].Status = financev1.DebtPeriodStatus_DEBT_PERIOD_STATUS_PARTIALLY_PAID
		}
	}
	for _, d := range debts {
		d.NextPeriod = next[d.GetId()]
	}
	return wrapDB(rows.Err())
}

// loanBaseDate is the first day a rate change can be dated for a loan that is not entered by its contract.
func (l *loanRow) baseDate() time.Time { return l.BaseAt.UTC().Truncate(24 * time.Hour) }

func checkStepDates(steps []RateStep, fromContract bool, from time.Time) error {
	if fromContract {
		return nil
	}
	for _, r := range steps {
		if r.On.Before(from) {
			return invalidReason("rate_step_before_base", "a rate change cannot be dated before the schedule starts")
		}
	}
	return nil
}

// insertRateSteps writes the rate changes of a loan.
func insertRateSteps(ctx context.Context, tx pgx.Tx, workspaceID, debtID string, steps []RateStep) error {
	for _, r := range steps {
		if _, err := tx.Exec(ctx, `INSERT INTO finance_debt_rate_steps (debt_id, workspace_id, effective_on, rate_bps) VALUES ($1::uuid, $2, $3, $4)`,
			debtID, workspaceID, r.On, r.BP); err != nil {
			return wrapDB(err)
		}
	}
	return nil
}

// checkPayAccount checks the default account of a loan: it exists, the caller can see it and it has the currency.
func checkPayAccount(ctx context.Context, tx pgx.Tx, a Actor, id, currency string) error {
	if id == "" {
		return nil
	}
	acc, err := loadAccount(ctx, tx, a, id, false)
	if err != nil {
		return err
	}
	if acc.Currency != currency {
		return precondition(ReasonCurrencyMismatch, "the account is not in "+currency)
	}
	return nil
}

// ---- preview ----

// PreviewDebtSchedule computes the schedule of loan terms without saving anything.
func (s *Store) PreviewDebtSchedule(ctx context.Context, a Actor, req *financev1.PreviewDebtScheduleRequest) (*financev1.PreviewDebtScheduleResponse, error) {
	if req.GetPrincipalMinor() <= 0 {
		return nil, invalid("the amount must be above zero")
	}
	in, err := s.parseLoan(req.GetLoan())
	if err != nil {
		return nil, err
	}
	today, err := s.workspaceToday(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	opened := today
	if req.GetOpenedOn() != "" {
		if opened, err = s.parseDate(req.GetOpenedOn()); err != nil {
			return nil, err
		}
	}
	t := in.Terms
	t.Disbursed, t.OpeningRemaining = opened, in.Opening
	t.Prorate = t.Prorate && (t.FromContract || t.PaidPeriods == 0)
	shift, incomplete, err := s.loanShift(ctx, a.WorkspaceID, req.GetLoan().GetNextBusinessDay(), t.FirstDue, t.Term)
	if err != nil {
		return nil, err
	}
	t.Shift = shift
	ps := BuildSchedule(req.GetPrincipalMinor(), t)
	out := &financev1.PreviewDebtScheduleResponse{CalendarIncomplete: incomplete, RemainingMinor: StartBalance(req.GetPrincipalMinor(), t)}
	pr, ir, fr := LoanTotals(ps)
	out.Totals = &financev1.ScheduleTotals{PrincipalMinor: pr, InterestMinor: ir, FeeMinor: fr, TotalMinor: pr + ir + fr}
	next := firstOpen(ps)
	for i, p := range ps {
		out.Periods = append(out.Periods, periodProto(p, today, i == next))
	}
	return out, nil
}

// ---- convert, remove, rates ----

// ConvertDebtToLoan turns a debt into a loan paid monthly. The payments made so far stay as history (they are not part of
// the schedule, which starts from the balance now or from the contract); the ledger is not touched.
func (s *Store) ConvertDebtToLoan(ctx context.Context, a Actor, req *financev1.ConvertDebtToLoanRequest) (*financev1.ConvertDebtToLoanResponse, error) {
	in, err := s.parseLoan(req.GetLoan())
	if err != nil {
		return nil, err
	}
	shift, incomplete, err := s.loanShift(ctx, a.WorkspaceID, req.GetLoan().GetNextBusinessDay(), in.Terms.FirstDue, in.Terms.Term)
	if err != nil {
		return nil, err
	}
	hash := hashReq(req, func(r *financev1.ConvertDebtToLoanRequest) { r.IdempotencyKey = "" })
	res, replayed, err := s.Idempotent(ctx, a, req.GetIdempotencyKey(), "ConvertDebtToLoan", hash, func(tx pgx.Tx) (Result, error) {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), true)
		if err != nil {
			return nil, err
		}
		if d.Version != req.GetExpectedVersion() {
			return nil, stale(d.Version)
		}
		switch {
		case d.VoidedAt != nil:
			return nil, precondition("voided", "the debt is voided")
		case d.Outstanding <= 0:
			return nil, precondition("settled", "the debt is settled")
		case d.Loan != nil:
			return nil, precondition("already_loan", "the debt is already paid monthly")
		}
		if _, err := lockWritable(ctx, tx, a, d.AccountID); err != nil {
			return nil, err
		}
		if err := checkPayAccount(ctx, tx, a, in.PayAccount, d.Currency); err != nil {
			return nil, err
		}
		var live int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM finance_debt_payments WHERE debt_id = $1::uuid AND voided_at IS NULL`, d.ID).Scan(&live); err != nil {
			return nil, wrapDB(err)
		}
		t := in.Terms
		t.Disbursed = d.Opened
		t.Prorate = t.Prorate && t.FromContract
		original := d.Principal
		if d.Existing {
			original += d.PaidBefore
		}
		// the balance the schedule runs on: the one of the ledger, unless the debt is one that existed before the app and
		// has no payment in it, where the number the user says wins (and the debt is changed to match it)
		remaining := d.Outstanding
		if d.Existing && live == 0 {
			if in.Opening > 0 {
				remaining = in.Opening
			} else if t.FromContract {
				remaining = StartBalance(original, t)
			}
		} else if in.Opening > 0 && in.Opening != d.Outstanding {
			return nil, invalidReason("loan_remaining_locked", "the balance follows the payments already recorded: adjust the debt to change it")
		}
		if remaining != d.Outstanding {
			if remaining <= 0 || remaining > original {
				return nil, invalidReason("loan_remaining_over_principal", "the balance must be above zero and not more than the original amount")
			}
			var adj int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(delta_minor), 0) FROM finance_debt_adjustments WHERE debt_id = $1::uuid`, d.ID).Scan(&adj); err != nil {
				return nil, wrapDB(err)
			}
			if remaining-adj <= 0 {
				return nil, invalidReason("loan_remaining_range", "the balance must be above zero")
			}
			if _, err := tx.Exec(ctx, `UPDATE finance_debts SET principal_minor = $2, paid_before_minor = $3 WHERE id = $1::uuid`, d.ID, remaining-adj, original-remaining); err != nil {
				return nil, wrapDB(err)
			}
		}
		if err := checkStepDates(t.Steps, t.FromContract, s.now().UTC().Truncate(24*time.Hour)); err != nil {
			return nil, err
		}
		base := remaining
		var opening *int64
		liftToContract(&t, original, remaining)
		if t.FromContract {
			base = original
			if base < remaining {
				return nil, invalidReason("loan_remaining_over_principal", "the balance is more than the original amount")
			}
			if StartBalance(base, t) != remaining {
				opening = &remaining
			}
			t.OpeningRemaining = remaining
		}
		if _, err := tx.Exec(ctx, `DELETE FROM finance_debt_schedule WHERE debt_id = $1::uuid`, d.ID); err != nil {
			return nil, wrapDB(err)
		}
		if err := s.setLoan(ctx, tx, d.ID, in, t, base, opening, req.GetLoan().GetNextBusinessDay()); err != nil {
			return nil, err
		}
		if err := insertRateSteps(ctx, tx, a.WorkspaceID, d.ID, t.Steps); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debts SET version = version + 1 WHERE id = $1::uuid`, d.ID); err != nil {
			return nil, wrapDB(err)
		}
		got, err := loadDebt(ctx, tx, a, d.ID, false)
		if err != nil {
			return nil, err
		}
		if err := s.rebuildSchedule(ctx, tx, got, shift); err != nil {
			return nil, err
		}
		return Result{"debt": d.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	got, err := s.GetDebt(ctx, a, &financev1.GetDebtRequest{DebtId: res["debt"]})
	if err != nil {
		return nil, err
	}
	return &financev1.ConvertDebtToLoanResponse{Debt: got.Debt, Replayed: replayed, CalendarIncomplete: incomplete}, nil
}

// setLoan writes the loan columns of a debt.
func (s *Store) setLoan(ctx context.Context, tx pgx.Tx, debtID string, in loanInput, t LoanTerms, base int64, opening *int64, nbd bool) error {
	_, err := tx.Exec(ctx, `UPDATE finance_debts SET loan_method = $2, rate_bps = $3, term_months = $4, grace_months = $5, first_due_on = $6, next_business_day = $7,
		period_fee_minor = $8, prepay_fee_bps = $9, loan_from_contract = $10, paid_periods_at_import = $11, opening_remaining_minor = $12, loan_base_minor = $13,
		loan_base_at = now(), prorate_first_period = $14, pay_account_id = NULLIF($15, '')::uuid, prepay_mode = $16 WHERE id = $1::uuid`,
		debtID, t.Method, t.RateBP, t.Term, t.Grace, t.FirstDue, nbd, t.PeriodFee, t.PrepayFeeBP, t.FromContract, t.PaidPeriods, opening, base,
		t.Prorate, in.PayAccount, in.Mode)
	return wrapDB(err)
}

// RemoveDebtLoan drops the loan terms and the schedule of a debt: it is an ordinary debt again, every payment is kept.
func (s *Store) RemoveDebtLoan(ctx context.Context, a Actor, req *financev1.RemoveDebtLoanRequest) (*financev1.RemoveDebtLoanResponse, error) {
	var out *financev1.RemoveDebtLoanResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, req.GetDebtId(), true)
		if err != nil {
			return err
		}
		if d.Version != req.GetExpectedVersion() {
			return stale(d.Version)
		}
		if d.VoidedAt != nil {
			return precondition("voided", "the debt is voided")
		}
		if d.Loan == nil {
			return precondition("not_loan", "the debt is not paid monthly")
		}
		if _, err := tx.Exec(ctx, `DELETE FROM finance_debt_schedule WHERE debt_id = $1::uuid`, d.ID); err != nil {
			return wrapDB(err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM finance_debt_rate_steps WHERE debt_id = $1::uuid`, d.ID); err != nil {
			return wrapDB(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debts SET loan_method = NULL, rate_bps = NULL, term_months = NULL, first_due_on = NULL, loan_base_minor = NULL, loan_base_at = NULL,
			opening_remaining_minor = NULL, grace_months = 0, period_fee_minor = 0, prepay_fee_bps = 0, loan_from_contract = false, paid_periods_at_import = 0,
			prorate_first_period = false, pay_account_id = NULL, prepay_mode = 'recompute', version = version + 1 WHERE id = $1::uuid`, d.ID); err != nil {
			return wrapDB(err)
		}
		got, err := loadDebt(ctx, tx, a, d.ID, false)
		if err != nil {
			return err
		}
		out = &financev1.RemoveDebtLoanResponse{Debt: s.debtProto(got)}
		return nil
	})
	return out, err
}

// changeRate adds, changes or removes a rate change of a loan and rebuilds the periods not paid.
func (s *Store) changeRate(ctx context.Context, a Actor, debtID string, version int64, onStr string, bp *int32) (*financev1.Debt, error) {
	on, err := s.parseDate(onStr)
	if err != nil || onStr == "" {
		return nil, invalidReason("rate_step_date", "a rate change needs a date (YYYY-MM-DD)")
	}
	if bp != nil && (*bp < 0 || int64(*bp) > maxRateBP) {
		return nil, invalidReason("loan_rate_range", "the rate is from 0% to 10000% a year")
	}
	shift, _, err := s.debtShift(ctx, a, debtID)
	if err != nil {
		return nil, err
	}
	var out *financev1.Debt
	err = s.tx(ctx, func(tx pgx.Tx) error {
		d, err := loadDebt(ctx, tx, a, debtID, true)
		if err != nil {
			return err
		}
		if d.Version != version {
			return stale(d.Version)
		}
		if d.VoidedAt != nil {
			return precondition("voided", "the debt is voided")
		}
		if d.Loan == nil {
			return precondition("not_loan", "the debt is not paid monthly")
		}
		if _, err := lockWritable(ctx, tx, a, d.AccountID); err != nil {
			return err
		}
		if bp != nil {
			if err := checkStepDates([]RateStep{{On: on}}, d.Loan.FromContract, d.Loan.baseDate()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO finance_debt_rate_steps (debt_id, workspace_id, effective_on, rate_bps) VALUES ($1::uuid, $2, $3, $4)
				ON CONFLICT (debt_id, effective_on) DO UPDATE SET rate_bps = EXCLUDED.rate_bps`, d.ID, a.WorkspaceID, on, *bp); err != nil {
				return wrapDB(err)
			}
		} else {
			tag, err := tx.Exec(ctx, `DELETE FROM finance_debt_rate_steps WHERE debt_id = $1::uuid AND effective_on = $2`, d.ID, on)
			if err != nil {
				return wrapDB(err)
			}
			if tag.RowsAffected() == 0 {
				return notFoundOr(pgx.ErrNoRows, "rate change")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE finance_debts SET version = version + 1 WHERE id = $1::uuid`, d.ID); err != nil {
			return wrapDB(err)
		}
		got, err := loadDebt(ctx, tx, a, d.ID, false)
		if err != nil {
			return err
		}
		if err := s.rebuildSchedule(ctx, tx, got, shift); err != nil {
			return err
		}
		out, err = s.debtDetail(ctx, tx, a, got)
		return err
	})
	return out, err
}

// SetDebtRate adds a rate change to a loan (or changes the one of the same day).
func (s *Store) SetDebtRate(ctx context.Context, a Actor, req *financev1.SetDebtRateRequest) (*financev1.SetDebtRateResponse, error) {
	bp := req.GetRateBps()
	d, err := s.changeRate(ctx, a, req.GetDebtId(), req.GetExpectedVersion(), req.GetEffectiveOn(), &bp)
	if err != nil {
		return nil, err
	}
	return &financev1.SetDebtRateResponse{Debt: d}, nil
}

// DeleteDebtRate removes a rate change of a loan.
func (s *Store) DeleteDebtRate(ctx context.Context, a Actor, req *financev1.DeleteDebtRateRequest) (*financev1.DeleteDebtRateResponse, error) {
	d, err := s.changeRate(ctx, a, req.GetDebtId(), req.GetExpectedVersion(), req.GetEffectiveOn(), nil)
	if err != nil {
		return nil, err
	}
	return &financev1.DeleteDebtRateResponse{Debt: d}, nil
}

// periodLabel is "5/240".
func periodLabel(seq, term int) string { return itoa(seq) + "/" + itoa(term) }
