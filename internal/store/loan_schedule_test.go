package store

import (
	"testing"
	"time"
)

const m120 = 120_000_000

func terms(method string) LoanTerms {
	return LoanTerms{Method: method, RateBP: 1200, Term: 12, FirstDue: d(2026, 2, 5)}
}

func sums(ps []Period) (p, i, f int64) { return LoanTotals(ps) }

func requirePrincipal(t *testing.T, ps []Period, want int64) {
	t.Helper()
	if p, _, _ := sums(ps); p != want {
		t.Fatalf("principal total = %d, want %d", p, want)
	}
}

func TestLoanEqualPrincipal(t *testing.T) {
	ps := BuildSchedule(m120, terms(MethodEqualPrincipal))
	if len(ps) != 12 || ps[0].Principal != 10_000_000 || ps[0].Interest != 1_200_000 || ps[1].Interest != 1_100_000 || ps[11].Interest != 100_000 {
		t.Fatalf("bad schedule %+v", ps)
	}
	p, i, _ := sums(ps)
	if p != m120 || i != 7_800_000 {
		t.Fatalf("totals %d %d", p, i)
	}
}

func TestLoanFlat(t *testing.T) {
	ps := BuildSchedule(m120, terms(MethodFlat))
	p, i, _ := sums(ps)
	if p != m120 || i != 14_400_000 || ps[11].Interest != 1_200_000 || ps[0].Principal != 10_000_000 {
		t.Fatalf("flat %d %d %+v", p, i, ps[0])
	}
}

func TestLoanAnnuity(t *testing.T) {
	ps := BuildSchedule(m120, terms(MethodAnnuity))
	if got := ps[0].Principal + ps[0].Interest; got != 10_661_855 {
		t.Fatalf("pmt = %d", got)
	}
	requirePrincipal(t, ps, m120)
}

func TestLoanInterestOnly(t *testing.T) {
	ps := BuildSchedule(m120, terms(MethodInterestOnly))
	for i, p := range ps {
		want := int64(0)
		if i == 11 {
			want = m120
		}
		if p.Principal != want || p.Interest != 1_200_000 {
			t.Fatalf("period %d: %+v", i+1, p)
		}
	}
}

func TestLoanGraceAndFee(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	tm.Grace, tm.PeriodFee = 3, 50_000
	ps := BuildSchedule(m120, tm)
	for i := 0; i < 3; i++ {
		if ps[i].Principal != 0 || ps[i].Interest != 1_200_000 || ps[i].Fee != 50_000 {
			t.Fatalf("grace period %d: %+v", i+1, ps[i])
		}
	}
	if ps[3].Principal != 120_000_000/9 {
		t.Fatalf("after grace %+v", ps[3])
	}
	requirePrincipal(t, ps, m120)
}

func TestLoanPrincipalAlwaysSums(t *testing.T) {
	for _, m := range []string{MethodEqualPrincipal, MethodFlat, MethodAnnuity, MethodInterestOnly} {
		for _, term := range []int{1, 2, 7, 13, 240} {
			for _, grace := range []int{0, 1} {
				if grace >= term {
					continue
				}
				tm := LoanTerms{Method: m, RateBP: 1050, Term: term, Grace: grace, FirstDue: d(2026, 1, 31)}
				requirePrincipal(t, BuildSchedule(1_000_003, tm), 1_000_003)
			}
		}
	}
}

func TestLoanDay31AndFebruary(t *testing.T) {
	tm := LoanTerms{Method: MethodEqualPrincipal, RateBP: 1200, Term: 4, FirstDue: d(2027, 1, 31)}
	ps := BuildSchedule(1_000_000, tm)
	want := []time.Time{d(2027, 1, 31), d(2027, 2, 28), d(2027, 3, 31), d(2027, 4, 30)}
	for i, w := range want {
		if !ps[i].Due.Equal(w) {
			t.Fatalf("period %d due %v want %v", i+1, ps[i].Due, w)
		}
	}
}

func TestLoanShiftDoesNotDrift(t *testing.T) {
	tm := LoanTerms{Method: MethodEqualPrincipal, RateBP: 1200, Term: 3, FirstDue: d(2026, 2, 7), // a Saturday
		Shift: func(x time.Time) time.Time {
			for x.Weekday() == time.Saturday || x.Weekday() == time.Sunday {
				x = x.AddDate(0, 0, 1)
			}
			return x
		}}
	ps := BuildSchedule(300, tm)
	if !ps[0].Due.Equal(d(2026, 2, 9)) || !ps[1].Due.Equal(d(2026, 3, 9)) || !ps[2].Due.Equal(d(2026, 4, 7)) {
		t.Fatalf("%v %v %v", ps[0].Due, ps[1].Due, ps[2].Due)
	}
}

func TestLoanRateChange(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	// 12% for the first 6 periods (accrual from 5 Jan .. 5 Jun), 6% from the period that starts on 5 Jul
	tm.Steps = []RateStep{{On: d(2026, 7, 5), BP: 600}}
	ps := BuildSchedule(m120, tm)
	want := []int64{1_200_000, 1_100_000, 1_000_000, 900_000, 800_000, 700_000, 300_000, 250_000, 200_000, 150_000, 100_000, 50_000}
	for i, w := range want {
		if ps[i].Interest != w {
			t.Fatalf("period %d interest %d want %d", i+1, ps[i].Interest, w)
		}
	}
	if _, i, _ := sums(ps); i != 6_750_000 {
		t.Fatalf("total interest %d", i)
	}
	// the change is removed: back to the old rate
	tm.Steps = nil
	if _, i, _ := sums(BuildSchedule(m120, tm)); i != 7_800_000 {
		t.Fatalf("interest %d", i)
	}
}

func TestLoanAnnuityRateChange(t *testing.T) {
	tm := terms(MethodAnnuity)
	tm.Steps = []RateStep{{On: d(2026, 7, 5), BP: 600}}
	ps := BuildSchedule(m120, tm)
	requirePrincipal(t, ps, m120)
	a, b := ps[0].Principal+ps[0].Interest, ps[7].Principal+ps[7].Interest
	if a == b {
		t.Fatalf("the payment did not change: %d", a)
	}
	// the new payment pays what is left in the periods left at the new rate
	if want := annuityPayment(ps[6].bStart, 600, 6); ps[6].Principal+ps[6].Interest != want {
		t.Fatalf("pmt %d want %d", ps[6].Principal+ps[6].Interest, want)
	}
}

func pay(on time.Time, seq int, p, i int64, effect string) LoanPayment {
	return LoanPayment{PaidOn: on, Seq: seq, Principal: p, Interest: i, Effect: effect}
}

func TestLoanPayPeriodAndRecompute(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	pays := []LoanPayment{
		pay(d(2026, 2, 5), 1, 10_000_000, 1_200_000, ""),
		pay(d(2026, 2, 10), 0, 30_000_000, 0, EffectRecompute),
	}
	ps := Replay(m120, tm, pays, nil)
	if !ps[0].Done || ps[0].Interest != 1_200_000 {
		t.Fatalf("period 1 %+v", ps[0])
	}
	// 80,000,000 over periods 2..12
	if ps[1].Principal != 80_000_000/11 || ps[1].Interest != 800_000 {
		t.Fatalf("period 2 %+v", ps[1])
	}
	if ps[1].Principal != 7_272_727 {
		t.Fatalf("principal %d", ps[1].Principal)
	}
	requirePrincipal(t, ps, m120-30_000_000)
	// the last absorbs the cents: 80,000,000 - 10*7,272,727
	if ps[11].Principal != 80_000_000-10*7_272_727 {
		t.Fatalf("last %d", ps[11].Principal)
	}
}

func TestLoanOffset(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	pays := []LoanPayment{
		pay(d(2026, 2, 5), 1, 10_000_000, 1_200_000, ""),
		pay(d(2026, 2, 10), 0, 30_000_000, 0, EffectOffset),
	}
	ps := Replay(m120, tm, pays, nil)
	for k := 2; k <= 4; k++ {
		if p := ps[k-1]; p.Principal != 0 || p.Interest != 800_000 {
			t.Fatalf("period %d %+v", k, p)
		}
	}
	wantInt := []int64{800_000, 700_000, 600_000, 500_000, 400_000, 300_000, 200_000, 100_000}
	for i, w := range wantInt {
		p := ps[4+i]
		if p.Principal != 10_000_000 || p.Interest != w {
			t.Fatalf("period %d: %+v want interest %d", p.Seq, p, w)
		}
	}
	if len(ps) != 12 || !ps[11].Due.Equal(d(2027, 1, 5)) {
		t.Fatalf("the last period moved: %d %v", len(ps), ps[11].Due)
	}
	requirePrincipal(t, ps, m120-30_000_000)
}

func TestLoanOffsetThenRecompute(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	pays := []LoanPayment{
		pay(d(2026, 2, 5), 1, 10_000_000, 1_200_000, ""),
		pay(d(2026, 2, 10), 0, 30_000_000, 0, EffectOffset),
		pay(d(2026, 2, 11), 0, 10_000_000, 0, EffectRecompute),
	}
	ps := Replay(m120, tm, pays, nil)
	// actual balance 70,000,000 over periods 2..12
	if ps[1].Principal != 70_000_000/11 || ps[1].Interest != 700_000 {
		t.Fatalf("%+v", ps[1])
	}
	requirePrincipal(t, ps, 70_000_000+10_000_000)
}

func TestLoanOffsetWithRateChange(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	tm.Steps = []RateStep{{On: d(2026, 4, 5), BP: 600}}
	pays := []LoanPayment{pay(d(2026, 1, 20), 0, 20_000_000, 0, EffectOffset)}
	ps := Replay(m120, tm, pays, nil)
	// periods 1 and 2 pay no principal; the interest is on 100,000,000 at 12%, then 6% from period 4
	if ps[0].Principal != 0 || ps[1].Principal != 0 || ps[2].Principal != 10_000_000 {
		t.Fatalf("%+v %+v %+v", ps[0], ps[1], ps[2])
	}
	if ps[0].Interest != 1_000_000 || ps[3].Interest != 500_000*9/10 && ps[3].Interest <= 0 {
		t.Fatalf("interest %+v", ps[3])
	}
	requirePrincipal(t, ps, 100_000_000)
}

func TestLoanPartialPeriod(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	ps := Replay(m120, tm, []LoanPayment{pay(d(2026, 2, 5), 1, 4_000_000, 1_200_000, "")}, nil)
	if ps[0].Done || !ps[0].Partial() || ps[0].PaidPrincipal != 4_000_000 || ps[0].Principal != 10_000_000 {
		t.Fatalf("%+v", ps[0])
	}
	// the rest of the period is still due and the later periods did not change
	if ps[1].Principal != 10_000_000 || ps[1].Interest != 1_100_000 {
		t.Fatalf("%+v", ps[1])
	}
}

func TestLoanSeveralPeriodsAtOnce(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	// paid on 10 Apr: periods 1..3 are due; one payment of 30,000,000 pays them
	ps := Replay(m120, tm, []LoanPayment{pay(d(2026, 4, 10), 1, 30_000_000, 3_300_000, "")}, nil)
	for i := 0; i < 3; i++ {
		if !ps[i].Done {
			t.Fatalf("period %d not done: %+v", i+1, ps[i])
		}
	}
	if ps[3].Done || ps[3].Principal != 10_000_000 {
		t.Fatalf("%+v", ps[3])
	}
}

func TestLoanSettle(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	pays := []LoanPayment{pay(d(2026, 2, 5), 1, 10_000_000, 1_200_000, ""), pay(d(2026, 2, 20), 0, 110_000_000, 500_000, EffectRecompute)}
	ps := Replay(m120, tm, pays, nil)
	if !ps[0].Done {
		t.Fatalf("%+v", ps[0])
	}
	for _, p := range ps[1:] {
		if !p.Cancelled {
			t.Fatalf("period %d not cancelled", p.Seq)
		}
	}
}

func TestLoanPayEveryPeriodSettles(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	ps := BuildSchedule(m120, tm)
	var pays []LoanPayment
	for _, p := range ps {
		pays = append(pays, pay(p.Due, p.Seq, p.Principal, p.Interest, ""))
	}
	got := Replay(m120, tm, pays, nil)
	for _, p := range got {
		if !p.Done {
			t.Fatalf("period %d is not done", p.Seq)
		}
	}
}

func TestLoanImportFromContract(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	tm.FirstDue = d(2025, 11, 5)
	tm.FromContract, tm.PaidPeriods = true, 3
	ps := BuildSchedule(m120, tm)
	if len(ps) != 12 || !ps[0].Historical || !ps[2].Historical || ps[3].Historical {
		t.Fatalf("history wrong")
	}
	if ps[3].Principal != 10_000_000 || ps[3].Interest != 900_000 {
		t.Fatalf("%+v", ps[3])
	}
	// the bank says 85,000,000 is left: the next periods are built from it
	tm.OpeningRemaining = 85_000_000
	ps = BuildSchedule(m120, tm)
	if ps[3].Principal != 85_000_000/9 || ps[3].Interest != 850_000 {
		t.Fatalf("%+v", ps[3])
	}
	if StartBalance(m120, tm) != 85_000_000 {
		t.Fatal("start balance")
	}
}

func TestLoanImportRemainingOnly(t *testing.T) {
	tm := LoanTerms{Method: MethodEqualPrincipal, RateBP: 1200, Term: 10, PaidPeriods: 2, FirstDue: d(2026, 3, 5)}
	ps := BuildSchedule(80_000_000, tm)
	if len(ps) != 8 || ps[0].Seq != 3 || ps[7].Seq != 10 || ps[0].Principal != 10_000_000 || ps[0].Historical {
		t.Fatalf("%+v", ps[0])
	}
}

func TestLoanImportRateStepInThePast(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	tm.FirstDue = d(2025, 11, 5)
	tm.FromContract, tm.PaidPeriods = true, 2
	tm.Steps = []RateStep{{On: d(2025, 12, 5), BP: 600}}
	ps := BuildSchedule(m120, tm)
	// periods 1 and 2 at 12%; the period that starts on 5 Dec (the third) at 6%: 0.5% of 100,000,000
	if ps[0].Interest != 1_200_000 || ps[1].Interest != 1_100_000 || ps[2].Interest != 500_000 {
		t.Fatalf("%+v %+v %+v", ps[0], ps[1], ps[2])
	}
}

func TestLoanProrateFirstPeriod(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	tm.FirstDue = d(2026, 2, 5)
	tm.Disbursed, tm.Prorate = d(2026, 1, 15), true
	ps := BuildSchedule(m120, tm)
	if ps[0].Interest != 1_200_000*21/30 || ps[1].Interest != 1_100_000 {
		t.Fatalf("%+v %+v", ps[0], ps[1])
	}
	tm.Prorate = false
	if BuildSchedule(m120, tm)[0].Interest != 1_200_000 {
		t.Fatal("whole month expected")
	}
}

func TestLoanAdjustment(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	ps := Replay(m120, tm, nil, []LoanAdjustment{{On: d(2026, 1, 10), Delta: -12_000_000}})
	requirePrincipal(t, ps, 108_000_000)
	if ps[0].Principal != 9_000_000 {
		t.Fatalf("%+v", ps[0])
	}
}

func TestLoanPrepayFee(t *testing.T) {
	if PrepayFee(30_000_000, 200) != 600_000 {
		t.Fatal("fee")
	}
}

func TestLoanAdjustmentCompletesPartialPeriod(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	pays := []LoanPayment{pay(d(2026, 1, 20), 1, 9_000_000, 1_000_000, "")}
	ps := Replay(m120, tm, pays, []LoanAdjustment{{On: d(2026, 1, 20), Delta: -12_000_000}})
	if !ps[0].Done || ps[0].Principal != 9_000_000 {
		t.Fatalf("%+v", ps[0])
	}
}

func TestLoanImportAheadOfContractOffsetsPrincipal(t *testing.T) {
	tm := terms(MethodEqualPrincipal)
	tm.FirstDue = d(2025, 11, 5)
	tm.FromContract, tm.PaidPeriods, tm.OpeningRemaining, tm.PrepayMode = true, 3, 50_000_000, EffectOffset
	ps := BuildSchedule(m120, tm)
	// the contract says 90,000,000 is left, the bank says 50,000,000: 40,000,000 was prepaid and covers periods 4..7
	for k := 4; k <= 7; k++ {
		if p := ps[k-1]; p.Principal != 0 || p.Interest != 500_000 {
			t.Fatalf("period %d: %+v", k, p)
		}
	}
	if ps[7].Principal != 10_000_000 || ps[7].Interest != 500_000 || len(ps) != 12 {
		t.Fatalf("period 8: %+v", ps[7])
	}
	if StartBalance(m120, tm) != 50_000_000 {
		t.Fatal("start balance")
	}
	requirePrincipal(t, ps[3:], 50_000_000)
	// recompute splits the 50,000,000 over the 9 periods left
	tm.PrepayMode = EffectRecompute
	if ps = BuildSchedule(m120, tm); ps[3].Principal != 50_000_000/9 {
		t.Fatalf("%+v", ps[3])
	}
}
