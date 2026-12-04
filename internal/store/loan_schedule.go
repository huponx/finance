package store

import (
	"math"
	"math/big"
	"sort"
	"time"
)

// The schedule of a loan paid monthly (a debt with loan terms). It is pure: no database, no clock. The schedule is DERIVED
// from the terms and the payments, so voiding a payment only needs a new Replay.
//
// Three balances are followed (see Replay): the contract balance (what the schedule says is owed: the principal of a
// period comes from it), the credit C (a prepayment that was not taken off the principal of the periods yet, only for the
// "offset" effect) and the actual balance = contract balance - C, which is what the interest is charged on.

// Loan methods.
const (
	MethodEqualPrincipal = "equal_principal"
	MethodFlat           = "flat"
	MethodAnnuity        = "annuity"
	MethodInterestOnly   = "interest_only"
)

// Prepayment effects.
const (
	EffectRecompute = "recompute"
	EffectOffset    = "offset"
)

// RateStep is a change of the yearly rate (basis points) from a day on.
type RateStep struct {
	On time.Time
	BP int64
}

// LoanTerms are the terms of a loan.
type LoanTerms struct {
	Method string
	// RateBP is the initial yearly rate in basis points (1050 = 10.5%); Steps change it from a day on.
	RateBP int64
	Steps  []RateStep
	// Term is the number of periods, the grace ones included; Grace the first ones that pay interest only.
	Term, Grace int
	// FirstDue is the due date of the first period (of the contract when FromContract, else of the first one to pay).
	FirstDue    time.Time
	PeriodFee   int64
	PrepayFeeBP int64
	// Shift moves a due date to a working day; nil keeps it. It never applies to a period of history.
	Shift func(time.Time) time.Time
	// Disbursed and Prorate: the interest of the first period is by the days from Disbursed to the first due date.
	Disbursed time.Time
	Prorate   bool
	// FromContract: the schedule starts at the contract and its first PaidPeriods periods are history. Otherwise the
	// periods are numbered from PaidPeriods + 1 and nothing is history.
	FromContract bool
	PaidPeriods  int
	// OpeningRemaining is the balance reported by the bank when it differs from the computed one (0 = none). Lower than
	// the contract balance it means a prepayment was made: with PrepayMode "offset" it is a credit that the next periods
	// use up (no principal until then), otherwise the balance is split again over the periods left.
	OpeningRemaining int64
	PrepayMode       string
}

// Period is one period of a schedule.
type Period struct {
	Seq                      int
	Due                      time.Time
	Principal, Interest, Fee int64
	// Done: paid in full (principal); Historical: paid before the app; Cancelled: closed by a settlement.
	Done, Historical, Cancelled bool
	// What was paid for the period.
	PaidPrincipal, PaidInterest, PaidFee int64

	// the state the period was generated from (a prepayment rebuilds the periods from it)
	sched, bStart, cStart, flatStart int64
}

// Partial reports a period with part of its principal paid.
func (p Period) Partial() bool { return !p.Done && !p.Cancelled && p.PaidPrincipal > 0 }

// AmountDue is principal + interest + fee of the period.
func (p Period) AmountDue() int64 { return p.Principal + p.Interest + p.Fee }

// LoanPayment is a payment of the loan, in the order it was made.
type LoanPayment struct {
	PaidOn                   time.Time
	Seq                      int // 0: for no period, all its principal is a prepayment
	Principal, Interest, Fee int64
	Effect                   string // EffectRecompute | EffectOffset
}

// LoanAdjustment raises or lowers the balance.
type LoanAdjustment struct {
	On    time.Time
	Delta int64
}

type genState struct{ b, c, flat int64 }

type loanCalc struct {
	LoanTerms
	first int // the seq of FirstDue
}

func newLoanCalc(t LoanTerms) *loanCalc {
	l := &loanCalc{LoanTerms: t, first: 1}
	if !t.FromContract {
		l.first = t.PaidPeriods + 1
	}
	sort.SliceStable(l.Steps, func(i, j int) bool { return l.Steps[i].On.Before(l.Steps[j].On) })
	return l
}

func (l *loanCalc) nominal(seq int) time.Time { return nominalDue(l.FirstDue, seq, l.first-1) }

// accrualStart is the day the interest of a period starts: the nominal due date of the period before.
func (l *loanCalc) accrualStart(seq int) time.Time {
	if seq == l.first {
		if l.Prorate && !l.Disbursed.IsZero() {
			return l.Disbursed
		}
		return addMonths(l.FirstDue, -1)
	}
	return l.nominal(seq - 1)
}

// rateAt is the rate of the period: the latest change on or before the day it starts, else the initial rate.
func (l *loanCalc) rateAt(day time.Time) int64 {
	rate := l.RateBP
	for _, s := range l.Steps {
		if s.On.After(day) {
			break
		}
		rate = s.BP
	}
	return rate
}

// roundDiv is a*b/c rounded half up, in big integers (no overflow).
func roundDiv(a, b, c int64) int64 { return roundMulDiv(c, a, b) }

// roundMulDiv is the product of the factors divided by den, rounded half up.
func roundMulDiv(den int64, factors ...int64) int64 {
	num := big.NewInt(1)
	for _, f := range factors {
		num.Mul(num, big.NewInt(f))
	}
	d := big.NewInt(den)
	num.Mul(num, big.NewInt(2))
	num.Add(num, d)
	d.Mul(d, big.NewInt(2))
	return num.Quo(num, d).Int64()
}

// monthInterest is the interest of a whole month on balance at a yearly rate in basis points.
func monthInterest(balance, rateBP int64) int64 {
	if balance <= 0 || rateBP <= 0 {
		return 0
	}
	return roundDiv(balance, rateBP, 12*10000)
}

// annuityPayment is the equal payment (principal + interest) that pays balance in n periods at a yearly rate.
func annuityPayment(balance, rateBP int64, n int) int64 {
	if n <= 0 {
		return balance
	}
	r := float64(rateBP) / 12 / 10000
	if r == 0 {
		return int64(math.Round(float64(balance) / float64(n)))
	}
	return int64(math.Round(float64(balance) * r / (1 - math.Pow(1+r, -float64(n)))))
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// generate returns the periods from..to (to = 0: the last one) from a state and the state after them.
func (l *loanCalc) generate(from, to int, st genState) ([]Period, genState) {
	if to == 0 || to > l.Term {
		to = l.Term
	}
	var out []Period
	var pmt, pmtRate, unit int64
	pmtSet, unitSet := false, false
	for k := from; k <= to; k++ {
		nominal := l.nominal(k)
		rate := l.rateAt(l.accrualStart(k))
		n := l.Term - maxInt(k-1, l.Grace) // the periods that amortize, this one included
		var p int64
		switch {
		case k == l.Term:
			p = st.b
		case k <= l.Grace || l.Method == MethodInterestOnly:
			p = 0
		case l.Method == MethodAnnuity:
			if !pmtSet || rate != pmtRate {
				pmt, pmtRate, pmtSet = annuityPayment(st.b, rate, n), rate, true
			}
			p = pmt - monthInterest(st.b, rate)
		default: // equal principal and flat: the balance split equally over the periods left, the last takes the rest
			if !unitSet {
				unit, unitSet = st.b/int64(n), true
			}
			p = unit
		}
		if p < 0 {
			p = 0
		}
		if p > st.b {
			p = st.b
		}
		base := st.b - st.c
		if l.Method == MethodFlat {
			base = st.flat
		}
		interest := roundDiv(maxInt64(base, 0), rate, 12*10000)
		if k == l.first && l.Prorate && !l.Disbursed.IsZero() {
			if days := int64(nominal.Sub(l.Disbursed).Hours() / 24); days >= 0 {
				interest = roundMulDiv(12*10000*30, maxInt64(base, 0), rate, days)
			}
		}
		use := minInt64(st.c, p)
		due := nominal
		if l.Shift != nil {
			due = l.Shift(nominal)
		}
		out = append(out, Period{Seq: k, Due: due, Principal: p - use, Interest: interest, Fee: l.PeriodFee,
			sched: p, bStart: st.b, cStart: st.c, flatStart: st.flat})
		st.c -= use
		st.b -= p
	}
	return out, st
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// start gives the periods of history, the state the periods to pay start from and the balance owed at that point.
func (l *loanCalc) start(base int64) ([]Period, genState, int64) {
	st := genState{b: base, flat: base}
	if !l.FromContract || (l.PaidPeriods == 0 && l.OpeningRemaining == 0) {
		return nil, st, base
	}
	var hist []Period
	end := st
	if l.PaidPeriods > 0 {
		hist, end = l.generate(1, l.PaidPeriods, st)
	}
	for i := range hist {
		hist[i].Done, hist[i].Historical = true, true
		hist[i].Due = l.nominal(hist[i].Seq)
		hist[i].PaidPrincipal = hist[i].Principal
		hist[i].PaidInterest, hist[i].PaidFee = hist[i].Interest, hist[i].Fee
	}
	if l.OpeningRemaining > 0 && l.OpeningRemaining != end.b {
		if l.PrepayMode == EffectOffset && l.Method != MethodFlat && l.OpeningRemaining < end.b {
			end = genState{b: end.b, c: end.b - l.OpeningRemaining, flat: end.flat}
		} else {
			end = genState{b: l.OpeningRemaining, flat: l.OpeningRemaining}
		}
	}
	return hist, end, end.b - end.c
}

// StartBalance is the balance owed when the periods still to pay start: the principal, or what is left of the contract
// after the periods of history (the one the bank reports when given).
func StartBalance(base int64, t LoanTerms) int64 {
	_, _, owed := newLoanCalc(t).start(base)
	return owed
}

// BuildSchedule is the schedule of a loan before any payment.
func BuildSchedule(principal int64, t LoanTerms) []Period { return Replay(principal, t, nil, nil) }

type paidAcc struct{ p, i, f int64 }

// Replay builds the schedule from base (the principal the schedule starts from) and the payments and the adjustments made
// after it, in the order they happened:
//   - a payment for a period fills the periods not done from the earliest, up to that one (and the next ones that are due
//     by the day of the payment), the principal first; the principal that is left is a prepayment. A payment for no
//     period is a prepayment as a whole;
//   - a prepayment with the "offset" effect adds to the credit C (the periods after it pay no principal until it is used
//     up, their interest is on the actual balance); with "recompute" the contract balance becomes the actual balance and
//     the periods left are split again from it;
//   - a payment that leaves nothing owed cancels the periods after it.
//
// Periods paid are kept as they were paid; the ones not paid are rebuilt from the balance now, with the rate of each.
func Replay(base int64, t LoanTerms, pays []LoanPayment, adjs []LoanAdjustment) []Period {
	l := newLoanCalc(t)
	hist, st, actual := l.start(base)
	frozen := hist
	tail, _ := l.generate(l.first+len(hist), 0, st)
	paid := map[int]*paidAcc{}
	acc := func(seq int) *paidAcc {
		if paid[seq] == nil {
			paid[seq] = &paidAcc{}
		}
		return paid[seq]
	}
	// freeze the periods at the head that are done
	settleHead := func() {
		for len(tail) > 0 {
			h := tail[0]
			a := paid[h.Seq]
			if a == nil || !(a.p > 0 || a.i > 0 || a.f > 0) || a.p < h.Principal {
				return
			}
			h.Done, h.PaidPrincipal, h.PaidInterest, h.PaidFee = true, a.p, a.i, a.f
			h.Interest, h.Fee = a.i, a.f
			frozen = append(frozen, h)
			tail = tail[1:]
		}
	}
	cancel := func() {
		for _, h := range tail {
			if a := paid[h.Seq]; a != nil && (a.p > 0 || a.i > 0 || a.f > 0) {
				h.Done, h.PaidPrincipal, h.PaidInterest, h.PaidFee = true, a.p, a.i, a.f
				frozen = append(frozen, h)
				continue
			}
			h.Cancelled, h.Principal, h.Interest, h.Fee = true, 0, 0, 0
			frozen = append(frozen, h)
		}
		tail = nil
	}
	type event struct {
		on  time.Time
		pay *LoanPayment
		adj *LoanAdjustment
	}
	var events []event
	for i := range pays {
		events = append(events, event{on: pays[i].PaidOn, pay: &pays[i]})
	}
	for i := range adjs {
		events = append(events, event{on: adjs[i].On, adj: &adjs[i]})
	}
	// by day, the payments of a day before its adjustments; the order given is kept otherwise
	sort.SliceStable(events, func(i, j int) bool {
		if !events[i].on.Equal(events[j].on) {
			return events[i].on.Before(events[j].on)
		}
		return events[i].pay != nil && events[j].pay == nil
	})
	for _, e := range events {
		if len(tail) == 0 {
			break
		}
		if e.adj != nil {
			actual += e.adj.Delta
			h := tail[0]
			st := genState{b: h.bStart + e.adj.Delta, c: h.cStart, flat: h.flatStart + e.adj.Delta}
			tail, _ = l.generate(h.Seq, 0, st)
			settleHead() // the period at the head may now be covered by what was already paid
			if actual <= 0 {
				cancel()
			}
			continue
		}
		p := e.pay
		actual -= p.Principal
		left, iLeft, fLeft := p.Principal, p.Interest, p.Fee
		if p.Seq > 0 {
			var last *Period
			for i := range tail {
				per := &tail[i]
				if per.Seq > p.Seq && per.Due.After(p.PaidOn) {
					break
				}
				if left == 0 && iLeft == 0 && fLeft == 0 {
					break
				}
				a := acc(per.Seq)
				take := minInt64(left, maxInt64(per.Principal-a.p, 0))
				ti := minInt64(iLeft, maxInt64(per.Interest-a.i, 0))
				tf := minInt64(fLeft, maxInt64(per.Fee-a.f, 0))
				if take <= 0 && ti <= 0 && tf <= 0 && per.Seq != p.Seq {
					continue
				}
				a.p, a.i, a.f = a.p+take, a.i+ti, a.f+tf
				left, iLeft, fLeft = left-take, iLeft-ti, fLeft-tf
				last = per
			}
			if last != nil { // what was declared above the schedule belongs to the last period it reached
				a := acc(last.Seq)
				a.i, a.f = a.i+iLeft, a.f+fLeft
			}
		}
		settleHead()
		if actual <= 0 {
			cancel()
			continue
		}
		if left > 0 && len(tail) > 0 {
			h := tail[0]
			var st genState
			if p.Effect == EffectOffset && l.Method != MethodFlat {
				st = genState{b: h.bStart, c: h.cStart + left, flat: h.flatStart}
			} else {
				b := actual
				if a := paid[h.Seq]; a != nil {
					b += a.p
				}
				st = genState{b: b, flat: b}
			}
			tail, _ = l.generate(h.Seq, 0, st)
		}
	}
	if actual <= 0 && len(tail) > 0 {
		cancel()
	}
	for i := range tail {
		if a := paid[tail[i].Seq]; a != nil {
			tail[i].PaidPrincipal, tail[i].PaidInterest, tail[i].PaidFee = a.p, a.i, a.f
		}
	}
	return append(frozen, tail...)
}

// LoanTotals sums the periods that are not cancelled.
func LoanTotals(ps []Period) (principal, interest, fee int64) {
	for _, p := range ps {
		if p.Cancelled {
			continue
		}
		principal += p.Principal
		interest += p.Interest
		fee += p.Fee
	}
	return
}

// PrepayFee is the fee of prepaying principal.
func PrepayFee(principal, bp int64) int64 {
	if principal <= 0 || bp <= 0 {
		return 0
	}
	return roundDiv(principal, bp, 10000)
}
